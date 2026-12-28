// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package licensebuilder

import (
	"crypto/ed25519"
	"os"
	"path/filepath"
	"testing"

	"github.com/signal18/replication-manager/plugins/signature"
)

// An embedded-signed plugin of a seat also gets a detached .sig over the binary as delivered (its
// embedded signature included): a release before the embedded signature verifies only that. No
// key is an error, never a seat without the .sig.
func TestCollectPluginsDetachedSig(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(nil)
	tmp := t.TempDir()
	keyPath := filepath.Join(tmp, "plugin-signing.key")
	os.WriteFile(keyPath, priv, 0o600)
	defer func(old func() string) { signingKeyPath = old }(signingKeyPath)
	signingKeyPath = func() string { return keyPath }
	src := filepath.Join(tmp, "src")
	os.MkdirAll(filepath.Join(src, "build", "plugins"), 0o755)
	signed, err := pluginsig.Sign(priv, []byte("seat plugin body"), "plugin-seat", "v3.1.55")
	if err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(src, "build", "plugins", "plugin-seat"), signed, 0o755)
	plugins, err := collectPlugins(src)
	if err != nil || len(plugins) != 1 {
		t.Fatalf("collect: %v %d", err, len(plugins))
	}
	if !ed25519.Verify(pub, plugins[0].Data, plugins[0].Sig) {
		t.Fatal("the detached .sig must verify the binary as delivered")
	}
	signingKeyPath = func() string { return filepath.Join(tmp, "missing.key") }
	if _, err := collectPlugins(src); err == nil {
		t.Fatal("no key must be an error, never a seat without its detached .sig")
	}
}
