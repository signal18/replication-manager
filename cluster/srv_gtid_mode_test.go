// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"database/sql"
	"testing"

	"github.com/signal18/replication-manager/utils/dbhelper"
)

// A child master replicates from its parent through the parent's channel name, not its own: its
// GTID mode is its channels', so a GTID link to the parent shows GTID positions, not file:pos.
func TestNativeLinksUseGTID(t *testing.T) {
	row := func(mode string) Replication {
		return &replicationBase{row: dbhelper.SlaveStatus{UsingGtid: sql.NullString{String: mode, Valid: true}}}
	}
	if !nativeLinksUseGTID(ReplicationList{row("No"), row("Slave_Pos")}) {
		t.Error("a Slave_Pos channel is GTID")
	}
	if !nativeLinksUseGTID(ReplicationList{row("Current_Pos")}) {
		t.Error("a Current_Pos channel is GTID")
	}
	if nativeLinksUseGTID(ReplicationList{row("No")}) || nativeLinksUseGTID(nil) {
		t.Error("no GTID channel, no GTID")
	}
}
