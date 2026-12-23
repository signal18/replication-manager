// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/signal18/replication-manager/plugins/replication/wire"
)

// The settings of the external replication plugins (REPLICATION_INTERFACE.md "Settings: per
// plugin"): a plugin's manifest declares them (PluginSetting, as the snapshot and archive
// plugins), the cluster stores each plugin's values in one [[repl-plugin]] entry of its TOML, a
// secret encrypted with the repman key (F9), and the plugin gets them in its environment, a
// secret decrypted only there (REPMAN_REPL_SECRET_<NAME>). Three levels, the most specific
// wins: the manifest's default, the cluster's value, the link's ([[repl-link]], not coded yet).
//
// The existing keys of the core (replication-plugin-*, force-slave-*, replication-*) are not
// settings of an entry: they stay what they are, read by repman as before, and are the cluster
// level of the settings they name (no key removed, renamed or rewritten, T16).

// ReplPluginEntry is the settings of one external replication plugin in a cluster.
type ReplPluginEntry struct {
	Plugin   string                 `mapstructure:"plugin" toml:"plugin" json:"plugin"`
	Settings map[string]interface{} `mapstructure:",remain" toml:"-" json:"settings"`
}

// replPluginEntryMu guards the entries: the save (config-sync goroutine) and the plugin runs
// read them.
var replPluginEntryMu sync.Mutex

// isEncrypted: a value held encrypted, the only form a secret is stored in (F9).
func isEncrypted(v interface{}) bool {
	s, ok := v.(string)
	return ok && strings.HasPrefix(s, "hash_")
}

// MarshalJSON never sends a secret, not even encrypted: secretsSet names the ones held.
func (e ReplPluginEntry) MarshalJSON() ([]byte, error) {
	settings, secrets := splitSecretSettings(e.Settings, func(k string) bool { return isEncrypted(e.Settings[k]) })
	return json.Marshal(struct {
		Plugin     string                 `json:"plugin"`
		Settings   map[string]interface{} `json:"settings"`
		SecretsSet []string               `json:"secretsSet"`
	}{e.Plugin, settings, secrets})
}

// ReplPluginEntryOf is a copy of the settings of the plugin known under any of names (its
// name and its aliases: an entry written under an alias keeps working); empty when none.
func (conf *Config) ReplPluginEntryOf(names ...string) ReplPluginEntry {
	replPluginEntryMu.Lock()
	defer replPluginEntryMu.Unlock()
	for _, n := range names {
		for _, e := range conf.ReplPluginEntries {
			if e.Plugin == n {
				return ReplPluginEntry{Plugin: e.Plugin, Settings: cloneSettings(e.Settings)}
			}
		}
	}
	first := ""
	if len(names) > 0 {
		first = names[0]
	}
	return ReplPluginEntry{Plugin: first, Settings: map[string]interface{}{}}
}

// ReplPluginEnv is the environment a replication plugin gets for the settings ss its manifest
// declares, by pluginSettingsEnv: the cluster's value, else the manifest's default. A secret
// held in clear (written by hand) never reaches it: a secret is stored encrypted (F9).
func (conf *Config) ReplPluginEnv(ss PluginSettings, names ...string) []string {
	values := conf.ReplPluginEntryOf(names...).Settings
	for k, v := range values {
		if ss.HasSecret(k) && !isEncrypted(v) {
			delete(values, k)
		}
	}
	return conf.pluginSettingsEnv(ss, values, wire.EnvReplSettingPrefix, wire.EnvReplSecretPrefix)
}

// ReplPluginEntriesToml renders the entries as [[<section>.repl-plugin]] tables for the saved
// config: the secrets as held, encrypted.
func (conf *Config) ReplPluginEntriesToml(section string) (string, error) {
	replPluginEntryMu.Lock()
	defer replPluginEntryMu.Unlock()
	entries := append([]ReplPluginEntry(nil), conf.ReplPluginEntries...)
	sort.SliceStable(entries, func(i, j int) bool { return entries[i].Plugin < entries[j].Plugin })
	var b strings.Builder
	for _, e := range entries {
		if len(e.Settings) == 0 {
			continue
		}
		if err := writeEntryToml(&b, section, "repl-plugin", map[string]interface{}{"plugin": e.Plugin}, e.Settings); err != nil {
			return "", err
		}
	}
	return b.String(), nil
}

// ErrReplSecretNoKey: no repman key to encrypt a secret with; it is never stored in clear.
var ErrReplSecretNoKey = errors.New("no replication-manager encryption key: a replication plugin secret is never stored in clear (F9)")

// PutReplPluginSettings applies settings (by name, typed by the manifest's ss; a secret
// encrypted, an empty one keeping the one held) and unset to the entry of plugin, a
// replication plugin whose manifest declares ss: the generic store of every replication
// plugin's settings (REPLICATION_INTERFACE.md "Settings: per plugin").
func (conf *Config) PutReplPluginSettings(plugin string, ss PluginSettings, settings map[string]interface{}, unset []string) error {
	if len(ss) == 0 {
		return fmt.Errorf("replication plugin %s declares no setting", plugin)
	}
	clean := make(map[string]interface{}, len(settings))
	for name, v := range settings {
		if v == nil {
			if ss.HasSecret(name) {
				continue
			}
			return fmt.Errorf("setting %s: null, use unset to remove it", name)
		}
		// the value goes into the plugin's environment: one line, no NUL
		if strings.ContainsAny(fmt.Sprintf("%v", v), "\x00\n\r") {
			return fmt.Errorf("setting %s: a NUL or a line break is not allowed", name)
		}
		if ss.HasSecret(name) && fmt.Sprintf("%v", v) != "" {
			if conf.SecretKey == nil {
				conf.LoadEncrytionKey()
			}
			if conf.SecretKey == nil {
				return ErrReplSecretNoKey
			}
		}
		clean[name] = v
	}
	for _, name := range unset {
		if _, ok := ss.Setting(name); !ok {
			return fmt.Errorf("plugin %s has no setting %s", plugin, name)
		}
	}
	replPluginEntryMu.Lock()
	defer replPluginEntryMu.Unlock()
	next := make([]ReplPluginEntry, 0, len(conf.ReplPluginEntries)+1)
	var cur map[string]interface{}
	for _, e := range conf.ReplPluginEntries {
		if e.Plugin == plugin {
			cur = cloneSettings(e.Settings)
			continue
		}
		next = append(next, e)
	}
	if cur == nil {
		cur = map[string]interface{}{}
	}
	if err := conf.applyEntrySpec(cur, ss, plugin, clean, unset); err != nil {
		return err
	}
	if len(cur) > 0 {
		next = append(next, ReplPluginEntry{Plugin: plugin, Settings: cur})
	}
	sort.Slice(next, func(i, j int) bool { return next[i].Plugin < next[j].Plugin })
	// a new slice: a Config copied by value never shares the entry being changed
	conf.ReplPluginEntries = next
	return nil
}

// ReplPluginBool is the boolean setting name of the plugin known under names: the cluster's
// value when it holds one, else def (the caller's: a compatibility key, or the manifest's default).
func (conf *Config) ReplPluginBool(name string, def bool, names ...string) bool {
	v, ok := conf.ReplPluginEntryOf(names...).Settings[name]
	if !ok || v == nil {
		return def
	}
	b, err := strconv.ParseBool(fmt.Sprintf("%v", v))
	if err != nil {
		return def
	}
	return b
}
