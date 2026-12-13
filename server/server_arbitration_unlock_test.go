// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/signal18/replication-manager/config"
	logtest "github.com/sirupsen/logrus/hooks/test"
)

// A standby that lost its registration before it could record the unlock takes it from its peer, of the
// same pair (its answer proves the pair's arbitration secret for this request's challenge) and the same
// release line; a peer of another pair, of another line, a proof for another challenge or line, and the
// secret itself in the answer do not unlock it (T34).
func TestPeerArbitrationUnlock(t *testing.T) {
	defer config.ResetArbitrationUnlock()
	logger, _ := logtest.NewNullLogger()
	tmp := t.TempDir()
	r := &ReplicationManager{Logrus: logger, Conf: &config.Config{WorkingDir: tmp, ArbitrationSasSecret: "pair-secret", Daemon: true}}
	line := arbitrationReleaseLine()
	nonce, other := newHeartbeatNonce(), newHeartbeatNonce()
	if !validHeartbeatNonce(nonce) || nonce == other {
		t.Fatalf("challenges must be fresh and valid: %q %q", nonce, other)
	}
	proof := arbitrationUnlockProof("pair-secret", nonce, line)
	for _, c := range []struct {
		name string
		h    Heartbeat
		want bool
	}{
		{"another pair", Heartbeat{ArbitrationUnlocked: line, ArbitrationProof: arbitrationUnlockProof("other", nonce, line)}, false},
		{"another line", Heartbeat{ArbitrationUnlocked: "9.9", ArbitrationProof: arbitrationUnlockProof("pair-secret", nonce, "9.9")}, false},
		{"peer not unlocked", Heartbeat{ArbitrationProof: proof}, false},
		{"no proof", Heartbeat{ArbitrationUnlocked: line}, false},
		{"a proof for another challenge (replayed)", Heartbeat{ArbitrationUnlocked: line, ArbitrationProof: arbitrationUnlockProof("pair-secret", other, line)}, false},
		{"the secret in the answer, no proof", Heartbeat{Secret: "pair-secret", ArbitrationUnlocked: line}, false},
		{"its peer, unlocked on the line, with the proof", Heartbeat{ArbitrationUnlocked: line, ArbitrationProof: proof}, true},
	} {
		config.ResetArbitrationUnlock()
		os.Remove(filepath.Join(tmp, config.ArbitrationUnlockFile))
		r.takePeerArbitrationUnlock("peer:10001", c.h, nonce)
		if got := config.ArbitrationUnlocked(); got != c.want {
			t.Errorf("%s: unlocked %v, want %v", c.name, got, c.want)
		}
	}
	config.ResetArbitrationUnlock()
	if !config.LoadArbitrationUnlock(tmp, line) {
		t.Fatal("the unlock taken from the peer must survive a restart")
	}
}

// The heartbeat answer (both routes) carries no arbitration secret; an unlocked instance answers a
// challenge with the proof its peer checks, and nothing without a valid challenge.
func TestHeartbeatAnswerProvesWithoutTheSecret(t *testing.T) {
	defer config.ResetArbitrationUnlock()
	logger, _ := logtest.NewNullLogger()
	tmp := t.TempDir()
	const secret = "pair-secret-7e1c"
	r := &ReplicationManager{Logrus: logger, Conf: &config.Config{WorkingDir: tmp, ArbitrationSasSecret: secret, Daemon: true}}
	line := arbitrationReleaseLine()
	if err := config.MarkArbitrationUnlocked(tmp, line); err != nil {
		t.Fatalf("unlock: %s", err)
	}
	nonce := newHeartbeatNonce()
	for _, route := range []struct {
		name    string
		handler func(http.ResponseWriter, *http.Request)
	}{
		{"/api/heartbeat", r.handlerMuxMonitorHeartbeat},
		{"/heartbeat", r.handlerHeartbeat},
	} {
		for _, q := range []string{"", "?nonce=" + nonce, "?nonce=short"} {
			w := httptest.NewRecorder()
			route.handler(w, httptest.NewRequest("GET", route.name+q, nil))
			body := w.Body.String()
			if strings.Contains(body, secret) || strings.Contains(body, `"secret"`) {
				t.Errorf("%s%s: the answer carries the secret: %s", route.name, q, body)
			}
			var h Heartbeat
			if err := json.Unmarshal(w.Body.Bytes(), &h); err != nil {
				t.Fatalf("%s%s: not a heartbeat: %s", route.name, q, err)
			}
			if h.ArbitrationUnlocked != line {
				t.Errorf("%s%s: unlock line %q, want %q", route.name, q, h.ArbitrationUnlocked, line)
			}
			wantProof := ""
			if q == "?nonce="+nonce {
				wantProof = arbitrationUnlockProof(secret, nonce, line)
			}
			if h.ArbitrationProof != wantProof {
				t.Errorf("%s%s: proof %q, want %q", route.name, q, h.ArbitrationProof, wantProof)
			}
		}
	}
}

// Unregistration drops the kept password's dynamic flag: the next save never writes it back (#2528).
func TestEraseCloud18AccountDropsDynamicPassword(t *testing.T) {
	logger, _ := logtest.NewNullLogger()
	r := &ReplicationManager{Logrus: logger, Conf: &config.Config{Daemon: true}}
	conf := &config.Config{Cloud18GitUser: "a@b.c"}
	conf.SetDynamicFlag("cloud18-gitlab-password", "hash_x")
	r.eraseCloud18Account(conf)
	if _, ok := conf.GetDynamicFlag("cloud18-gitlab-password"); ok {
		t.Fatal("the password's dynamic flag must be dropped at unregistration")
	}
	if conf.Cloud18GitUser != "" || conf.Cloud18GitPassword != "" {
		t.Fatal("the account must be erased")
	}
}
