// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"errors"
	"testing"

	"github.com/signal18/replication-manager/cluster/replplugin/wire"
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
