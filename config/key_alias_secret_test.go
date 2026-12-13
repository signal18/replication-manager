// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package config

import (
	"strings"
	"testing"
)

// legacySecretAliases are the legacy names (GetKeyAliasMap) of the secret keys, by legacy name.
func legacySecretAliases() map[string]string {
	secret := map[string]bool{}
	for _, k := range SecretKeys {
		secret[k] = true
	}
	out := map[string]string{}
	for alias, key := range GetKeyAliasMap() {
		if secret[key] {
			out[alias] = key
		}
	}
	return out
}

// The legacy names of the secrets, audited: each maps to its secret in one step. A new legacy
// name of a secret is covered by the same code (CanonicalKey), this list says which exist.
func TestLegacySecretAliasesAudited(t *testing.T) {
	want := map[string]string{
		"rpluser":        "replication-credential",
		"api-user":       "api-credentials",
		"api-credential": "api-credentials",
	}
	got := legacySecretAliases()
	for alias, key := range want {
		if got[alias] != key {
			t.Errorf("%s: legacy name of %q, want %q", alias, got[alias], key)
		}
	}
	for alias, key := range got {
		if _, ok := want[alias]; !ok {
			t.Errorf("%s, a legacy name of the secret %s, is not in this audit: add it", alias, key)
		}
	}
}

// Every legacy name resolves to its current name in one step: a chain would leave a legacy name
// in the config maps.
func TestCanonicalKeyOneStep(t *testing.T) {
	for alias, key := range GetKeyAliasMap() {
		if CanonicalKey(alias) != key || !IsAliasKey(alias) {
			t.Errorf("%s: CanonicalKey %q, want %q", alias, CanonicalKey(alias), key)
		}
		if IsAliasKey(key) {
			t.Errorf("%s -> %s: the current name is itself a legacy name", alias, key)
		}
		if CanonicalKey(strings.ToUpper(alias)) != key {
			t.Errorf("%s: case matters", alias)
		}
	}
	if CanonicalKey("replication-credential") != "replication-credential" || IsAliasKey("replication-credential") {
		t.Error("a current name is changed")
	}
}

// A legacy name of a secret in the immutable map: read through its current name, masked for the
// GUI, never in the immutable checksum.
func TestImmuableFlagLegacySecretName(t *testing.T) {
	for alias, key := range legacySecretAliases() {
		value := "legacy:MARKER" + alias
		conf := Config{ImmuableFlagMap: map[string]interface{}{key: value}}
		secrets := map[string]Secret{}
		for _, k := range SecretKeys {
			secrets[k] = Secret{}
		}
		conf.Secrets = NewSecrets(secrets)
		if v, ok := conf.GetImmuableFlag(alias); !ok || v != value {
			t.Errorf("%s: GetImmuableFlag through the legacy name = %v, %v", alias, v, ok)
		}
		// a map built before the fix: the legacy name next to the current one
		conf.ImmuableFlagMap[alias] = value
		for k, v := range conf.ImmuableFlagValues() {
			if strings.Contains(v, "MARKER") {
				t.Errorf("%s: %s shown in clear", alias, k)
			}
		}
		h, err := conf.GetImmutableChecksum()
		if err != nil {
			t.Fatal(err)
		}
		without := Config{ImmuableFlagMap: map[string]interface{}{key: value}, Secrets: conf.Secrets}
		h2, _ := without.GetImmutableChecksum()
		if string(h.Sum(nil)) != string(h2.Sum(nil)) {
			t.Errorf("%s: the legacy name is summed with the plain settings", alias)
		}
	}
}
