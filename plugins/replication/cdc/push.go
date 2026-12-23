// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"fmt"
	"sync"
	"time"

	"github.com/signal18/replication-manager/plugins/replication/wire"
)

// The publisher's concurrent uploads (CDC_S3_STREAM.md, "Concurrent uploads at the publisher"):
// a checkpoint is numbered when it is cut and handed to one of at most N uploads; N is self-tuned
// on the bytes/s uploaded (the tuner, T2), at most replication-plugin-threads-max. Uploads end in
// any order; what is committed (the State, the local reader told) is the run of checkpoints with
// every earlier one uploaded, in order, and the published mark (wire.PublishedMark) says how far
// that run goes, for a reader that meets a gap. Every method is called by the one goroutine that
// owns the stream (the capture, under its lock): the commits run there, never in an upload.

// pushRateWindow is the least time a measure of the uploaded bytes/s covers.
const pushRateWindow = 2 * time.Second

// pushMarkEvery is the least time between two writes of the published mark.
const pushMarkEvery = time.Second

// pushJob is one checkpoint handed to an upload: its commit runs once it and every earlier one
// are uploaded.
type pushJob struct {
	seq    int64
	commit func(n int64) error
	ended  bool
	n      int64
	err    error
}

type pushResult struct {
	job *pushJob
	n   int64
	err error
}

// pusher uploads the checkpoints of one stream path, up to its tuner's N at once.
type pusher struct {
	tr      Transport
	tune    *tuner // nil: one upload at a time, no mark (replication-plugin-threads-max 1)
	results chan pushResult
	jobs    []*pushJob    // handed out, not committed, in sequence order
	running int           // uploads not ended
	failed  error         // the first upload that failed: the stream stops
	created chan struct{} // closed once the last checkpoint handed out is created in tr

	committed int64 // the highest checkpoint with every earlier one uploaded (and committed)
	marked    int64 // the mark last written
	markedAt  time.Time

	// the measure of the uploaded bytes/s: bytes ended since winStart, and whether the publisher
	// had to wait for a free upload in that window (else it measures the source)
	winStart time.Time
	winBytes int64
	waited   bool
}

// inFlightBounds is where a self-tuned count in flight starts (replication-plugin-threads) and its
// most (replication-plugin-threads-max, 0: 4 x threads), capped by maxThreads.
func inFlightBounds(threads, threadsMax int) (start, hi int) {
	start = threadsOf(threads)
	hi = threadsMax
	if hi <= 0 {
		hi = 4 * start
	}
	return start, min(hi, maxThreads)
}

// newPusher is the uploads of tr, its committed checkpoint base (everything up to it is there).
// With more than one upload allowed, the published mark is written now, before any upload: a
// reader of the path then never takes the first checkpoint it sees for the stream's first one.
func newPusher(tr Transport, cfg wire.Config, base int64) (*pusher, error) {
	p := &pusher{tr: tr, results: make(chan pushResult, maxThreads), committed: base, winStart: time.Now()}
	start, hi := inFlightBounds(cfg.Threads, cfg.ThreadsMax)
	if hi <= 1 {
		return p, nil
	}
	p.tune = newTuner(min(start, hi), hi)
	if err := p.mark(true); err != nil {
		return nil, err
	}
	return p, nil
}

// N is the uploads allowed at once now.
func (p *pusher) N() int {
	if p == nil || p.tune == nil {
		return 1
	}
	return p.tune.N()
}

// InFlight is the checkpoints handed out and not committed yet.
func (p *pusher) InFlight() int {
	if p == nil {
		return 0
	}
	return len(p.jobs)
}

// Committed is the highest checkpoint with every earlier one uploaded.
func (p *pusher) Committed() int64 { return p.committed }

// Submit hands checkpoint m (its Seq set, the next after the last one handed out) to an upload,
// once one is free; commit runs when it and every earlier one are uploaded, n its size. The
// commits of the uploads that ended meanwhile run here. An upload that failed is returned.
func (p *pusher) Submit(m wire.Manifest, files map[string][]byte, commit func(n int64) error) error {
	if err := p.Collect(); err != nil {
		return err
	}
	for p.running >= p.N() {
		p.waited = true
		if err := p.take(<-p.results); err != nil {
			return err
		}
	}
	j := &pushJob{seq: m.Seq, commit: commit}
	p.jobs = append(p.jobs, j)
	p.running++
	if p.tune == nil {
		// one upload at a time: written here, visible and committed when Submit returns, as before
		n, err := publishTo(p.tr, m, files)
		return p.take(pushResult{job: j, n: n, err: err})
	}
	// the checkpoints are created in sequence order (Create waits for room in the transport): a
	// later one never takes the room an earlier one waits for, which its reader, held at the gap,
	// would never free
	prev, created := p.created, make(chan struct{})
	p.created = created
	go func() {
		if prev != nil {
			<-prev
		}
		w, err := p.tr.Create(m.Seq)
		close(created)
		var n int64
		if err == nil {
			n, err = writeCheckpoint(w, m, files)
		}
		releaseSpool(files) // a build's spooled part: written, or failed, its files go
		p.results <- pushResult{job: j, n: n, err: err}
	}()
	return nil
}

// collectEvery runs p's Collect every pushMarkEvery under mu (the lock its Submit runs under)
// until the function returned is called: an upload that ends is committed and its published mark
// written then, not at the next Submit (a part of a gigabyte is cut every few seconds or more,
// its reader held one part behind the uploads, 04/12).
func collectEvery(mu sync.Locker, p func() *pusher) (stop func()) {
	done := make(chan struct{})
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		t := time.NewTicker(pushMarkEvery / 4)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-t.C:
				mu.Lock()
				p().Collect() // a failure is returned by the next Submit or Drain
				mu.Unlock()
			}
		}
	}()
	var once sync.Once
	return func() { once.Do(func() { close(done); <-ended }) }
}

