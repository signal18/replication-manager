// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package config

import (
	"strings"
	"testing"
)

// The registered account's credential repman keeps: usable while kept and not refused; a refused
// version is revoked; a rotated version is picked up at the next read, without a restart; none
// kept and no kept login: revoked. The config git sign-in reads the same stored credential.
func TestCloud18LoginRevokedAndRotation(t *testing.T) {
	conf := &Config{WorkingDir: t.TempDir(), Cloud18: true, Cloud18GitUser: "owner@example.com", Cloud18GitPassword: "v1"}
	if why := conf.Cloud18LoginRevoked(); why != "" {
		t.Fatalf("a kept credential: %q", why)
	}
	// the realm refused that version
	cloud18Sessions.Lock()
	s := conf.cloud18SessionLocked()
	s.refused, s.refusedWhy = cloud18AccountFingerprint("owner@example.com", "v1"), "invalid_grant"
	cloud18Sessions.Unlock()
	if why := conf.Cloud18LoginRevoked(); !strings.Contains(why, "refused") || strings.Contains(why, "v1") {
		t.Fatalf("a refused credential: %q (never the credential itself)", why)
	}
	// rotated: the new version is read at once
	conf.Cloud18GitPassword = "v2"
	if why := conf.Cloud18LoginRevoked(); why != "" {
		t.Fatalf("a rotated credential: %q", why)
	}
	// the config git sign-in and the link read the same stored credential
	if u, p, ok := conf.Cloud18RegisteredAccount(); !ok || u != "owner@example.com" || p != "v2" {
		t.Fatalf("the registered account for git: %q %v", u, ok)
	}
	// removed, no kept login: revoked
	conf.Cloud18GitPassword = ""
	if why := conf.Cloud18LoginRevoked(); !strings.Contains(why, "no credential") {
		t.Fatalf("no credential: %q", why)
	}
}
