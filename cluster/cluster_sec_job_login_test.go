// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Author: Stephane Varoqui  <svaroqui@gmail.com>
// License: GNU General Public License, version 3. Redistribution/Reuse of this code is permitted under the GNU v3 license, as
// an additional term, ALL code must carry the original Author(s) credit in comment form.
// See LICENSE in this directory for the integrity of this file.

package cluster

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/crypto"
	"github.com/signal18/replication-manager/utils/jobapi"
	"github.com/signal18/replication-manager/utils/state"
)

// clientJobBody builds a job body as the jobs post it (jobapi, replication-manager-cli job):
// the payload's members stamped with a timestamp and a random nonce, encrypted under a random
// IV with the database password. The payload is the test's own, so a body without a server
// can be built too.
func clientJobBody(t *testing.T, payload, password string) []byte {
	t.Helper()
	return clientJobBodyKey(t, payload, password, "")
}

// clientJobBodyKey is clientJobBody encrypted with the jobs key when jobsKey is set.
func clientJobBodyKey(t *testing.T, payload, password, jobsKey string) []byte {
	t.Helper()
	clear := map[string]interface{}{}
	if err := json.Unmarshal([]byte(payload), &clear); err != nil {
		t.Fatalf("payload %s: %v", payload, err)
	}
	nonce, iv := make([]byte, 16), make([]byte, 16)
	rand.Read(nonce)
	rand.Read(iv)
	clear["ts"], clear["nonce"] = time.Now().Unix(), hex.EncodeToString(nonce)
	secret, keyname := password, "db"
	if jobsKey != "" {
		secret, keyname = jobsKey, "jobs"
	}
	body, err := jobapi.SealBody(clear, secret, keyname, iv)
	if err != nil {
		t.Fatal(err)
	}
	return body
}

// legacyJobBody is the body of a jobs script older than the one-time format: the IV derived
// from the password, no timestamp, no nonce.
func legacyJobBody(t *testing.T, payload, password string) []byte {
	t.Helper()
	cmd := exec.Command("openssl", "aes-256-cbc", "-a", "-A", "-nosalt", "-K", crypto.GetSHA256Hash(password), "-iv", crypto.GetMD5Hash(password))
	cmd.Stdin = strings.NewReader(payload)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("openssl: %v", err)
	}
	b, _ := json.Marshal(map[string]string{"data": strings.TrimSpace(string(out))})
	return b
}

func jobLoginServer() *ServerMonitor {
	c := &Cluster{Name: "c1", Conf: &config.Config{APISecretLoginWindow: 300}}
	c.SecurityStateMachine = new(state.StateMachine)
	c.SecurityStateMachine.Init()
	s := &ServerMonitor{URL: "db1:3306", Host: "db1", Port: "3306", Pass: "s3cr3t", ClusterGroup: c}
	c.Servers = []*ServerMonitor{s}
	return s
}

// A one-time body of the script is accepted once, its payload intact; the same body again is
// a replay; a body outside the window is refused.
func TestOpenJobBodyOneTime(t *testing.T) {
	s := jobLoginServer()
	body := clientJobBody(t, `{"server":"db1:3306", "secret":"pw"}`, s.Pass)
	now := time.Now()

	data, mode, code, err := s.OpenJobBody(body, now, false)
	if err != nil || code != 200 || mode != JobKeyDB {
		t.Fatalf("first use: code %d, mode %s, err %v", code, mode, err)
	}
	secret, payload, err := s.DecodeSecret(data)
	if err != nil || secret != "pw" || !secretPayloadHas(payload, "nonce") {
		t.Fatalf("payload: secret %q, %s, err %v", secret, payload, err)
	}
	if _, _, code, err = s.OpenJobBody(body, now, false); code != 401 || err == nil {
		t.Fatalf("replay must be refused 401, got %d %v", code, err)
	}

	late := clientJobBody(t, `{"server":"db1:3306", "secret":"pw"}`, s.Pass)
	if _, _, code, _ = s.OpenJobBody(late, now.Add(10*time.Minute), false); code != 401 {
		t.Fatalf("a body 10 min old must be refused with a 5 min window, got %d", code)
	}
	empty := clientJobBody(t, `{}`, s.Pass)
	if _, _, code, err = s.OpenJobBody(empty, now, false); code != 200 {
		t.Fatalf("an empty object stamped by the script must be valid JSON, got %d %v", code, err)
	}
}

