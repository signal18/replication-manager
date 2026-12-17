// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"
)

// A cluster's credential stores (#2227, doc/implementation/config/CREDENTIAL_STORES.md "Store
// entries"): the built-in secret_kv-config store (the config, whose value is only the seed,
// and the versioned local file, monitoring-secret-versioning), and n secret_kv-vault entries,
// the same model as the archives (archive.go): a TOML array of tables, [[<cluster>.secret-kv]]
// in a config file, [[saved-<cluster>.secret-kv]] in the saved <cluster>.toml, each entry a
// name, its plugin, its settings (secrets encrypted, F9) and whether it is enabled. There is no
// primary: every enabled store is versioned and gets every version of every secret, at a path
// repman computes (<mount>/<space>/databases/<server>/<key>), never typed.
//
// The Vault settings of a cluster (vault-server-addr and the vault-* keys, database_engine
// mode included) are migrated at load into the entry vault-default, enabled, and the Vault*
// fields go back to their defaults: a cluster no longer declares Vault by a bare path in a
// credential (a path left in the config is read once as the seed, cluster_secret_kv.go).

// The secret_kv plugins. secret_kv-config is built in and always there: the config files and
// the versioned local file (secret_store.json) as one store, holding every secret and its
// versions; it is the base store, never an entry of the list. secret_kv-vault has n entries at
// both levels. secret_kv-opensvc and secret_kv-kubernetes are server entries only: the server
// secrets in the orchestrator's secret object, through a cluster's connection (at the cluster
// level the orchestrator's env secret is the reserved "orchestrator" entry, always on).
const (
	ConstSecretKvPluginConfig     = "secret_kv-config"     // built in: the config and the versioned local file
	ConstSecretKvPluginVault      = "secret_kv-vault"      // a Vault KV, one per entry
	ConstSecretKvPluginOpenSVC    = "secret_kv-opensvc"    // the OpenSVC secret system/sec/repman (server level)
	ConstSecretKvPluginKubernetes = "secret_kv-kubernetes" // a Kubernetes Secret repman-system (server level)
)

// The settings of a server secret_kv-opensvc or secret_kv-kubernetes entry.
const (
	// ConstSecretKvOrchestratorCluster: the cluster whose orchestrator connection (its agent,
	// its certificate, its Kubernetes client) carries the server secrets
	ConstSecretKvOrchestratorCluster = "cluster"
	// ConstSecretKvKubernetesNamespace: the namespace of the repman-system Secret
	ConstSecretKvKubernetesNamespace = "namespace"
)

// The objects the orchestrator server entries write, every instance its own keys in them:
// <instance name, "/" as "_">_<key>.
const (
	ConstSecretKvOpenSVCServerNamespace = "system"
	ConstSecretKvOpenSVCServerObject    = "repman"
	ConstSecretKvKubernetesServerSecret = "repman-system"
)

// ConstSecretKvVaultDefault is the entry the vault-* keys are migrated into.
const ConstSecretKvVaultDefault = "vault-default"

// SecretKvPluginManifest is the config a secret_kv plugin comes with: the typed settings of
// its entries (secrets included). The entry forms are drawn from it.
type SecretKvPluginManifest struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Tier        string         `json:"tier,omitempty"` // ConstArchiveTierEnterprise, "" for every plan
	Settings    PluginSettings `json:"settings"`
	// ServerOnly: an entry of the server's list only, never of a cluster's
	ServerOnly bool `json:"serverOnly,omitempty"`
}

// The settings of a secret_kv-vault entry.
const (
	ConstSecretKvVaultAddress = "address"
	ConstSecretKvVaultMount   = "mount"
	// ConstSecretKvVaultPathPrefix: the folder under the mount the cluster's folder goes in
	// (empty: the cluster at the mount's root)
	ConstSecretKvVaultPathPrefix = "path-prefix"
	ConstSecretKvVaultMode       = "mode" // config_store_v2 (KV v2), database_engine (Vault makes the passwords)
	ConstSecretKvVaultAuth       = "auth"
	ConstSecretKvVaultRoleID     = "role-id"
	ConstSecretKvVaultSecretID   = "secret-id"
)

// Vault auth methods an entry signs in with.
const (
	ConstVaultAuthAppRole = "approle"
	ConstVaultAuthJWT     = "jwt" // the instance's Cloud18 identity token (#2159)
)

var secretKvManifests = map[string]SecretKvPluginManifest{
	ConstSecretKvPluginConfig: {
		Name:        ConstSecretKvPluginConfig,
		Description: "Built in, always there: the config (the seed) and the versioned local file (monitoring-secret-versioning)",
		Settings:    PluginSettings{},
	},
	ConstSecretKvPluginVault: {
		Name:        ConstSecretKvPluginVault,
		Description: "A Vault: the user's own or the Cloud18 vault, KV v2 (every version of every secret) or its database engine (Vault makes the passwords)",
		Settings: PluginSettings{
			{Name: ConstSecretKvVaultAddress, Type: ConstArchiveSettingTypeString},
			{Name: ConstSecretKvVaultMount, Type: ConstArchiveSettingTypeString},
			{Name: ConstSecretKvVaultPathPrefix, Type: ConstArchiveSettingTypeString},
			{Name: ConstSecretKvVaultMode, Type: ConstArchiveSettingTypeEnum, Values: []string{VaultConfigStoreV2, VaultDbEngine}},
			{Name: ConstSecretKvVaultAuth, Type: ConstArchiveSettingTypeEnum, Values: []string{ConstVaultAuthAppRole, ConstVaultAuthJWT}},
			{Name: ConstSecretKvVaultRoleID, Type: ConstArchiveSettingTypeString},
			{Name: ConstSecretKvVaultSecretID, Type: ConstArchiveSettingTypeSecret},
		},
	},
	ConstSecretKvPluginOpenSVC: {
		Name:        ConstSecretKvPluginOpenSVC,
		Description: "The OpenSVC secret system/sec/repman, through the agent of a cluster on OpenSVC: keys <instance name>_<key>, readable by the OpenSVC cluster's administrators",
		ServerOnly:  true,
		Settings: PluginSettings{
			{Name: ConstSecretKvOrchestratorCluster, Type: ConstArchiveSettingTypeString},
		},
	},
	ConstSecretKvPluginKubernetes: {
		Name:        ConstSecretKvPluginKubernetes,
		Description: "The Kubernetes Secret repman-system in a namespace, through the client of a cluster on Kubernetes: keys <instance name>_<key>",
		ServerOnly:  true,
		Settings: PluginSettings{
			{Name: ConstSecretKvOrchestratorCluster, Type: ConstArchiveSettingTypeString},
			{Name: ConstSecretKvKubernetesNamespace, Type: ConstArchiveSettingTypeString},
		},
	},
}

// SecretKvPluginAllowedAt: an entry of plugin may be in level's list (secret_kv-config never is).
func SecretKvPluginAllowedAt(level SecretKvLevel, plugin string) bool {
	m, ok := secretKvManifests[plugin]
	if !ok || plugin == ConstSecretKvPluginConfig {
		return false
	}
	return level == SecretKvLevelServer || !m.ServerOnly
}

