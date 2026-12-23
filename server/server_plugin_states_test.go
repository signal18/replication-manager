// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package server

import (
	"crypto/ed25519"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/signal18/replication-manager/plugins/signature"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/state"
	logtest "github.com/sirupsen/logrus/hooks/test"
)

func pluginStatesRepman(t *testing.T) (*ReplicationManager, string, string, ed25519.PrivateKey) {
	t.Helper()
	tmp := t.TempDir()
	workingDir := filepath.Join(tmp, "data")
	shareDir := filepath.Join(tmp, "share")
	pullDir := filepath.Join(workingDir, ".pull")
	for _, dir := range []string{filepath.Join(shareDir, "plugins"), filepath.Join(pullDir, "plugins")} {
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
	}
	pub, priv, _ := ed25519.GenerateKey(nil) // a local key, as a build without signer credentials
	pubPath := filepath.Join(shareDir, "plugins", "plugin-signing.pub")
	if err := os.WriteFile(pubPath, pub, 0644); err != nil {
		t.Fatal(err)
	}
	logger, _ := logtest.NewNullLogger()
	sm := &state.StateMachine{}
	sm.Init()
	repman := &ReplicationManager{
		Conf:         &config.Config{WorkingDir: workingDir, ShareDir: shareDir, PluginSigningPublicKey: pubPath, Daemon: true},
		Logrus:       logger,
		StateMachine: sm,
	}
	return repman, pullDir, pubPath, priv
}

func openStates(repman *ReplicationManager, prefix string) []string {
	var out []string
	for k, st := range *repman.StateMachine.CurState {
		if strings.HasPrefix(k, prefix) {
			out = append(out, k+" : "+st.ErrDesc)
		}
	}
	return out
}

// A public key that is not the official one (a local keypair) opens GWARN032 with its fingerprint.
func TestProducePluginKeyStatesLocalKey(t *testing.T) {
	repman, _, pubPath, _ := pluginStatesRepman(t)
	repman.ProducePluginKeyStates()
	if !repman.StateMachine.CurState.Search("GWARN032") {
		t.Fatalf("GWARN032 not opened for a local key: %v", openStates(repman, ""))
	}
	pub, _ := pluginsig.ReadPublicKey(pubPath)
	if s := openStates(repman, "GWARN032"); len(s) != 1 || !strings.Contains(s[0], pluginsig.KeyFingerprint(pub)) {
		t.Fatalf("GWARN032 text: %v", s)
	}
	// no key configured: nothing (WARN0207 is the loaders')
	repman.Conf.PluginSigningPublicKey = ""
	repman.StateMachine.Init()
	repman.ProducePluginKeyStates()
	if repman.StateMachine.CurState.Search("GWARN032") {
		t.Fatal("GWARN032 opened with no key configured")
	}
}

