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
func TestLinksUseGTID(t *testing.T) {
	row := func(mode string) Replication {
		return &replicationBase{row: dbhelper.SlaveStatus{UsingGtid: sql.NullString{String: mode, Valid: true}}}
	}
	if !linksUseGTID(ReplicationList{row("No"), row("Slave_Pos")}) {
		t.Error("a Slave_Pos channel is GTID")
	}
	if !linksUseGTID(ReplicationList{row("Current_Pos")}) {
		t.Error("a Current_Pos channel is GTID")
	}
	if linksUseGTID(ReplicationList{row("No")}) || linksUseGTID(nil) {
		t.Error("no GTID channel, no GTID")
	}
	// an index-mode child: CDC feeds only, no native channel
	cdc := &replicationBase{row: dbhelper.SlaveStatus{Kind: string(ReplicationKindCDC), UsingGtid: sql.NullString{String: "Slave_Pos", Valid: true}}}
	if !linksUseGTID(ReplicationList{cdc}) {
		t.Error("a child with CDC feeds only is GTID")
	}
}