// A legacy body (an older script) is accepted only to fetch the new script (legacyAllowed: the
// jobs check and upgrade endpoints), noted for WARN0276; refused everywhere else, secret-login
// included; and refused everywhere once the new script answered (a one-time body). No setting.
func TestOpenJobBodyLegacy(t *testing.T) {
	s := jobLoginServer()
	body := legacyJobBody(t, `{"server":"db1:3306","secret":"pw"}`, s.Pass)
	if _, _, code, _ := s.OpenJobBody(body, time.Now(), false); code != 401 {
		t.Fatalf("a legacy body outside the script upgrade must be refused 401, got %d", code)
	}
	for i := 0; i < 2; i++ { // replayable by nature: accepted for the upgrade until the script is sent
		if _, mode, code, err := s.OpenJobBody(body, time.Now(), true); code != 200 || mode != JobKeyLegacy || err != nil {
			t.Fatalf("legacy for the upgrade: code %d, mode %s, err %v", code, mode, err)
		}
	}
	if atomic.LoadInt64(&s.legacyJobLoginAt) == 0 {
		t.Fatal("a legacy body must be noted")
	}
	s.ClusterGroup.CheckSecretLoginLegacy()
	open := s.ClusterGroup.SecurityStateMachine.GetOpenStates()
	if len(open) != 1 || open[0].ErrKey != "WARN0276" || !strings.Contains(open[0].ErrDesc, s.URL) {
		t.Fatalf("WARN0276 on the server: %+v", open)
	}

	// the new script answers: a one-time body from the server closes the legacy one everywhere
	if _, _, code, err := s.OpenJobBody(clientJobBody(t, `{"server":"db1:3306","secret":"pw"}`, s.Pass), time.Now(), false); code != 200 {
		t.Fatalf("one-time body of the new script: %d %v", code, err)
	}
	if _, _, code, _ := s.OpenJobBody(body, time.Now(), true); code != 401 {
		t.Fatalf("once the new script answered, a legacy body must be refused even for the upgrade, got %d", code)
	}
}

// A malformed IV is a bad request; a full nonce store refuses (bounded, F4) until the oldest
// expire.
func TestOpenJobBodyBadIVAndBound(t *testing.T) {
	s := jobLoginServer()
	if _, _, code, _ := s.OpenJobBody([]byte(`{"data":"x","iv":"zz"}`), time.Now(), false); code != 400 {
		t.Fatalf("bad iv must be 400, got %d", code)
	}

	now := time.Now()
	resetJobNonces := func() {
		jobNonces.Lock()
		jobNonces.seen = make(map[string]time.Time)
		jobNonces.expiry = nil
		jobNonces.perCluster = make(map[string]int)
		jobNonces.Unlock()
	}
	resetJobNonces()
	defer resetJobNonces()
	// the cluster's share full: its bodies refused, another cluster's still accepted
	for i := 0; i < jobNonceClusterMax; i++ {
		if ok, err := useJobNonce(s.ClusterGroup.Name, fmt.Sprintf("n%d", i), now, now.Add(time.Minute)); !ok || err != nil {
			t.Fatalf("nonce %d: %v %v", i, ok, err)
		}
	}
	body := clientJobBody(t, `{"server":"db1:3306","secret":"pw"}`, s.Pass)
	if _, _, code, _ := s.OpenJobBody(body, now, false); code != 503 {
		t.Fatalf("a full cluster share must refuse 503, got %d", code)
	}
	if ok, err := useJobNonce("other-cluster", "n0", now, now.Add(time.Minute)); !ok || err != nil {
		t.Fatalf("another cluster must not be refused by this one's share: %v %v", ok, err)
	}
	if _, _, code, err := s.OpenJobBody(body, now.Add(2*time.Minute), false); code != 200 {
		t.Fatalf("expired nonces leave the store, got %d %v", code, err)
	}
	jobNonces.Lock()
	n, left := len(jobNonces.seen), len(jobNonces.expiry)
	jobNonces.Unlock()
	if n != 1 || left != 1 {
		t.Fatalf("only the last nonce stays, got %d seen %d in expiry", n, left)
	}
}

func secretPayloadHas(payload, field string) bool {
	var m map[string]interface{}
	if json.Unmarshal([]byte(payload), &m) != nil {
		return false
	}
	_, ok := m[field]
	return ok
}

// With the cluster's jobs key, the body carries no database password: accepted for the server
// it names, refused for another server of the cluster, refused when the key cannot be derived;
// SecretLoginCheck lets it in without "secret".
func TestOpenJobBodyJobsKey(t *testing.T) {
	s := jobLoginServer()
	c := s.ClusterGroup
	c.Conf.SecretKey = []byte("0123456789abcdef0123456789abcdef")
	other := &ServerMonitor{URL: "db2:3306", Host: "db2", Port: "3306", Pass: "other", ClusterGroup: c}
	c.Servers = append(c.Servers, other)
	jk := c.GetJobsKey()
	if jk == "" || jk == c.GetSystemAPIKey() {
		t.Fatalf("the jobs key is derived per cluster, apart from the system key: %q", jk)
	}

	body := clientJobBodyKey(t, `{"server":"db1:3306"}`, s.Pass, jk)
	if !strings.Contains(string(body), `"key":"jobs"`) {
		t.Fatalf("the script must name the jobs key: %s", body)
	}
	data, mode, code, err := s.OpenJobBody(body, time.Now(), false)
	if code != 200 || mode != JobKeyJobs || err != nil || strings.Contains(string(data), "secret") {
		t.Fatalf("jobs key: code %d, mode %s, err %v, data %s", code, mode, err, data)
	}

	stolen := clientJobBodyKey(t, `{"server":"db1:3306"}`, s.Pass, jk)
	if _, _, code, _ := other.OpenJobBody(stolen, time.Now(), false); code != 401 {
		t.Fatalf("a body naming db1 posted for db2 must be refused, got %d", code)
	}

	login := clientJobBodyKey(t, `{"server":"db1:3306"}`, s.Pass, jk)
	if node, _, code, err := c.SecretLoginCheck(map[string]string{"serverName": "db1", "serverPort": "3306"}, io.NopCloser(bytes.NewReader(login))); code != 200 || node != s {
		t.Fatalf("secret-login with the jobs key and no secret: code %d, err %v", code, err)
	}

	c.Conf.SecretKey = nil
	late := clientJobBodyKey(t, `{"server":"db1:3306"}`, s.Pass, jk)
	if _, _, code, _ := s.OpenJobBody(late, time.Now(), false); code != 401 {
		t.Fatalf("no persistent key: a jobs-key body must be refused, got %d", code)
	}
}