// A stale pulled file (refused) while the installed copy verifies and runs: one instance-level
// GWARN033 naming the pulled file, and no per-cluster refusal (WARN0206); a refused file with no
// installed copy stays a per-cluster refusal.
func TestSyncPluginsFromPullStaleFileKeptInstalled(t *testing.T) {
	repman, pullDir, _, priv := pluginStatesRepman(t)
	pull := func(name string, data []byte) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(pullDir, "plugins", name), data, 0755); err != nil {
			t.Fatal(err)
		}
		repman.syncPluginsFromPull(pullDir)
	}
	good, err := pluginsig.Sign(priv, []byte("plugin-a build 1"), "plugin-a", "")
	if err != nil {
		t.Fatal(err)
	}
	pull("plugin-a", good)
	stale := append([]byte(nil), good...)
	stale[2] ^= 1
	pull("plugin-a", stale)
	installed, _ := os.ReadFile(filepath.Join(repman.Conf.WorkingDir, "plugins", "plugin-a"))
	if string(installed) != string(good) {
		t.Fatal("the installed copy must be kept")
	}
	if _, ok := repman.pullPluginKept["plugin-a"]; !ok || repman.pullPluginRefusedReason["plugin-a"] == "" {
		t.Fatalf("plugin-a not kept: kept %v refused %v", repman.pullPluginKept, repman.pullPluginRefusedReason)
	}
	// a refused file with no installed copy: missing, per cluster
	pull("plugin-b", stale) // signed for plugin-a
	if _, ok := repman.pullPluginKept["plugin-b"]; ok {
		t.Fatal("plugin-b has no installed copy: it is not kept")
	}
	// the second pull of the same files (cached path) keeps the classification
	repman.syncPluginsFromPull(pullDir)
	if _, ok := repman.pullPluginKept["plugin-a"]; !ok || len(repman.pullPluginKept) != 1 {
		t.Fatalf("kept after a second pull: %v", repman.pullPluginKept)
	}
	repman.ProducePluginKeyStates()
	s := openStates(repman, "GWARN033")
	if len(s) != 1 || !strings.Contains(s[0], "GWARN033@plugin-a") {
		t.Fatalf("GWARN033 states: %v", s)
	}
	if !strings.Contains((*repman.StateMachine.CurState)["GWARN033@plugin-a"].ErrDesc, filepath.Join(pullDir, "plugins", "plugin-a")) {
		t.Fatal("GWARN033 does not name the pulled file")
	}
	// missing -> kept: plugin-b's installed copy arrives later (valid), the cached refusal now kept
	goodB, _ := pluginsig.Sign(priv, []byte("plugin-b build 1"), "plugin-b", "")
	os.WriteFile(filepath.Join(repman.Conf.WorkingDir, "plugins", "plugin-b"), goodB, 0755)
	repman.syncPluginsFromPull(pullDir)
	if _, ok := repman.pullPluginKept["plugin-b"]; !ok {
		t.Fatal("plugin-b installed later: its stale pulled file must now be kept")
	}
	// kept -> missing: plugin-a's installed copy replaced by an invalid one
	broken := append([]byte(nil), good...)
	broken[1] ^= 1
	os.WriteFile(filepath.Join(repman.Conf.WorkingDir, "plugins", "plugin-a"), append(broken, 'x'), 0755)
	repman.syncPluginsFromPull(pullDir)
	if _, ok := repman.pullPluginKept["plugin-a"]; ok {
		t.Fatal("plugin-a's installed copy is invalid: it is missing, not kept")
	}
	os.WriteFile(filepath.Join(repman.Conf.WorkingDir, "plugins", "plugin-a"), good, 0755)
	repman.syncPluginsFromPull(pullDir)
	if _, ok := repman.pullPluginKept["plugin-a"]; !ok {
		t.Fatal("plugin-a valid again: kept")
	}
	// the public key changes, the installed binary does not: verified again, now missing
	other, _, _ := ed25519.GenerateKey(nil)
	otherPath := filepath.Join(t.TempDir(), "other.pub")
	os.WriteFile(otherPath, other, 0644)
	repman.Conf.PluginSigningPublicKey = otherPath
	repman.syncPluginsFromPull(pullDir)
	if _, ok := repman.pullPluginKept["plugin-a"]; ok {
		t.Fatal("plugin-a's copy does not verify with the new key: it must not stay kept")
	}
	repman.Conf.PluginSigningPublicKey = filepath.Join(repman.Conf.ShareDir, "plugins", "plugin-signing.pub")
	repman.syncPluginsFromPull(pullDir)
	// the pull no longer holds it: the state goes
	os.Remove(filepath.Join(pullDir, "plugins", "plugin-a"))
	os.Remove(filepath.Join(pullDir, "plugins", "plugin-b"))
	repman.syncPluginsFromPull(pullDir)
	repman.StateMachine.Init()
	repman.ProducePluginKeyStates()
	if len(openStates(repman, "GWARN033")) != 0 {
		t.Fatal("GWARN033 stays after the pull dropped the file")
	}
}

// A pulled binary of a log plugin that runs built in (plugin-enterprise-security, an unsigned
// file an older set delivered and the back office never removes) is skipped like the loader
// skips it: not copied, not refused, so no WARN0206 on every cluster. An unsigned external
// plugin next to it is still refused.
func TestSyncPluginsFromPullSkipsBuiltinDuplicate(t *testing.T) {
	repman, pullDir, _, _ := pluginStatesRepman(t)
	for _, name := range []string{"plugin-enterprise-security", "plugin-external-x"} {
		if err := os.WriteFile(filepath.Join(pullDir, "plugins", name), []byte("unsigned "+name), 0755); err != nil {
			t.Fatal(err)
		}
	}
	repman.syncPluginsFromPull(pullDir)
	if _, ok := repman.pullPluginRefusedReason["plugin-enterprise-security"]; ok {
		t.Fatalf("the built-in duplicate was refused: %v", repman.pullPluginRefusedReason)
	}
	if _, err := os.Stat(filepath.Join(repman.Conf.WorkingDir, "plugins", "plugin-enterprise-security")); err == nil {
		t.Fatal("the built-in duplicate was copied")
	}
	if _, ok := repman.pullPluginRefusedReason["plugin-external-x"]; !ok {
		t.Fatalf("an unsigned external plugin must stay refused: %v", repman.pullPluginRefusedReason)
	}
	if !pulledPluginIsBuiltin("plugin-enterprise-replication") || pulledPluginIsBuiltin("plugin-workload-pfs-digest") || pulledPluginIsBuiltin("plugin-enterprise-security.manifest.json") {
		t.Fatal("pulledPluginIsBuiltin")
	}
}
