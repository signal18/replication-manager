// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"strings"
	"testing"

	"github.com/signal18/replication-manager/config"
)

// Each index as the GUI shows it, without a running feed: its destination, the plugin that writes
// it (its own, its engine's, the child's), its CDC work tables, stopped.
func TestReplicationPluginIndexStatus(t *testing.T) {
	cl := &Cluster{Name: "dwh", Conf: &config.Config{WorkingDir: t.TempDir(), ReplicationPluginDestination: ReplicationPluginMariaDBMariaDBCDC,
		ReplicationPluginIndexes: []config.ReplicationPluginIndex{
			{Name: "sales_innodb", SQL: "SELECT 1", SlaveSchema: "dwh", SlaveTable: "sales_innodb", TargetEngine: "InnoDB"},
			{Name: "sales_duckdb", SQL: "SELECT 1", SlaveSchema: "dwh", SlaveTable: "sales_duckdb", TargetEngine: "DuckDB"},
		}}}
	got := cl.ReplicationPluginIndexStatus()
	if len(got) != 2 || got[0].Destination != "dwh.sales_innodb" || got[0].Plugin != ReplicationPluginMariaDBMariaDBCDC || got[0].State != "stopped" {
		t.Fatalf("%+v", got)
	}
	if got[1].Plugin != IndexEngineDestination("duckdb") {
		t.Errorf("the DuckDB index's plugin: %s", got[1].Plugin)
	}
	if len(got[0].WorkTables) != 5 || got[0].WorkTables[0] != "cdc_sales_innodb_dwh_sales_innodb_stage_rows" || !strings.HasSuffix(got[0].WorkTables[4], "_applied") {
		t.Errorf("work tables %v", got[0].WorkTables)
	}
}
