// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"strings"
	"testing"

	"github.com/signal18/replication-manager/cluster/replplugin/wire"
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
	// a DuckDB index is a link of the MariaDB destination, applied by the DuckDB plugin
	if got[1].Plugin != ReplicationPluginMariaDBMariaDBCDC || got[1].ApplyPlugin != ReplicationPluginMariaDBDuckDBCDC {
		t.Errorf("the DuckDB index's plugin: %s, apply %s", got[1].Plugin, got[1].ApplyPlugin)
	}
	if len(got[0].WorkTables) != 5 || got[0].WorkTables[0] != "cdc_sales_innodb_dwh_sales_innodb_stage_rows" || !strings.HasSuffix(got[0].WorkTables[4], "_applied") {
		t.Errorf("work tables %v", got[0].WorkTables)
	}
}

// An index whose engine the child has not loaded: its db tag is added (the child's engines are its
// own), once; an engine nothing can load is refused, nothing stored; a built-in one needs nothing.
func TestIndexEngineTag(t *testing.T) {
	cl := newColumnstoreTestCluster()
	cl.Name = "dwh"
	cl.Conf.ProvDbDockerEnginesBundle, cl.Conf.ProvDbImg = true, "mariadb:13.0.2"
	if err := cl.indexEngineTag(config.ReplicationPluginIndex{Name: "a", TargetEngine: "Aria"}); err != nil || cl.Configurator.HaveDBTag("myrocks") {
		t.Fatalf("a built-in engine: %v", err)
	}
	if err := cl.indexEngineTag(config.ReplicationPluginIndex{Name: "r", TargetEngine: "RocksDB"}); err != nil || !cl.Configurator.HaveDBTag("myrocks") {
		t.Fatalf("RocksDB: tag not added: %v", err)
	}
	if err := cl.indexEngineTag(config.ReplicationPluginIndex{Name: "d", TargetEngine: "DuckDB"}); err != nil || !cl.Configurator.HaveDBTag("duckdb") {
		t.Fatalf("DuckDB: tag not added: %v", err)
	}
	cl.Conf.ProvDbImg = "example.org/custom:1"
	if err := cl.indexEngineTag(config.ReplicationPluginIndex{Name: "t", TargetEngine: "TidesDB"}); err == nil || !strings.Contains(err.Error(), "cannot be") {
		t.Fatalf("an engine nothing loads must be refused: %v", err)
	}
}

// An S3 index without its partitioning is refused at put: the S3 plugin refuses it at its start,
// where no one sees it.
func TestPutS3IndexNeedsPartitioning(t *testing.T) {
	cl := newColumnstoreTestCluster()
	cl.Name = "dwh"
	cl.Conf.ReplicationPluginDestination = ReplicationPluginMariaDBMariaDBCDC
	cl.Conf.ProvDbDockerEnginesBundle, cl.Conf.ProvDbImg = true, "mariadb:13.0.2"
	err := cl.PutReplicationPluginIndex(config.ReplicationPluginIndex{Name: "s", TargetEngine: "S3", SQL: "SELECT 1"})
	if err == nil || !strings.Contains(err.Error(), "partition-column") {
		t.Fatalf("an unpartitioned S3 index must be refused: %v", err)
	}
}

// An index whose apply fails is shown failing with the error, never applying (it is retried as is).
func TestReplicationPluginIndexStatusFailing(t *testing.T) {
	st := wire.Status{IndexesReady: []string{"orders_mcs"}, ApplyError: "checkpoint 4: index orders_mcs: the rows touched: Error 1178"}
	if got := indexStateOf("orders_mcs", &st); got.State != "failing" || !strings.Contains(got.Error, "1178") {
		t.Fatalf("%+v", got)
	}
	st.ApplyError = ""
	if got := indexStateOf("orders_mcs", &st); got.State != "applying" || got.Error != "" {
		t.Fatalf("%+v", got)
	}
}

