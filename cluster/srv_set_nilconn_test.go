package cluster

import (
	"testing"

	"github.com/signal18/replication-manager/utils/dbhelper"
)

// An unconnected server (nil pool) must never panic the monitor when the arbitration
// fail-safe or a failover asks it to go read-only.
func TestSetReadOnlyWithoutConnection(t *testing.T) {
	server := &ServerMonitor{}
	if _, err := server.SetReadOnly(); err == nil {
		t.Fatal("SetReadOnly on a server without connection: want an error")
	}
	if err := dbhelper.PostgresExecReadWrite(nil, "SELECT 1"); err == nil {
		t.Fatal("PostgresExecReadWrite on a nil pool: want an error")
	}
}
