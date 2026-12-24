// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package kvstore

import (
	"testing"
	"time"

	"github.com/signal18/replication-manager/config"
)

// A failover to a monitor whose clock is behind: the rotation it writes sorts after the version
// it replaces, so a merge with the old active's file never makes the banned value current again.
func TestNewVersionSortsAfterTheLastWhateverTheClock(t *testing.T) {
	conf := testConf()
	key := "replication-credential"
	ahead := time.Now().Add(time.Hour).UTC().Format(time.RFC3339Nano)
	oldActive := map[string][]FileVersion{key: {{Version: 1, HashValue: conf.EncryptSecretValue("repl:compromised"), RotatedAt: ahead, WrittenBy: 1}}}
	vs := NewVersionStore(func() *config.Config { return conf }, func(k string) bool { return k == key }, nil, nil)
	vs.Load(oldActive)
	if err := vs.Set(key, "repl:banned"); err != nil {
		t.Fatal(err)
	}
	vs.Merge(oldActive)
	if v, _ := vs.Latest(key); v.Value != "repl:banned" {
		t.Fatalf("after the merge the current value is %q", v.Value)
	}
	vs.TakeConfigFileValue(key, "repl:file") // first seen: kept as before the versions
	if !vs.TakeConfigFileValue(key, "repl:edited") {
		t.Fatal("an edit of the config file is the current version")
	}
	vs.Merge(oldActive)
	if v, _ := vs.Latest(key); v.Value != "repl:edited" {
		t.Fatalf("after the merge the edit is not the current value: %q", v.Value)
	}
}

// A list is encrypted when every password in it is.
func TestLooksEncryptedEveryEntry(t *testing.T) {
	for value, want := range map[string]bool{
		"hash_abc":                    true,
		"admin:hash_a,ops:hash_b":     true,
		"admin:hash_a,ops:clear":      false,
		"admin:clear,ops:hash_b":      false,
		"hash_user:clear":             false,
		"clear":                       false,
		"":                            false,
		"admin:hash_a, ops:hash_b , ": true,
	} {
		if got := LooksEncrypted(value); got != want {
			t.Errorf("%q: %v, want %v", value, got, want)
		}
	}
}
