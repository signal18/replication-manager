// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package server

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/signal18/replication-manager/config"
	logtest "github.com/sirupsen/logrus/hooks/test"
)

// A standby that lost its registration before it could record the unlock takes it from its peer
// (same arbitration secret, same release line); a peer of another pair or another line does not
// unlock it (T34).
func TestPeerArbitrationUnlock(t *testing.T) {
	defer config.ResetArbitrationUnlock()
	logger, _ := logtest.NewNullLogger()
	tmp := t.TempDir()
	r := &ReplicationManager{Logrus: logger, Conf: &config.Config{WorkingDir: tmp, ArbitrationSasSecret: "pair-secret", Daemon: true}}
	line := arbitrationReleaseLine()
	for _, c := range []struct {
		name string
		h    Heartbeat
		want bool
	}{
		{"another pair", Heartbeat{Secret: "other", ArbitrationUnlocked: line}, false},
		{"another line", Heartbeat{Secret: "pair-secret", ArbitrationUnlocked: "9.9"}, false},
		{"peer not unlocked", Heartbeat{Secret: "pair-secret"}, false},
		{"its peer, unlocked on the line", Heartbeat{Secret: "pair-secret", ArbitrationUnlocked: line}, true},
	} {
		config.ResetArbitrationUnlock()
		os.Remove(filepath.Join(tmp, config.ArbitrationUnlockFile))
		r.takePeerArbitrationUnlock("peer:10001", c.h)
		if got := config.ArbitrationUnlocked(); got != c.want {
			t.Errorf("%s: unlocked %v, want %v", c.name, got, c.want)
		}
	}
	config.ResetArbitrationUnlock()
	if !config.LoadArbitrationUnlock(tmp, line) {
		t.Fatal("the unlock taken from the peer must survive a restart")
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
