package cluster

import (
	"testing"

	"github.com/signal18/replication-manager/config"
)

// dbPlanTestCluster: a single-server PostgreSQL cluster whose engine app pg1 is its server, the
// app plan 64G / 16 cores / 500G / 3000 iops, the database plan at the settings' defaults.
func dbPlanTestCluster(t *testing.T) (*Cluster, *App) {
	t.Helper()
	conf := &config.Config{
		ProvMem:   "4G",
		ProvCores: "1",
		ProvDisk:  "20G",
		ProvIops:  "300",
		DefaultFlagMap: map[string]interface{}{
			"prov-db-memory":    "4G",
			"prov-db-cpu-cores": "1",
			"prov-db-disk-size": "20G",
			"prov-db-disk-iops": "300",
			"prov-db-agents":    "",
		},
	}
	cl := &Cluster{Conf: conf}
	cl.Name = "pgc"
	cl.Configurator.ClusterConfig = *conf
	pg := &config.AppConfig{AppHost: "pg1", AppPort: "5432", AppMonitorMode: AppMonitorModePostgres,
		ProvAppMem: "65536", ProvAppCpuCores: "16", ProvAppDisk: "500G", ProvAppDiskIops: "3000"}
	app := &App{Name: "pg1", Host: "pg1", Port: "5432", AppConfig: pg}
	cl.Apps = append(cl.Apps, app)
	server := &ServerMonitor{Name: "pg1", Host: "pg1", Port: "5432", Datadir: t.TempDir(), ClusterGroup: cl}
	cl.Servers = append(cl.Servers, server)
	if cl.engineServerOfApp(app) != server || app.ConfiguratorType() == "" {
		t.Fatal("pg1 is not the engine server of the cluster")
	}
	return cl, app
}

// (1) A single engine server whose database plan the operator set: a config push (a tag push
// runs initDBSizingFromEngineApp) changes nothing, at the first push or any later one.
func TestInitDBSizingKeepsOperatorPlan(t *testing.T) {
	cl, app := dbPlanTestCluster(t)
	cl.SetDBMemorySize("16384")
	cl.SetDBCores("4")
	cl.IsNeedConfigSave = false
	for i := 0; i < 3; i++ {
		cl.initDBSizingFromEngineApp(app)
	}
	if cl.Conf.ProvMem != "16384" || cl.Conf.ProvCores != "4" || cl.Conf.ProvDisk != "20G" || cl.Conf.ProvIops != "300" {
		t.Fatalf("operator plan changed: mem %s cores %s disk %s iops %s", cl.Conf.ProvMem, cl.Conf.ProvCores, cl.Conf.ProvDisk, cl.Conf.ProvIops)
	}
	if cl.IsNeedConfigSave {
		t.Fatal("a push that changed nothing asked for a save")
	}
	// a key the operator set while memory is at its default is kept as well
	cl2, app2 := dbPlanTestCluster(t)
	cl2.SetDBCores("4")
	cl2.initDBSizingFromEngineApp(app2)
	if cl2.Conf.ProvCores != "4" || cl2.Conf.ProvMem != "65536" {
		t.Fatalf("cores %s mem %s", cl2.Conf.ProvCores, cl2.Conf.ProvMem)
	}
}

// (2) A fresh cluster with no database plan: initialized from the app plan once, saved; a second
// push (after the operator lowered the memory, or not) changes nothing.
func TestInitDBSizingOnceOnFreshCluster(t *testing.T) {
	cl, app := dbPlanTestCluster(t)
	cl.initDBSizingFromEngineApp(app)
	if cl.Conf.ProvMem != "65536" || cl.Conf.ProvCores != "16" || cl.Conf.ProvDisk != "500" || cl.Conf.ProvIops != "3000" {
		t.Fatalf("not initialized: mem %s cores %s disk %s iops %s", cl.Conf.ProvMem, cl.Conf.ProvCores, cl.Conf.ProvDisk, cl.Conf.ProvIops)
	}
	if !cl.IsNeedConfigSave {
		t.Fatal("the initialization is not saved")
	}
	cl.IsNeedConfigSave = false
	cl.SetDBMemorySize("16384")
	app.AppConfig.ProvAppMem = "131072" // the app plan moves: the database plan does not follow
	cl.initDBSizingFromEngineApp(app)
	if cl.Conf.ProvMem != "16384" || cl.Conf.ProvCores != "16" || cl.IsNeedConfigSave {
		t.Fatalf("second push changed the plan: mem %s cores %s save %v", cl.Conf.ProvMem, cl.Conf.ProvCores, cl.IsNeedConfigSave)
	}
	// a memory written in another unit than the default's is still the default
	if !cl.dbPlanValueNeverSet("prov-db-memory", "4096") || cl.dbPlanValueNeverSet("prov-db-memory", "16384") {
		t.Fatal("memory default not compared by size")
	}
}

// (3) The database plan defined in the cluster's configuration file (immutable): never
// overwritten, and a memory pinned there means the plan is set.
func TestInitDBSizingImmutable(t *testing.T) {
	cl, app := dbPlanTestCluster(t)
	cl.Conf.SetImmuableFlag("prov-db-memory", "4G")
	cl.initDBSizingFromEngineApp(app)
	if cl.Conf.ProvMem != "4G" || cl.Conf.ProvCores != "1" || cl.Conf.ProvDisk != "20G" {
		t.Fatalf("immutable plan changed: mem %s cores %s disk %s", cl.Conf.ProvMem, cl.Conf.ProvCores, cl.Conf.ProvDisk)
	}
	// memory free, cores pinned: the memory is initialized, the cores kept
	cl2, app2 := dbPlanTestCluster(t)
	cl2.Conf.SetImmuableFlag("prov-db-cpu-cores", "1")
	cl2.initDBSizingFromEngineApp(app2)
	if cl2.Conf.ProvMem != "65536" || cl2.Conf.ProvCores != "1" {
		t.Fatalf("mem %s cores %s", cl2.Conf.ProvMem, cl2.Conf.ProvCores)
	}
}
