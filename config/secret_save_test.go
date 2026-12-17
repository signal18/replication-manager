// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package config

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/pelletier/go-toml"
	"github.com/signal18/replication-manager/utils/crypto"
)

// TestIsEncryptedSecretValue: the forms a stored secret takes, and those still holding a clear part.
func TestIsEncryptedSecretValue(t *testing.T) {
	for v, want := range map[string]bool{
		"": true, "hash_ab": true, "root:hash_ab": true, "root:": true, "a:hash_1,b:hash_2": true,
		"plain": false, "root:plain": false, "a:hash_1,b:plain": false, "xhash_ab": false, "root:xhash_": false,
		"a,b": false, "user:pa:ss": false, "user:hash_1:x": true,
	} {
		if got := IsEncryptedSecretValue(v); got != want {
			t.Errorf("IsEncryptedSecretValue(%q) = %v, want %v", v, got, want)
		}
	}
	// with a key, what EncryptSecretValue writes is recognised and reads back the same, a
	// password holding a colon or a list included
	conf := &Config{}
	conf.SecretKey = []byte("0123456789abcdef")
	for _, v := range []string{"user:pa:ss", "a:x,b:y", "root@pam!t=v", "id:sec,ret"} {
		enc := conf.EncryptSecretValue(v)
		if !IsEncryptedSecretValue(enc) || strings.Contains(enc, "pa:ss") || strings.Contains(enc, "=v") {
			t.Errorf("%q encrypted as %q", v, enc)
		}
		if got := conf.DecryptSecretValue("k", enc); got != v {
			t.Errorf("%q read back as %q", v, got)
		}
	}
}

// newNoKeyConf is a config with no encryption key: the key file it names does not exist.
func newNoKeyConf(t *testing.T) *Config {
	t.Helper()
	conf := &Config{
		MonitoringKeyPath: filepath.Join(t.TempDir(), "no.key"),
		DynamicFlagMap:    map[string]interface{}{},
		ImmuableFlagMap:   map[string]interface{}{},
		DefaultFlagMap:    map[string]interface{}{},
	}
	conf.DecryptSecretsFromConfig()
	return conf
}

// writeTestKey writes a key file and returns its path.
func writeTestKey(t *testing.T) string {
	t.Helper()
	key, err := crypto.Keygen()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "test.key")
	if err := crypto.WriteKey(key, path, false); err != nil {
		t.Fatal(err)
	}
	return path
}

// Without a key, a secret holding a clear part is never handed to a save: ok false and no value,
// whatever form it takes (alone, user:password, a list with one clear part, a clear value cached as
// the ciphertext by an older save). An empty value and a ciphertext the instance cannot decrypt
// are written as they are. Once the key can be read, the same value is encrypted.
func TestStableEncryptedValueWithheldWithoutKey(t *testing.T) {
	conf := newNoKeyConf(t)
	for _, v := range []string{"MARKERSMTP", "user:MARKERPASS", "a:hash_00ff,b:MARKERLIST"} {
		if got, ok := conf.GetStableEncryptedValue("mail-smtp-password", v); ok || got != "" {
			t.Errorf("%q without a key: (%q, %v), want (\"\", false)", v, got, ok)
		}
	}
	if got, ok := conf.GetStableEncryptedValue("mail-smtp-password", ""); !ok || got != "" {
		t.Errorf("empty value: (%q, %v), want (\"\", true)", got, ok)
	}
	cipher := "hash_" + strings.Repeat("ab", 20)
	if got, ok := conf.GetStableEncryptedValue("mail-smtp-password", cipher); !ok || got != cipher {
		t.Errorf("a ciphertext without a key: (%q, %v), want it as it is", got, ok)
	}
	conf.Secrets.Set("mail-smtp-password", Secret{Value: "MARKERSMTP", Crypted: "MARKERSMTP"})
	if got, ok := conf.GetStableEncryptedValue("mail-smtp-password", "MARKERSMTP"); ok || got != "" {
		t.Errorf("a clear value cached as the ciphertext is reused: (%q, %v)", got, ok)
	}
	conf.DynamicFlagMap["mail-smtp-password"] = "MARKERSMTP"
	if got, ok := conf.GetStableEncryptedValue("mail-smtp-password", "MARKERSMTP"); ok || got != "" {
		t.Errorf("a clear value loaded from a saved file is reused: (%q, %v)", got, ok)
	}

	conf.MonitoringKeyPath = writeTestKey(t)
	got, ok := conf.GetStableEncryptedValue("mail-smtp-password", "MARKERSMTP")
	if !ok || !IsEncryptedSecretValue(got) || strings.Contains(got, "MARKER") {
		t.Fatalf("with the key back: (%q, %v), want a ciphertext", got, ok)
	}
	if back := conf.DecryptSecretValue("mail-smtp-password", got); back != "MARKERSMTP" {
		t.Fatalf("read back as %q", back)
	}
	if again, ok := conf.GetStableEncryptedValue("mail-smtp-password", "MARKERSMTP"); !ok || again != got {
		t.Fatalf("the ciphertext is not stable: %q then %q", got, again)
	}
}

