// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package pluginsig

import (
	"crypto/ed25519"
	"regexp"
	"testing"
)

// A local keypair (a source build without the signer credentials) is never the official key.
func TestIsOfficialKeyLocalKey(t *testing.T) {
	if !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(OfficialKeyFingerprint) {
		t.Fatalf("official fingerprint %q is not a SHA-256 hex", OfficialKeyFingerprint)
	}
	pub, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	if IsOfficialKey(pub) {
		t.Fatal("a freshly generated key taken for the official one")
	}
	if fp := KeyFingerprint(pub); len(fp) != 64 || fp == OfficialKeyFingerprint {
		t.Fatalf("fingerprint %q", fp)
	}
}
