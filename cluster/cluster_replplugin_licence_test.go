// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/state"
)

// A commercial replication plugin running under a test licence is stopped at the tick its licence
// ends, with ERR00132 naming the plugin, the reason and that the link is kept, without a restart;
// a paid licence (valid or expired) delivered later starts it again by itself (T34).
func TestCommercialReplPluginStopsWhenTestLicenceEnds(t *testing.T) {
	defer config.ResetHeldLicences()
	work := t.TempDir()
	cl := newColumnstoreTestCluster()
	cl.Name = "shop-cdc"
	cl.Conf.WorkingDir = work
	cl.Conf.ShareDir = work
	cl.Status = ConstMonitorActif
	cl.StateMachine = &state.StateMachine{}
	cl.StateMachine.Init()
	bin := filepath.Join(work, "plugins")
	os.MkdirAll(bin, 0755)
	script := "#!/bin/sh\necho '{\"wire\":1,\"state\":\"running\",\"gtid\":\"1-1-9\"}'\nexec sleep 60\n"
	os.WriteFile(filepath.Join(bin, "replplugin-paid"), []byte(script), 0755)
	os.WriteFile(filepath.Join(bin, "replplugin-paid.manifest.json"), []byte(`{"tier":"enterprise"}`), 0644)
	dir := cl.replPluginDir()
	os.MkdirAll(dir, 0755)
	os.WriteFile(filepath.Join(dir, "paid.toml"), []byte("plugin = \"paid\"\nenabled = true\n[[rule]]\nschema = \"s\"\n"), 0644)
	defer cl.StopReplicationPlugins()
	running := func() bool {
		cl.replPluginsMu.Lock()
		defer cl.replPluginsMu.Unlock()
		return len(cl.replPlugins) == 1
	}

	config.ResetHeldLicences()
	config.SetLicenceFile(&config.HeldLicence{URI: "a.b.c", Kind: "test", End: time.Now().Add(time.Hour)})
	cl.CheckReplicationPlugins()
	if !running() {
		t.Fatalf("a running test licence starts the commercial plugin: %s", openState(cl, "ERR00132"))
	}

	// the test licence ends: stopped at this tick, the reason in ERR00132
	config.ResetHeldLicences()
	config.SetLicenceFile(&config.HeldLicence{URI: "a.b.c", Kind: "test", End: time.Now().Add(-time.Minute)})
	cl.CheckReplicationPlugins()
	if running() {
		t.Fatal("an ended test licence must stop the running commercial plugin")
	}
	if d := openState(cl, "ERR00132"); !strings.Contains(d, "stopped by the licence") || !strings.Contains(d, "test licence") || !strings.Contains(d, "link") {
		t.Fatalf("ERR00132: %q", d)
	}
	if _, err := os.Stat(filepath.Join(dir, "paid.toml")); err != nil {
		t.Fatal("the link (its TOML) must be kept")
	}

	// a paid licence, even expired, starts it again by itself
	config.SetLicenceFile(&config.HeldLicence{URI: "a.b.c", Kind: "support", End: time.Now().AddDate(0, -1, 0)})
	// the next ticks (the stopped process releases its claim first)
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline) && !running(); time.Sleep(200 * time.Millisecond) {
		cl.CheckReplicationPlugins()
	}
	if !running() {
		t.Fatalf("a paid licence must start it again: %s", openState(cl, "ERR00132"))
	}
}
