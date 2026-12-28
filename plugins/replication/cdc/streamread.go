// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"context"
	"fmt"
	"sync"
	"syscall"

	"github.com/signal18/replication-manager/plugins/replication/wire"
)

// The init read by one session (CDC_S3_STREAM.md, "The load speed of a build", 13): when the
// source is read by one session (it refused the lock step of the parallel readers: its BACKUP
// privilege; or replication-plugin-threads 1), the init is ONE streamed SELECT, with no ranges
// and no probe of their bounds. Its rows are read continuously into the part's spool files; a
// part cut is queued, on disk, for an upload goroutine of its own, so the read never waits for
// room in the transport and never leaves a half-read result set paused (net_write_timeout). The
// queue is bounded by the spool's cap (spool_max_mb) and the free space of its filesystem
// (spoolReserve): past either, the build fails with the reason (its version aborted, the reason in
// the index's status), never a disk filled (F3). Ranges are kept to split the work between
// parallel readers only.

// spoolMaxMB is spool_max_mb (Config.SpoolMaxMB), set at the plugin's start: the most the spool
// may hold; 0 or less: no streamed read (one session reads by ranges, pausing between them)
var spoolMaxMB int

// spoolMaxBytes is the spool's cap in bytes, 0 none (the streamed read off).
func spoolMaxBytes() int64 {
	if spoolMaxMB <= 0 {
		return 0
	}
	return int64(spoolMaxMB) << 20
}

// spoolReserve: the free space the spool leaves on its filesystem, at least spoolReserveMin and
// spoolReservePct of the filesystem
const (
	spoolReserveMin = 2 << 30
	spoolReservePct = 10
)

// spoolFree is the free space of the spool's filesystem and its size, in bytes.
var spoolFree = func(dir string) (free, size int64, err error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0, 0, err
	}
	return int64(st.Bavail) * int64(st.Bsize), int64(st.Blocks) * int64(st.Bsize), nil
}

// spoolRoom: nil while the spool may grow, else why not.
func spoolRoom() error {
	if max := spoolMaxBytes(); spoolBytes.Load() > max {
		return fmt.Errorf("the spool holds %d MB of parts not uploaded yet, over spool_max_mb %d: one source session reads faster than the destination writes; raise replication-plugin-spool-max-gb, or grant the source user the BACKUP privilege (parallel readers pause between their ranges instead)", spoolBytes.Load()>>20, max>>20)
	}
	free, size, err := spoolFree(spoolDir)
	if err != nil {
		return fmt.Errorf("the free space of the spool %s: %w", spoolDir, err)
	}
	if reserve := max(spoolReserveMin, size/100*spoolReservePct); free < reserve {
		return fmt.Errorf("the spool's filesystem (%s) has %d MB free, under its reserve of %d MB: the parts not uploaded yet (%d MB) stop here; free space, lower replication-plugin-spool-max-gb, or grant the source user the BACKUP privilege (parallel readers)", spoolDir, free>>20, reserve>>20, spoolBytes.Load()>>20)
	}
	return nil
}

// cutPart is a part cut from an init: its manifest, its partitions' rows (spooled or in memory).
type cutPart struct {
	m     wire.Manifest
	parts map[string]*initPart
	// fileKey: the part's key in parts of a file whose partition is not that key (the NULL rows
	// held until the init-end, initNullPart), by its Inserts file
	fileKey map[string]string
}

// release removes the spooled files of a part never sent.
func (c cutPart) release() {
	for _, pp := range c.parts {
		if pp.sf != nil {
			pp.sf.release()
		}
	}
}

// partQueue holds the parts cut by a streamed read until their upload goroutine sends them, in
// order; bounded by the spool (spoolRoom), the parts on disk, never in memory.
type partQueue struct {
	mu     sync.Mutex
	cond   *sync.Cond
	items  []cutPart
	closed bool
	err    error
	done   chan struct{}
}

func newPartQueue() *partQueue {
	q := &partQueue{done: make(chan struct{})}
	q.cond = sync.NewCond(&q.mu)
	return q
}

// put queues c, its spool files closed (a queue of parts holds no descriptor); after a failed
// send, c is released at once.
func (q *partQueue) put(c cutPart) error {
	var err error
	for _, pp := range c.parts {
		if pp.sf != nil && err == nil {
			err = pp.sf.seal()
		}
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if err == nil {
		err = q.err
	}
	if err != nil {
		c.release()
		return err
	}
	q.items = append(q.items, c)
	q.cond.Signal()
	return nil
}

// failed is the first send's error, nil none.
func (q *partQueue) failed() error {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.err
}

// run sends the queued parts one after the other until the queue is closed and empty; a failed
// send cancels the read (stop) and releases every part after it.
func (q *partQueue) run(send func(cutPart) error, stop func()) {
	defer close(q.done)
	for {
		q.mu.Lock()
		for len(q.items) == 0 && !q.closed {
			q.cond.Wait()
		}
		if len(q.items) == 0 {
			q.mu.Unlock()
			return
		}
		c := q.items[0]
		q.items = append([]cutPart(nil), q.items[1:]...) // a fresh array: the sent part freed (T18)
		failed := q.err != nil
		q.mu.Unlock()
		if failed {
			c.release()
			continue
		}
		if err := send(c); err != nil {
			q.mu.Lock()
			q.err = err
			q.mu.Unlock()
			stop()
		}
	}
}

// fail records err (the read failed): the parts still queued are released, never sent.
func (q *partQueue) fail(err error) {
	q.mu.Lock()
	if q.err == nil {
		q.err = err
	}
	q.mu.Unlock()
}

// close waits for every queued part to be sent (or released after a failure): the first send's error.
func (q *partQueue) close() error {
	q.mu.Lock()
	q.closed = true
	q.cond.Broadcast()
	q.mu.Unlock()
	<-q.done
	return q.failed()
}

// streamInit reads s by one streamed SELECT (eachStreamed): each chunk added to the part being
// filled (add), the part cut when full and queued for its upload goroutine (send), the init-end
// queued after every part. false: s is not read that way (it has parallel readers, no spool, or
// the streamed read is off: spool_max_mb 0).
func streamInit(parent context.Context, s *selectSource, enc rowEncoder, add func(*encodedChunk) error, full func() bool, cut func(bool) cutPart, send func(cutPart) error) (bool, error) {
	if len(s.readers) > 0 || spoolDir == "" || spoolMaxBytes() <= 0 {
		return false, nil
	}
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	q := newPartQueue()
	go q.run(send, cancel)
	used, err := s.eachStreamed(ctx, enc, func(c *encodedChunk) error {
		if err := q.failed(); err != nil {
			return err
		}
		if err := add(c); err != nil {
			return err
		}
		if err := spoolRoom(); err != nil {
			return err
		}
		if full() {
			return q.put(cut(false))
		}
		return nil
	})
	if err == nil {
		err = q.put(cut(true)) // the init-end, after every part
	}
	serr := q.failed() // a send failed first: its error, not the read's cancel it caused
	if err != nil {
		q.fail(err)
	}
	if cerr := q.close(); serr == nil && err == nil {
		err = cerr
	}
	if serr != nil {
		err = serr
	}
	return used, err
}
