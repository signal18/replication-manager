// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package vault

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/plugins/kvstore"
	"github.com/signal18/replication-manager/plugins/kvstore/vault/vaultfake"
)

func kvSettings(v *vaultfake.Vault) VaultSettings {
	return VaultSettings{Address: v.URL, Mount: "kv", Mode: config.VaultConfigStoreV2, Auth: config.ConstVaultAuthAppRole, RoleID: "role", SecretID: "sid", MaxVersions: 5}
}

// #2227: approle signs in with the role and secret id; jwt with the identity token, the role
// being the realm's client id when no role id is set
func TestVaultSignIn(t *testing.T) {
	v := vaultfake.New("kv", "role", "sid")
	defer v.Close()
	if _, err := NewVaultKV(kvSettings(v), nil).Connect(context.Background()); err != nil {
		t.Fatalf("approle: %s", err)
	}
	bad := kvSettings(v)
	bad.SecretID = "wrong"
	if _, err := NewVaultKV(bad, nil).Connect(context.Background()); err == nil {
		t.Fatal("approle with a wrong secret id accepted")
	}
	v.JWTRole = config.ConstCloud18IdentityClientID
	jwt := VaultSettings{Address: v.URL, Mount: "kv", Mode: config.VaultConfigStoreV2, Auth: config.ConstVaultAuthJWT, JWT: func() (string, error) { return "identity-token", nil }}
	client, err := NewVaultKV(jwt, nil).Connect(context.Background())
	if err != nil || client.Token() != "jwt-token" {
		t.Fatalf("jwt: %v", err)
	}
	jwt.JWT = func() (string, error) { return "", errors.New("no identity") }
	if _, err := NewVaultKV(jwt, nil).Connect(context.Background()); err == nil {
		t.Fatal("jwt without an identity accepted")
	}
}

// #2227: a version is a whole secret at <path>/<key> with written-at and written-by, max-versions
// set at its first write; a compare item is written only when the store holds another value;
// the version read back carries its time and writer
func TestVaultWriteVersions(t *testing.T) {
	v := vaultfake.New("kv", "role", "sid")
	defer v.Close()
	kv := NewVaultKV(kvSettings(v), nil)
	at := time.Date(2026, 10, 28, 10, 0, 0, 0, time.UTC)
	it := kvstore.StoreItem{Entry: "e", Path: "pair-x/c1/databases/db1", Key: "db-servers-credential", Version: kvstore.Version{Value: "u:p1", At: at, By: 7}}
	if failed, err := kv.WriteAll(context.Background(), []kvstore.StoreItem{it}, kvstore.Timeout(time.Second)); err != nil || len(failed) != 0 {
		t.Fatalf("write: %v %v", failed, err)
	}
	path := "pair-x/c1/databases/db1/db-servers-credential"
	d := v.Get(path)
	if d["db-servers-credential"] != "u:p1" || d["written-by"] != "7" || v.MaxVersions(path) != 5 {
		t.Fatalf("stored %v max %d", d, v.MaxVersions(path))
	}
	it.Compare = true
	kv.WriteAll(context.Background(), []kvstore.StoreItem{it}, kvstore.Timeout(time.Second))
	if v.Versions(path) != 1 {
		t.Fatalf("same value written again: %d versions", v.Versions(path))
	}
	it.Version.Value = "u:p2"
	kv.WriteAll(context.Background(), []kvstore.StoreItem{it}, kvstore.Timeout(time.Second))
	if v.Versions(path) != 2 {
		t.Fatalf("a different value not written: %d versions", v.Versions(path))
	}
	client, _ := kv.Connect(context.Background())
	ver, found, err := kv.ReadVersion(context.Background(), client, path, "db-servers-credential")
	if err != nil || !found || ver.Value != "u:p2" || !ver.At.Equal(at) || ver.By != 7 {
		t.Fatalf("read %+v %v %v", ver, found, err)
	}
	if _, found, err := kv.ReadVersion(context.Background(), client, "nothing/here", "k"); found || err != nil {
		t.Fatalf("absent: %v %v", found, err)
	}
}

// #2227: a failing or slow store returns its items, within the timeout
func TestVaultWriteFailsWithinTimeout(t *testing.T) {
	v := vaultfake.New("kv", "role", "sid")
	defer v.Close()
	v.SetDelay(2 * time.Second)
	kv := NewVaultKV(kvSettings(v), nil)
	items := []kvstore.StoreItem{{Entry: "e", Path: "s/c1/databases/db1", Key: "k", Version: kvstore.Version{Value: "x"}}}
	start := time.Now()
	failed, err := kv.WriteAll(context.Background(), items, kvstore.Timeout(200*time.Millisecond))
	if err == nil || len(failed) != 1 || time.Since(start) > 1500*time.Millisecond {
		t.Fatalf("failed %v err %v after %s", failed, err, time.Since(start))
	}
}

// #2227: the database engine makes the passwords: rotate-role, static creds as user:password,
// no KV write; a seed path is read as user:password
func TestVaultDatabaseEngine(t *testing.T) {
	v := vaultfake.New("kv", "role", "sid")
	defer v.Close()
	v.SetStatic("repman", "first")
	s := kvSettings(v)
	s.Mode = config.VaultDbEngine
	kv := NewVaultKV(s, nil)
	if !kv.Generates() || kv.Versioned() {
		t.Fatal("engine capabilities")
	}
	client, err := kv.Connect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if value, _, err := kv.StaticCreds(context.Background(), client, "repman"); err != nil || value != "repman:first" {
		t.Fatalf("static %q %v", value, err)
	}
	if err := kv.RotateRole(context.Background(), client, "repman"); err != nil {
		t.Fatal(err)
	}
	if value, _, _ := kv.StaticCreds(context.Background(), client, "repman"); value != "repman:rotated-1" {
		t.Fatalf("after rotation %q", value)
	}
	if value, err := kv.Read(context.Background(), client, "database/static-creds/repman", "db-servers-credential"); err != nil || value != "repman:rotated-1" {
		t.Fatalf("seed read %q %v", value, err)
	}
	if failed, err := kv.WriteAll(context.Background(), []kvstore.StoreItem{{Entry: "e", Path: "p", Key: "k", Version: kvstore.Version{Value: "x"}}}, kvstore.Timeout(time.Second)); err != nil || failed != nil || len(v.Paths()) != 0 {
		t.Fatalf("engine took a write: %v %v %v", failed, err, v.Paths())
	}
}
