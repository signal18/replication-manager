// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"testing"

	"github.com/signal18/replication-manager/config"
)

// A database server is shown as a derived app: implicit template rdbms/<flavor>, monitor rdbms,
// the cluster's prov-db-* plan, its agent as an override when the cluster lists several; the view
// adds nothing to the app list (never checked, never written).
func TestDerivedAppsDatabase(t *testing.T) {
	c := &Cluster{Name: "c1", Conf: &config.Config{ProvDbImg: "mariadb:11.4", ProvMem: "2048", ProvCores: "2", ProvDisk: "20", ProvAgents: "n1,n2"}}
	c.Servers = serverList{
		{Id: "db1", Name: "db1", Host: "db1", Port: "3306", Agent: "n1", State: "Master"},
		{Id: "db2", Name: "db2", Host: "db2", Port: "3306", Agent: "n1,n2", State: "Slave"},
		{Id: "x1", Name: "db1", Host: "db1.child", Port: "3306", SourceClusterName: "child"},
	}
	d := c.DerivedApps()
	if len(d) != 2 || len(c.Apps) != 0 {
		t.Fatalf("derived %d, app list %d", len(d), len(c.Apps))
	}
	db1 := d[0]
	if !db1.Derived || db1.Template != "rdbms/mariadb" || db1.AppMonitorMode != "rdbms" || db1.Kind != "database" {
		t.Fatalf("%+v", db1)
	}
	if db1.Plan.Unit != "DBU" || db1.Plan.Memory != "2048" || db1.Plan.Cores != "2" || db1.Plan.Disk != "20" {
		t.Fatalf("plan %+v", db1.Plan)
	}
	if len(db1.Overrides) != 1 || db1.Overrides[0].Key != "prov-db-agents" || db1.Overrides[0].Value != "n1" || db1.Overrides[0].Default != "n1,n2" {
		t.Fatalf("overrides %+v", db1.Overrides)
	}
	if len(d[1].Overrides) != 0 {
		t.Fatalf("a member on the cluster's agents overrides nothing: %+v", d[1].Overrides)
	}
}