// The jobs volume maps the jobs key next to the database password when it can be derived, and
// the database password only without a persistent key; the ssh environment carries it.
func TestJobsKeyDelivery(t *testing.T) {
	c := &Cluster{Name: "c1", Conf: &config.Config{}}
	if got := c.OpenSVCGetJobsVolumeSecret()["secrets"]; got != "env/MYSQL_ROOT_PASSWORD:/" {
		t.Fatalf("without a persistent key: %q", got)
	}
	c.Conf.SecretKey = []byte("0123456789abcdef0123456789abcdef")
	if got := c.OpenSVCGetJobsVolumeSecret()["secrets"]; got != "env/MYSQL_ROOT_PASSWORD:/ env/JOBS_API_KEY:/" {
		t.Fatalf("with a persistent key: %q", got)
	}
	s := &ServerMonitor{URL: "db1:3306", Host: "db1", Port: "3306", ClusterGroup: c}
	c.Servers = []*ServerMonitor{s}
	if env := s.GetSshEnv(); !strings.Contains(env, "JOBS_API_KEY="+c.GetJobsKey()) && !strings.Contains(env, "JOBS_API_KEY='"+c.GetJobsKey()+"'") {
		t.Fatalf("the ssh environment must export the jobs key")
	}
}

// A jobs token (secret-login) reaches the jobs script's endpoints of its own cluster and
// nothing else, whatever the `system` account holds.
func TestJobsPrincipalGrants(t *testing.T) {
	c := newTokenTestCluster("c1")
	sys := APIUser{User: "system", Password: "x", Roles: map[string]bool{}}
	c.SetUserGrants(&sys, "db proxy "+config.GrantClusterResourceSensor)
	c.APIUsers["system"] = sys
	c.EnsureJobsPrincipal()
	p := c.JobsPrincipalName()
	srv := "/api/clusters/c1/servers/db1/3306"

	for _, url := range []string{
		srv + "/needs/backup",
		srv + "/write-log/main",
		srv + "/actions/receive-task/backup",
		srv + "/actions/job-state/backup/done",
		srv + "/actions/receive-jobs-check",
		srv + "/actions/send-jobs-upgrade",
		srv + "/config-receiver",
		srv + "/config-dummy-sender",
	} {
		if !c.IsValidACL(p, "", url, "token") {
			t.Errorf("a jobs token must reach %s", url)
		}
	}
	for _, url := range []string{
		srv + "/actions/backup-physical",
		srv + "/actions/reseed/mariabackup",
		srv + "/actions/maintenance",
		srv + "/actions/stop",
		srv + "/variables",
		"/api/clusters/c1/actions/switchover",
		"/api/clusters/c1/settings/actions/switch/failover-mode",
	} {
		if c.IsValidACL(p, "", url, "token") {
			t.Errorf("a jobs token must not reach %s", url)
		}
	}
	other := newTokenTestCluster("c2")
	other.APIUsers["system"] = sys
	if other.IsValidACL(p, "", "/api/clusters/c2/servers/db1/3306/needs/backup", "token") {
		t.Error("a jobs token of c1 has no principal on c2")
	}
	if c.IsValidACL(p, "", srv+"/needs/backup", "password") {
		t.Error("the jobs principal is no user: a password check refuses it")
	}
}

// openJobStream takes a stream on the jobs listener of db1:3306 as replication-manager-cli
// does (Client.CheckStream, nonces in dir): it returns what goes through and why it was refused.
func openJobStream(dir string, stream []byte, password, jobsKey string) (string, string) {
	c := &jobapi.Client{Server: "db1", Port: "3306", Secret: password, JobsKey: jobsKey}
	r := bytes.NewReader(stream)
	if err := c.CheckStream(r, filepath.Join(dir, "nonces"), time.Now()); err != nil {
		return "", err.Error()
	}
	rest, _ := io.ReadAll(r)
	return string(rest), ""
}

