// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package localfile

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/plugins/kvstore"
)

// A file that exists but cannot be read is never overwritten: the versions it holds would be
// lost. A later save reads it again, merges it and writes it.
func TestUnreadFileIsNotOverwritten(t *testing.T) {
	conf := testConf()
	key := "replication-credential"
	dir := t.TempDir()
	b := &FileBinding{DataDir: func() string { return dir }, Scope: kvstore.ClusterScope("c1")}
	if err := os.MkdirAll(filepath.Dir(b.Path()), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(b.Path(), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	vs := kvstore.NewVersionStore(func() *config.Config { return conf }, func(k string) bool { return k == key }, nil, nil)
	if err := b.LoadInto(vs); err == nil {
		t.Fatal("a corrupt file loads")
	}
	if err := vs.Set(key, "repl:new"); err != nil {
		t.Fatal(err)
	}
	if err := b.Save(vs, kvstore.LooksEncrypted, nil); err == nil {
		t.Fatal("an unread file was overwritten")
	}
	if raw, _ := os.ReadFile(b.Path()); string(raw) != "{not json" {
		t.Fatalf("the file changed: %q", raw)
	}
	kept := map[string][]kvstore.FileVersion{key: {{Version: 1, HashValue: conf.EncryptSecretValue("repl:kept"), RotatedAt: time.Now().Add(-time.Hour).UTC().Format(time.RFC3339Nano)}}}
	if err := (LocalFile{DataDir: dir}).Write(kvstore.ClusterScope("c1"), kept); err != nil {
		t.Fatal(err)
	}
	if err := b.Save(vs, kvstore.LooksEncrypted, nil); err != nil {
		t.Fatal(err)
	}
	file, err := (LocalFile{DataDir: dir}).Load(kvstore.ClusterScope("c1"))
	if err != nil || len(file[key]) != 2 {
		t.Fatalf("the repaired file is merged, not replaced: %v, %d versions", err, len(file[key]))
	}
}

// testConf is a configuration with a test encryption key (not a secret: it encrypts the test
// values only).
func testConf() *config.Config {
	return &config.Config{
		SecretKey:       []byte("0123456789abcdef"),
		ConfRewrite:     true,
		DynamicFlagMap:  map[string]interface{}{},
		ImmuableFlagMap: map[string]interface{}{},
		DefaultFlagMap:  map[string]interface{}{"replication-credential": "root:mariadb"},
	}
}
