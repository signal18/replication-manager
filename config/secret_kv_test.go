// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package config

import (
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/spf13/viper"
)

func secretKvTestConf() *Config {
	return &Config{
		DefaultFlagMap: map[string]interface{}{
			"vault-server-addr": "",
			"vault-mount":       "kv",
			"vault-mode":        VaultConfigStoreV2,
			"vault-auth":        ConstVaultAuthAppRole,
			"vault-role-id":     "",
			"vault-secret-id":   "",
		},
		ImmuableFlagMap: map[string]interface{}{},
		DynamicFlagMap:  map[string]interface{}{},
		VaultMount:      "kv",
		VaultMode:       VaultConfigStoreV2,
		VaultAuth:       ConstVaultAuthAppRole,
		SecretKey:       []byte("0123456789abcdef"),
	}
}

// #2227: no Vault, no entry
func TestSecretKvNoMigrationWithoutVault(t *testing.T) {
	conf := secretKvTestConf()
	conf.MigrateSecretKvs()
	if len(conf.SecretKvs) != 0 || conf.IsVaultUsed() {
		t.Fatalf("entries %+v", conf.SecretKvs)
	}
}

// #2227: a cluster using Vault gets vault-default from its vault-* keys, enabled, the secret
// encrypted; the flat Vault fields go back to their defaults: Vault is an entry now
func TestSecretKvMigrationFromVaultKeys(t *testing.T) {
	conf := secretKvTestConf()
	conf.VaultServerAddr = "https://vault.example:8200"
	conf.VaultMount = "secret"
	conf.VaultRoleId = "role-1"
	conf.VaultSecretId = "s3cr3t-id"
	conf.MigrateSecretKvs()

	if len(conf.SecretKvs) != 1 {
		t.Fatalf("entries %+v", conf.SecretKvs)
	}
	e := conf.SecretKvs[0]
	if e.Name != ConstSecretKvVaultDefault || e.Plugin != ConstSecretKvPluginVault || !e.Enabled {
		t.Fatalf("entry %+v", e)
	}
	if e.Settings["address"] != "https://vault.example:8200" || e.Settings["mount"] != "secret" || e.Settings["role-id"] != "role-1" {
		t.Fatalf("settings %+v", e.Settings)
	}
	if _, ok := e.Settings["mode"]; ok {
		t.Errorf("a default value is stored: %+v", e.Settings)
	}
	sid, _ := e.Settings["secret-id"].(string)
	if !strings.HasPrefix(sid, "hash_") || conf.SecretKvSetting(e, "secret-id") != "s3cr3t-id" {
		t.Fatalf("secret-id held %q", sid)
	}
	if conf.IsVaultUsed() || conf.VaultMount != "kv" || conf.VaultRoleId != "" || conf.VaultSecretId != "" {
		t.Fatalf("flat Vault fields kept: %q %q %q", conf.VaultServerAddr, conf.VaultMount, conf.VaultRoleId)
	}
	if !conf.SecretKvHoldsLegacyKey("vault-server-addr") || !conf.SecretKvHoldsLegacyKey("vault-secret-id") {
		t.Fatal("the save would keep the flat vault keys")
	}
	if a := conf.SecretKvActive(); len(a) != 1 || a[0].Name != ConstSecretKvVaultDefault {
		t.Fatalf("active %+v", a)
	}
	// a second load (the saved list) leaves it as it is
	conf.MigrateSecretKvs()
	if len(conf.SecretKvs) != 1 || conf.SecretKvs[0].Settings["address"] != "https://vault.example:8200" {
		t.Fatalf("second load %+v", conf.SecretKvs)
	}
}

