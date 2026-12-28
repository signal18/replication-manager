// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"archive/tar"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"sync/atomic"
	"time"

	gzip "github.com/klauspost/pgzip"
	"github.com/signal18/replication-manager/plugins/replication/wire"
)

// The transport is the one seam between the capture and the apply (CDC_CORE.md "The
// transport"): capture (the init's row stream, the binlog delta) -> micro checkpoint (the
// tar.gz: its manifest, sequence and GTID, the keys to delete, the rows to load) -> transport
// -> apply (the destination). The apply reads nothing of the capture but what the transport
// gives: the checkpoints, in sequence order. A checkpoint is written as a stream, never as a
// file path: an init streams each part into the transport while it reads the dump's chunks or
// the SELECT's ranges, a part held in memory up to its bound (T18), so a transport to an
// object store (S3, a later step: a CDC that travels across replication-manager clusters)
// needs no local spool. The local-disk queue below is the only transport today.
type Transport interface {
	// Create opens checkpoint seq: the tar.gz is written to the stream, Close makes it
	// visible whole, Abort drops it. It waits while the transport holds more than its bound
	// (the capture pauses: F3, never a dropped change)
	Create(seq int64) (CheckpointStream, error)
	// Pending lists the checkpoints after seq after, in order
	Pending(after int64) []int64
	// Open reads checkpoint seq
	Open(seq int64) (io.ReadCloser, error)
	// Ack: checkpoint seq is applied, the transport may free it
	Ack(seq int64) error
	// PendingBytes is what waits to be applied
	PendingBytes() int64
	// Clear drops every checkpoint waiting: those of an initial load that did not finish
	Clear() error
	// MarkStale adds r to the ranges of checkpoints the reader skips (wire.StaleMarker): an
	// init run interrupted, published again after them
	MarkStale(r wire.SeqRange) error
	// Stale is the ranges the reader skips, none when no marker was written
	Stale() ([]wire.SeqRange, error)
}

// CheckpointStream is one checkpoint being written into a transport.
type CheckpointStream interface {
	io.Writer
	Close() error
	Abort()
}

// The stream's counters (one plugin process, one stream): plain scalars, bounded by nature.
var (
	streamBytes  atomic.Int64 // checkpoint bytes written into the transport, or read from it
	streamPurged atomic.Int64 // checkpoints deleted past the stream's cap before a reader applied them
	publishedSeq atomic.Int64 // the last checkpoint published
)

type countingWriter struct {
	w io.Writer
	n int64
}

func (c *countingWriter) Write(b []byte) (int, error) {
	n, err := c.w.Write(b)
	c.n += int64(n)
	return n, err
}

type countingReader struct{ r io.Reader }

func (c countingReader) Read(b []byte) (int, error) {
	n, err := c.r.Read(b)
	streamBytes.Add(int64(n))
	return n, err
}

// publish writes checkpoint m with its files into tr.
func publish(tr Transport, m wire.Manifest, files map[string][]byte) error {
	_, err := publishSized(tr, m, files)
	return err
}

// publishSized is publish, with the size of the checkpoint written.
func publishSized(tr Transport, m wire.Manifest, files map[string][]byte) (int64, error) {
	n, err := publishTo(tr, m, files)
	if err != nil {
		return 0, err
	}
	streamBytes.Add(n)
	publishedSeq.Store(m.Seq)
	return n, nil
}

// publishTo writes one checkpoint into tr and returns its size, without the live stream's counters
// (a version's sub-stream has its own numbers).
func publishTo(tr Transport, m wire.Manifest, files map[string][]byte) (int64, error) {
	defer releaseSpool(files) // a build's spooled part: written, or failed, its files go
	w, err := tr.Create(m.Seq)
	if err != nil {
		return 0, err
	}
	return writeCheckpoint(w, m, files)
}

// writeCheckpoint writes checkpoint m into w, a checkpoint created in a transport, and makes it
// visible (Close); its size returned.
func writeCheckpoint(w CheckpointStream, m wire.Manifest, files map[string][]byte) (int64, error) {
	if m.SourceTime == 0 {
		m.SourceTime = time.Now().Unix() // an init part: the time it was read
	}
	defer timeStage(stageCompress)()
	cw := &countingWriter{w: w}
	if err := encodeCheckpoint(cw, m, files); err != nil {
		w.Abort()
		return 0, err
	}
	if err := w.Close(); err != nil {
		return 0, err
	}
	return cw.n, nil
}

