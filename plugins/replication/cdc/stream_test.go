// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"testing"

	"github.com/signal18/replication-manager/plugins/replication/wire"
)

// the order of publish positions a worker skips by: a checkpoint, its partial publishes in their
// order, then the whole
func TestStreamPositionBefore(t *testing.T) {
	at := func(seq int64, partial bool, table string, after int64) StreamPosition {
		return StreamPosition{Applied: wire.Applied{Seq: seq}, Partial: partial, Table: table, After: after}
	}
	order := []StreamPosition{at(4, false, "", 0), at(5, true, "a", 10), at(5, true, "a", 20), at(5, true, "b", 1), at(5, false, "", 0), at(6, true, "a", 1)}
	for i := range order {
		for j := range order {
			if got := order[i].Before(order[j]); got != (i < j) {
				t.Fatalf("%d before %d: %v", i, j, got)
			}
		}
	}
	// a key keeps its worker
	for k := uint64(0); k < 100; k++ {
		if StreamWorkerOf(k, 4) != StreamWorkerOf(k, 4) || StreamWorkerOf(k, 4) >= 4 || StreamWorkerOf(k, 1) != 0 {
			t.Fatal("worker")
		}
	}
}
