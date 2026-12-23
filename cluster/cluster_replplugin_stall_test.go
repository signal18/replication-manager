// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"strings"
	"testing"
	"time"

	"github.com/signal18/replication-manager/plugins/replication/wire"
	"github.com/signal18/replication-manager/utils/state"
)

// A feed with work: no progress over a window, or a backlog that would take more than six windows
// at the window's pace, is a verdict naming the indexes not ready; moving again clears it; a feed
// with nothing to do is never stalled.
func TestReplPluginStall(t *testing.T) {
	r := &replPluginRunner{cfg: wire.Config{Plugin: "p", Indexes: []wire.Index{{Name: "sales_aria"}, {Name: "sales_innodb"}}}}
	verdict := func(st *wire.Status, ago time.Duration) string {
		r.stall.since = time.Now().Add(-ago)
		cl := &Cluster{Name: "dwh", Conf: newColumnstoreTestCluster().Conf, StateMachine: &state.StateMachine{}}
		cl.StateMachine.Init()
		cl.Conf.ReplicationPluginStallTimeout = 600
		cl.checkReplPluginStall(r, st)
		return r.stall.verdict
	}
	r.stall = replStall{applied: 440, pendingMB: 82}
	st := &wire.Status{AppliedSeq: 440, PendingMB: 82, IndexesReady: []string{"sales_innodb"}}
	if v := verdict(st, 11*time.Minute); !strings.HasPrefix(v, "no progress") {
		t.Fatalf("no progress: %q", v)
	}
	// the Aria crawl: 4 checkpoints and 3 MB in a window, 79 MB waiting
	r.stall = replStall{applied: 440, pendingMB: 82}
	st = &wire.Status{AppliedSeq: 444, PendingMB: 79, IndexesReady: []string{"sales_innodb"}}
	if v := verdict(st, 11*time.Minute); !strings.HasPrefix(v, "crawling") {
		t.Fatalf("crawl: %q", v)
	}
	// moving: half the backlog drained in a window
	r.stall = replStall{applied: 444, pendingMB: 79}
	st = &wire.Status{AppliedSeq: 500, PendingMB: 40}
	if v := verdict(st, 11*time.Minute); v != "" {
		t.Fatalf("moving: %q", v)
	}
	// nothing to do: never stalled
	r.stall = replStall{verdict: "no progress"}
	if v := verdict(&wire.Status{AppliedSeq: 500}, time.Hour); v != "" {
		t.Fatalf("idle: %q", v)
	}
}