// #2227: a database engine Vault is migrated too, its mode kept
func TestSecretKvMigrationDatabaseEngine(t *testing.T) {
	conf := secretKvTestConf()
	conf.VaultServerAddr = "https://vault.example:8200"
	conf.VaultMode = VaultDbEngine
	conf.MigrateSecretKvs()
	if len(conf.SecretKvs) != 1 || conf.SecretKvs[0].Settings["mode"] != VaultDbEngine {
		t.Fatalf("entries %+v", conf.SecretKvs)
	}
	if conf.IsVaultUsed() || conf.VaultMode != VaultConfigStoreV2 {
		t.Fatalf("flat fields %q %q", conf.VaultServerAddr, conf.VaultMode)
	}
}

// #2227: a vault-* key pinned in a config file wins over the saved entry
func TestSecretKvPinnedKeyWins(t *testing.T) {
	conf := secretKvTestConf()
	conf.SecretKvs = []SecretKvConfig{{Name: ConstSecretKvVaultDefault, Plugin: ConstSecretKvPluginVault, Enabled: true, Settings: map[string]interface{}{"address": "https://old:8200"}}}
	conf.ImmuableFlagMap["vault-server-addr"] = "https://new:8200"
	conf.VaultServerAddr = "https://new:8200"
	conf.MigrateSecretKvs()
	if conf.SecretKvs[0].Settings["address"] != "https://new:8200" || conf.IsVaultUsed() {
		t.Fatalf("entry %+v runtime %q", conf.SecretKvs[0].Settings, conf.VaultServerAddr)
	}
}

// #2227: a login injected after the load (the back-office) goes into vault-default
func TestSecretKvSyncInjectedLogin(t *testing.T) {
	conf := secretKvTestConf()
	conf.VaultServerAddr = "https://vault.example:8200"
	conf.MigrateSecretKvs()
	conf.VaultRoleId, conf.VaultSecretId = "role-2", "id-2"
	conf.SyncSecretKvFromConfig()
	e := conf.SecretKvs[0]
	if e.Settings["role-id"] != "role-2" || conf.SecretKvSetting(e, "secret-id") != "id-2" || conf.VaultRoleId != "" {
		t.Fatalf("entry %+v field %q", e.Settings, conf.VaultRoleId)
	}
}

// #2227: the saved list reads back the same, its secret encrypted, never in clear; the API
// never sends it
func TestSecretKvsTomlRoundTrip(t *testing.T) {
	conf := secretKvTestConf()
	conf.VaultServerAddr = "https://vault.example:8200"
	conf.VaultSecretId = "s3cr3t-id"
	conf.MigrateSecretKvs()
	conf.SecretKvs = append(conf.SecretKvs, SecretKvConfig{Name: "cloud18", Plugin: ConstSecretKvPluginVault, Enabled: false, Settings: map[string]interface{}{"address": "https://c18:8200", "auth": "jwt"}})

	out, err := conf.SecretKvsToml("saved-c1")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "s3cr3t-id") {
		t.Fatalf("secret in clear in\n%s", out)
	}
	v := viper.New()
	v.SetConfigType("toml")
	if err := v.ReadConfig(strings.NewReader("[saved-c1]\ntitle = \"c1\"\n" + out)); err != nil {
		t.Fatalf("%s\n%s", err, out)
	}
	var back Config
	if err := v.Sub("saved-c1").Unmarshal(&back); err != nil {
		t.Fatal(err)
	}
	back.SecretKey = conf.SecretKey
	if len(back.SecretKvs) != 2 {
		t.Fatalf("read back %+v from\n%s", back.SecretKvs, out)
	}
	e := back.SecretKvs[0]
	if e.Name != ConstSecretKvVaultDefault || !e.Enabled || e.Settings["address"] != "https://vault.example:8200" || back.SecretKvSetting(e, "secret-id") != "s3cr3t-id" {
		t.Fatalf("vault-default %+v", e)
	}
	if _, ok := e.Settings["name"]; ok {
		t.Fatalf("name kept as a setting: %+v", e.Settings)
	}
	if back.SecretKvs[1].Name != "cloud18" || back.SecretKvs[1].Enabled || back.SecretKvs[1].Settings["auth"] != "jwt" {
		t.Fatalf("cloud18 %+v", back.SecretKvs[1])
	}
	if a := back.SecretKvActive(); len(a) != 1 {
		t.Fatalf("active %+v", a)
	}
	js, _ := json.Marshal(back.SecretKvs[0])
	if strings.Contains(string(js), "hash_") || !strings.Contains(string(js), `"secretsSet":["secret-id"]`) {
		t.Fatalf("json %s", js)
	}
}

