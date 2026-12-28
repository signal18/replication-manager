// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"errors"
	"testing"
	"time"

	"github.com/signal18/replication-manager/plugins/replication/wire"
)

// A checkpoint applied clears the failure of an earlier round: the link no longer shows its SQL
// thread stopped while it works through its backlog.
func TestProgressClearsAnEarlierRoundsError(t *testing.T) {
	a := &applier{}
	a.setErr(errors.New("dial tcp [::1]:3306: connect: connection refused"))
	a.progressed(wire.Applied{Seq: 2282, GTID: "0-1-977486"})
	if a.err != "" {
		t.Fatalf("error kept after a checkpoint applied: %q", a.err)
	}
	if a.done.Seq != 2282 || a.done.GTID != "0-1-977486" {
		t.Fatalf("position not recorded: %+v", a.done)
	}
}

// The delay of every CDC destination: 0 when nothing waits, else now minus the source time of
// the oldest transaction not applied (the first of the oldest checkpoint waiting), else of the
// last applied (after a restart); a checkpoint applied forgets its time.
func TestLagSecondsOfALaggingApply(t *testing.T) {
	now := time.Unix(10_000, 0)
	a := &applier{lastSourceTime: 9_000}
	if got := a.lagSeconds(nil, now); got != 0 {
		t.Errorf("nothing waiting: %d, want 0 (an idle source is not late)", got)
	}
	if got := a.lagSeconds([]int64{7, 8}, now); got != 1_000 {
		t.Errorf("after a restart: %d, want 1000 (the last applied)", got)
	}
	a.published(7, 9_400)
	a.published(8, 9_900)
	if got := a.lagSeconds([]int64{7, 8}, now); got != 600 {
		t.Errorf("two checkpoints waiting: %d, want 600 (the oldest's first transaction)", got)
	}
	a.progressed(wire.Applied{Seq: 7})
	if _, ok := a.firstTimes[7]; ok || len(a.firstTimes) != 1 {
		t.Errorf("applied checkpoint 7 kept: %v", a.firstTimes)
	}
	if got := a.lagSeconds([]int64{8}, now); got != 100 {
		t.Errorf("one waiting: %d, want 100", got)
	}
	if got := (&applier{}).lagSeconds([]int64{1}, now); got != 0 {
		t.Errorf("no time known: %d, want 0", got)
	}
}
