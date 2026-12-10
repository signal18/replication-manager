package cluster

import (
	"sync/atomic"
	"testing"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/dbhelper"
	"github.com/signal18/replication-manager/utils/state"
	"github.com/sirupsen/logrus"
)

// TestGetTablesFallsBackToTheRestoredDictionary: after a restart the scan's list is empty until
// the next scan; GetTables then returns the restored dictionary (largest first) and requests a
// scan, and returns the scan's list once there is one.
func TestGetTablesFallsBackToTheRestoredDictionary(t *testing.T) {
	sm := &state.StateMachine{}
	sm.Init()
	cl := &Cluster{Name: "c1", Conf: &config.Config{MonitorSchemaChange: true}, StateMachine: sm, Logrus: logrus.New()}
	srv := &ServerMonitor{URL: "db1:3306", ClusterGroup: cl, Tables: make([]dbhelper.Table, 0), DictTables: dbhelper.NewTablesMap()}

	if got := srv.GetTables(); len(got) != 0 {
		t.Fatalf("no scan, no dictionary: want no table, got %d", len(got))
	}
	if atomic.LoadInt32(&cl.SchemaMonitorRequested) != 0 {
		t.Error("a server without any table must not request a scan")
	}

	srv.DictTables.Set("s.small", &dbhelper.Table{TableSchema: "s", TableName: "small", DataLength: 10})
	srv.DictTables.Set("s.big", &dbhelper.Table{TableSchema: "s", TableName: "big", DataLength: 1000, IndexLength: 5})
	got := srv.GetTables()
	if len(got) != 2 || got[0].TableName != "big" || got[1].TableName != "small" {
		t.Fatalf("restored dictionary, largest first: got %+v", got)
	}
	if atomic.LoadInt32(&cl.SchemaMonitorRequested) != 1 {
		t.Error("reading the restored dictionary must request a schema scan")
	}

	srv.Tables = []dbhelper.Table{{TableSchema: "s", TableName: "scanned"}}
	if got := srv.GetTables(); len(got) != 1 || got[0].TableName != "scanned" {
		t.Fatalf("after a scan its list wins: got %+v", got)
	}

	cl.Conf.MonitorSchemaChange = false
	atomic.StoreInt32(&cl.SchemaMonitorRequested, 0)
	srv.Tables = nil
	if got := srv.GetTables(); len(got) != 2 || atomic.LoadInt32(&cl.SchemaMonitorRequested) != 0 {
		t.Errorf("schema monitoring off: the dictionary, no scan requested (got %d tables)", len(got))
	}
}