// Collect commits what ended, without waiting, and writes the published mark when it is due.
func (p *pusher) Collect() error {
	if p == nil {
		return nil
	}
	for {
		select {
		case r := <-p.results:
			if err := p.take(r); err != nil {
				return err
			}
		default:
			if p.failed != nil {
				return p.failed
			}
			return p.mark(false)
		}
	}
}

// Drain waits for every upload in flight and commits them, the mark written: nothing is in flight
// after it. Every other write into the stream, and every State that records more than a position,
// comes after a Drain.
func (p *pusher) Drain() error {
	if p == nil {
		return nil
	}
	for p.running > 0 {
		if err := p.take(<-p.results); err != nil {
			return err
		}
	}
	if p.failed != nil {
		return p.failed
	}
	return p.mark(true)
}

// take records an upload ended and commits the run that is now gap-free. A failed upload stops the
// stream: the others are waited for, those before it committed, its error returned.
func (p *pusher) take(r pushResult) error {
	p.ended(r)
	if r.err == nil {
		p.winBytes += r.n
	}
	p.commitRun()
	p.observe()
	if p.failed == nil {
		return nil
	}
	for p.running > 0 {
		p.ended(<-p.results)
	}
	p.commitRun()
	p.jobs = nil
	return p.failed
}

// ended records upload r ended.
func (p *pusher) ended(r pushResult) {
	p.running--
	r.job.ended, r.job.n, r.job.err = true, r.n, r.err
	if r.err != nil && p.failed == nil {
		p.failed = fmt.Errorf("checkpoint %d: %w", r.job.seq, r.err)
	}
}

// commitRun commits, in order, the checkpoints uploaded with every earlier one.
func (p *pusher) commitRun() {
	for len(p.jobs) > 0 && p.jobs[0].ended && p.jobs[0].err == nil {
		j := p.jobs[0]
		p.jobs[0] = nil
		p.jobs = p.jobs[1:]
		p.committed = j.seq
		if j.commit != nil {
			if err := j.commit(j.n); err != nil && p.failed == nil {
				p.failed = err
			}
		}
	}
	if len(p.jobs) == 0 {
		p.jobs = nil // a fresh array: the old one's jobs freed (T18)
	}
}

// observe gives the tuner the bytes/s uploaded over the window, when the window is long enough and
// the publisher waited for a free upload in it (else the source was the limit, not the uploads).
func (p *pusher) observe() {
	el := time.Since(p.winStart)
	if el < pushRateWindow {
		return
	}
	if p.tune != nil && p.waited && p.winBytes > 0 {
		p.tune.Observe(float64(p.winBytes) / el.Seconds())
	}
	p.winStart, p.winBytes, p.waited = time.Now(), 0, false
}

// mark writes the published mark when it moved, at most every pushMarkEvery unless forced; never
// with one upload at a time.
func (p *pusher) mark(force bool) error {
	if p.tune == nil {
		return nil
	}
	if p.committed == p.marked && !p.markedAt.IsZero() {
		return nil
	}
	if !force && time.Since(p.markedAt) < pushMarkEvery {
		return nil
	}
	ss, ok := p.tr.(SubStreamer)
	if !ok {
		return nil
	}
	if err := ss.PutMark(wire.PublishedMark, wire.Published{Seq: p.committed, At: time.Now().UTC().Format(time.RFC3339)}); err != nil {
		return fmt.Errorf("the published mark: %w", err)
	}
	p.marked, p.markedAt = p.committed, time.Now()
	return nil
}

// publishedMark is the stream path's published mark: its sequence, false when there is none (a
// publisher uploading one checkpoint at a time, or one before the mark).
func publishedMark(tr Transport) (int64, bool) {
	ss, ok := tr.(SubStreamer)
	if !ok {
		return 0, false
	}
	var pm wire.Published
	if found, err := ss.Mark(wire.PublishedMark, &pm); err != nil || !found {
		return 0, false
	}
	return pm.Seq, true
}

// dropAfterGap, at a publisher's start: the checkpoints of tr above base (its State's sequence or
// its reader's position, the higher) and above its published mark (all there up to it) are kept
// while they follow each other, every one after the first gap deleted (an upload that ended after
// a crash cut an earlier one). A path without a mark had one upload at a time: no gap to find, none
// deleted. It returns the last one kept (base when none) and the ones deleted.
func dropAfterGap(tr Transport, base int64) (last int64, dropped []int64, err error) {
	mark, ok := publishedMark(tr)
	if !ok {
		return base, nil, nil
	}
	last = max(base, mark)
	for _, seq := range tr.Pending(last) {
		if seq == last+1 && dropped == nil {
			last = seq
			continue
		}
		if err := deleteCheckpoint(tr, seq); err != nil {
			return last, dropped, fmt.Errorf("checkpoint %d after the gap at %d: %w", seq, last+1, err)
		}
		dropped = append(dropped, seq)
	}
	return last, dropped, nil
}

// checkpointDeleter is a transport that deletes one checkpoint without acknowledging it.
type checkpointDeleter interface {
	DeleteCheckpoint(seq int64) error
}

func deleteCheckpoint(tr Transport, seq int64) error {
	d, ok := tr.(checkpointDeleter)
	if !ok {
		return fmt.Errorf("the transport deletes no checkpoint")
	}
	return d.DeleteCheckpoint(seq)
}