// #2227: without an encryption key the secret is left out of the saved entry, and the flat
// vault-secret-id is kept by the save as before (F9)
func TestSecretKvNoKeyNoClearSecret(t *testing.T) {
	conf := secretKvTestConf()
	conf.SecretKey = nil
	conf.VaultServerAddr = "https://vault.example:8200"
	conf.VaultSecretId = "s3cr3t-id"
	conf.MigrateSecretKvs()
	out, err := conf.SecretKvsToml("saved-c1")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "s3cr3t-id") || strings.Contains(out, "secret-id") {
		t.Fatalf("secret written without a key:\n%s", out)
	}
	if conf.SecretKvHoldsLegacyKey("vault-secret-id") {
		t.Fatal("the flat secret would be dropped with nowhere to go")
	}
}

// #2227: a peer's event sets one setting, enables an entry, removes it; the list holds Vault
// entries only; an entry's Vault login is instance-local
func TestSecretKvSetSettingFromEvent(t *testing.T) {
	conf := secretKvTestConf()
	for _, ev := range [][2]string{{"plugin", ConstSecretKvPluginVault}, {"address", "https://c18:8200"}, {"enabled", "true"}} {
		if err := conf.SetSecretKvSetting("cloud18", ev[0], ev[1], false); err != nil {
			t.Fatal(err)
		}
	}
	if a := conf.SecretKvActive(); len(a) != 1 || a[0].Settings["address"] != "https://c18:8200" {
		t.Fatalf("active %+v", a)
	}
	if err := conf.SetSecretKvSetting("cloud18", "nonsense", "1", false); err == nil {
		t.Fatal("unknown setting accepted")
	}
	if err := conf.SetSecretKvSetting("other", "plugin", "secret_kv-localstore", false); err == nil {
		t.Fatal("a non-Vault entry accepted")
	}
	if err := conf.SetSecretKvSetting("cloud18", "plugin", "", true); err != nil || len(conf.SecretKvActive()) != 0 {
		t.Fatalf("unset plugin: %v %+v", err, conf.SecretKvs)
	}
	if !IsSecretKvInstanceLocalKey("secret-kv.vault-default.secret-id") || IsSecretKvInstanceLocalKey("secret-kv.vault-default.address") {
		t.Fatal("instance-local keys")
	}
}

// #2227: the cluster's folder in a vault entry: <path-prefix>/<cluster>, or the cluster at the
// mount's root
func TestSecretKvFolder(t *testing.T) {
	conf := &Config{}
	e := SecretKvConfig{Name: "v", Plugin: ConstSecretKvPluginVault, Settings: map[string]interface{}{}}
	if f := conf.SecretKvFolder(e, "c1"); f != "c1" {
		t.Fatalf("folder %q", f)
	}
	e.Settings["path-prefix"] = "d/s"
	if f := conf.SecretKvFolder(e, "c1"); f != "d/s/c1" {
		t.Fatalf("folder %q", f)
	}
	if s := conf.ClusterSpace("c1"); s != "c1" {
		t.Fatalf("bucket space %q", s)
	}
}

