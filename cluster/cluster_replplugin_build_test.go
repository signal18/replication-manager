package cluster

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/signal18/replication-manager/plugins/replication/wire"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/state"
)

// A new build of a running replication plugin's binary, installed as the pull sync installs it
// (a new file renamed over the old one), restarts the plugin on it; while an index of it is
// loading, the plugin keeps running its old build and restarts once the load is done.
func TestReplicationPluginRestartsOnNewBuild(t *testing.T) {
	work := t.TempDir()
	cl := newColumnstoreTestCluster()
	cl.Name = "dwh"
	cl.Conf.WorkingDir = work
	cl.Conf.ShareDir = work
	cl.Status = ConstMonitorActif
	cl.StateMachine = &state.StateMachine{}
	cl.StateMachine.Init()
	bin := filepath.Join(work, "plugins")
	if err := os.MkdirAll(bin, 0755); err != nil {
		t.Fatal(err)
	}
	binary := filepath.Join(bin, "replplugin-fake")
	n := 0
	// wireAnswer: what the build answers to -wire ("" a build without the flag)
	install := func(gtid, inits, wireAnswer string) {
		n++
		probe := ""
		if wireAnswer != "" {
			probe = "[ \"$1\" = -wire ] && { echo " + wireAnswer + "; exit 0; }\n"
		} else {
			probe = "[ \"$1\" = -wire ] && { echo 'flag provided but not defined: -wire' >&2; exit 2; }\n"
		}
		script := "#!/bin/sh\n" + probe + "echo '{\"wire\":1,\"state\":\"running\",\"gtid\":\"" + gtid + "\"" + inits + "}'\nexec sleep 60\n"
		tmp := filepath.Join(bin, ".replplugin-fake.tmp")
		if err := os.WriteFile(tmp, []byte(script), 0755); err != nil {
			t.Fatal(err)
		}
		// a new modification time, whatever the clock resolution
		future := time.Now().Add(time.Duration(n) * time.Minute)
		os.Chtimes(tmp, future, future)
		if err := os.Rename(tmp, binary); err != nil {
			t.Fatal(err)
		}
	}
	dir := cl.replPluginDir()
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "index-a.toml"), []byte("plugin = \"fake\"\nenabled = true\n[[rule]]\nschema = \"s\"\n"), 0644); err != nil {
		t.Fatal(err)
	}
	defer cl.StopReplicationPlugins()

	// one monitor tick: the states of the last one cleared, as the monitor loop does
	tick := func() {
		cl.StateMachine.ClearState()
		cl.CheckReplicationPlugins()
	}

	// the GTID the running process reported: each build reports its own (CINF0017 keeps the
	// description it opened with while it stays open)
	running := func() string {
		cl.replPluginsMu.Lock()
		defer cl.replPluginsMu.Unlock()
		for _, r := range cl.replPlugins {
			if st := r.status.Load(); st != nil {
				return st.GTID
			}
		}
		return ""
	}
	waitGTID := func(want string) {
		deadline := time.Now().Add(15 * time.Second)
		for time.Now().Before(deadline) {
			tick()
			if running() == want {
				return
			}
			time.Sleep(100 * time.Millisecond)
		}
		t.Fatalf("plugin not running the build of GTID %s: %q", want, running())
	}
	gen := func() int64 {
		cl.replPluginsMu.Lock()
		defer cl.replPluginsMu.Unlock()
		for _, r := range cl.replPlugins {
			r.inMu.Lock()
			g := r.gen
			r.inMu.Unlock()
			return g
		}
		return 0
	}

	// build 1, loading an index: a build 2 installed meanwhile waits
	install("0-1-1", ",\"inits\":[{\"index\":\"a\",\"table\":\"s.t\",\"rows\":5}]", strconv.Itoa(wire.WireVersion))
	waitGTID("0-1-1")
	install("0-1-2", "", strconv.Itoa(wire.WireVersion))
	// its wire checked, it waits for the load
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && !strings.Contains(openState(cl, "CINF0044"), "waits for the initial load") {
		tick()
		time.Sleep(50 * time.Millisecond)
	}
	if running() != "0-1-1" || gen() != 1 {
		t.Fatalf("restarted during the load of its index: %q", running())
	}
	// the wait is a state, naming the plugin, the new build and what it waits for
	if d := openState(cl, "CINF0044"); !strings.Contains(d, "fake (index-a.toml): build sha256 ") || !strings.Contains(d, "waits for the initial load of index a") {
		t.Fatalf("CINF0044: %q", d)
	}

	// the load done (the running build says so): it restarts on build 2
	cl.replPluginsMu.Lock()
	for _, r := range cl.replPlugins {
		st := *r.status.Load()
		st.Inits = nil
		r.status.Store(&st)
	}
	cl.replPluginsMu.Unlock()
	waitGTID("0-1-2")

	// a steady plugin restarts on build 3 at once
	install("0-1-3", "", strconv.Itoa(wire.WireVersion))
	waitGTID("0-1-3")

	// the same content written again with a new date: the same build, no restart, no state
	same, err := os.ReadFile(binary)
	if err != nil {
		t.Fatal(err)
	}
	g3 := gen()
	tmp := filepath.Join(bin, ".replplugin-fake.tmp")
	if err := os.WriteFile(tmp, same, 0755); err != nil {
		t.Fatal(err)
	}
	n++
	future := time.Now().Add(time.Duration(n) * time.Minute)
	os.Chtimes(tmp, future, future)
	if err := os.Rename(tmp, binary); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 10; i++ {
		tick()
		time.Sleep(50 * time.Millisecond)
	}
	if gen() != g3 || running() != "0-1-3" || openState(cl, "CINF0044") != "" {
		t.Fatalf("restarted on the same content: gen %d->%d, %q, CINF0044 %q", g3, gen(), running(), openState(cl, "CINF0044"))
	}

	// a build of another wire, or one that does not say its wire, is never restarted on
	steady := func(gtid, wireAnswer, want string) {
		install(gtid, "", wireAnswer)
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			tick()
			if strings.Contains(openState(cl, "CINF0044"), want) {
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
		if d := openState(cl, "CINF0044"); !strings.Contains(d, want) {
			t.Fatalf("CINF0044 for %s: %q", gtid, d)
		}
		if running() != "0-1-3" {
			t.Fatalf("restarted on build %s: %q", gtid, running())
		}
	}
	steady("0-1-4", "99", "it speaks wire 99, this replication-manager wire "+strconv.Itoa(wire.WireVersion))
	steady("0-1-5", "", "it does not say its wire version")

	// plugin-upgrade = restart: a good build waits for the next restart, its wire never asked
	cl.Conf.PluginUpgrade = config.PluginUpgradeRestart
	steady("0-1-6", strconv.Itoa(wire.WireVersion), "its next restart (plugin-upgrade = restart)")
	cl.replPluginsMu.Lock()
	for _, r := range cl.replPlugins {
		if p := r.buildPending.Load(); p == nil || p.Probed {
			cl.replPluginsMu.Unlock()
			t.Fatalf("restart mode asked the wire of the new build: %+v", p)
		}
	}
	cl.replPluginsMu.Unlock()

	// its stderr log names the build each start ran
	if b, err := os.ReadFile(replPluginStderrLogPath(filepath.Join(dir, "index-a.toml"))); err != nil || strings.Count(string(b), ": started ("+binary+", build sha256 ") != 3 {
		t.Fatalf("stderr log: %v %q", err, b)
	}
}