// signedJobStream is a stream of db1:3306 to replication-manager as replication-manager-cli
// sends it (stream --job --to): the job stream header, then the payload.
func signedJobStream(t *testing.T, payload, jobsKey string) string {
	t.Helper()
	h, err := jobapi.StreamHeader(jobsKey, jobapi.StreamToMonitor, "db1:3306", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return string(h) + payload
}

// A stream to the jobs listener is taken only with the header replication-manager signs with
// the key of the server's job bodies: once, within the window; a stream without it (whoever
// connects to the port first), replayed, forged or signed for the other direction is refused
// with nothing written. A server whose script posts legacy bodies gets no header; once its
// script signs, a legacy body is a replay.
func TestJobStreamHeader(t *testing.T) {
	s := jobLoginServer()
	c := s.ClusterGroup
	c.Conf.SecretKey = []byte("0123456789abcdef0123456789abcdef")
	jk := c.GetJobsKey()
	payload := "#!/bin/bash\necho new script\n# EOF\n"
	open := openJobStream

	if _, _, code, _ := s.OpenJobBody(legacyJobBody(t, `{"server":"db1:3306"}`, s.Pass), time.Now(), true); code != 200 {
		t.Fatalf("legacy body: %d", code)
	}
	if h, err := s.JobStreamHeader(time.Now()); h != nil || err != nil {
		t.Fatalf("an older script reads no header: got %q %v", h, err)
	}
	if _, _, code, err := s.OpenJobBody(clientJobBodyKey(t, `{"server":"db1:3306"}`, s.Pass, jk), time.Now(), false); code != 200 {
		t.Fatalf("jobs key body: %d %v", code, err)
	}
	if _, _, code, _ := s.OpenJobBody(legacyJobBody(t, `{"server":"db1:3306"}`, s.Pass), time.Now(), true); code != 401 {
		t.Fatalf("a legacy body once the script signs is a replay, got %d", code)
	}
	h, err := s.JobStreamHeader(time.Now())
	if err != nil || h == nil {
		t.Fatalf("header: %q %v", h, err)
	}
	dir := t.TempDir()
	if got, why := open(dir, append(append([]byte{}, h...), payload...), s.Pass, jk); got != payload || why != "" {
		t.Fatalf("signed stream: got %q, refused %q", got, why)
	}
	if got, why := open(dir, append(append([]byte{}, h...), payload...), s.Pass, jk); got != "" || !strings.Contains(why, "replay") {
		t.Fatalf("replayed header: got %q, refused %q", got, why)
	}
	if got, why := open(dir, []byte(payload), s.Pass, jk); got != "" || why == "" {
		t.Fatalf("no header (first to connect): got %q, refused %q", got, why)
	}
	now := time.Now().Unix()
	nonce := strings.Repeat("ab", 16)
	forged := []byte(fmt.Sprintf("MRMSTREAM1 %d %s %s\n", now, nonce, jobapi.StreamMAC("guess", jobapi.StreamToDB, "db1:3306", now, nonce)))
	if got, why := open(dir, append(forged, payload...), s.Pass, jk); got != "" || !strings.Contains(why, "not signed") {
		t.Fatalf("forged header: got %q, refused %q", got, why)
	}
	otherWay, _ := jobapi.StreamHeader(jk, jobapi.StreamToMonitor, "db1:3306", time.Now())
	if got, why := open(dir, append(otherWay, payload...), s.Pass, jk); got != "" || !strings.Contains(why, "not signed") {
		t.Fatalf("a header of the other direction: got %q, refused %q", got, why)
	}
	old, _ := s.JobStreamHeader(time.Now().Add(-time.Hour))
	if got, why := open(dir, append(old, payload...), s.Pass, jk); got != "" || !strings.Contains(why, "window") {
		t.Fatalf("old header: got %q, refused %q", got, why)
	}

	// without a jobs key the script signs with the database password, and so does the header
	if _, _, code, err := s.OpenJobBody(clientJobBody(t, `{"server":"db1:3306"}`, s.Pass), time.Now(), false); code != 200 {
		t.Fatalf("db key body: %d %v", code, err)
	}
	h, _ = s.JobStreamHeader(time.Now())
	if got, why := open(dir, append(h, payload...), s.Pass, ""); got != payload || why != "" {
		t.Fatalf("db key stream: got %q, refused %q", got, why)
	}
}

// A replication-manager receiver takes the stream the jobs sign (stream --job --to) and
// refuses one without the header, closing it and waiting for the next on the same listener:
// whoever connects first neither writes the backup nor blocks it; WARN0277 says so.
func TestJobStreamReceiver(t *testing.T) {
	s := jobLoginServer()
	c := s.ClusterGroup
	c.Conf.SecretKey = []byte("0123456789abcdef0123456789abcdef")
	jk := c.GetJobsKey()
	if _, _, code, err := s.OpenJobBody(clientJobBodyKey(t, `{"server":"db1:3306"}`, s.Pass, jk), time.Now(), false); code != 200 {
		t.Fatalf("jobs key body: %d %v", code, err)
	}
	payload := "backup bytes\x00\x01 and more\n"
	signed := signedJobStream(t, payload, jk)
	if !strings.HasPrefix(signed, jobapi.StreamTag+" ") || !strings.HasSuffix(signed, payload) {
		t.Fatalf("signed stream: %q", signed)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	sst := &SST{cluster: c, listener: ln}
	got := make(chan string, 1)
	go func() {
		conn, err := sst.acceptJobStream(s, "mariabackup")
		if err != nil {
			got <- "accept: " + err.Error()
			return
		}
		b, _ := io.ReadAll(conn)
		conn.Close()
		got <- string(b)
	}()
	send := func(b string) {
		conn, err := net.Dial("tcp", ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		conn.Write([]byte(b))
		conn.Close()
	}
	send("injected backup\n")
	send(signed)
	select {
	case r := <-got:
		if r != payload {
			t.Fatalf("the receiver must take the signed stream only, got %q", r)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the receiver did not take the signed stream after refusing the first")
	}
	if err := s.CheckJobStream(pipeWith(signed)); err == nil || !strings.Contains(err.Error(), "replay") {
		t.Fatalf("the same signed stream again is a replay: %v", err)
	}
	c.CheckJobStreamRefused()
	if !c.SecurityStateMachine.IsInState("WARN0277") {
		t.Fatal("a refused stream opens WARN0277")
	}
}

// pipeWith is a connection that sends b.
func pipeWith(b string) net.Conn {
	a, z := net.Pipe()
	go func() { z.Write([]byte(b)); z.Close() }()
	return a
}

// The PostgreSQL sidecar (replication-manager-cli job, utils/jobapi) posts one-time bodies
// too, with the jobs key or the password, and its stream listener (stream --listen --job)
// takes replication-manager's signed stream only, once.
func TestJobAPIClientOneTime(t *testing.T) {
	s := jobLoginServer()
	c := s.ClusterGroup
	c.Conf.SecretKey = []byte("0123456789abcdef0123456789abcdef")
	for _, key := range []string{"", c.GetJobsKey()} {
		client := &jobapi.Client{Server: "db1", Port: "3306", Secret: s.Pass, JobsKey: key}
		body, err := client.Body(time.Now())
		if err != nil {
			t.Fatal(err)
		}
		data, mode, code, err := s.OpenJobBody(body, time.Now(), false)
		if code != 200 || (key != "") != (mode == JobKeyJobs) {
			t.Fatalf("jobapi body (jobs key %v): code %d, mode %s, err %v", key != "", code, mode, err)
		}
		if secret, _, _ := s.DecodeSecret(data); (secret == s.Pass) == (key != "") {
			t.Fatalf("the password travels without a jobs key only (jobs key %v)", key != "")
		}
		if _, _, code, _ := s.OpenJobBody(body, time.Now(), false); code != 401 {
			t.Fatalf("jobapi body replayed: %d", code)
		}

		h, _ := s.JobStreamHeader(time.Now())
		secret, _ := client.StreamSecret()
		nonces := t.TempDir() + "/nonces"
		check := func(r io.Reader) error {
			line, err := jobapi.ReadStreamHeader(r)
			if err != nil {
				return err
			}
			nonce, err := jobapi.CheckStreamHeader(line, secret, jobapi.StreamToDB, client.Name(), time.Now(), 300*time.Second)
			if err != nil {
				return err
			}
			return jobapi.TakeStreamNonce(nonces, nonce, time.Now(), 600*time.Second)
		}
		if err := check(bytes.NewReader(append(append([]byte{}, h...), "data"...))); err != nil {
			t.Fatalf("sidecar check of replication-manager's header: %v", err)
		}
		if err := check(bytes.NewReader(append(append([]byte{}, h...), "data"...))); err == nil {
			t.Fatal("the sidecar must refuse a header twice")
		}
	}
}

// A body that does not decrypt is no older script: refused, never noted (no WARN0276 raised by
// whoever reaches the endpoint).
func TestOpenJobBodyLegacyStrangerNotNoted(t *testing.T) {
	s := jobLoginServer()
	body := legacyJobBody(t, `{"server":"db1:3306","secret":"pw"}`, "not-the-password")
	if _, _, code, _ := s.OpenJobBody(body, time.Now(), false); code == 200 {
		t.Fatal("a body under another password must be refused")
	}
	if atomic.LoadInt64(&s.legacyJobLoginAt) != 0 {
		t.Fatal("a body that does not decrypt must not be noted")
	}
	s.ClusterGroup.CheckSecretLoginLegacy()
	if len(s.ClusterGroup.SecurityStateMachine.GetOpenStates()) != 0 {
		t.Fatalf("no state for a stranger: %+v", s.ClusterGroup.SecurityStateMachine.GetOpenStates())
	}
}

// A PostgreSQL sidecar with an older client cannot fetch a new one: its legacy bodies are
// accepted everywhere (its backups go on, F12) under WARN0278, until its first one-time body.
func TestOpenJobBodyLegacyPostgreSQL(t *testing.T) {
	s := jobLoginServer()
	s.postgresDeclared = true
	body := legacyJobBody(t, `{"server":"db1:3306","secret":"pw"}`, s.Pass)
	if _, mode, code, err := s.OpenJobBody(body, time.Now(), false); code != 200 || mode != JobKeyLegacy {
		t.Fatalf("an older PostgreSQL client must keep its jobs: %d %s %v", code, mode, err)
	}
	s.ClusterGroup.CheckSecretLoginLegacy()
	open := s.ClusterGroup.SecurityStateMachine.GetOpenStates()
	if len(open) != 1 || open[0].ErrKey != "WARN0278" || !strings.Contains(open[0].ErrDesc, s.URL) {
		t.Fatalf("WARN0278 on the PostgreSQL server: %+v", open)
	}
	if _, _, code, err := s.OpenJobBody(clientJobBody(t, `{"server":"db1:3306","secret":"pw"}`, s.Pass), time.Now(), false); code != 200 {
		t.Fatalf("one-time body of the new client: %d %v", code, err)
	}
	if _, _, code, _ := s.OpenJobBody(body, time.Now(), false); code != 401 {
		t.Fatalf("once the new client answered, its legacy body is a replay, got %d", code)
	}
}

// A connection that sends nothing holds itself only: the signed stream sent after it is taken
// at once, not after the header deadline.
func TestJobStreamSilentConnectionDoesNotBlock(t *testing.T) {
	s := jobLoginServer()
	c := s.ClusterGroup
	c.Conf.SecretKey = []byte("0123456789abcdef0123456789abcdef")
	jk := c.GetJobsKey()
	if _, _, code, err := s.OpenJobBody(clientJobBodyKey(t, `{"server":"db1:3306"}`, s.Pass, jk), time.Now(), false); code != 200 {
		t.Fatalf("jobs key body: %d %v", code, err)
	}
	payload := "backup bytes\n"
	signed := signedJobStream(t, payload, jk)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	sst := &SST{cluster: c, listener: ln}
	got := make(chan string, 1)
	go func() {
		conn, err := sst.acceptJobStream(s, "mariabackup")
		if err != nil {
			got <- "accept: " + err.Error()
			return
		}
		b, _ := io.ReadAll(conn)
		conn.Close()
		got <- string(b)
	}()
	for i := 0; i < 3; i++ {
		silent, err := net.Dial("tcp", ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		defer silent.Close()
	}
	conn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	conn.Write([]byte(signed))
	conn.Close()
	select {
	case r := <-got:
		if r != payload {
			t.Fatalf("the receiver must take the signed stream, got %q", r)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("silent connections held the receiver")
	}
}

// A one-time body of the server's own script refused once decrypted (its clock off) opens
// ERR00120, its jobs stop; a replay of a captured body does not.
func TestOpenJobBodyRefusedIsAState(t *testing.T) {
	s := jobLoginServer()
	body := clientJobBody(t, `{"server":"db1:3306","secret":"pw"}`, s.Pass)
	if _, _, code, _ := s.OpenJobBody(body, time.Now().Add(time.Hour), false); code != 401 {
		t.Fatalf("a body an hour off must be refused, got %d", code)
	}
	s.ClusterGroup.CheckJobLoginRefused()
	open := s.ClusterGroup.SecurityStateMachine.GetOpenStates()
	if len(open) != 1 || open[0].ErrKey != "ERR00120" || !strings.Contains(open[0].ErrDesc, "clocks") {
		t.Fatalf("ERR00120 naming the clock: %+v", open)
	}

	r := jobLoginServer()
	fresh := clientJobBody(t, `{"server":"db1:3306","secret":"pw"}`, r.Pass)
	if _, _, code, _ := r.OpenJobBody(fresh, time.Now(), false); code != 200 {
		t.Fatalf("first use: %d", code)
	}
	if _, _, code, _ := r.OpenJobBody(fresh, time.Now(), false); code != 401 {
		t.Fatalf("replay: %d", code)
	}
	r.ClusterGroup.CheckJobLoginRefused()
	if len(r.ClusterGroup.SecurityStateMachine.GetOpenStates()) != 0 {
		t.Fatal("a replay is not the script's fault: no state")
	}
}

// A jobs check posted again (a replayed legacy body) replaces the receiver no one connected
// to: one listener per server, however often.
func TestJobsCheckReceiverOnePerServer(t *testing.T) {
	s := jobLoginServer()
	c := s.ClusterGroup
	c.Conf.BindAddr = "127.0.0.1"
	c.SstAvailablePorts = map[string]string{}
	file := filepath.Join(t.TempDir(), "dbjobs_new.current")
	count := func() int {
		SSTs.Lock()
		defer SSTs.Unlock()
		n := 0
		for _, sst := range SSTs.SSTconnections {
			if sst.cluster == c {
				n++
			}
		}
		return n
	}
	for i := 0; i < 5; i++ {
		if _, err := c.SSTRunJobsCheckReceiver(s, file); err != nil {
			t.Fatalf("check %d: %v", i, err)
		}
	}
	deadline := time.Now().Add(5 * time.Second)
	for count() > 1 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if n := count(); n != 1 {
		t.Fatalf("one jobs check receiver per server, got %d", n)
	}
	s.jobsCheckSST.Load().tcplistener.Close()
}

// A jobs check whose stream ended frees its server: the next check opens a receiver instead of
// being refused as busy (the receiver used to stay registered with its connection until restart).
func TestJobsCheckReceiverFreedAfterItsStream(t *testing.T) {
	s := jobLoginServer()
	c := s.ClusterGroup
	c.Conf.BindAddr = "127.0.0.1"
	c.SstAvailablePorts = map[string]string{}
	file := filepath.Join(t.TempDir(), "dbjobs_new.current")
	port, err := c.SSTRunJobsCheckReceiver(s, file)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := net.Dial("tcp", "127.0.0.1:"+port)
	if err != nil {
		t.Fatal(err)
	}
	conn.Write([]byte("#!/bin/bash\n# EOF\n"))
	conn.Close()
	deadline := time.Now().Add(5 * time.Second)
	for s.jobsCheckSST.Load() != nil && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if s.jobsCheckSST.Load() != nil {
		t.Fatal("the jobs check receiver stays registered after its stream")
	}
	if _, err := c.SSTRunJobsCheckReceiver(s, file); err != nil {
		t.Fatalf("the next jobs check is refused: %v", err)
	}
	s.jobsCheckSST.Load().tcplistener.Close()
}

// needs jobs-upgrade asked by an older script: its legacy body is one of this server's own script
// when this server's password opens it and its secret is the database password. A one-time body
// is not opened (its nonce stays unused); a legacy body of another password or another secret is
// not one; none is once this server's jobs posted a one-time body (a replay).
func TestLegacyJobsUpgradeBody(t *testing.T) {
	s := jobLoginServer()
	s.ClusterGroup.Conf.Secrets = config.NewSecrets(map[string]config.Secret{"db-servers-credential": {Value: "root:pw"}})
	now := time.Now()

	if !s.LegacyJobsUpgradeBody(legacyJobBody(t, `{"server":"db1:3306","secret":"pw"}`, s.Pass), now) {
		t.Fatal("the legacy body of the server's own script must be one")
	}
	if atomic.LoadInt64(&s.legacyJobLoginAt) == 0 || !s.postsLegacyJobBodies() {
		t.Fatal("it is noted for WARN0276, the server's script posts legacy bodies")
	}
	for name, body := range map[string][]byte{
		"another password": legacyJobBody(t, `{"server":"db1:3306","secret":"pw"}`, "not-the-server-password"),
		"another secret":   legacyJobBody(t, `{"server":"db1:3306","secret":"wrong"}`, s.Pass),
		"no body":          nil,
		"not a job body":   []byte(`{"lines":[]}`),
	} {
		if s.LegacyJobsUpgradeBody(body, now) {
			t.Fatalf("%s: not a legacy body of this server's script", name)
		}
	}
	oneTime := clientJobBody(t, `{"server":"db1:3306","secret":"pw"}`, s.Pass)
	if s.LegacyJobsUpgradeBody(oneTime, now) {
		t.Fatal("a one-time body is not a legacy one")
	}
	if _, _, code, err := s.OpenJobBody(oneTime, now, false); code != 200 {
		t.Fatalf("the one-time body was not opened there, its nonce is still unused: %d %v", code, err)
	}
	if s.postsLegacyJobBodies() || s.LegacyJobsUpgradeBody(legacyJobBody(t, `{"server":"db1:3306","secret":"pw"}`, s.Pass), now) {
		t.Fatal("once the server's jobs posted a one-time body, a legacy body is a replay")
	}
}

// An older script (legacy job body) sent the current one waits for its CLI: ERR00155, an error
// of the config domain, once jobsCliAfterUpgrade passed without a call through
// replication-manager-cli, naming on OpenSVC the containers to restart and their order; the first
// CLI call closes it. A legacy body later than legacyUpgradeTaken means the send did not take: no
// wait; the older script's last lines right after the send keep it.
func TestLegacyJobsUpgradeWaitsForCli(t *testing.T) {
	s := jobLoginServer()
	c := s.ClusterGroup
	c.Conf.Secrets = config.NewSecrets(map[string]config.Secret{"db-servers-credential": {Value: "root:pw"}})
	c.ConfigStateMachine = new(state.StateMachine)
	c.ConfigStateMachine.Init()
	c.Conf.ProvOrchestrator = config.ConstOrchestratorOpenSVC
	c.Conf.ProvType = "docker"
	s.ServiceName = "c1/svc/db1"
	tick := func() []state.State {
		c.ConfigStateMachine.ClearState()
		c.CheckJobsCli()
		return c.ConfigStateMachine.GetOpenStates()
	}

	s.jobsLegacyUpgradeAt.Store(time.Now().Add(-jobsCliAfterUpgrade + time.Minute).Unix())
	if open := tick(); len(open) != 0 {
		t.Fatalf("the current script has its first runs to download its CLI: %+v", open)
	}
	s.jobsLegacyUpgradeAt.Store(time.Now().Add(-jobsCliAfterUpgrade - time.Minute).Unix())
	for i := 0; i < 2; i++ {
		open := tick()
		if len(open) != 1 || open[0].ErrKey != "ERR00155" || open[0].ErrType != "ERROR" || open[0].ServerUrl != s.URL ||
			!strings.Contains(open[0].ErrDesc, "om c1/svc/db1 restart --rid container#02, then om c1/svc/db1 restart --rid container#jobs") {
			t.Fatalf("tick %d: ERR00155 naming the containers to restart: %+v", i, open)
		}
	}
	s.JobsCliCalled("v3.1.56")
	if open := tick(); len(open) != 0 || s.jobsLegacyUpgradeAt.Load() != 0 {
		t.Fatalf("the first call through the CLI closes it: %+v", open)
	}

	legacy := func() {
		if _, _, code, err := s.OpenJobBody(legacyJobBody(t, `{"server":"db1:3306","secret":"pw"}`, s.Pass), time.Now(), true); code != 200 {
			t.Fatalf("legacy body: %d %v", code, err)
		}
	}
	at := time.Now().Add(-time.Minute).Unix()
	s.jobsLegacyUpgradeAt.Store(at)
	legacy()
	if s.jobsLegacyUpgradeAt.Load() != at {
		t.Fatal("the older script's last lines right after the send keep the wait")
	}
	s.jobsLegacyUpgradeAt.Store(time.Now().Add(-legacyUpgradeTaken - time.Minute).Unix())
	legacy()
	if s.jobsLegacyUpgradeAt.Load() != 0 {
		t.Fatal("a legacy body after legacyUpgradeTaken: the send did not take, the server waits for no CLI")
	}

	c.Conf.ProvOrchestrator = config.ConstOrchestratorKubernetes
	if a := s.jobsCliRefreshAction(); !strings.Contains(a, "its pod on Kubernetes") {
		t.Fatalf("Kubernetes: %q", a)
	}
	c.Conf.ProvOrchestrator = config.ConstOrchestratorOnPremise
	if a := s.jobsCliRefreshAction(); !strings.Contains(a, "restart its database service") {
		t.Fatalf("elsewhere: %q", a)
	}
}

// A log body write-log refused is WARN0158, a security state of the server opened every tick from
// the last refusal: open between the refusals, closed by itself legacyJobLoginShown after the
// last one.
func TestJobLogRefusedStable(t *testing.T) {
	s := jobLoginServer()
	c := s.ClusterGroup
	tick := func() []state.State {
		c.SecurityStateMachine.ClearState()
		c.CheckJobLogRefused()
		return c.SecurityStateMachine.GetOpenStates()
	}
	if open := tick(); len(open) != 0 {
		t.Fatalf("no refusal, no state: %+v", open)
	}
	s.JobLogRefused("Legacy job body refused: an older jobs script may only fetch the new one (jobs upgrade)")
	for i := 0; i < 3; i++ {
		open := tick()
		if len(open) != 1 || open[0].ErrKey != "WARN0158" || open[0].ServerUrl != s.URL || !strings.Contains(open[0].ErrDesc, "Legacy job body refused") {
			t.Fatalf("tick %d: WARN0158 open on the server: %+v", i, open)
		}
	}
	s.jobLogRefused.Store(jobStreamRefusal{At: time.Now().Add(-legacyJobLoginShown - time.Second), Reason: "an older refusal"})
	if open := tick(); len(open) != 0 {
		t.Fatalf("closed by itself once the refusals stopped: %+v", open)
	}
}

// scheduler-jobs-mode outside api and sql (saved before the settings API checked it, or set in a
// configuration file) is WARN0405 in the config domain, every tick, until it is fixed.
func TestCheckSchedulerJobsMode(t *testing.T) {
	c := &Cluster{Name: "c1", Conf: &config.Config{SchedulerJobsMode: "undefined"}, ConfigStateMachine: new(state.StateMachine)}
	c.ConfigStateMachine.Init()
	c.CheckSchedulerJobsMode()
	if open := c.ConfigStateMachine.GetOpenStates(); len(open) != 1 || open[0].ErrKey != "WARN0405" || !strings.Contains(open[0].ErrDesc, `"undefined"`) {
		t.Fatalf("WARN0405 naming the value: %+v", open)
	}
	for _, m := range []string{config.ConstSchedulerJobsModeAPI, config.ConstSchedulerJobsModeSQL} {
		c.Conf.SchedulerJobsMode = m
		c.ConfigStateMachine.ClearState()
		c.CheckSchedulerJobsMode()
		if open := c.ConfigStateMachine.GetOpenStates(); len(open) != 0 {
			t.Fatalf("%s: no state: %+v", m, open)
		}
	}
}
