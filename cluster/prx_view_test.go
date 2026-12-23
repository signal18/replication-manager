// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/signal18/replication-manager/config"
)

// TestProxyOwnServerSurvivesTheAPIDoubleMarshal: the API marshals a proxy, unmarshals it into a
// Proxy and encodes that (api_proxy.go, api_cluster.go, repmanv3.go). The proxy's own server
// (shardProxy) must come back as the server monitor it was, as when the field was a
// *ServerMonitor, and none must stay null.
func TestProxyOwnServerSurvivesTheAPIDoubleMarshal(t *testing.T) {
	srv := &ServerMonitor{URL: "db1:3306", Host: "db1", Port: "3306", State: config.ConstStateMaster}
	with := &Proxy{Name: "p1"}
	with.ShardProxy.Server = srv
	first, err := json.Marshal(with)
	if err != nil {
		t.Fatal(err)
	}
	var back Proxy
	if err := json.Unmarshal(first, &back); err != nil {
		t.Fatalf("unmarshal into Proxy: %s", err)
	}
	got, ok := back.ShardProxy.Server.(*ServerMonitor)
	if !ok || got.URL != "db1:3306" || got.State != config.ConstStateMaster {
		t.Fatalf("shardProxy decoded as %#v", back.ShardProxy.Server)
	}
	second, _ := json.Marshal(&back)
	want, _ := json.Marshal(srv)
	if !bytes.Contains(second, append([]byte(`"shardProxy":`), want...)) {
		t.Fatalf("re-encoded shardProxy differs: %s", second)
	}

	none, _ := json.Marshal(&Proxy{Name: "p2"})
	if !bytes.Contains(none, []byte(`"shardProxy":null`)) {
		t.Fatalf("a proxy without its own server: %s", none)
	}
	var backNone Proxy
	if err := json.Unmarshal(none, &backNone); err != nil || backNone.ShardProxy.Server != nil {
		t.Fatalf("null shardProxy decoded as %#v (%v)", backNone.ShardProxy.Server, err)
	}
}

// TestGetProxyServersSkipsEmptySlotsAndKeepsOrder: the plain data the proxies read.
func TestGetProxyServersSkipsEmptySlotsAndKeepsOrder(t *testing.T) {
	c := &Cluster{Conf: &config.Config{}}
	a := &ServerMonitor{Id: "a", URL: "a:3306", Host: "a", Port: "3306", State: config.ConstStateMaster, ClusterGroup: c}
	b := &ServerMonitor{Id: "b", URL: "b:3306", Host: "b", Port: "3306", State: config.ConstStateSlave, IsSlave: true, IP: "10.0.0.2", ClusterGroup: c}
	c.Servers = []*ServerMonitor{a, nil, b}
	c.master = a
	got := c.GetProxyServers()
	if len(got) != 2 || got[0].URL != "a:3306" || got[1].URL != "b:3306" {
		t.Fatalf("%+v", got)
	}
	if !got[0].IsMaster || !got[0].IsLeader || got[1].IsMaster || !got[1].IsSlaveOrSync || got[1].IP != "10.0.0.2" {
		t.Fatalf("%+v", got)
	}
}
