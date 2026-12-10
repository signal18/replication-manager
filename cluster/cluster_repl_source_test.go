// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"testing"

	"github.com/BurntSushi/toml"
	"github.com/signal18/replication-manager/cluster/replplugin/wire"
	"github.com/signal18/replication-manager/config"
)

// A CDC plugin is paused when its source is gone (none, failed, refusing its credentials), never
// while it is only suspect: a 2 s DNS timeout on a test cluster's master stopped every index of its
// child and dropped the versions they were building (08/12).
func TestReplSourceLost(t *testing.T) {
	if !replSourceLost(nil) {
		t.Fatal("no source: lost")
	}
	for st, lost := range map[string]bool{stateMaster: false, stateSuspect: false, stateFailed: true, stateErrorAuth: true} {
		if got := replSourceLost(&ServerMonitor{State: st}); got != lost {
			t.Errorf("%s: lost %v, want %v", st, got, lost)
		}
	}
}

// An index written into an app carries the app's memory and disk (TargetMemoryMB, TargetDiskMB:
// Manticore checks the room for a version against its disk), and a change of the app's disk
// reaches its TOML at once: before, the index saw it only at its next put.
func TestIndexTargetDiskFollowsApp(t *testing.T) {
	cl := &Cluster{Name: "search", Conf: &config.Config{WorkingDir: t.TempDir(), ReplicationPluginDestination: ReplicationPluginMariaDBMariaDBCDC}}
	app := &App{Id: "ap1", Name: "manticore1", ClusterGroup: cl, AppConfig: &config.AppConfig{AppMonitorMode: "manticore", ProvAppDisk: "4", ProvAppMem: "2048"}}
	cl.Apps = []*App{app}
	if err := writeReplPluginConfig(cl.analyticPluginPath(), wire.Config{Plugin: ReplicationPluginMariaDBMariaDBCDC, SourceCluster: "tpcc",
		Source: wire.Endpoint{Host: "db1.tpcc", Port: 3306}, Target: wire.Endpoint{Host: "db1.search", Port: 3306}}); err != nil {
		t.Fatal(err)
	}
	if err := cl.Conf.PutReplicationPluginIndex(config.ReplicationPluginIndex{Name: "sales", SQL: "SELECT id FROM app.sales", SlaveSchema: "app", SlaveTable: "sales", TargetApp: "manticore1", TargetEngine: "manticore"}); err != nil {
		t.Fatal(err)
	}
	if err := cl.writeReplPluginIndexes(); err != nil {
		t.Fatal(err)
	}
	read := func() wire.Config {
		t.Helper()
		var c wire.Config
		if _, err := toml.DecodeFile(cl.analyticIndexPath("sales"), &c); err != nil {
			t.Fatal(err)
		}
		return c
	}
	if c := read(); c.TargetDiskMB != 4096 || c.TargetMemoryMB != 2048 {
		t.Fatalf("the app's disk and memory: %d MB, %d MB", c.TargetDiskMB, c.TargetMemoryMB)
	}
	if err := app.SetSetting("prov-app-disk-size", "16"); err != nil {
		t.Fatal(err)
	}
	if c := read(); c.TargetDiskMB != 16384 {
		t.Fatalf("a grown disk not in the index's TOML: %d MB", c.TargetDiskMB)
	}
}
