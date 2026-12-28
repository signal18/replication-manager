// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"

	"github.com/signal18/replication-manager/plugins/replication/wire"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/state"
)

type bufCloser struct{ bytes.Buffer }

func (*bufCloser) Close() error { return nil }

// newCpimportCluster: a cluster in API jobs mode with the setting on, one target server and one
// running plugin runner writing to stdin.
func newCpimportCluster(t *testing.T) (*Cluster, *ServerMonitor, *replPluginRunner, *bufCloser) {
	t.Helper()
	cl, srv := newTestRuntimeOnlyClusterServer(t, "cs", "db1", "3306")
	cl.Conf.SchedulerJobsMode = "api"
	cl.Conf.ReplicationPluginColumnstoreCpimport = true
	cl.ConfigStateMachine = &state.StateMachine{}
	cl.ConfigStateMachine.Init()
	stdin := &bufCloser{}
	r := &replPluginRunner{path: "/x/idx.toml", cfg: wire.Config{Plugin: "innodb", Target: wire.Endpoint{Host: "db1", Port: 3306}}, stdin: stdin}
	cl.replPlugins = map[string]*replPluginRunner{r.path: r}
	return cl, srv, r, stdin
}

func readResults(t *testing.T, b *bufCloser) []wire.CpimportResult {
	t.Helper()
	var out []wire.CpimportResult
	br := bufio.NewReader(bytes.NewReader(b.Bytes()))
	for {
		in, payload, err := wire.ReadInput(br)
		if err != nil {
			return out
		}
		if in.Type != wire.InputCpimportResult {
			t.Fatalf("frame %q", in.Type)
		}
		var res wire.CpimportResult
		json.Unmarshal(payload, &res)
		out = append(out, res)
	}
}

// TestCpimportArmReceiveReport: a request arms the task once (its cookie), receive-task answers the
// port and the arguments, dbjobs' end goes to the plugin's stdin as the result frame.
func TestCpimportArmReceiveReport(t *testing.T) {
	cl, srv, r, stdin := newCpimportCluster(t)
	req := wire.CpimportRequest{ID: "a1", Schema: "db", Table: "t_v1", Addr: "0.0.0.0:4444", Token: "tok"}
	st := &wire.Status{CpimportRequests: []wire.CpimportRequest{req}}
	cl.checkCpimportRequests(r, st)
	cl.checkCpimportRequests(r, st) // repeated: armed once
	if !srv.hasCookie(cpimportCookie) {
		t.Fatal("the cpimport cookie is not set")
	}
	if ok, _ := srv.CheckTaskNeeded(string(config.ConstTaskCpimport)); !ok {
		t.Fatal("needs/cpimport must answer true")
	}
	answer, err := cl.CpimportReceiver(srv)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(answer, "RECEIVER_PORT=4444 CPIMPORT_ARGS=") {
		t.Fatalf("answer %q", answer)
	}
	args, _ := base64.StdEncoding.DecodeString(strings.TrimPrefix(answer, "RECEIVER_PORT=4444 CPIMPORT_ARGS="))
	if got := strings.Split(string(args), "\n"); got[0] != "tok" || got[1] != "db" || got[2] != "t_v1" || len(got) != 3+len(wire.CpimportArgs()) {
		t.Fatalf("args %q", got)
	}
	if _, err := cl.CpimportReceiver(srv); err == nil {
		t.Fatal("a second receive-task for one load must be refused")
	}
	cl.CpimportReported(srv, true, json.RawMessage(`{"rows":42,"errors":0,"exit":0,"message":"ok"}`))
	res := readResults(t, stdin)
	if len(res) != 1 || res[0].ID != "a1" || res[0].Rows != 42 || !res[0].OK() {
		t.Fatalf("results %+v", res)
	}
	// the plugin drops the request once answered: disarmed, nothing more sent
	cl.checkCpimportRequests(r, &wire.Status{})
	if len(cl.cpimportArms) != 0 || len(readResults(t, stdin)) != 1 {
		t.Fatal("the answered load must be forgotten")
	}
}

// TestCpimportPreflightFallback: a failed preflight is a fallback frame and WARN0383 on the server
// until a load succeeds there.
func TestCpimportPreflightFallback(t *testing.T) {
	cl, srv, r, stdin := newCpimportCluster(t)
	cl.checkCpimportRequests(r, &wire.Status{CpimportRequests: []wire.CpimportRequest{{ID: "p1", Schema: "db", Table: "t", Addr: ":5555", Token: "x"}}})
	if _, err := cl.CpimportReceiver(srv); err != nil {
		t.Fatal(err)
	}
	cl.CpimportReported(srv, false, json.RawMessage(`{"rows":0,"errors":0,"exit":-1,"preflight":true,"message":"preflight: /dev/shm is 524288 KB"}`))
	res := readResults(t, stdin)
	if len(res) != 1 || !res[0].Fallback || !strings.Contains(res[0].Message, "/dev/shm") {
		t.Fatalf("results %+v", res)
	}
	cl.raiseCpimportPreflight()
	if !cl.ConfigStateMachine.IsInState("WARN0383@db1:3306") {
		t.Fatal("WARN0383 not raised in the configuration domain")
	}
}

// TestCpimportOneLoaderPerTable: two requests for one table arm one load; without the API jobs
// mode, or the setting off, the plugin is told to fall back.
func TestCpimportOneLoaderPerTable(t *testing.T) {
	cl, _, r, stdin := newCpimportCluster(t)
	cl.checkCpimportRequests(r, &wire.Status{CpimportRequests: []wire.CpimportRequest{
		{ID: "a", Schema: "db", Table: "t", Addr: ":1", Token: "x"},
		{ID: "b", Schema: "DB", Table: "T", Addr: ":2", Token: "y"},
	}})
	if len(cl.cpimportArms) != 1 {
		t.Fatalf("%d loads armed for one table", len(cl.cpimportArms))
	}
	if len(readResults(t, stdin)) != 0 {
		t.Fatal("the second load waits, it is not failed")
	}
	cl2, _, r2, stdin2 := newCpimportCluster(t)
	cl2.Conf.SchedulerJobsMode = "sql"
	cl2.checkCpimportRequests(r2, &wire.Status{CpimportRequests: []wire.CpimportRequest{{ID: "c", Schema: "db", Table: "t", Addr: ":1", Token: "x"}}})
	if res := readResults(t, stdin2); len(res) != 1 || !res[0].Fallback {
		t.Fatalf("sql jobs mode: %+v", res)
	}
}

// TestCpimportWithdrawn: a request the plugin drops before dbjobs took it withdraws the cookie.
func TestCpimportWithdrawn(t *testing.T) {
	cl, srv, r, _ := newCpimportCluster(t)
	cl.checkCpimportRequests(r, &wire.Status{CpimportRequests: []wire.CpimportRequest{{ID: "w", Schema: "db", Table: "t", Addr: ":7", Token: "x"}}})
	cl.checkCpimportRequests(r, &wire.Status{})
	if srv.hasCookie(cpimportCookie) {
		t.Fatal("the cookie of a dropped request stays")
	}
	// the task's slot is free again
	cl.checkCpimportRequests(r, &wire.Status{CpimportRequests: []wire.CpimportRequest{{ID: "w2", Schema: "db", Table: "t", Addr: ":7", Token: "x"}}})
	if !srv.hasCookie(cpimportCookie) {
		t.Fatal("a new load after a withdrawn one is not armed")
	}
}
