// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"sync"
	"testing"

	"github.com/signal18/replication-manager/config"
)

func TestAppStatusWord(t *testing.T) {
	st := &AppProductStatus{Values: map[string]string{}}
	appStatusWord(st)
	if st.Status != "OK" || st.StatusLevel != MonitorStatusOK || st.Values["status"] != "OK" {
		t.Fatalf("no finding: %q %q", st.Status, st.StatusLevel)
	}
	st = &AppProductStatus{Values: map[string]string{}, Findings: []AppProductFinding{{Key: ErrAppProductMemory, Severity: "WARN"}}}
	appStatusWord(st)
	if st.Status != "WARNING" || st.StatusLevel != MonitorStatusWarn {
		t.Fatalf("a warning: %q %q", st.Status, st.StatusLevel)
	}
	// the plugin's own word kept, its level raised by an ERROR finding
	st = &AppProductStatus{Status: "YELLOW", Values: map[string]string{}, Findings: []AppProductFinding{{Key: ErrAppProductHealth, Severity: "WARN"}, {Key: ErrAppProductPersistence, Severity: "ERROR"}}}
	appStatusWord(st)
	if st.Status != "YELLOW" || st.StatusLevel != MonitorStatusError {
		t.Fatalf("own word: %q %q", st.Status, st.StatusLevel)
	}
}

func TestProductStatusWords(t *testing.T) {
	var h esHealth
	h.Status = "yellow"
	es := elasticsearchStatusFrom(esRoot{}, h, nil)
	appStatusWord(es)
	if es.Status != "YELLOW" || es.StatusLevel != MonitorStatusWarn {
		t.Fatalf("elasticsearch: %q %q", es.Status, es.StatusLevel)
	}
	vk := redisStatusFromInfo(map[string]string{"valkey_version": "8.1.12", "role": "master", "loading": "1", "loading_loaded_perc": "42.0", "maxmemory": "1000"}, nil)
	appStatusWord(vk)
	if vk.Status != "LOADING" || vk.StatusLevel != MonitorStatusWarn {
		t.Fatalf("valkey loading: %q %q", vk.Status, vk.StatusLevel)
	}
	ch := clickhouseStatusFrom(map[string]string{"version": "26.8.57.3", "readonly_replicas": "2", "replication_queue": "5"})
	appStatusWord(ch)
	if ch.Status != "READONLY" || ch.StatusLevel != MonitorStatusError || ch.Values["replication_queue"] != "5" {
		t.Fatalf("clickhouse read only: %q %q %v", ch.Status, ch.StatusLevel, ch.Values)
	}
	ch = clickhouseStatusFrom(map[string]string{"version": "26.8.57.3", "readonly_replicas": "0"})
	appStatusWord(ch)
	if ch.Status != "OK" {
		t.Fatalf("clickhouse ok: %q", ch.Status)
	}
}

func TestRustfsStatusFrom(t *testing.T) {
	var r rustfsReady
	r.Ready, r.Status, r.Version = true, "ok", "1.0.7"
	r.Details.Storage.ReadQuorum, r.Details.Storage.WriteQuorum, r.Details.Storage.Status = true, true, "connected"
	st := rustfsStatusFrom(r)
	appStatusWord(st)
	if st.Status != "READY" || st.StatusLevel != MonitorStatusOK || st.Version != "1.0.7" || st.Flavor != "rustfs" || len(st.Findings) != 0 {
		t.Fatalf("ready: %+v", st)
	}
	r.Details.Storage.MissingDrives = []string{"/data1"}
	st = rustfsStatusFrom(r)
	appStatusWord(st)
	if st.Status != "DEGRADED" || st.StatusLevel != MonitorStatusWarn || st.Values["missing_drives"] != "1" {
		t.Fatalf("degraded: %+v", st)
	}
	r.Details.Storage.WriteQuorum = false
	st = rustfsStatusFrom(r)
	appStatusWord(st)
	if st.Status != "NOT READY" || st.StatusLevel != MonitorStatusError || st.Findings[0].Key != ErrAppProductHealth {
		t.Fatalf("no write quorum: %+v", st)
	}
	if _, ok := appProductMonitorByName("rustfs"); !ok {
		t.Fatal("rustfs not registered")
	}
}

// TestInventoryMonitorFields: the inventory reads version, status and tags of every row through the
// Monitor interface: an app its product's version and its type's tags, a PostgreSQL server the
// PostgreSQL tags (never the MariaDB ones).
func TestInventoryMonitorFields(t *testing.T) {
	cluster := &Cluster{Conf: &config.Config{ProvTags: "innodb,threadpool", ProvValkeyTags: "lru,aof", ProvPostgresTags: "pgtune"}}
	app := &App{Id: "a1", Name: "valkey1", Mutex: &sync.Mutex{}, AppConfig: &config.AppConfig{AppMonitorMode: "redis"}}
	app.MonitorStatus = &AppProductStatus{Flavor: "valkey", Version: "8.1.12", Status: "OK", StatusLevel: MonitorStatusOK}
	var it InventoryItem
	cluster.inventoryMonitorFields(&it, app)
	if it.Engine != "valkey" || it.Version != "8.1.12" || it.Status != "OK" || len(it.Tags) != 2 || it.Tags[0] != "lru" {
		t.Fatalf("app row: %+v", it)
	}
	app.MonitorStatus = &AppProductStatus{Flavor: "clickhouse", Version: "26.8.57.3"}
	cluster.inventoryMonitorFields(&it, app)
	if it.Version != "26.8.57.3" {
		t.Fatalf("clickhouse version shown %q", it.Version)
	}
}

// TestRouteNotPublishable: a route in the instance's Cloud18 zone without a gateway domain can
// never get its DNS record (APPERR025); with a gateway, or outside the zone, it is checked as usual.
func TestRouteNotPublishable(t *testing.T) {
	cl := &Cluster{Name: "dm-dwh", Conf: &config.Config{Cloud18Domain: "signal18", Cloud18SubDomain: "rs", Cloud18SubDomainZone: "fr-1"}}
	managed := config.Route{CName: "s3.dm-dwh.rs-fr-1.signal18.cloud18.io"}
	if !cl.routeNotPublishable(managed) {
		t.Fatal("a managed name without a gateway domain must be unpublishable")
	}
	if cl.routeNotPublishable(config.Route{CName: "shop.example.com"}) {
		t.Fatal("an operator-managed name is checked as usual")
	}
	cl.Conf.Cloud18GatewayDomainName = "igw-s18-rs1.cloud18.io"
	if cl.routeNotPublishable(managed) {
		t.Fatal("with a gateway domain the record is created")
	}
	if appProductStateDomain(ErrAppRouteNotPublished) != AppProductDomainConfig || config.ClusterError[ErrAppRouteNotPublished] == "" {
		t.Fatal("APPERR025: config domain, described")
	}
}