// readSeq reads checkpoint seq of tr.
func readSeq(tr Transport, seq int64) (wire.Manifest, map[string][]byte, error) {
	defer timeStage(stageRead)()
	r, err := tr.Open(seq)
	if err != nil {
		return wire.Manifest{}, nil, err
	}
	defer r.Close()
	return decodeCheckpoint(countingReader{r})
}

// encodeCheckpoint writes the tar.gz of m and its files to w, the manifest last.
func encodeCheckpoint(w io.Writer, m wire.Manifest, files map[string][]byte) error {
	m.Wire = wire.WireVersion
	// parallel gzip, 1 MB blocks over the CPUs: the gzip of a big period (the restore's
	// rows) was the slow part of a checkpoint
	gz := gzip.NewWriter(w)
	if err := gz.SetConcurrency(1<<20, runtime.NumCPU()); err != nil {
		return err
	}
	tw := tar.NewWriter(gz)
	names := make([]string, 0, len(files))
	for n := range files {
		names = append(names, n)
	}
	sort.Strings(names)
	add := func(name string, data []byte) error {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0644, Size: int64(len(data)), ModTime: time.Now()}); err != nil {
			return err
		}
		_, err := tw.Write(data)
		return err
	}
	for _, n := range names {
		if err := add(n, files[n]); err != nil {
			return err
		}
	}
	mb, err := json.Marshal(m)
	if err != nil {
		return err
	}
	if err := add(wire.ManifestName, mb); err != nil {
		return err
	}
	if err := tw.Close(); err != nil {
		return err
	}
	return gz.Close()
}

// decodeCheckpoint reads a checkpoint's manifest and files.
func decodeCheckpoint(r io.Reader) (wire.Manifest, map[string][]byte, error) {
	var m wire.Manifest
	gz, err := gzip.NewReaderN(r, 1<<20, runtime.NumCPU())
	if err != nil {
		return m, nil, err
	}
	defer gz.Close()
	files := map[string][]byte{}
	var held []*spoolFile
	fail := func(err error) (wire.Manifest, map[string][]byte, error) {
		for _, s := range held {
			s.release()
		}
		return m, nil, err
	}
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fail(err)
		}
		if spoolDir != "" && h.Size >= spoolMinBytes {
			// a large entry (a build's part): extracted into a spool file and mapped, never
			// read into memory; released once the checkpoint is applied (releaseSpool)
			sf, err := newSpoolFile()
			if err != nil {
				return fail(err)
			}
			held = append(held, sf)
			if _, err := io.Copy(sf, tr); err != nil {
				return fail(err)
			}
			if files[h.Name], err = sf.mapped(); err != nil {
				return fail(err)
			}
			continue
		}
		b, err := io.ReadAll(tr)
		if err != nil {
			return fail(err)
		}
		files[h.Name] = b
	}
	holdSpool(files, held)
	mb, ok := files[wire.ManifestName]
	if !ok {
		releaseSpool(files)
		return m, nil, fmt.Errorf("no %s", wire.ManifestName)
	}
	if err := json.Unmarshal(mb, &m); err != nil {
		releaseSpool(files)
		return m, nil, err
	}
	// wires 1 and 2 wrote the same checkpoints: kept after an upgrade, so a running index does not
	// restart its init
	if m.Wire != 1 && m.Wire != 2 && m.Wire != wire.WireVersion {
		releaseSpool(files)
		return m, nil, fmt.Errorf("checkpoint of wire %d, this plugin wire %d", m.Wire, wire.WireVersion)
	}
	return m, files, nil
}

// diskQueue is the local-disk transport: the checkpoints in dir (<name>.checkpoints next to
// the plugin's TOML), each written to a temporary file renamed whole, the writer waiting while
// those not yet applied exceed maxPending.
type diskQueue struct {
	dir        string
	maxPending int64
	paused     func(pending int64) // told while it waits, 0 when it ends; called with the capture's lock held: it must not take it
}

// diskRoomPoll: how often a publisher waiting for room in the local queue looks again (a stat of
// the queue's directory)
const diskRoomPoll = 100 * time.Millisecond

func (w *diskQueue) waitRoom() error {
	start := time.Now()
	defer func() { stages.add(stageRoomWait, time.Since(start)) }()
	for waited := false; ; waited = true {
		if why := abandonedReason(w); why != "" {
			// a version path its reader dropped: never written again (its build starts again)
			if waited && w.paused != nil {
				w.paused(0)
			}
			return errors.New(why)
		}
		p := wire.PendingBytes(w.dir)
		if p <= w.maxPending && !w.overInFlight() {
			if waited && w.paused != nil {
				w.paused(0) // room again: the pause ends
			}
			return nil
		}
		if w.paused != nil {
			w.paused(p)
		}
		time.Sleep(diskRoomPoll)
	}
}