// WithheldSecrets: by file, the union named once each, a file cleared by a save that wrote all.
func TestWithheldSecrets(t *testing.T) {
	var w WithheldSecrets
	if len(w.Keys()) != 0 || w.Has("a") || w.In("x.toml") {
		t.Fatal("a new record holds something")
	}
	w.Set("x.toml", []string{"b", "a"})
	w.Set("y.toml", []string{"c", "a"})
	if got := w.Keys(); !reflect.DeepEqual(got, []string{"a", "b", "c"}) {
		t.Fatalf("Keys = %v", got)
	}
	if !w.Has("c") || w.Has("d") || !w.In("z.toml", "y.toml") || w.In("z.toml") {
		t.Fatal("Has / In")
	}
	w.Set("y.toml", nil)
	if got := w.Keys(); !reflect.DeepEqual(got, []string{"a", "b"}) || w.In("y.toml") {
		t.Fatalf("after y.toml wrote all: %v", got)
	}
	w.Set("x.toml", []string{})
	if len(w.Keys()) != 0 {
		t.Fatalf("after every file wrote all: %v", w.Keys())
	}
}

// KeyUnreadable: no file is no key (not this state), a readable key is loaded, and a file that is
// there but cannot be read gives the system's reason, never a key byte.
func TestKeyUnreadable(t *testing.T) {
	conf := newNoKeyConf(t)
	if err := conf.KeyUnreadable(); err != nil {
		t.Fatalf("no key file: %v, want nil", err)
	}
	conf.MonitoringKeyPath = writeTestKey(t)
	if err := conf.KeyUnreadable(); err != nil || !conf.CanEncrypt() {
		t.Fatalf("a readable key: %v, can encrypt %v", err, conf.CanEncrypt())
	}
	if conf.SecretKey != nil {
		t.Fatal("the check set the key: only GetEncryptedString loads it (one writer)")
	}

	// there and not readable: below a regular file (as root, the permissions would not stop it)
	notDir := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(notDir, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	conf = newNoKeyConf(t)
	conf.MonitoringKeyPath = filepath.Join(notDir, ".replication-manager.key")
	err := conf.KeyUnreadable()
	if err == nil || conf.CanEncrypt() || !strings.HasPrefix(err.Error(), "open: ") || strings.Contains(err.Error(), notDir) {
		t.Fatalf("an unreadable key file: %v, can encrypt %v", err, conf.CanEncrypt())
	}

	if os.Geteuid() != 0 {
		path := writeTestKey(t)
		if err := os.Chmod(path, 0); err != nil {
			t.Fatal(err)
		}
		conf = newNoKeyConf(t)
		conf.MonitoringKeyPath = path
		if err := conf.KeyUnreadable(); err == nil || !strings.Contains(err.Error(), "permission denied") {
			t.Fatalf("a key file without read permission: %v", err)
		}
	}
}

// EncryptSecretInTree: a clear value left in an overwrite tree becomes its ciphertext, or goes
// (withheld) when it cannot be encrypted; a ciphertext, a Vault path and a key with no save case
// are left as they were.
func TestEncryptSecretInTree(t *testing.T) {
	conf := newNoKeyConf(t)
	conf.VaultServerAddr = "http://vault.example:8200"
	tree, err := toml.TreeFromMap(map[string]interface{}{
		"clear-encrypted": "MARKERA", "clear-nokey": "MARKERB", "vault-path": "secret/data/db",
		"no-save-case": "MARKERD", "cipher": "hash_00ff",
	})
	if err != nil {
		t.Fatal(err)
	}
	stored := func(key string) (string, bool) {
		switch key {
		case "clear-encrypted":
			return "hash_aaaa", true
		case "clear-nokey":
			return "", false
		}
		return "", true
	}
	withheld := map[string]bool{}
	for _, k := range []string{"clear-encrypted", "clear-nokey", "vault-path", "no-save-case", "cipher", "absent"} {
		withheld[k] = conf.EncryptSecretInTree(tree, k, stored)
	}
	if !withheld["clear-nokey"] || tree.Has("clear-nokey") {
		t.Errorf("a clear value without a key: withheld %v, still there %v", withheld["clear-nokey"], tree.Has("clear-nokey"))
	}
	for k, want := range map[string]string{"clear-encrypted": "hash_aaaa", "vault-path": "secret/data/db", "no-save-case": "MARKERD", "cipher": "hash_00ff"} {
		if got := fmt.Sprintf("%v", tree.Get(k)); got != want || withheld[k] {
			t.Errorf("%s: %q (withheld %v), want %q", k, got, withheld[k], want)
		}
	}
	if withheld["absent"] {
		t.Error("an absent key reported withheld")
	}
}

// A key file read with an error (an empty file, a directory) gives a key of zeros, a known key: it
// still reads the values it encrypted and never encrypts a new one; KeyUnreadable says why and
// CanEncrypt is false. A key set directly that is not zeros encrypts.
func TestKeyReadWithErrorNeverEncrypts(t *testing.T) {
	// what such an instance wrote before, with the key of zeros
	p := crypto.Password{Key: make([]byte, 16), PlainText: "MARKEROLD"}
	p.Encrypt()
	old := "hash_" + p.CipherText
	empty := filepath.Join(t.TempDir(), "empty.key")
	if err := os.WriteFile(empty, nil, 0600); err != nil {
		t.Fatal(err)
	}
	for name, path := range map[string]string{"empty file": empty, "directory": t.TempDir()} {
		conf := newNoKeyConf(t)
		conf.MonitoringKeyPath = path
		if k, err := conf.LoadEncrytionKey(); k == nil || err == nil {
			t.Fatalf("%s: the key read as before (bytes kept, error returned): %v %v", name, k, err)
		}
		if conf.CanEncrypt() {
			t.Errorf("%s: CanEncrypt true", name)
		}
		err := conf.KeyUnreadable()
		if err == nil || strings.Contains(err.Error(), path) {
			t.Errorf("%s: KeyUnreadable %v", name, err)
		}
		if got := conf.GetEncryptedString("MARKERNEW"); got != "MARKERNEW" {
			t.Errorf("%s: a new value encrypted with the bytes read: %q", name, got)
		}
		if got, ok := conf.GetStableEncryptedValue("mail-smtp-password", "MARKERNEW"); ok || got != "" {
			t.Errorf("%s: a new value saved: (%q, %v)", name, got, ok)
		}
		if got := conf.DecryptSecretValue("mail-smtp-password", old); got != "MARKEROLD" {
			t.Errorf("%s: a value encrypted with the zeros no longer reads: %q", name, got)
		}
		conf.DynamicFlagMap["mail-smtp-password"] = old
		conf.DecryptSecretsFromConfig()
		if got, ok := conf.GetStableEncryptedValue("mail-smtp-password", "MARKEROLD"); !ok || got != old {
			t.Errorf("%s: the value it encrypted is not kept as it is: (%q, %v)", name, got, ok)
		}
	}
	if err := (&Config{}).KeyUnreadable(); err != nil {
		t.Fatalf("no key path at all: %v", err)
	}
	set := &Config{SecretKey: []byte("0123456789abcdef")}
	if !set.CanEncrypt() || set.KeyUnreadable() != nil || set.GetEncryptedString("x") == "x" {
		t.Fatal("a key set directly does not encrypt")
	}
}
