// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// The compare-and-swap of checkReseedRefusal (#2398). The tick marks a tracked refusal as published, or
// downgrades it to one without a record, with CompareAndSwap(r, n). The refusal is stored as a struct value and
// the swap compares values: it succeeds only while the stored refusal still equals r (same primary, kind, reason
// and state). When a refusal with a different value was stored since the Load, the swap fails and that refusal is
// left alone (judged at the next tick). A plain Store(n) would put the older refusal back over it, and a refusal
// the operator never saw would be lost.
//
// What the swap does not establish: it cannot tell a later refusal whose value is identical to r from r itself.
// Such a refusal is overwritten with n, which has the same text; the tick judged the link state seen for r, so
// the later refusal is marked on that judgement (published, or downgraded to one without a record) instead of its
// own. These tests, whose refusals differ by reason, do not cover that case.
//
// A deterministic test would need a seam between the Load and the swap, which production code does not have
// and this fix does not add. These tests race the real writer (setLogicalJobRefusal, which a job calls) against
// the real checker, with refusals that differ in value (the reason carries a sequence number), and assert the
// invariant the swap protects for such refusals: the stored refusal never goes back to an older one. They are
// statistical: a mutation of the swap into a Store fails them, a correct swap never does, but a run that
// happens never to interleave proves nothing, which is why each test counts the interleavings it saw (checks
// that ran while a newer refusal was stored) and says so when there were none.

// refusalSeq is the sequence number written into a refusal's reason.
func refusalSeq(desc string) int {
	var n int
	if i := strings.Index(desc, "seq "); i >= 0 {
		fmt.Sscanf(desc[i:], "seq %d", &n)
	}
	return n
}

func TestRefusalCheckerNeverPutsAnOlderRefusalBack(t *testing.T) {
	for _, c := range []struct {
		name     string
		hasLinks bool // the WARN0252 list is not empty: the swap marks published; empty: it downgrades
	}{{"swap to published (record present)", true}, {"swap to downgraded (record gone)", false}} {
		c := c
		t.Run(c.name, func(t *testing.T) {
			db2, _, _, _ := preparedLogicalRequest(t, 1)
			cluster := db2.ClusterGroup
			master := cluster.GetMaster()
			if master == nil {
				t.Fatal("no master")
			}
			cluster.Conf.MonitoringTicker = 2
			if !c.hasLinks {
				linkRecordsAged(db2)
				db2.linkChangesMu.Lock()
				db2.linkChanges = nil // no record: the checker downgrades
				db2.linkChangesMu.Unlock()
			}

			const writes = 4000
			var done atomic.Bool
			var wg sync.WaitGroup
			wg.Add(1)
			go func() { // the job: a newer refusal each time
				defer wg.Done()
				defer done.Store(true)
				for i := 1; i <= writes; i++ {
					db2.setLogicalJobRefusal(master, fmt.Sprintf("seq %d", i), true)
				}
			}()
			wg.Add(1)
			go func() { // the tick
				defer wg.Done()
				for !done.Load() {
					db2.checkReseedRefusal()
				}
			}()

			last, regressed, interleaved := 0, 0, 0
			for !done.Load() {
				r, _ := db2.reseedRefusal.Load().(reseedRefusal)
				if r.desc == "" {
					continue
				}
				seq := refusalSeq(r.desc)
				if seq < last {
					regressed++
				}
				if seq > last {
					interleaved++
					last = seq
				}
			}
			wg.Wait()
			db2.checkReseedRefusal() // the tick after the last write
			r, _ := db2.reseedRefusal.Load().(reseedRefusal)
			if refusalSeq(r.desc) != writes {
				t.Errorf("the stored refusal after the last write is %q, wanted seq %d: an older refusal was put back over the newest", r.desc, writes)
			}
			if regressed != 0 {
				t.Errorf("the stored refusal went back to an older one %d times", regressed)
			}
			if interleaved < 50 {
				t.Logf("only %d refusals observed while the checker ran: this run says little", interleaved)
			}
		})
	}
}

// A refusal the checker has published stays published; a later refusal, which has a different value, starts
// unpublished and is judged on its own at the next tick.
func TestRefusalCheckerJudgesTheNewerRefusalAtTheNextTick(t *testing.T) {
	db2, _, _, _ := preparedLogicalRequest(t, 1)
	cluster := db2.ClusterGroup
	master := cluster.GetMaster()
	cluster.Conf.MonitoringTicker = 2

	db2.setLogicalJobRefusal(master, "seq 1", true)
	db2.checkReseedRefusal() // record present: published
	if r, _ := db2.reseedRefusal.Load().(reseedRefusal); !r.published || !r.linkTracked {
		t.Fatalf("the first refusal must be published and still tracked: %+v", r)
	}
	db2.setLogicalJobRefusal(master, "seq 2", true) // a newer refusal replaces it before the next look
	if r, _ := db2.reseedRefusal.Load().(reseedRefusal); r.published || refusalSeq(r.desc) != 2 {
		t.Fatalf("the newer refusal starts unpublished: %+v", r)
	}
	db2.checkReseedRefusal()
	if r, _ := db2.reseedRefusal.Load().(reseedRefusal); !r.published || refusalSeq(r.desc) != 2 {
		t.Fatalf("the newer refusal is judged on its own: %+v", r)
	}
}
