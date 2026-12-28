// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"strings"
	"testing"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/plugins/monitors/rdbms"
	"github.com/signal18/replication-manager/plugins/replication/wire"
	"github.com/signal18/replication-manager/utils/version"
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

// A variable absent from the source's last read is unknown, never OFF: only a value the server
// reported refuses it (a half-refilled map read log_bin as absent and stopped an analytic child's
// plugins on a false ERR00130, 11/12).
func TestReplSourceRefusalMissingVariableIsUnknown(t *testing.T) {
	srv := &ServerMonitor{Observation: rdbms.Observation{Variables: config.NewStringsMap(), DBVersion: &version.Version{Flavor: "MariaDB", Major: 11, Minor: 8}}, ClusterGroup: &Cluster{Conf: &config.Config{}}}
	if why := replSourceRefusal(srv, true); why != "" {
		t.Fatalf("no variable read yet: refused %q", why)
	}
	srv.Variables.Set("BINLOG_FORMAT", "ROW")
	if why := replSourceRefusal(srv, false); why != "" {
		t.Fatalf("log_bin absent: refused %q", why)
	}
	srv.Variables.Set("LOG_BIN", "OFF")
	if why := replSourceRefusal(srv, false); !strings.Contains(why, "log_bin is OFF") {
		t.Fatalf("log_bin read OFF: %q", why)
	}
}

// A refusal stops a plugin only once it has held for failover-falsepositive-ping-counter ticks
// without a break: one bad tick, or refusals separated by accepted checks, never confirm it.
func TestReplSourceRefusalConfirmedAfterTicks(t *testing.T) {
	cl := &Cluster{Conf: &config.Config{MonitoringTicker: 2, MaxFail: 5}}
	t0 := time.Unix(1000000, 0)
	at := func(s int) time.Time { return t0.Add(time.Duration(s) * time.Second) }
	const url = "db1:3306"
	if cl.replSourceRefusalConfirmed(url, "log_bin is OFF", at(0)) {
		t.Fatal("one bad tick confirmed the refusal")
	}
	// several checks in the same tick (one per index) are still one tick
	for i := 0; i < 11; i++ {
		if cl.replSourceRefusalConfirmed(url, "log_bin is OFF", at(0)) {
			t.Fatal("the checks of one tick confirmed the refusal")
		}
	}
	cl.replSourceRefusalConfirmed(url, "", at(2)) // the next read is good: the hold starts again
	for s := 4; s < 12; s += 2 {
		if cl.replSourceRefusalConfirmed(url, "log_bin is OFF", at(s)) {
			t.Fatalf("confirmed after %d s of a 5-tick hold", s-4)
		}
	}
	if !cl.replSourceRefusalConfirmed(url, "log_bin is OFF", at(12)) {
		t.Fatal("held for 5 ticks: not confirmed")
	}
	// a long gap between two refusals is not a hold
	if cl.replSourceRefusalConfirmed(url, "log_bin is OFF", at(60)) {
		t.Fatal("a refusal after a 48 s gap confirmed at once")
	}
	// failcount below 2 still needs two ticks
	cl1 := &Cluster{Conf: &config.Config{MonitoringTicker: 2, MaxFail: 0}}
	if cl1.replSourceRefusalConfirmed(url, "x", at(0)) || !cl1.replSourceRefusalConfirmed(url, "x", at(2)) {
		t.Fatal("failcount 0: confirmed after 2 ticks, not at once")
	}
}