// IsOrchestratorSecretKvPlugin: plugin writes through a cluster's orchestrator connection.
func IsOrchestratorSecretKvPlugin(plugin string) bool {
	return plugin == ConstSecretKvPluginOpenSVC || plugin == ConstSecretKvPluginKubernetes
}

// SecretKvPlugin is the manifest of a secret_kv plugin.
func SecretKvPlugin(name string) (SecretKvPluginManifest, bool) {
	m, ok := secretKvManifests[name]
	return m, ok
}

// SecretKvPlugins lists the cluster level's secret_kv plugin manifests, by name.
func SecretKvPlugins() []SecretKvPluginManifest { return SecretKvPluginsAt(SecretKvLevelCluster) }

// SecretKvPluginsAt lists the manifests of the plugins level's list may hold, and the built-in
// one, by name.
func SecretKvPluginsAt(level SecretKvLevel) []SecretKvPluginManifest {
	out := make([]SecretKvPluginManifest, 0, len(secretKvManifests))
	for _, m := range secretKvManifests {
		if m.Name == ConstSecretKvPluginConfig || SecretKvPluginAllowedAt(level, m.Name) {
			out = append(out, m)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// secretKvVaultLegacyKeys are the flat keys a secret_kv-vault entry replaces, by setting.
// vault-token stays flat: it is a session token, not a setting.
var secretKvVaultLegacyKeys = map[string]string{
	ConstSecretKvVaultAddress:  "vault-server-addr",
	ConstSecretKvVaultMount:    "vault-mount",
	ConstSecretKvVaultMode:     "vault-mode",
	ConstSecretKvVaultAuth:     "vault-auth",
	ConstSecretKvVaultRoleID:   "vault-role-id",
	ConstSecretKvVaultSecretID: "vault-secret-id",
}

// IsSecretKvLegacyKey: key is one of the vault-* keys an entry replaces.
func IsSecretKvLegacyKey(key string) bool {
	for _, k := range secretKvVaultLegacyKeys {
		if k == key {
			return true
		}
	}
	return false
}

// IsSecretKvInstanceLocalKey: the event key ("secret-kv.<name>.<setting>") is an entry's Vault
// login (role-id, secret-id): each instance owns its own, as vault-role-id and vault-secret-id.
func IsSecretKvInstanceLocalKey(key string) bool {
	rest, ok := strings.CutPrefix(key, "secret-kv.")
	if !ok {
		return false
	}
	return strings.HasSuffix(rest, "."+ConstSecretKvVaultRoleID) || strings.HasSuffix(rest, "."+ConstSecretKvVaultSecretID)
}

// SecretKvConfig is one entry of the credential store list. Settings holds the settings and
// the secrets (encrypted) its plugin's manifest declares.
type SecretKvConfig struct {
	Name     string                 `mapstructure:"name" toml:"name" json:"name"`
	Plugin   string                 `mapstructure:"plugin" toml:"plugin" json:"plugin"`
	Enabled  bool                   `mapstructure:"enabled" toml:"enabled" json:"enabled"`
	Settings map[string]interface{} `mapstructure:",remain" toml:"-" json:"settings"`
	// Offer names the marketplace vault offer the entry comes from ("" for the user's own):
	// the back-office manages its settings, only its switch is the cluster's
	Offer string `mapstructure:"offer" toml:"offer" json:"-"`
	// OfferInfo is the offer as the catalogue describes it, for the API (never saved)
	OfferInfo *SecretKvOffer `mapstructure:"-" toml:"-" json:"offer"`
	// WrittenAs is the instance's name a server entry holds the server secrets under, set at
	// its first write: when the name changes (one of the cloud18-* name settings) the
	// secrets are moved from there (CREDENTIAL_STORES.md "The move"). Saved, so a
	// restart or the other monitor knows where they are.
	WrittenAs string `mapstructure:"written-as" toml:"written-as" json:"-"`
	// AliasWrittenAs is the host the orchestrator store last wrote the user list's documented
	// key under (<api host>_api-credentials): when api-public-url names another host, the old
	// key is left with a moved-to marker, never deleted (CREDENTIAL_STORES.md "Mandatory
	// copies"). Saved, so a restart knows which key the store kept.
	AliasWrittenAs string `mapstructure:"alias-written-as" toml:"alias-written-as" json:"-"`
}

// SecretKvOffer is the marketplace vault offer an entry comes from, as the API gives it.
type SecretKvOffer struct {
	Name    string `json:"name"`
	Title   string `json:"title,omitempty"`
	Partner string `json:"partner,omitempty"`
}

// isSecret: the entry's plugin declares name as a secret.
func (e SecretKvConfig) isSecret(name string) bool {
	m, ok := SecretKvPlugin(e.Plugin)
	return ok && m.Settings.HasSecret(name)
}

// MarshalJSON never sends a secret, not even encrypted: secretsSet names the ones held.
func (e SecretKvConfig) MarshalJSON() ([]byte, error) {
	settings, secrets := splitSecretSettings(e.Settings, e.isSecret)
	offer := e.OfferInfo
	if offer == nil && e.Offer != "" {
		offer = &SecretKvOffer{Name: e.Offer}
	}
	return json.Marshal(struct {
		Name       string                 `json:"name"`
		Plugin     string                 `json:"plugin"`
		Enabled    bool                   `json:"enabled"`
		Settings   map[string]interface{} `json:"settings"`
		SecretsSet []string               `json:"secretsSet"`
		Offer      *SecretKvOffer         `json:"offer"`
	}{e.Name, e.Plugin, e.Enabled, settings, secrets, offer})
}

// Setting is the entry's setting as a string: its value, else the default of the flat key it
// replaced, else "". A secret is returned as held (encrypted).
func (conf *Config) secretKvSetting(e *SecretKvConfig, name string) string {
	if v, ok := e.Settings[name]; ok && v != nil {
		return fmt.Sprintf("%v", v)
	}
	if key, ok := secretKvVaultLegacyKeys[name]; ok && e.Plugin == ConstSecretKvPluginVault {
		if def, ok := conf.DefaultFlagMap[key]; ok && def != nil {
			return fmt.Sprintf("%v", def)
		}
	}
	return ""
}

// SecretKvSetting is the entry's setting as SecretKvConfig.Setting reads it; a secret
// decrypted. For the store's own use, never for a log or the API.
func (conf *Config) SecretKvSetting(e SecretKvConfig, name string) string {
	v := conf.secretKvSetting(&e, name)
	if e.isSecret(name) {
		return conf.GetDecryptedPassword(name, v)
	}
	return v
}

// secretKvMu guards the lists: the save, the peer replay and the store writer read and write
// them.
var secretKvMu sync.Mutex

// SecretKvLevel is the level of a list of credential stores (CREDENTIAL_STORES.md "Two
// levels"): a cluster's entries ([[<cluster>.secret-kv]]) hold its secrets, the server's
// ([[default.server-secret-kv]]) the server secrets. The same code serves both.
type SecretKvLevel string

const (
	SecretKvLevelCluster SecretKvLevel = "cluster"
	SecretKvLevelServer  SecretKvLevel = "server"
)

// secretKvsAt is the list of level.
func (conf *Config) secretKvsAt(level SecretKvLevel) *[]SecretKvConfig {
	if level == SecretKvLevelServer {
		return &conf.ServerSecretKvs
	}
	return &conf.SecretKvs
}

// secretKvTable is the TOML table of level's entries.
func secretKvTable(level SecretKvLevel) string {
	if level == SecretKvLevelServer {
		return "server-secret-kv"
	}
	return "secret-kv"
}

func cloneSecretKvs(in []SecretKvConfig) []SecretKvConfig {
	if in == nil {
		return nil
	}
	out := make([]SecretKvConfig, len(in))
	for i, e := range in {
		out[i] = e
		out[i].Settings = cloneSettings(e.Settings)
	}
	return out
}

func (conf *Config) secretKvByName(name string) *SecretKvConfig {
	return conf.secretKvByNameAt(SecretKvLevelCluster, name)
}

func (conf *Config) secretKvByNameAt(level SecretKvLevel, name string) *SecretKvConfig {
	list := conf.secretKvsAt(level)
	for i := range *list {
		if (*list)[i].Name == name {
			return &(*list)[i]
		}
	}
	return nil
}

// cleanSecretKvSettings drops from the entries read what their plugin does not declare, and the
// entries of a plugin the level does not take (secret_kv-config is built in, never an entry;
// the orchestrator plugins are the server's).
func (conf *Config) cleanSecretKvSettings() { conf.cleanSecretKvSettingsAt(SecretKvLevelCluster) }

func (conf *Config) cleanSecretKvSettingsAt(level SecretKvLevel) {
	list := conf.secretKvsAt(level)
	kept := (*list)[:0]
	for _, e := range *list {
		if SecretKvPluginAllowedAt(level, e.Plugin) {
			kept = append(kept, e)
		}
	}
	*list = kept
	for i := range *list {
		e := &(*list)[i]
		if e.Settings == nil {
			e.Settings = map[string]interface{}{}
		}
		if level == SecretKvLevelCluster && ReservedSecretKvPrefix(conf.secretKvSetting(e, ConstSecretKvVaultPathPrefix)) {
			// read from a config file: kept, switched off, never written under a server folder
			e.Enabled = false
		}
		m, ok := SecretKvPlugin(e.Plugin)
		if !ok {
			continue
		}
		for k := range e.Settings {
			if _, declared := m.Settings.Setting(k); !declared {
				delete(e.Settings, k)
			}
		}
	}
}

// LoadServerSecretKvs resolves the server list once read: its own copy, the vault entries
// only, what their plugin does not declare dropped. No migration: the flat vault-* keys are a
// cluster's (MigrateSecretKvs).
func (conf *Config) LoadServerSecretKvs() {
	secretKvMu.Lock()
	defer secretKvMu.Unlock()
	conf.ServerSecretKvs = cloneSecretKvs(conf.ServerSecretKvs)
	conf.cleanSecretKvSettingsAt(SecretKvLevelServer)
}

// MigrateSecretKvs resolves the credential store list at cluster init: a cluster using Vault
// (vault-server-addr set, KV v2 or database engine) gets vault-default from its vault-* keys, enabled, unless the
// list has it; the vault-* keys a config file pins replace its settings (the file wins). Then
// the Vault* fields go back to their defaults: Vault is an entry, no longer the flat config.
func (conf *Config) MigrateSecretKvs() {
	secretKvMu.Lock()
	defer secretKvMu.Unlock()
	// a Config is copied by value: the list must not share entries with another copy
	conf.SecretKvs = cloneSecretKvs(conf.SecretKvs)
	conf.cleanSecretKvSettings()
	conf.captureVaultDefault()
}

// SyncSecretKvFromConfig moves into vault-default the Vault* fields a setter or inject.toml
// changed since the load (the back-office injects vault-role-id and vault-secret-id), as at
// load.
func (conf *Config) SyncSecretKvFromConfig() {
	secretKvMu.Lock()
	defer secretKvMu.Unlock()
	conf.captureVaultDefault()
}

// captureVaultDefault stores the non-default vault-* fields into vault-default (created
// enabled when missing, with an address), then resets the fields. Call it under secretKvMu.
func (conf *Config) captureVaultDefault() {
	e := conf.secretKvByName(ConstSecretKvVaultDefault)
	changed := false
	for _, key := range secretKvVaultLegacyKeys {
		if f, ok := configField(conf, key); ok && !conf.isDefaultValue(key, f) {
			changed = true
		}
	}
	if !changed {
		return
	}
	if e == nil {
		if conf.VaultServerAddr == "" {
			return // a login without a Vault: kept flat until the address comes
		}
		conf.SecretKvs = append(conf.SecretKvs, SecretKvConfig{Name: ConstSecretKvVaultDefault, Plugin: ConstSecretKvPluginVault, Enabled: true, Settings: map[string]interface{}{}})
		e = &conf.SecretKvs[len(conf.SecretKvs)-1]
	}
	for name, key := range secretKvVaultLegacyKeys {
		f, ok := configField(conf, key)
		if !ok || conf.isDefaultValue(key, f) {
			continue
		}
		v := fmt.Sprintf("%v", fieldValue(f))
		if e.isSecret(name) && conf.GetDecryptedPassword(name, v) == conf.GetDecryptedPassword(name, conf.secretKvSetting(e, name)) {
			continue // the same secret: keep its ciphertext, the save stays stable
		}
		conf.storeSecretKvValue(e, name, v)
	}
	conf.resetVaultFields()
}

// resetVaultFields puts the migrated Vault* fields back to their defaults: Vault is not used
// through the flat config any more (IsVaultUsed false).
func (conf *Config) resetVaultFields() {
	for _, key := range secretKvVaultLegacyKeys {
		f, ok := configField(conf, key)
		if !ok {
			continue
		}
		if def, ok := conf.DefaultFlagMap[key]; ok {
			setField(f, def)
		} else {
			f.Set(reflect.Zero(f.Type()))
		}
	}
}

// storeSecretKvValue stores a printed value into the entry, typed by its plugin's manifest; a
// secret encrypted (an already encrypted one kept as it is).
func (conf *Config) storeSecretKvValue(e *SecretKvConfig, name, value string) {
	if e.Settings == nil {
		e.Settings = map[string]interface{}{}
	}
	m, ok := SecretKvPlugin(e.Plugin)
	if !ok {
		e.Settings[name] = value
		return
	}
	st, ok := m.Settings.Setting(name)
	if !ok {
		return
	}
	if v, err := conf.typedSettingValue(st, value); err == nil {
		e.Settings[name] = v
	}
}

// SecretKvHoldsLegacyKey: vault-default carries the vault-* key, so the save leaves the flat
// key out. A secret it cannot hold encrypted (no encryption key) stays flat: the entry never
// writes it (F9).
func (conf *Config) SecretKvHoldsLegacyKey(key string) bool {
	secretKvMu.Lock()
	defer secretKvMu.Unlock()
	e := conf.secretKvByName(ConstSecretKvVaultDefault)
	if e == nil {
		return false
	}
	for name, k := range secretKvVaultLegacyKeys {
		if k != key {
			continue
		}
		if e.isSecret(name) {
			v, ok := e.Settings[name]
			return ok && strings.HasPrefix(fmt.Sprintf("%v", v), "hash_")
		}
		return true
	}
	return false
}

// SecretKvsToml renders the cluster list as [[<section>.secret-kv]] tables for the saved config.
func (conf *Config) SecretKvsToml(section string) (string, error) {
	return conf.SecretKvsTomlAt(SecretKvLevelCluster, section)
}

// SecretKvsTomlAt renders level's list as [[<section>.secret-kv]] (cluster) or
// [[<section>.server-secret-kv]] (server) tables. A secret not encrypted (no encryption key) is
// left out: it never reaches the config repository in clear (F9).
func (conf *Config) SecretKvsTomlAt(level SecretKvLevel, section string) (string, error) {
	secretKvMu.Lock()
	defer secretKvMu.Unlock()
	var b strings.Builder
	for _, e := range *conf.secretKvsAt(level) {
		head := map[string]interface{}{"name": e.Name, "plugin": e.Plugin, "enabled": e.Enabled}
		if e.Offer != "" {
			head["offer"] = e.Offer
		}
		if e.WrittenAs != "" {
			head["written-as"] = e.WrittenAs
		}
		if e.AliasWrittenAs != "" {
			head["alias-written-as"] = e.AliasWrittenAs
		}
		settings := make(map[string]interface{}, len(e.Settings))
		for k, v := range e.Settings {
			if e.isSecret(k) && !strings.HasPrefix(fmt.Sprintf("%v", v), "hash_") {
				continue
			}
			settings[k] = v
		}
		if err := writeEntryToml(&b, section, secretKvTable(level), head, settings); err != nil {
			return "", err
		}
	}
	return b.String(), nil
}

// SecretKvList is a copy of the cluster list.
func (conf *Config) SecretKvList() []SecretKvConfig { return conf.SecretKvListAt(SecretKvLevelCluster) }

// SecretKvListAt is a copy of level's list.
func (conf *Config) SecretKvListAt(level SecretKvLevel) []SecretKvConfig {
	secretKvMu.Lock()
	defer secretKvMu.Unlock()
	return cloneSecretKvs(*conf.secretKvsAt(level))
}

// SecretKvActive are the cluster list's enabled entries, in the list's order: each gets every
// version of every secret.
func (conf *Config) SecretKvActive() []SecretKvConfig {
	return conf.SecretKvActiveAt(SecretKvLevelCluster)
}

// SecretKvActiveAt are level's enabled entries, in the list's order.
func (conf *Config) SecretKvActiveAt(level SecretKvLevel) []SecretKvConfig {
	secretKvMu.Lock()
	defer secretKvMu.Unlock()
	var out []SecretKvConfig
	for _, e := range *conf.secretKvsAt(level) {
		if e.Enabled && SecretKvPluginAllowedAt(level, e.Plugin) {
			out = append(out, cloneSecretKvs([]SecretKvConfig{e})[0])
		}
	}
	return out
}

// SecretKvActiveEntry is the cluster list's entry name when it is enabled.
func (conf *Config) SecretKvActiveEntry(name string) (SecretKvConfig, bool) {
	return conf.SecretKvActiveEntryAt(SecretKvLevelCluster, name)
}

// SecretKvEntryAt is the entry name of level's list, on or off.
func (conf *Config) SecretKvEntryAt(level SecretKvLevel, name string) (SecretKvConfig, bool) {
	for _, e := range conf.SecretKvListAt(level) {
		if e.Name == name {
			return e, true
		}
	}
	return SecretKvConfig{}, false
}

// SecretKvActiveEntryAt is level's entry name when it is enabled.
func (conf *Config) SecretKvActiveEntryAt(level SecretKvLevel, name string) (SecretKvConfig, bool) {
	for _, e := range conf.SecretKvActiveAt(level) {
		if e.Name == name {
			return e, true
		}
	}
	return SecretKvConfig{}, false
}

// ServerSecretKvFolder is the instance's folder in a server entry, below its mount:
// <path-prefix>/system/repman/<instance name>, or system/repman/<instance name> with no prefix.
// The name is InstanceStoreName: never a URL.
func (conf *Config) ServerSecretKvFolder(e SecretKvConfig, instance string) string {
	if IsOrchestratorSecretKvPlugin(e.Plugin) {
		// a flat secret object: the folder is the keys' prefix
		return ServerOrchestratorKeyPrefix(instance)
	}
	folder := "system/repman/" + instance
	if prefix := strings.Trim(conf.secretKvSetting(&e, ConstSecretKvVaultPathPrefix), "/"); prefix != "" {
		return prefix + "/" + folder
	}
	return folder
}

// ServerOrchestratorKeyPrefix is the instance's keys' prefix in a flat orchestrator secret:
// each part's "_" doubled, the parts joined by a single "_". The name's parts hold letters,
// digits, '-', '_' and '.', which the OpenSVC and Kubernetes keys both take, and never start
// or end with '_' (ValidInstanceNamePart): a part's underscores then always come in even runs
// and a separator is a lone one, so two names never give the same prefix (a_b/c is a__b_c,
// a/b_c is a_b__c), as two Vault folders never coincide.
func ServerOrchestratorKeyPrefix(instance string) string {
	parts := strings.Split(instance, "/")
	for i, p := range parts {
		parts[i] = strings.ReplaceAll(p, "_", "__")
	}
	return strings.Join(parts, "_")
}

// ServerSecretKvLocation says where a server entry puts the instance's secrets, for the API
// and the GUI (no secret).
func (conf *Config) ServerSecretKvLocation(e SecretKvConfig, instance string) string {
	prefix := ServerOrchestratorKeyPrefix(instance)
	switch e.Plugin {
	case ConstSecretKvPluginOpenSVC:
		return ConstSecretKvOpenSVCServerNamespace + "/sec/" + ConstSecretKvOpenSVCServerObject + ", keys " + prefix + "_<key>"
	case ConstSecretKvPluginKubernetes:
		return conf.secretKvSetting(&e, ConstSecretKvKubernetesNamespace) + "/secret/" + ConstSecretKvKubernetesServerSecret + ", keys " + prefix + "_<key>"
	}
	return conf.ServerSecretKvFolder(e, instance)
}

// SecretKvFolder is the cluster's folder in a vault entry, below its mount:
// <path-prefix>/<cluster>, or <cluster> with no prefix. The client lays its own Vault out with
// the prefix; on Cloud18 the marketplace entry fills it with <domain>/<sub-domain>.
func (conf *Config) SecretKvFolder(e SecretKvConfig, cluster string) string {
	if prefix := strings.Trim(conf.secretKvSetting(&e, ConstSecretKvVaultPathPrefix), "/"); prefix != "" {
		return prefix + "/" + cluster
	}
	return cluster
}

// SetSecretKvSetting applies one entry setting by name (a peer's event
// "secret-kv.<name>.<setting>"), creating the entry when needed. unset removes the setting
// or, for "plugin", the entry. A secret is the peer's ciphertext: peers share the encryption
// key.
func (conf *Config) SetSecretKvSetting(entry, setting, value string, unset bool) error {
	secretKvMu.Lock()
	defer secretKvMu.Unlock()
	if err := validateEntryName("credential store", entry); err != nil {
		return err
	}
	e := conf.secretKvByName(entry)
	if e == nil {
		if unset {
			return nil
		}
		conf.SecretKvs = append(conf.SecretKvs, SecretKvConfig{Name: entry, Settings: map[string]interface{}{}})
		e = &conf.SecretKvs[len(conf.SecretKvs)-1]
	}
	if e.Settings == nil {
		e.Settings = map[string]interface{}{}
	}
	switch setting {
	case "name":
		return nil
	case "plugin":
		if unset {
			for i := range conf.SecretKvs {
				if conf.SecretKvs[i].Name == entry {
					conf.SecretKvs = append(conf.SecretKvs[:i], conf.SecretKvs[i+1:]...)
					break
				}
			}
		} else if value != ConstSecretKvPluginVault {
			return fmt.Errorf("credential store %s: plugin %q, the list holds %s entries only", entry, value, ConstSecretKvPluginVault)
		} else {
			e.Plugin = value
		}
	case "offer":
		if unset {
			e.Offer = ""
		} else {
			e.Offer = value
		}
	case "enabled":
		if unset {
			e.Enabled = false
		} else {
			b, err := strconv.ParseBool(value)
			if err != nil {
				return fmt.Errorf("enabled: %q is not a bool", value)
			}
			if b && ReservedSecretKvPrefix(conf.secretKvSetting(e, ConstSecretKvVaultPathPrefix)) {
				return fmt.Errorf("credential store %s: %w", entry, ErrSecretKvReservedPrefix)
			}
			e.Enabled = b
		}
	default:
		m, known := SecretKvPlugin(e.Plugin)
		st, declared := m.Settings.Setting(setting)
		switch {
		case unset:
			delete(e.Settings, setting)
		case known && !declared:
			return fmt.Errorf("plugin %s has no setting %s", e.Plugin, setting)
		case setting == ConstSecretKvVaultPathPrefix && ReservedSecretKvPrefix(value):
			return fmt.Errorf("credential store %s: %w", entry, ErrSecretKvReservedPrefix)
		case known && st.Type == ConstArchiveSettingTypeSecret:
			e.Settings[setting] = value
		case known:
			v, err := conf.typedSettingValue(st, value)
			if err != nil {
				return err
			}
			e.Settings[setting] = v
		default:
			e.Settings[setting] = value
		}
	}
	return nil
}

// SecretKvSpec is a vault entry to add or change, from the API or the GUI: Settings by the
// names of the plugin's manifest (a secret written only, never returned), Unset the names to
// clear, Enabled when given.
type SecretKvSpec struct {
	Name     string                 `json:"name"`
	Plugin   string                 `json:"plugin"`
	Enabled  *bool                  `json:"enabled,omitempty"`
	Settings map[string]interface{} `json:"settings"`
	Unset    []string               `json:"unset,omitempty"`
}

// PutSecretKv adds (create) or changes the entry spec gives, checked against its plugin's
// manifest; the list holds secret_kv-vault entries only. It returns the entry's name.
func (conf *Config) PutSecretKv(spec SecretKvSpec, create bool) (string, error) {
	return conf.PutSecretKvAt(SecretKvLevelCluster, spec, create)
}

// PutSecretKvAt is PutSecretKv on level's list.
func (conf *Config) PutSecretKvAt(level SecretKvLevel, spec SecretKvSpec, create bool) (string, error) {
	secretKvMu.Lock()
	defer secretKvMu.Unlock()
	cur := conf.secretKvByNameAt(level, spec.Name)
	switch {
	case create && cur != nil:
		return "", fmt.Errorf("credential store %s already exists", spec.Name)
	case !create && cur == nil:
		return "", fmt.Errorf("unknown credential store %s", spec.Name)
	}
	var e SecretKvConfig
	if cur != nil {
		if cur.Offer != "" {
			return "", fmt.Errorf("credential store %s: %w", spec.Name, ErrSecretKvOfferManaged)
		}
		e = cloneSecretKvs([]SecretKvConfig{*cur})[0]
	} else {
		if err := validateEntryName("credential store", spec.Name); err != nil {
			return "", err
		}
		if strings.HasPrefix(spec.Name, ConstSecretKvMarketplacePrefix) {
			return "", fmt.Errorf("credential store %s: the names %s* are the marketplace's offers", spec.Name, ConstSecretKvMarketplacePrefix)
		}
		e = SecretKvConfig{Name: spec.Name, Plugin: ConstSecretKvPluginVault, Settings: map[string]interface{}{}}
	}
	if spec.Plugin != "" {
		if !SecretKvPluginAllowedAt(level, spec.Plugin) {
			return "", fmt.Errorf("plugin %q: the %s list does not take it", spec.Plugin, level)
		}
		if cur != nil && spec.Plugin != e.Plugin {
			return "", fmt.Errorf("credential store %s: its plugin is %s, remove it and add another", spec.Name, e.Plugin)
		}
		e.Plugin = spec.Plugin
	}
	m, _ := SecretKvPlugin(e.Plugin)
	placeBefore := conf.secretKvPlace(&e)
	if err := conf.applyEntrySpec(e.Settings, m.Settings, e.Plugin, spec.Settings, spec.Unset); err != nil {
		return "", err
	}
	if conf.secretKvPlace(&e) != placeBefore && e.WrittenAs != "" {
		// another address, mount, prefix, cluster or namespace is another place: the secrets
		// are copied there with their history, as for a rename (server_secret_kv_move.go)
		e.WrittenAs = ConstSecretKvWrittenAsNewPlace
	}
	if spec.Enabled != nil {
		e.Enabled = *spec.Enabled
	}
	if err := conf.requiredSecretKvSettings(&e); err != nil {
		return "", err
	}
	if level == SecretKvLevelCluster && ReservedSecretKvPrefix(conf.secretKvSetting(&e, ConstSecretKvVaultPathPrefix)) {
		return "", fmt.Errorf("credential store %s: %w", e.Name, ErrSecretKvReservedPrefix)
	}
	if cur != nil {
		*cur = e
	} else {
		list := conf.secretKvsAt(level)
		*list = append(*list, e)
	}
	return e.Name, nil
}

// requiredSecretKvSettings: what an entry of its plugin cannot do without.
func (conf *Config) requiredSecretKvSettings(e *SecretKvConfig) error {
	var required []string
	switch e.Plugin {
	case ConstSecretKvPluginVault:
		required = []string{ConstSecretKvVaultAddress}
	case ConstSecretKvPluginOpenSVC:
		required = []string{ConstSecretKvOrchestratorCluster}
	case ConstSecretKvPluginKubernetes:
		required = []string{ConstSecretKvOrchestratorCluster, ConstSecretKvKubernetesNamespace}
	}
	for _, name := range required {
		if strings.TrimSpace(conf.secretKvSetting(e, name)) == "" {
			return fmt.Errorf("credential store %s: %s is required", e.Name, name)
		}
	}
	if e.Plugin == ConstSecretKvPluginKubernetes && !validKubernetesNamespace(conf.secretKvSetting(e, ConstSecretKvKubernetesNamespace)) {
		return fmt.Errorf("credential store %s: a namespace is 1 to 63 lower-case letters, digits or '-', starting and ending with a letter or digit", e.Name)
	}
	return nil
}

// validKubernetesNamespace: a DNS-1123 label, what Kubernetes takes as a namespace.
func validKubernetesNamespace(s string) bool {
	if s == "" || len(s) > 63 || s[0] == '-' || s[len(s)-1] == '-' {
		return false
	}
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-') {
			return false
		}
	}
	return true
}

// secretKvPlace is what says where an entry writes, its login aside.
// SecretKvPlace is where entry e writes: its address, mount, path-prefix, cluster and
// namespace. Two entries, or one entry before and after an edit, with the same place write
// the same folders.
func (conf *Config) SecretKvPlace(e SecretKvConfig) string { return conf.secretKvPlace(&e) }

func (conf *Config) secretKvPlace(e *SecretKvConfig) string {
	var b strings.Builder
	for _, name := range []string{ConstSecretKvVaultAddress, ConstSecretKvVaultMount, ConstSecretKvVaultPathPrefix,
		ConstSecretKvOrchestratorCluster, ConstSecretKvKubernetesNamespace} {
		b.WriteString(conf.secretKvSetting(e, name) + "\x00")
	}
	return b.String()
}

// SetSecretKvWrittenAsAt records the instance's name level's entry holds its secrets under
// ("" forgets it). False when the entry is gone or already says so.
func (conf *Config) SetSecretKvWrittenAsAt(level SecretKvLevel, name, as string) bool {
	secretKvMu.Lock()
	defer secretKvMu.Unlock()
	e := conf.secretKvByNameAt(level, name)
	if e == nil || e.WrittenAs == as {
		return false
	}
	e.WrittenAs = as
	return true
}

// SetSecretKvAliasWrittenAsAt records the host level's entry last wrote the user list's
// documented key under, and returns the one it replaces ("" the first time). changed is false
// when the entry is gone or already says so.
func (conf *Config) SetSecretKvAliasWrittenAsAt(level SecretKvLevel, name, host string) (old string, changed bool) {
	secretKvMu.Lock()
	defer secretKvMu.Unlock()
	e := conf.secretKvByNameAt(level, name)
	if e == nil || e.AliasWrittenAs == host {
		return "", false
	}
	old, e.AliasWrittenAs = e.AliasWrittenAs, host
	return old, true
}

// SetSecretKvWrittenAsIfAt sets the name level's entry holds its secrets under to as, only
// when it still says from and its place is still place (SecretKvPlace): a compare and set, an
// edit of the place meanwhile wins, even one that leaves written-as as it was. True when it
// changed it.
func (conf *Config) SetSecretKvWrittenAsIfAt(level SecretKvLevel, name, from, as, place string) bool {
	secretKvMu.Lock()
	defer secretKvMu.Unlock()
	e := conf.secretKvByNameAt(level, name)
	if e == nil || e.WrittenAs != from || from == as || conf.secretKvPlace(e) != place {
		return false
	}
	e.WrittenAs = as
	return true
}

// SetSecretKvEnabled turns an entry on or off. Off stops its versions; what it holds stays.
func (conf *Config) SetSecretKvEnabled(name string, enabled bool) error {
	return conf.SetSecretKvEnabledAt(SecretKvLevelCluster, name, enabled)
}

// SetSecretKvEnabledAt is SetSecretKvEnabled on level's list.
func (conf *Config) SetSecretKvEnabledAt(level SecretKvLevel, name string, enabled bool) error {
	secretKvMu.Lock()
	defer secretKvMu.Unlock()
	e := conf.secretKvByNameAt(level, name)
	if e == nil {
		return fmt.Errorf("unknown credential store %s", name)
	}
	if enabled && level == SecretKvLevelCluster && ReservedSecretKvPrefix(conf.secretKvSetting(e, ConstSecretKvVaultPathPrefix)) {
		return fmt.Errorf("credential store %s: %w", name, ErrSecretKvReservedPrefix)
	}
	e.Enabled = enabled
	return nil
}

// DeleteSecretKv takes the entry out of the list; repman never deletes what it holds.
func (conf *Config) DeleteSecretKv(name string) error {
	return conf.DeleteSecretKvAt(SecretKvLevelCluster, name)
}

// DeleteSecretKvAt is DeleteSecretKv on level's list.
func (conf *Config) DeleteSecretKvAt(level SecretKvLevel, name string) error {
	secretKvMu.Lock()
	defer secretKvMu.Unlock()
	list := conf.secretKvsAt(level)
	for i := range *list {
		if (*list)[i].Name == name {
			if (*list)[i].Offer != "" {
				return fmt.Errorf("credential store %s: %w", name, ErrSecretKvOfferManaged)
			}
			*list = append((*list)[:i], (*list)[i+1:]...)
			return nil
		}
	}
	return fmt.Errorf("unknown credential store %s", name)
}

// ErrSecretKvReservedPrefix refuses a cluster entry whose folder would be under the server's:
// system/ is the server level's (system/repman/<instance name>), a cluster never writes there.
var ErrSecretKvReservedPrefix = errors.New("a path-prefix holding a segment system, . or .. is refused at the cluster level: system/repman/<instance name> is the server level's, a cluster's secrets never go there")

// ReservedSecretKvPrefix: a cluster entry's path-prefix that could reach a server folder,
// <prefix>/system/repman/<instance name> whatever the server entry's own prefix: any segment
// system (in any case), or a segment . or .. or empty (a path that moves elsewhere than it says).
func ReservedSecretKvPrefix(prefix string) bool {
	prefix = strings.Trim(strings.TrimSpace(prefix), "/")
	if prefix == "" {
		return false
	}
	for _, seg := range strings.Split(prefix, "/") {
		if seg == "" || seg == "." || seg == ".." || strings.EqualFold(seg, "system") {
			return true
		}
	}
	return false
}

// ReservedPrefixSecretKvs are the cluster entries switched off because their path-prefix
// reaches a server folder (ReservedSecretKvPrefix): read from a config file, never written.
func (conf *Config) ReservedPrefixSecretKvs() []string {
	secretKvMu.Lock()
	defer secretKvMu.Unlock()
	var out []string
	for i := range conf.SecretKvs {
		if ReservedSecretKvPrefix(conf.secretKvSetting(&conf.SecretKvs[i], ConstSecretKvVaultPathPrefix)) {
			out = append(out, conf.SecretKvs[i].Name)
		}
	}
	return out
}

// ErrSecretKvOfferManaged refuses a change of an entry a marketplace offer gives: the
// back-office manages its settings, only its switch is the cluster's.
var ErrSecretKvOfferManaged = errors.New("it comes from a Cloud18 marketplace offer: the back-office manages its settings, only its switch can be changed")

// ConstSecretKvWrittenAsNewPlace is the written-as of a server entry whose place changed (an
// edit of its address, mount, prefix, cluster or namespace, or an offer that moved it): never
// an instance name, so the move copies every kept version there, with no moved-to marker
// (the old place is not known any more).
const ConstSecretKvWrittenAsNewPlace = "(new place)"

// ConstSecretKvMarketplacePrefix starts the name of the entry a marketplace vault offer gives
// a cluster: cloud18-<offer name>.
const ConstSecretKvMarketplacePrefix = "cloud18-"

// ConstSecretKvOrchestratorOffer is the Offer of a mandatory orchestrator store at the server level
// (cloud18-opensvc, cloud18-kubernetes), for an instance whose clusters run on that orchestrator:
// repman manages it, always on.
const ConstSecretKvOrchestratorOffer = "orchestrator"

// EnsureOrchestratorSecretKvAt gives level's list the managed entry name writing through
// plugin's orchestrator (secret_kv-opensvc, secret_kv-kubernetes) by clusterName's connection, in
// namespace for Kubernetes; on, whatever its switch was: the copy of the server secrets to the
// orchestrator the clusters run on is not a choice. An existing entry follows the cluster and
// namespace (a new place: the secrets are copied there with their history). True when it changed.
func (conf *Config) EnsureOrchestratorSecretKvAt(level SecretKvLevel, name, plugin, clusterName, namespace string) (bool, error) {
	if err := validateEntryName("credential store", name); err != nil {
		return false, err
	}
	if !IsOrchestratorSecretKvPlugin(plugin) {
		return false, fmt.Errorf("credential store %s: %s does not write through an orchestrator", name, plugin)
	}
	want := map[string]interface{}{ConstSecretKvOrchestratorCluster: clusterName}
	if plugin == ConstSecretKvPluginKubernetes {
		want[ConstSecretKvKubernetesNamespace] = namespace
	}
	secretKvMu.Lock()
	defer secretKvMu.Unlock()
	e := conf.secretKvByNameAt(level, name)
	if e == nil {
		list := conf.secretKvsAt(level)
		*list = append(*list, SecretKvConfig{Name: name, Plugin: plugin, Enabled: true, Settings: want, Offer: ConstSecretKvOrchestratorOffer})
		return true, nil
	}
	if e.Plugin != plugin {
		return false, fmt.Errorf("credential store %s is not a %s entry", name, plugin)
	}
	changed := false
	if e.Offer != ConstSecretKvOrchestratorOffer {
		e.Offer, changed = ConstSecretKvOrchestratorOffer, true
	}
	if !e.Enabled {
		e.Enabled, changed = true, true
	}
	if e.Settings == nil {
		e.Settings = map[string]interface{}{}
	}
	placeBefore := conf.secretKvPlace(e)
	for k, v := range want {
		if fmt.Sprintf("%v", e.Settings[k]) != fmt.Sprintf("%v", v) {
			e.Settings[k] = v
			changed = true
		}
	}
	if conf.secretKvPlace(e) != placeBefore && e.WrittenAs != "" {
		e.WrittenAs = ConstSecretKvWrittenAsNewPlace
	}
	return changed, nil
}

// EnsureMarketplaceVault gives the cluster the entry of a marketplace vault offer (#2227): the
// Cloud18 vault is the central place of a registered cluster's credentials, so a new entry is
// on when no other credential store of the cluster is on (any plugin, another offer's entry
// included), off next to one that is. Once the entry exists its switch is the operator's (the
// sponsor turns it off or on): a catalogue read again never changes it. created is true when
// this call added the entry, on its switch at that creation. See EnsureMarketplaceVaultAt.
func (conf *Config) EnsureMarketplaceVault(offer MarketplaceVaultOffer, pathPrefix string) (changed, created, on bool, err error) {
	return conf.ensureMarketplaceVaultAt(SecretKvLevelCluster, offer, pathPrefix, true)
}

// EnsureMarketplaceVaultAt gives level's list the entry of a marketplace vault offer, signed in
// with the instance's Cloud18 identity (jwt), at the offer's address, mount and path-prefix; an
// existing one follows the offer's address, mount, role and path-prefix, its switch untouched.
// A new entry is on when onIfAlone and no other entry of the list is on, else off. True when
// it changed.
func (conf *Config) EnsureMarketplaceVaultAt(level SecretKvLevel, offer MarketplaceVaultOffer, pathPrefix string, onIfAlone bool) (bool, error) {
	changed, _, _, err := conf.ensureMarketplaceVaultAt(level, offer, pathPrefix, onIfAlone)
	return changed, err
}

// ensureMarketplaceVaultAt is EnsureMarketplaceVaultAt, and whether it created the entry with
// which switch: both decided under secretKvMu, so the caller never looks the entry up apart.
func (conf *Config) ensureMarketplaceVaultAt(level SecretKvLevel, offer MarketplaceVaultOffer, pathPrefix string, onIfAlone bool) (changed, created, on bool, err error) {
	name := ConstSecretKvMarketplacePrefix + offer.Name
	if err := validateEntryName("credential store", name); err != nil {
		return false, false, false, err
	}
	if strings.TrimSpace(offer.Address) == "" {
		return false, false, false, fmt.Errorf("vault offer %s: no address", offer.Name)
	}
	// the prefix comes from the remote catalogue or the instance's URI: each folder of it is a
	// real one, never empty, "." or ".."
	for _, seg := range strings.Split(strings.Trim(pathPrefix, "/"), "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false, false, false, fmt.Errorf("vault offer %s: path-prefix %q holds an empty, \".\" or \"..\" folder", offer.Name, pathPrefix)
		}
	}
	mount := offer.Mount
	if mount == "" {
		mount = "kv"
	}
	want := map[string]interface{}{
		ConstSecretKvVaultAddress:    offer.Address,
		ConstSecretKvVaultMount:      mount,
		ConstSecretKvVaultAuth:       ConstVaultAuthJWT,
		ConstSecretKvVaultPathPrefix: pathPrefix,
	}
	if offer.Role != "" {
		want[ConstSecretKvVaultRoleID] = offer.Role
	}
	secretKvMu.Lock()
	defer secretKvMu.Unlock()
	e := conf.secretKvByNameAt(level, name)
	if e == nil {
		list := conf.secretKvsAt(level)
		on = onIfAlone
		for _, o := range *list {
			if o.Enabled {
				on = false
			}
		}
		*list = append(*list, SecretKvConfig{Name: name, Plugin: ConstSecretKvPluginVault, Enabled: on, Settings: want, Offer: offer.Name})
		return true, true, on, nil
	}
	if e.Plugin != ConstSecretKvPluginVault {
		return false, false, false, fmt.Errorf("credential store %s is not a vault entry", name)
	}
	if e.Offer != offer.Name {
		e.Offer, changed = offer.Name, true
	}
	placeBefore := conf.secretKvPlace(e)
	for k, v := range want {
		if fmt.Sprintf("%v", e.Settings[k]) != fmt.Sprintf("%v", v) {
			e.Settings[k] = v
			changed = true
		}
	}
	if conf.secretKvPlace(e) != placeBefore && e.WrittenAs != "" {
		// the offer moved the entry to another place (address, mount, prefix), as an edit does
		// (PutSecretKvAt): the secrets are copied there with their history
		e.WrittenAs = ConstSecretKvWrittenAsNewPlace
	}
	return changed, false, false, nil
}