// #2227: an entry added and changed from its manifest's settings: the secret encrypted and
// kept by an empty field, an unknown setting or another plugin refused, an address required
func TestPutSecretKv(t *testing.T) {
	conf := secretKvTestConf()
	on := true
	if _, err := conf.PutSecretKv(SecretKvSpec{Name: "own", Enabled: &on, Settings: map[string]interface{}{"address": "https://v:8200", "role-id": "r", "secret-id": "s1"}}, true); err != nil {
		t.Fatal(err)
	}
	if _, err := conf.PutSecretKv(SecretKvSpec{Name: "own", Settings: map[string]interface{}{"address": "https://v:8200"}}, true); err == nil {
		t.Fatal("added twice")
	}
	if _, err := conf.PutSecretKv(SecretKvSpec{Name: "own", Settings: map[string]interface{}{"secret-id": "", "path-prefix": "d/s"}}, false); err != nil {
		t.Fatal(err)
	}
	e := conf.SecretKvs[0]
	if !e.Enabled || e.Settings["path-prefix"] != "d/s" || conf.SecretKvSetting(e, "secret-id") != "s1" || !strings.HasPrefix(e.Settings["secret-id"].(string), "hash_") {
		t.Fatalf("entry %+v", e)
	}
	for _, bad := range []SecretKvSpec{
		{Name: "x", Settings: map[string]interface{}{"address": "https://v", "nonsense": 1}},
		{Name: "y", Plugin: "secret_kv-localstore", Settings: map[string]interface{}{"address": "https://v"}},
		{Name: "z", Settings: map[string]interface{}{"mount": "kv"}},
		{Name: "Bad Name", Settings: map[string]interface{}{"address": "https://v"}},
	} {
		if _, err := conf.PutSecretKv(bad, true); err == nil {
			t.Errorf("%+v accepted", bad)
		}
	}
	if err := conf.SetSecretKvEnabled("own", false); err != nil || conf.SecretKvs[0].Enabled {
		t.Fatal("not turned off")
	}
	if err := conf.DeleteSecretKv("own"); err != nil || len(conf.SecretKvs) != 0 {
		t.Fatal("not removed")
	}
}

// A store's error over several lines is kept whole on one line (Vault's code and errors follow its
// first line "Error making API request."), and bounded.
func TestSecretKvBehindReason(t *testing.T) {
	vault := "vault login: vault jwt login: Error making API request.\n\nURL: PUT https://vault.example/v1/auth/jwt/login\nCode: 400. Errors:\n\n* role \"x\" could not be found"
	got := SecretKvBehindReason(vault)
	if strings.Contains(got, "\n") || !strings.Contains(got, "Code: 400.") || !strings.HasSuffix(got, `role "x" could not be found`) {
		t.Fatalf("reason %q", got)
	}
	long := SecretKvBehindReason(strings.Repeat("é", 400))
	if len(long) > secretKvBehindReasonMax+len("…") || !strings.HasSuffix(long, "…") || !utf8.ValidString(long) {
		t.Fatalf("bounded reason: %d bytes, valid %v", len(long), utf8.ValidString(long))
	}
}

