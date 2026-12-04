// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import "sync"

// tuner is the count of micro checkpoints in flight (CDC_S3_STREAM.md, "The queue's bound is the
// concurrency, self-tuned"): the number that saturates the side that takes them, found by
// climbing. It starts at replication-plugin-threads; while the rate it measures keeps rising
// (5% at least) it goes on in the same direction, when it stops rising it steps back the other
// way; it never leaves 1..max (replication-plugin-threads-max). One implementation for the
// reader's writers (applied rows/s) and the publisher's uploads (pushed bytes/s): T2.
type tuner struct {
	mu   sync.Mutex
	n    int
	max  int
	best float64
	dir  int
}

// tunerRise is how much a rate must rise over the best seen to count as rising.
const tunerRise = 1.05

// newTuner starts at start (1 at least), bounded by max (start when lower).
func newTuner(start, max int) *tuner {
	if start < 1 {
		start = 1
	}
	if max < start {
		max = start
	}
	return &tuner{n: start, max: max, dir: 1}
}

// N is the count in flight now.
func (t *tuner) N() int {
	if t == nil {
		return 1
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.n
}

// Observe takes the rate measured with the current count and moves it one step.
func (t *tuner) Observe(rate float64) {
	if t == nil || rate <= 0 {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	switch {
	case t.best == 0, rate > t.best*tunerRise:
		// the first measure, or still rising: on in the same direction
		t.best = rate
	default:
		// no longer rising: the other way, from this rate
		t.dir, t.best = -t.dir, rate
	}
	t.n += t.dir
	if t.n < 1 {
		t.n, t.dir = 1, 1
	}
	if t.n > t.max {
		t.n, t.dir = t.max, -1
	}
}