// secretKvBehindReasonMax bounds a store's behind reason: it is kept per entry and shown in the
// states and the GUI.
const secretKvBehindReasonMax = 512

// SecretKvBehindReason is why a store is behind, on one line and whole: a store's error over
// several lines keeps every line (Vault's "Error making API request." is followed by the URL,
// the HTTP code and Vault's own errors, the only part that says why), joined by spaces and
// bounded to secretKvBehindReasonMax bytes. The reasons are the stores' errors, which name a
// path, never a value (F10).
func SecretKvBehindReason(why string) string {
	why = strings.Join(strings.Fields(why), " ")
	if len(why) <= secretKvBehindReasonMax {
		return why
	}
	cut := secretKvBehindReasonMax
	for cut > 0 && !utf8.RuneStart(why[cut]) {
		cut--
	}
	return why[:cut] + "…"
}

// InstanceStoreName is this instance's name in a shared credential store, the folder of its
// server secrets: <cloud18-domain>/<cloud18-sub-domain>/<cloud18-sub-domain-zone>, the instance's
// one name, registered with Cloud18 or not. Registering or unregistering does not change it, nor
// does Cloud18 being turned off by a failed GitLab login: only a change of one of the three
// settings does, and the server secrets then move (server_secret_kv_move.go).
// ok false while a part is empty or not a valid folder: the server secrets then stay in the
// local version store.
func (conf *Config) InstanceStoreName() (string, bool) {
	parts := []string{conf.Cloud18Domain, conf.Cloud18SubDomain, conf.Cloud18SubDomainZone}
	for _, p := range parts {
		if ValidInstanceNamePart(p) != nil {
			return "", false
		}
	}
	return strings.Join(parts, "/"), true
}

