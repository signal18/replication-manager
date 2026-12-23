// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"sync"
	"time"

	"github.com/signal18/replication-manager/plugins/replication/wire"
)

// The time each stage of a build takes, in the plugin's status (CDC_S3_STREAM.md, "The load
// speed of a build", 4): busy time summed over the goroutines that run the stage, and how many
// times it ran. A stage whose busy time follows the wall time while the others wait is the serial
// one. Bounded (T18): one entry per stage name, the names fixed below.
const (
	stageSourceRead   = "source read"       // the init's range SELECTs, read whole
	stageBoundCut     = "bound cut"         // a range's upper key found on the source (per range, its reader's session)
	stageInFlightWait = "in-flight wait"    // a reader waiting for room among the ranges read and not handed over yet
	stageHandOver     = "hand-over"         // a reader waiting for the in-order sink to take its range
	stageEncode       = "encode"            // rows to TSV, split per destination partition
	stageSort         = "sort key"          // a part's rows sorted by its index's sort key (sortkey.go)
	stageHandOff      = "hand-off"          // a part handed to an upload: the wait for a free one
	stageRoomWait     = "room wait"         // the transport's wait for room (the reader's in flight)
	stageCompress     = "compress+write"    // a checkpoint compressed and written (per upload)
	stageRead         = "read+decompress"   // the reader's read of a checkpoint
	stagePrepare      = "prepare"           // a part's partitions made, its rows grouped
	stageWrite        = "write part"        // a part's rows written into the target (per part)
	stageWindow       = "load window"       // a load window, wall time (its parts at once)
	stageApplyOne     = "apply checkpoint"  // a checkpoint applied alone (not in a window)
	stageIdle         = "reader idle"       // the reader's wait between two passes
	stageInitEnd      = "init-end assembly" // a version's partitions put together (checks, exchanges, drops)
	stageExchange     = "exchanges"         // the exchanges of the assembly, one after the other
	stagePkOrder      = "pk order rebuild"  // a load table rebuilt in primary-key order (per table, at once)
	stageAnalyze      = "analyze"           // the init-end's ANALYZE TABLE
	stageDocIDCheck   = "doc id check"      // the count of rows and distinct document ids of a table
)

var stageOrder = []string{stageBoundCut, stageInFlightWait, stageSourceRead, stageHandOver, stageEncode, stageSort, stageHandOff, stageRoomWait, stageCompress,
	stageRead, stagePrepare, stageWrite, stageWindow, stageApplyOne, stageInitEnd, stagePkOrder, stageExchange, stageAnalyze, stageDocIDCheck, stageIdle}

type stageAcc struct {
	d time.Duration
	n int64
}

// stageClock is the process's stage times.
type stageClock struct {
	mu sync.Mutex
	m  map[string]*stageAcc
}

var stages stageClock

// add counts d spent in stage name.
func (c *stageClock) add(name string, d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil {
		c.m = map[string]*stageAcc{}
	}
	s := c.m[name]
	if s == nil {
		s = &stageAcc{}
		c.m[name] = s
	}
	s.d += d
	s.n++
}

// total is the time spent in stage name so far.
func (c *stageClock) total(name string) time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	if s := c.m[name]; s != nil {
		return s.d
	}
	return 0
}

// timeStage starts timing stage name: the function returned ends it.
func timeStage(name string) func() {
	start := time.Now()
	return func() { stages.add(name, time.Since(start)) }
}

// times are the stages that ran, in the order of a build.
func (c *stageClock) times() []wire.StageTime {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []wire.StageTime
	for _, name := range stageOrder {
		if s := c.m[name]; s != nil && s.n > 0 {
			out = append(out, wire.StageTime{Stage: name, Ms: s.d.Milliseconds(), Count: s.n})
		}
	}
	return out
}
