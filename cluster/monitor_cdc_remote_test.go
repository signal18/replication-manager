// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/signal18/replication-manager/config"
)

// The remote side of a CDC link: read with this instance's Cloud18 token (never a password), the
// remote cluster's servers, open states and the link's reader; an unreachable remote is said, never
// a stall; the cache is bounded.
func TestReadCDCRemote(t *testing.T) {
	old := cdcRemoteToken
	defer func() { cdcRemoteToken = old }()
	cdcRemoteToken = func(*Cluster) (string, error) { return "instance-token", nil }
	var loginAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/login":
			loginAuth = r.Header.Get("Authorization")
			fmt.Fprint(w, `{"token":"session"}`)
		case r.Header.Get("Authorization") != "Bearer session":
			w.WriteHeader(http.StatusUnauthorized)
		case strings.HasSuffix(r.URL.Path, "/topology/servers"):
			fmt.Fprint(w, `[{"name":"db1","url":"db1.x:3306","state":"Master"},{"name":"db2","url":"db2.x:3306","state":"Slave"},{"name":"c1","url":"db1.child:3306","state":"Slave","sourceClusterName":"child"}]`)
		case strings.HasSuffix(r.URL.Path, "/topology/alerts"):
			fmt.Fprint(w, `{"errors":[],"warnings":[{"number":"WARN0368","desc":"link stopped"}]}`)
		case strings.HasSuffix(r.URL.Path, "/replication-plugin-stream"):
			fmt.Fprint(w, `[{"side":"feed","stream":"all","appliedSeq":527,"lagSeconds":3,"lagCheckpoints":1}]`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	cl := &Cluster{Name: "src", Conf: &config.Config{}}
	r := cl.readCDCRemote(srv.URL, "dev4-tpcc", "all")
	if !r.Reachable || loginAuth != "Bearer instance-token" || len(r.Servers) != 2 || r.Servers[0].State != "Master" || len(r.Warnings) != 1 || r.Reader == nil || r.Reader.AppliedSeq != 527 {
		t.Fatalf("read %+v auth %q", r, loginAuth)
	}
	srv.Close()
	if r := cl.readCDCRemote(srv.URL, "dev4-tpcc", "all"); r.Reachable || r.Error == "" {
		t.Fatalf("an unreachable remote: %+v", r)
	}
	cdcRemoteToken = func(*Cluster) (string, error) { return "", fmt.Errorf("not registered") }
	if r := cl.readCDCRemote("https://x.example", "c", "all"); r.Reachable || !strings.Contains(r.Error, "no Cloud18 token") {
		t.Fatalf("no token: %+v", r)
	}
	// bounded: past cdcRemoteMaxEntries remotes, no new one is followed
	for i := 0; i < cdcRemoteMaxEntries; i++ {
		cl.cdcRemotes.Store(fmt.Sprintf("k%d", i), &cdcRemoteEntry{})
	}
	if r := cl.cdcRemoteOf("https://y.example", "c", "all"); r == nil || r.Reachable || !strings.Contains(r.Error, "already followed") {
		t.Fatalf("the cache bound: %+v", r)
	}
}

func TestCDCLinkReplicator(t *testing.T) {
	cl := &Cluster{Name: "src", Conf: &config.Config{}}
	row := json.RawMessage(`{"connectionName":{"String":"dev4-tpcc","Valid":true},"plugin":"repl-mariadb-s3-cdc","pluginType":"cdc"}`)
	l := newCDCLink(cl, ExternalReplica{Name: "dev4-tpcc", State: "Slave"}, row, nil, nil)
	var m Monitor = l
	r, ok := m.(Replicator)
	if !ok || len(r.ReplicationLinks()) != 1 {
		t.Fatalf("a CDC link is a Replicator with its one link: %v %v", ok, r)
	}
}