// Cloud18MarketplacePartnerPublic: this instance is a marketplace partner that takes clusters
// from Cloud18 users: registered with Cloud18, on the "partner" subscription plan, and with a
// public API address (api-public-url not empty, not the default, not a loopback, unspecified
// or private address). Only then does the server level get the Cloud18 vault offer; an on-prem
// instance never does.
func (conf *Config) Cloud18MarketplacePartnerPublic() bool {
	if !conf.Cloud18 || conf.Cloud18GitUser == "" || conf.Cloud18SubscriptionPlan != "partner" {
		return false
	}
	return PublicAPIURL(conf.APIPublicURL)
}

// PublicAPIURL: raw is an http(s) address others can reach: a host name other than localhost,
// or an IP that is not loopback, unspecified, link-local or private.
func PublicAPIURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") {
		return false
	}
	host := strings.ToLower(u.Hostname())
	if host == "" || host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return false
	}
	if ip := net.ParseIP(host); ip != nil {
		return !(ip.IsLoopback() || ip.IsUnspecified() || ip.IsPrivate() || ip.IsLinkLocalUnicast())
	}
	return true
}

// IsInstanceNameSetting: one of the three settings that make the instance's name
// (InstanceStoreName). A change moves every server secret, so it takes the server
// credentials grant on every cluster.
func IsInstanceNameSetting(key string) bool {
	return key == "cloud18-domain" || key == "cloud18-sub-domain" || key == "cloud18-sub-domain-zone"
}

