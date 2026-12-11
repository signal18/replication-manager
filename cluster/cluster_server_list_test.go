// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"errors"
	"testing"

	"github.com/signal18/replication-manager/config"
)

func serverListCluster(immutable string) *Cluster {
	c := &Cluster{Name: "c1", Conf: &config.Config{Hosts: immutable, DynamicFlagMap: map[string]interface{}{}, ImmuableFlagMap: map[string]interface{}{}}}
	if immutable != "" {
		c.Conf.ImmuableFlagMap["db-servers-hosts"] = immutable
	}
	return c
}

// A list not set in the system config: an add or a removal is db-servers-hosts in the dynamic
// config, saved by the gate.
func TestServerListDynamic(t *testing.T) {
	c := serverListCluster("")
	c.recordServerAdded("db2:3306", "db1:3306,db2:3306")
	if v, _ := c.Conf.GetDynamicFlag("db-servers-hosts"); v != "db1:3306,db2:3306" || !c.IsNeedConfigSave {
		t.Fatalf("added: dynamic %v, save asked %v", v, c.IsNeedConfigSave)
	}
	if _, ok := c.Conf.GetDynamicFlag("db-servers-hosts-added"); ok {
		t.Fatal("no added list when db-servers-hosts is not set in the system config")
	}
	c.recordServerRemoved("db2:3306", "db1:3306")
	if v, _ := c.Conf.GetDynamicFlag("db-servers-hosts"); v != "db1:3306" {
		t.Fatalf("removed: dynamic %v", v)
	}
}

// A list set in the system config: a server added on top of it is db-servers-hosts-added, kept
// and monitored with the system list after a restart (hostsWithAdded); an added one can be removed;
// a server of the system list cannot, and nothing is removed.
func TestServerListImmutable(t *testing.T) {
	c := serverListCluster("db1:3306,db2")
	if !c.ServerListImmutable() || !c.inImmutableServerList(&ServerMonitor{HostCnf: "db2:3306"}) || c.inImmutableServerList(&ServerMonitor{HostCnf: "db3:3306"}) {
		t.Fatal("the system config list")
	}
	c.Conf.Hosts = "db1:3306,db2,db3:3306"
	c.recordServerAdded("db3:3306", c.Conf.Hosts)
	if c.Conf.HostsAdded != "db3:3306" {
		t.Fatalf("added list %q", c.Conf.HostsAdded)
	}
	if v, _ := c.Conf.GetDynamicFlag("db-servers-hosts-added"); v != "db3:3306" {
		t.Fatalf("dynamic added %v", v)
	}
	if _, ok := c.Conf.GetDynamicFlag("db-servers-hosts"); ok {
		t.Fatal("the system config list is never written to the dynamic config")
	}
	// a restart: the system list again, then the added servers on top, each once
	c.Conf.Hosts = "db1:3306,db2"
	if got := c.hostsWithAdded(); got != "db1:3306,db2,db3:3306" {
		t.Fatalf("after a restart: %q", got)
	}
	c.Conf.Hosts = "db1:3306,db2,db3:3306"
	if got := c.hostsWithAdded(); got != "db1:3306,db2,db3:3306" {
		t.Fatalf("an added server listed twice: %q", got)
	}
	// a server of the system list, monitored by its FQDN (made from the short entry "db2"):
	// refused, the in-memory list and servers untouched
	db2 := &ServerMonitor{Host: "db2.c1.svc.cloud18", Port: "3306", HostCnf: "db2"}
	c.Servers = []*ServerMonitor{db2}
	before := c.Conf.Hosts
	if err := c.RemoveServerMonitor("db2.c1.svc.cloud18", "3306"); !errors.Is(err, ErrServerListImmutable) {
		t.Fatalf("removal of a system config server: %v", err)
	}
	if c.Conf.Hosts != before || len(c.Servers) != 1 {
		t.Fatalf("changed by a refused removal: %q, %d servers", c.Conf.Hosts, len(c.Servers))
	}
	// an added server: removed from the added list
	c.recordServerRemoved("db3:3306", "db1:3306,db2")
	if c.Conf.HostsAdded != "" {
		t.Fatalf("added list after the removal %q", c.Conf.HostsAdded)
	}
}

// No resource ledger, or no per-node DBU: no plan pot to ask.
func TestCanAddDatabaseServerWithoutLedger(t *testing.T) {
	c := serverListCluster("")
	c.Conf.ProvDbDbu = 4
	if err := c.canAddDatabaseServer(); err != nil {
		t.Fatal(err)
	}
}

// The plan pot of the ledger fixture is negative on cpu: one more database server is refused
// with the reason, and no host is added; with no capacity known, the pot never gates.
func TestAddSeededServerRefusedByThePlanPot(t *testing.T) {
	m := ledgerFixture(t)
	c := serverListCluster("")
	c.resources = m
	c.Conf.ProvDbDbu = 2
	c.Conf.Hosts = "db1:3306"
	err := c.AddSeededServer("db2:3306")
	if err == nil || c.Conf.Hosts != "db1:3306" {
		t.Fatalf("pot exhausted: err %v, hosts %q", err, c.Conf.Hosts)
	}
	m.SetInfraCapacity(nil)
	if err := c.canAddDatabaseServer(); err != nil {
		t.Fatalf("unknown capacity never gates: %v", err)
	}
}

// An unknown server is ErrServerNotFound (the API answers 404 for it only).
func TestRemoveUnknownServerIsNotFound(t *testing.T) {
	c := &Cluster{Name: "c1", Conf: &config.Config{Hosts: "db1:3306", DynamicFlagMap: map[string]interface{}{}, ImmuableFlagMap: map[string]interface{}{}}}
	err := c.RemoveServerMonitor("nosuch", "3306")
	if !errors.Is(err, ErrServerNotFound) {
		t.Fatalf("got %v, want ErrServerNotFound", err)
	}
}
