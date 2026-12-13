// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Author: Stephane Varoqui  <svaroqui@gmail.com>
// License: GNU General Public License, version 3. Redistribution/Reuse of this code is permitted under the GNU v3 license, as an additional term ALL code must carry the original Author(s) credit in comment form.
// See LICENSE in this directory for the integral text.

package server

import (
	"bytes"
	"crypto/md5"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/mux"
	"github.com/signal18/replication-manager/cluster"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/jobapi"
	"github.com/signal18/replication-manager/utils/state"
	"github.com/signal18/replication-manager/utils/version"
	log "github.com/sirupsen/logrus"
)

// legacyBody is a job body as the jobs scripts before the one-time format posted it: the IV
// derived from the password (MD5), no timestamp, no nonce, no "iv" member.
func legacyBody(t *testing.T, payload, password string) []byte {
	t.Helper()
	iv := md5.Sum([]byte(password))
	data, err := jobapi.EncryptIV([]byte(payload), password, iv[:])
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(map[string]string{"data": data})
	return b
}

// oneTimeBody is a job body of an older script that already posts the one-time format.
func oneTimeBody(t *testing.T, payload map[string]interface{}, password string) []byte {
	t.Helper()
	nonce, iv := make([]byte, 16), make([]byte, 16)
	rand.Read(nonce)
	rand.Read(iv)
	payload["ts"], payload["nonce"] = time.Now().Unix(), hex.EncodeToString(nonce)
	b, err := jobapi.SealBody(payload, password, "db", iv)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// needsUpgradeCluster is a cluster of one MariaDB server whose jobs authenticate with the
// database password "pw" (no persistent key), scheduler-jobs-cli-fetch on.
func needsUpgradeCluster(t *testing.T) (*ReplicationManager, *cluster.Cluster, *cluster.ServerMonitor) {
	t.Helper()
	cl := &cluster.Cluster{Name: "c1", Conf: &config.Config{WorkingDir: t.TempDir(), APISecretLoginWindow: 300, SchedulerJobsCliFetch: true},
		StateMachine: &state.StateMachine{}, ConfigStateMachine: &state.StateMachine{}, SecurityStateMachine: &state.StateMachine{}, Logrus: log.New()}
	cl.Conf.Secrets = config.NewSecrets(map[string]config.Secret{"db-servers-credential": {Value: "root:pw"}})
	cl.StateMachine.Init()
	cl.ConfigStateMachine.Init()
	cl.SecurityStateMachine.Init()
	node := &cluster.ServerMonitor{Host: "127.0.0.1", Port: "3306", URL: "127.0.0.1:3306", Pass: "pw", ClusterGroup: cl, Datadir: t.TempDir()}
	node.DBVersion = &version.Version{Flavor: "MariaDB", Major: 11, Minor: 4}
	cl.Servers = []*cluster.ServerMonitor{node}
	repman := &ReplicationManager{Conf: &config.Config{}, Logrus: log.New(), Clusters: map[string]*cluster.Cluster{"c1": cl}}
	return repman, cl, node
}

// askNeedsUpgrade posts needs jobs-upgrade as an older script does (no CLI in the User-Agent).
func askNeedsUpgrade(repman *ReplicationManager, body []byte) string {
	req := httptest.NewRequest(http.MethodPost, "/api/clusters/c1/servers/127.0.0.1/3306/needs/jobs-upgrade", bytes.NewReader(body))
	req = mux.SetURLVars(req, map[string]string{"clusterName": "c1", "serverName": "127.0.0.1", "serverPort": "3306", "taskname": "jobs-upgrade"})
	w := httptest.NewRecorder()
	repman.handlerMuxServerNeeds(w, req)
	return strings.TrimSpace(w.Body.String())
}

// An older script that posts the legacy job body is refused on every other call: its needs
// jobs-upgrade is answered as any task (true while the upgrade cookie is set), never deferred.
// One that posts one-time bodies (its jobs go on), a legacy body that is not the server's own
// (another password, another secret) and scheduler-jobs-cli-fetch off keep the deferral and
// WARN0325.
func TestNeedsJobsUpgradeLegacyBodyNotDeferred(t *testing.T) {
	repman, cl, node := needsUpgradeCluster(t)
	own := legacyBody(t, `{"server":"127.0.0.1:3306","secret":"pw"}`, "pw")

	node.SetWaitJobsUpgradeCookie()
	if got := askNeedsUpgrade(repman, own); got != "true" || node.HasWaitJobsUpgradeCookie() {
		t.Fatalf("the legacy script gets its upgrade: %q, cookie %v", got, node.HasWaitJobsUpgradeCookie())
	}
	if got := askNeedsUpgrade(repman, own); got != "false" {
		t.Fatalf("no cookie, no upgrade: %q", got)
	}
	cl.CheckJobsCli()
	if open := cl.ConfigStateMachine.GetOpenStates(); len(open) != 0 {
		t.Fatalf("not deferred, no WARN0325: %+v", open)
	}

	for name, body := range map[string][]byte{
		"one-time body":    oneTimeBody(t, map[string]interface{}{"server": "127.0.0.1:3306", "secret": "pw"}, "pw"),
		"another password": legacyBody(t, `{"server":"127.0.0.1:3306","secret":"pw"}`, "another"),
		"another secret":   legacyBody(t, `{"server":"127.0.0.1:3306","secret":"wrong"}`, "pw"),
	} {
		cl.ConfigStateMachine.ClearState()
		node.SetWaitJobsUpgradeCookie()
		if got := askNeedsUpgrade(repman, body); got != "false" || node.HasWaitJobsUpgradeCookie() {
			t.Fatalf("%s: deferred as before: %q, cookie %v", name, got, node.HasWaitJobsUpgradeCookie())
		}
		cl.CheckJobsCli()
		if open := cl.ConfigStateMachine.GetOpenStates(); len(open) != 1 || open[0].ErrKey != "WARN0325" {
			t.Fatalf("%s: WARN0325: %+v", name, open)
		}
		node.JobsCliCalled("v3.1.56") // the deferral ends with a CLI call
	}

	cl.Conf.SchedulerJobsCliFetch = false
	cl.ConfigStateMachine.ClearState()
	node.SetWaitJobsUpgradeCookie()
	if got := askNeedsUpgrade(repman, own); got != "false" || node.HasWaitJobsUpgradeCookie() {
		t.Fatalf("scheduler-jobs-cli-fetch off: deferred as before: %q", got)
	}
	cl.CheckJobsCli()
	if open := cl.ConfigStateMachine.GetOpenStates(); len(open) != 1 || open[0].ErrKey != "WARN0325" {
		t.Fatalf("scheduler-jobs-cli-fetch off: WARN0325: %+v", open)
	}
}

// A log body write-log refuses is WARN0158 in the security state machine, kept open by the tick
// while the refusals go on, never in the HA one.
func TestWriteLogRefusedIsStableSecurityState(t *testing.T) {
	repman, cl, _ := needsUpgradeCluster(t)
	post := func(body []byte) int {
		req := httptest.NewRequest(http.MethodPost, "/api/clusters/c1/servers/127.0.0.1/3306/write-log/main", bytes.NewReader(body))
		req = mux.SetURLVars(req, map[string]string{"clusterName": "c1", "serverName": "127.0.0.1", "serverPort": "3306", "task": "main"})
		w := httptest.NewRecorder()
		repman.handlerMuxServersWriteLog(w, req)
		return w.Code
	}
	if code := post(legacyBody(t, `{"server":"127.0.0.1:3306","secret":"pw","lines":[]}`, "pw")); code != http.StatusUnauthorized {
		t.Fatalf("a legacy log body is refused: %d", code)
	}
	for i := 0; i < 3; i++ { // ticks without a POST in between
		cl.SecurityStateMachine.ClearState()
		cl.StateMachine.ClearState()
		cl.CheckJobLogRefused()
		open := cl.SecurityStateMachine.GetOpenStates()
		if len(open) != 1 || open[0].ErrKey != "WARN0158" || open[0].ServerUrl != "127.0.0.1:3306" || !strings.Contains(open[0].ErrDesc, "Legacy job body refused") {
			t.Fatalf("tick %d: WARN0158 stays open: %+v", i, open)
		}
		if ha := cl.StateMachine.GetOpenStates(); len(ha) != 0 {
			t.Fatalf("tick %d: nothing in the HA view: %+v", i, ha)
		}
	}
}

// needs jobs-upgrade asked without a CLI version (an older script over socat, or an older CLI)
// answers "false" and defers the upgrade; asked by the current CLI it answers as before and
// records the CLI version.
func TestNeedsJobsUpgradeDeferredWithoutCli(t *testing.T) {
	cl := &cluster.Cluster{Name: "c1", Conf: &config.Config{WorkingDir: t.TempDir()}, StateMachine: &state.StateMachine{},
		ConfigStateMachine: &state.StateMachine{}, Logrus: log.New()}
	cl.StateMachine.Init()
	cl.ConfigStateMachine.Init()
	node := &cluster.ServerMonitor{Host: "127.0.0.1", Port: "3306", URL: "127.0.0.1:3306", ClusterGroup: cl, Datadir: t.TempDir()}
	node.DBVersion = &version.Version{Flavor: "MariaDB", Major: 11, Minor: 4}
	cl.Servers = []*cluster.ServerMonitor{node}
	repman := &ReplicationManager{Conf: &config.Config{}, Logrus: log.New(), Clusters: map[string]*cluster.Cluster{"c1": cl}}
	ask := func(ua string) string {
		req := httptest.NewRequest(http.MethodPost, "/api/clusters/c1/servers/127.0.0.1/3306/needs/jobs-upgrade", nil)
		req = mux.SetURLVars(req, map[string]string{"clusterName": "c1", "serverName": "127.0.0.1", "serverPort": "3306", "taskname": "jobs-upgrade"})
		if ua != "" {
			req.Header.Set("User-Agent", ua)
		}
		w := httptest.NewRecorder()
		repman.handlerMuxServerNeeds(w, req)
		return strings.TrimSpace(w.Body.String())
	}

	node.SetWaitJobsUpgradeCookie()
	if got := ask(""); got != "false" || node.HasWaitJobsUpgradeCookie() {
		t.Fatalf("an older script is not upgraded: %q, cookie %v", got, node.HasWaitJobsUpgradeCookie())
	}
	cl.CheckJobsCli()
	if open := cl.ConfigStateMachine.GetOpenStates(); len(open) != 1 || open[0].ErrKey != "WARN0325" {
		t.Fatalf("WARN0325: %+v", open)
	}

	node.SetWaitJobsUpgradeCookie()
	if got := ask(jobapi.UserAgentPrefix + "v3.1.52"); got != "true" || func() bool { cl.CheckJobsCli(); return node.JobsCliVersion != "v3.1.52" }() {
		t.Fatalf("the current CLI gets its upgrade: %q, version %q", got, node.JobsCliVersion)
	}
	cl.ConfigStateMachine.ClearState()
	cl.CheckJobsCli()
	if open := cl.ConfigStateMachine.GetOpenStates(); len(open) != 0 {
		t.Fatalf("no longer deferred: %+v", open)
	}
}