// ValidInstanceNamePart: a part of the instance's name is one folder of a store path and one
// part of an OpenSVC key: 1 to 63 letters, digits, '-', '_' or '.', no '..'.
func ValidInstanceNamePart(s string) error {
	if s == "" || len(s) > 63 || strings.Contains(s, "..") || strings.HasPrefix(s, ".") || strings.HasSuffix(s, ".") ||
		strings.HasPrefix(s, "_") || strings.HasSuffix(s, "_") {
		return fmt.Errorf("an instance name part is 1 to 63 characters, no '..', not starting or ending with '.' or '_': %q", s)
	}
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' || r == '.') {
			return fmt.Errorf("an instance name part holds letters, digits, '-', '_' or '.' only: %q", s)
		}
	}
	return nil
}

// APIUserListWithPassword returns list (user:password,...) with user's password set to pass,
// every other entry as it is; false when user is not in it.
func APIUserListWithPassword(list, user, pass string) (string, bool) {
	entries := strings.Split(list, ",")
	found := false
	for i, e := range entries {
		u, _, _ := strings.Cut(strings.TrimSpace(e), ":")
		if u == user {
			entries[i] = user + ":" + pass
			found = true
		}
	}
	return strings.Join(entries, ","), found
}

// APIUserListHas: list (user:password,...) has an entry for user.
func APIUserListHas(list, user string) bool {
	for _, e := range strings.Split(list, ",") {
		if u, _, _ := strings.Cut(strings.TrimSpace(e), ":"); u == user {
			return true
		}
	}
	return false
}