// The Cloud18 vault is the central place of a registered cluster's credentials: its entry is
// created on when the cluster has no other entry on, off next to the cluster's own vault, and
// once it exists a catalogue read again never changes its switch, whichever way the operator set it.
func TestEnsureMarketplaceVaultClusterDefaultOn(t *testing.T) {
	offer := MarketplaceVaultOffer{Name: "vault-fr", Address: "https://vault.example:8200"}

	alone := &Config{}
	changed, created, on, err := alone.EnsureMarketplaceVault(offer, "d/s/fr")
	if err != nil || !changed || !created || !on || len(alone.SecretKvs) != 1 || !alone.SecretKvs[0].Enabled {
		t.Fatalf("alone: changed %v created %v err %v entries %+v", changed, created, err, alone.SecretKvs)
	}
	// the operator switches it off: the next catalogue load leaves it off
	if err := alone.SetSecretKvEnabled("cloud18-vault-fr", false); err != nil {
		t.Fatal(err)
	}
	if changed, created, _, err := alone.EnsureMarketplaceVault(offer, "d/s/fr"); err != nil || changed || created || alone.SecretKvs[0].Enabled {
		t.Fatalf("switched off then read again: changed %v created %v err %v entry %+v", changed, created, err, alone.SecretKvs[0])
	}

	// next to the cluster's own vault that is on, the offer comes off
	own := &Config{SecretKvs: []SecretKvConfig{{Name: "own", Plugin: ConstSecretKvPluginVault, Enabled: true, Settings: map[string]interface{}{"address": "https://own:8200"}}}}
	if _, created, on, err := own.EnsureMarketplaceVault(offer, "d/s/fr"); err != nil || !created || on {
		t.Fatalf("next to an entry on: created %v on %v err %v", created, on, err)
	}
	if e, ok := own.SecretKvEntryAt(SecretKvLevelCluster, "cloud18-vault-fr"); !ok || e.Enabled {
		t.Fatalf("next to an entry on: %+v %v", e, ok)
	}
	// the operator switches it on: the next catalogue load leaves it on
	if err := own.SetSecretKvEnabled("cloud18-vault-fr", true); err != nil {
		t.Fatal(err)
	}
	if changed, _, _, _ := own.EnsureMarketplaceVault(offer, "d/s/fr"); changed {
		t.Fatal("read again changed the entry")
	}
	if e, _ := own.SecretKvEntryAt(SecretKvLevelCluster, "cloud18-vault-fr"); !e.Enabled {
		t.Fatalf("switched on then read again: %+v", e)
	}

	// an own entry that is off does not hold the offer back
	offOwn := &Config{SecretKvs: []SecretKvConfig{{Name: "own", Plugin: ConstSecretKvPluginVault, Enabled: false, Settings: map[string]interface{}{"address": "https://own:8200"}}}}
	if _, _, _, err := offOwn.EnsureMarketplaceVault(offer, "d/s/fr"); err != nil {
		t.Fatal(err)
	}
	if e, _ := offOwn.SecretKvEntryAt(SecretKvLevelCluster, "cloud18-vault-fr"); !e.Enabled {
		t.Fatalf("next to an entry off: %+v", e)
	}

	// two offers in one catalogue: the first comes on, the second off (the first one counts)
	two := &Config{}
	second := MarketplaceVaultOffer{Name: "vault-de", Address: "https://vault-de.example:8200"}
	for _, o := range []MarketplaceVaultOffer{offer, second} {
		_, created, on, err := two.EnsureMarketplaceVault(o, "d/s/fr")
		if err != nil || !created || on != (o.Name == offer.Name) {
			t.Fatalf("offer %s: created %v on %v err %v", o.Name, created, on, err)
		}
	}
	first, _ := two.SecretKvEntryAt(SecretKvLevelCluster, "cloud18-vault-fr")
	other, _ := two.SecretKvEntryAt(SecretKvLevelCluster, "cloud18-vault-de")
	if !first.Enabled || other.Enabled {
		t.Fatalf("two offers: first %v second %v", first.Enabled, other.Enabled)
	}
}

// The global settings' list of the instance's accounts: a name keeps its stored password, name:
// is passwordless, name:pass sets one, an account left out goes, admin always stays.
func TestMergeAPIUserList(t *testing.T) {
	stored := "admin:hash_abc,old@x.io:oldpw,gone@x.io:gp"
	got, err := MergeAPIUserList(stored, "admin, old@x.io ,new@x.io:,set@x.io:newpw")
	if err != nil {
		t.Fatal(err)
	}
	if got != "admin:hash_abc,old@x.io:oldpw,new@x.io:,set@x.io:newpw" {
		t.Errorf("merged %q", got)
	}
	if names := APIUserListNames(got); len(names) != 4 || names[2] != "new@x.io" {
		t.Errorf("names %v", names)
	}
	for _, bad := range []string{
		"old@x.io",           // admin removed
		"admin,unknown@x.io", // a new account without : (no stored password)
		"admin,admin",        // twice
		"admin,a@x.io:p,w",   // a comma in a password is a new entry "w", unknown
		"admin,bad name:",    // a blank in a name
	} {
		if _, err := MergeAPIUserList(stored, bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}
