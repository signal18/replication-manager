// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package main

import (
	"crypto/ed25519"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/signal18/replication-manager/cluster/pluginsig"
)

// check-key: 3 and the banner for a local key, 1 for an unreadable or missing one (the Makefile
// fails on anything but 0 and 3, and on 3 when it publishes).
func TestRunCheckKey(t *testing.T) {
	dir := t.TempDir()
	pub, _, _ := ed25519.GenerateKey(nil)
	local := filepath.Join(dir, "local.pub")
	os.WriteFile(local, pub, 0644)
	bad := filepath.Join(dir, "bad.pub")
	os.WriteFile(bad, []byte("short"), 0644)

	if rc := runCheckKey([]string{"--public-key", local}); rc != 3 {
		t.Fatalf("local key: rc %d, want 3", rc)
	}
	if rc := runCheckKey([]string{"--public-key", bad}); rc != 1 {
		t.Fatalf("invalid key: rc %d, want 1", rc)
	}
	if rc := runCheckKey([]string{"--public-key", filepath.Join(dir, "none")}); rc != 1 {
		t.Fatalf("missing key: rc %d, want 1", rc)
	}
	if rc := runCheckKey(nil); rc != 1 {
		t.Fatalf("no key: rc %d, want 1", rc)
	}
	b := localKeyBanner(local, pluginsig.KeyFingerprint(pub))
	if !strings.Contains(b, "NOT THE OFFICIAL SIGNAL18 KEY") || !strings.Contains(b, pluginsig.OfficialKeyFingerprint) ||
		!strings.Contains(b, pluginsig.KeyFingerprint(pub)) {
		t.Fatalf("banner: %s", b)
	}
}
