// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"strings"
	"testing"

	"github.com/signal18/replication-manager/config"
)

// A plan sizes a cluster: it keeps the declared servers and only names the missing ones.
func TestServicePlanNewHostKeepsDeclaredNames(t *testing.T) {
	hosts := []string{"db1:3306", "db2:3306"}
	if got := servicePlanNewHost(hosts, 3); got != "db3" {
		t.Fatalf("third server: got %q, want db3", got)
	}
	// a declared server already called db3 is never taken over
	hosts = []string{"alpha:3306", "db3"}
	if got := servicePlanNewHost(hosts, 3); got != "db4" {
		t.Fatalf("db3 declared: got %q, want db4", got)
	}
}

func TestServicePlanPostgres(t *testing.T) {
	conf := &config.Config{}
	if servicePlanPostgres(conf, splitHosts("db1:3306,db2:3306")) {
		t.Fatal("a MariaDB list is not PostgreSQL")
	}
	if !servicePlanPostgres(conf, splitHosts("db1:5432/postgres")) {
		t.Fatal("a host:port/database entry is PostgreSQL")
	}
	if !servicePlanPostgres(&config.Config{MasterSlavePgStream: true}, nil) {
		t.Fatal("a PostgreSQL streaming topology is PostgreSQL")
	}
	if servicePlanPostgres(conf, splitHosts("")) {
		t.Fatal("an empty list is not PostgreSQL")
	}
}

// Each cluster restores its own configuration after a regression test: tests run on several
// clusters at once, and one shared copy gave a cluster the server list of another.
func TestRestoreConfIsPerCluster(t *testing.T) {
	a := &Cluster{Name: "a", Conf: &config.Config{Hosts: "db1:5432/postgres,db2:5432/postgres"}}
	b := &Cluster{Name: "b", Conf: &config.Config{Hosts: "db1:3306,db2:3306,db3:3306"}}
	a.SaveTestConf()
	b.SaveTestConf()
	a.Conf.Hosts = "changed-by-test"
	if a.testSaved.conf.Hosts != "db1:5432/postgres,db2:5432/postgres" {
		t.Fatalf("a's saved list: %q", a.testSaved.conf.Hosts)
	}
	if b.testSaved.conf.Hosts != "db1:3306,db2:3306,db3:3306" {
		t.Fatalf("b's saved list: %q", b.testSaved.conf.Hosts)
	}
	// a cluster that saved nothing keeps its configuration
	c := &Cluster{Name: "c", Conf: &config.Config{Hosts: "x1"}}
	c.RestoreConf()
	if c.Conf.Hosts != "x1" {
		t.Fatalf("restore without save changed the list: %q", c.Conf.Hosts)
	}
}

// A test that sets a dynamic flag does not change the copy its cluster is restored from.
func TestSaveTestConfOwnsItsFlagMaps(t *testing.T) {
	c := &Cluster{Name: "a", Conf: &config.Config{Hosts: "db1", DynamicFlagMap: map[string]interface{}{"db-servers-hosts": "db1"}}}
	c.SaveTestConf()
	c.Conf.DynamicFlagMap["db-servers-hosts"] = "changed-by-test"
	c.RestoreConf()
	if got := c.Conf.DynamicFlagMap["db-servers-hosts"]; got != "db1" {
		t.Fatalf("restored dynamic flag: %v", got)
	}
}

// A waiter asks one early gate cycle: once a save completed after its ask, it asks no more.
func TestWaitsConfigSaveOncePerAsk(t *testing.T) {
	c := &Cluster{Name: "a", Conf: &config.Config{}}
	if c.WaitsConfigSave() {
		t.Fatal("no waiter")
	}
	c.configSaveAskedAt.Store(100)
	c.configSaveWaiters.Add(1)
	if !c.WaitsConfigSave() {
		t.Fatal("a waiter with no save since its ask")
	}
	c.configSavedAsOf.Store(200)
	if c.WaitsConfigSave() {
		t.Fatal("a save completed after the ask: served")
	}
	c.configSaveWaiters.Add(-1)
	if c.WaitsConfigSave() {
		t.Fatal("the waiter left")
	}
}

// A server list being rebuilt has nil slots: the member list skips them.
func TestGetGCommSkipsUnfilledSlots(t *testing.T) {
	c := &Cluster{Name: "g", Conf: &config.Config{MultiMasterWsrep: true, MultiMasterWsrepPort: 4567}}
	c.Servers = serverList{&ServerMonitor{Host: "db1", ClusterGroup: c}, nil}
	if got := c.GetGComm(nil); got == "" || !strings.Contains(got, "db1:4567") {
		t.Fatalf("gcomm %q", got)
	}
}
