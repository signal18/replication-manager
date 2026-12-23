// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"path/filepath"
	"sync"
	"testing"

	"github.com/signal18/replication-manager/plugins/replication/wire"
	"github.com/signal18/replication-manager/config"
)

// An app's replication links are the CDC feeds written into it: the feed whose target, or one of
// whose members (a cluster of memcache), is the app's endpoint; a feed into another app or into
// the child's database is not one of them.
func TestAppReplicationLinksAreTheFeedsIntoIt(t *testing.T) {
	cl := &Cluster{Name: "dwh", Conf: &config.Config{WorkingDir: t.TempDir(), FailMaxDelay: 30, RplChecks: true}}
	app := &App{Name: "memcached2", Port: "11211", Mutex: &sync.Mutex{}, ClusterGroup: cl, AppConfig: &config.AppConfig{AppHost: "memcached2.dwh.svc.c1", AppPort: "11211"}}
	write := func(name string, c wire.Config) {
		c.Plugin, c.Enabled = ReplicationPluginMariaDBMemcachedCDC, true
		c.Source = wire.Endpoint{Host: "db1.parent.svc.c1", Port: 3306}
		if err := writeReplPluginConfig(filepath.Join(cl.replPluginDir(), name+".toml"), c); err != nil {
			t.Fatal(err)
		}
	}
	write("index-sales_cache", wire.Config{Target: wire.Endpoint{Host: "memcached1.dwh.svc.c1", Port: 11211},
		TargetMembers: []wire.Endpoint{{Host: "memcached1.dwh.svc.c1", Port: 11211}, {Host: "memcached2.dwh.svc.c1", Port: 11211}}})
	write("index-other", wire.Config{Target: wire.Endpoint{Host: "valkey1.dwh.svc.c1", Port: 6379}})
	write("index-db", wire.Config{Target: wire.Endpoint{Host: "db1.dwh.svc.c1", Port: 3306}})

	links := app.ReplicationLinks()
	if len(links) != 1 || links[0].Name() != "cdc:index-sales_cache" {
		names := []string{}
		for _, l := range links {
			names = append(names, l.Name())
		}
		t.Fatalf("links %v, want cdc:index-sales_cache", names)
	}
	if st := cl.replicationLinkState(links[0].Row()); st != stateSlaveIdxErr {
		t.Fatalf("state %s of a feed no process runs, want %s", st, stateSlaveIdxErr)
	}
	if (&App{Name: "x", Mutex: &sync.Mutex{}}).ReplicationLinks() == nil {
		t.Fatal("an app without a cluster answers nil")
	}
}

// An index's target-app names the app by its name or its id.
func TestIndexTargetAppByNameOrId(t *testing.T) {
	a := &App{Id: "ap42", Name: "memcache1", Mutex: &sync.Mutex{}, AppConfig: &config.AppConfig{}}
	cl := &Cluster{Name: "dwh", Conf: &config.Config{}, Apps: []*App{a}}
	if cl.indexTargetApp("memcache1") != a || cl.indexTargetApp("ap42") != a || cl.indexTargetApp("MEMCACHE1") != a {
		t.Fatal("the app is not found by its name or id")
	}
	if cl.indexTargetApp("valkey1") != nil {
		t.Fatal("an unknown app found")
	}
}
