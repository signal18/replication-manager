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

	"github.com/signal18/replication-manager/cluster/pluginsig"
	"github.com/signal18/replication-manager/config"
	logtest "github.com/sirupsen/logrus/hooks/test"
)

// A plugin built by any build of the same wire, its signature in the binary, is installed from
// the pull with no .sig in ShareDir (an older release receiving a newer build); a tampered one,
// or one signed for another plugin, is refused with the reason, kept as a refusal while the
// pull holds it.
func TestSyncPluginsFromPullEmbeddedSignature(t *testing.T) {
	tmp := t.TempDir()
	workingDir := filepath.Join(tmp, "data")
	shareDir := filepath.Join(tmp, "share")
	pullDir := filepath.Join(workingDir, ".pull")
	for _, dir := range []string{filepath.Join(shareDir, "plugins"), filepath.Join(pullDir, "plugins")} {
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
	}
	pub, priv, _ := ed25519.GenerateKey(nil) // a test key
	pubPath := filepath.Join(shareDir, "plugins", "plugin-signing.pub")
	os.WriteFile(pubPath, pub, 0644)
	logger, _ := logtest.NewNullLogger()
	repman := &ReplicationManager{
		Conf:   &config.Config{WorkingDir: workingDir, ShareDir: shareDir, PluginSigningPublicKey: pubPath, Daemon: true},
		Logrus: logger,
	}
	pull := func(name string, data []byte) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(pullDir, "plugins", name), data, 0755); err != nil {
			t.Fatal(err)
		}
		repman.syncPluginsFromPull(pullDir)
	}
	installed := func(name string) []byte {
		b, _ := os.ReadFile(filepath.Join(workingDir, "plugins", name))
		return b
	}

	signed, err := pluginsig.Sign(priv, []byte("a newer build of plugin-a"), "plugin-a", "")
	if err != nil {
		t.Fatal(err)
	}
	pull("plugin-a", signed)
	if string(installed("plugin-a")) != string(signed) {
		t.Fatal("an embedded-signed plugin must be installed without any .sig")
	}

	tampered := append([]byte(nil), signed...)
	tampered[3] ^= 1
	pull("plugin-b", tampered)
	if installed("plugin-b") != nil {
		t.Fatal("a tampered plugin must not be installed")
	}
	if r := repman.pullPluginRefusedReason["plugin-b"]; !strings.Contains(r, "bad signature") {
		t.Fatalf("refusal reason %q", r)
	}

	// plugin-a's signed binary delivered as plugin-c: signed for another plugin
	pull("plugin-c", signed)
	if installed("plugin-c") != nil || !strings.Contains(repman.pullPluginRefusedReason["plugin-c"], "wrong name") {
		t.Fatalf("moved signature: reason %q", repman.pullPluginRefusedReason["plugin-c"])
	}

	// the refusals stay while the pull holds the binaries, the cached path included
	repman.syncPluginsFromPull(pullDir)
	if len(repman.pullPluginRefusedReason) != 2 || repman.pullPluginRefusedReason["plugin-b"] == "" {
		t.Fatalf("refusals after a second pull: %v", repman.pullPluginRefusedReason)
	}
	// and go when it no longer does
	os.Remove(filepath.Join(pullDir, "plugins", "plugin-b"))
	os.Remove(filepath.Join(pullDir, "plugins", "plugin-c"))
	repman.syncPluginsFromPull(pullDir)
	if len(repman.pullPluginRefusedReason) != 0 {
		t.Fatalf("refusals of binaries gone from the pull: %v", repman.pullPluginRefusedReason)
	}
}