// APIUserListPassword is user's password in list (user:password,...), its first entry, as the
// list holds it; false when user is not in it. Never logged (F10).
func APIUserListPassword(list, user string) (string, bool) {
	for _, e := range strings.Split(list, ",") {
		if u, p, _ := strings.Cut(strings.TrimSpace(e), ":"); u == user {
			return p, true
		}
	}
	return "", false
}

// APIUserListNames are the account names of list (user:password,...), in its order. No password.
func APIUserListNames(list string) []string {
	var names []string
	for _, e := range strings.Split(list, ",") {
		if u, _, _ := strings.Cut(strings.TrimSpace(e), ":"); u != "" {
			names = append(names, u)
		}
	}
	return names
}

// MergeAPIUserList builds the instance's list (api-credentials) the global settings write from
// the list the admin edited, where no password is ever shown: `name` keeps the password stored
// for name (an account of stored), `name:` is an account without a password (it signs in through
// Cloud18 only), `name:password` sets it. An account left out is removed. admin is always kept
// in the list: removing it would lock the instance's own administration out. Never logged (F10).
func MergeAPIUserList(stored, edited string) (string, error) {
	var out []string
	seen := map[string]bool{}
	for _, e := range strings.Split(edited, ",") {
		e = strings.TrimSpace(e)
		if e == "" {
			continue
		}
		name, pass, hasPass := strings.Cut(e, ":")
		name = strings.TrimSpace(name)
		if name == "" || strings.ContainsAny(name, " \t") {
			return "", fmt.Errorf("invalid account name %q", name)
		}
		if seen[name] {
			return "", fmt.Errorf("account %s is listed twice", name)
		}
		seen[name] = true
		if !hasPass {
			p, ok := APIUserListPassword(stored, name)
			if !ok {
				return "", fmt.Errorf("account %s is new: write %s: for an account without a password (Cloud18 sign-in), or %s:<password>", name, name, name)
			}
			pass = p
		} else if strings.ContainsAny(pass, ", \t\n") {
			return "", fmt.Errorf("the password of %s holds a comma or a blank", name)
		}
		out = append(out, name+":"+pass)
	}
	if !seen["admin"] {
		return "", errors.New("admin must stay in the instance's accounts")
	}
	return strings.Join(out, ","), nil
}

// DecryptedAPIUserList is the instance's list (api-credentials) with every password in clear.
// Never logged (F10).
func (conf *Config) DecryptedAPIUserList() string {
	entries := strings.Split(conf.GetDecryptedValue("api-credentials"), ",")
	for i, e := range entries {
		u, p, ok := strings.Cut(strings.TrimSpace(e), ":")
		if ok {
			entries[i] = u + ":" + conf.GetDecryptedPassword("api-credentials", p)
		}
	}
	return strings.Join(entries, ",")
}
