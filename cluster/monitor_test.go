// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"testing"

	"github.com/signal18/replication-manager/config"
)

// monitor_rdbms: a database server answers the monitor contract from its own fields, and declares
// the replication, failover and backup capabilities.
func TestServerMonitorIsMonitorRDBMS(t *testing.T) {
	s := &ServerMonitor{Id: "db1", Name: "db1.x", Host: "db1", Port: "3306", URL: "db1:3306", State: "Slave", PrevState: "Suspect", ServiceName: "x/svc/db1", Agent: "n1"}
	var m Monitor = s
	if m.Kind() != MonitorKindRDBMS || m.GetId() != "db1" || m.GetName() != "db1.x" || m.GetHost() != "db1" || m.GetPort() != "3306" || m.GetURL() != "db1:3306" ||
		m.GetState() != "Slave" || m.GetPrevState() != "Suspect" || m.GetServiceName() != "x/svc/db1" || m.GetAgent() != "n1" {
		t.Fatalf("contract %+v", m)
	}
	if len(m.StatusValues()) != 0 || len(m.VariableValues()) != 0 {
		t.Fatal("no status read yet: empty maps")
	}
	s.Status = config.NewStringsMap()
	s.Status.Set("QUERIES", "7")
	if m.StatusValues()["QUERIES"] != "7" {
		t.Fatal("the status as key/values")
	}
	if _, ok := m.(Replicator); !ok {
		t.Fatal("monitor_rdbms replicates")
	}
	if f, ok := m.(Failover); !ok || !f.IsFailoverCandidate() {
		t.Fatal("monitor_rdbms is a failover candidate")
	}
	if b, ok := m.(Backup); !ok || len(b.BackupMethods()) != 2 {
		t.Fatal("monitor_rdbms backs up")
	}
}