// overInFlight: the checkpoints not applied reach twice the count its reader takes in flight (its
// InFlightMark; none written: no bound but the bytes): one load window applied while the next one
// is ready (aheadOfReader).
func (w *diskQueue) overInFlight() bool {
	var f wire.InFlight
	if found, err := w.Mark(wire.InFlightMark, &f); err != nil || !found || f.N <= 0 {
		return false
	}
	return len(pendingCheckpoints(w.dir, 0)) >= aheadOfReader(f.N)
}

// aheadOfReader is how many checkpoints not applied a publisher may hold for a reader loading n
// at once: the window being applied and the next one, ready when it ends (with n only, the two
// sides took turns: the publisher cut a window while the reader waited, then waited while the
// reader applied it, 04/12). The bytes stay bounded by max_pending_mb.
func aheadOfReader(n int) int { return 2 * n }

// SetInFlight writes the count of checkpoints in flight this reader takes, for its publisher.
func (w *diskQueue) SetInFlight(n int) error {
	return w.PutMark(wire.InFlightMark, wire.InFlight{N: n, At: time.Now().UTC().Format(time.RFC3339)})
}

type diskStream struct {
	f          *os.File
	tmp, final string
}

func (s *diskStream) Write(b []byte) (int, error) { return s.f.Write(b) }
func (s *diskStream) Abort()                      { s.f.Close(); os.Remove(s.tmp) }
func (s *diskStream) Close() error {
	if err := s.f.Close(); err != nil {
		os.Remove(s.tmp)
		return err
	}
	return os.Rename(s.tmp, s.final)
}

func (w *diskQueue) Create(seq int64) (CheckpointStream, error) {
	if err := w.waitRoom(); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(w.dir, 0750); err != nil {
		return nil, err
	}
	final := filepath.Join(w.dir, wire.CheckpointName(seq))
	f, err := os.OpenFile(final+".tmp", os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0640)
	if err != nil {
		return nil, err
	}
	return &diskStream{f: f, tmp: final + ".tmp", final: final}, nil
}

func (w *diskQueue) Pending(after int64) []int64 { return pendingCheckpoints(w.dir, after) }

func (w *diskQueue) Open(seq int64) (io.ReadCloser, error) {
	return os.Open(filepath.Join(w.dir, wire.CheckpointName(seq)))
}

func (w *diskQueue) Ack(seq int64) error { return w.DeleteCheckpoint(seq) }

// DeleteCheckpoint deletes checkpoint seq; one already gone is no error.
func (w *diskQueue) DeleteCheckpoint(seq int64) error {
	err := os.Remove(filepath.Join(w.dir, wire.CheckpointName(seq)))
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

func (w *diskQueue) PendingBytes() int64 { return wire.PendingBytes(w.dir) }

func (w *diskQueue) Clear() error {
	entries, _ := os.ReadDir(w.dir)
	for _, e := range entries {
		if _, ok := wire.ParseCheckpointName(e.Name()); ok {
			os.Remove(filepath.Join(w.dir, e.Name()))
		}
	}
	return nil
}

func (w *diskQueue) MarkStale(r wire.SeqRange) error {
	ranges, err := w.Stale()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(w.dir, 0750); err != nil {
		return err
	}
	b, err := json.Marshal(wire.AddStaleRange(ranges, r))
	if err != nil {
		return err
	}
	path := filepath.Join(w.dir, wire.StaleMarker)
	if err := os.WriteFile(path+".tmp", b, 0640); err != nil {
		return err
	}
	return os.Rename(path+".tmp", path)
}

func (w *diskQueue) Stale() ([]wire.SeqRange, error) {
	b, err := os.ReadFile(filepath.Join(w.dir, wire.StaleMarker))
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var ranges []wire.SeqRange
	if err := json.Unmarshal(b, &ranges); err != nil {
		return nil, fmt.Errorf("%s: %w", wire.StaleMarker, err)
	}
	return ranges, nil
}

// pendingCheckpoints are the seqs of the checkpoint files of dir after after, in order.
func pendingCheckpoints(dir string, after int64) []int64 {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var seqs []int64
	for _, e := range entries {
		if seq, ok := wire.ParseCheckpointName(e.Name()); ok && seq > after {
			seqs = append(seqs, seq)
		}
	}
	sort.Slice(seqs, func(i, j int) bool { return seqs[i] < seqs[j] })
	return seqs
}
