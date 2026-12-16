// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"errors"
	"strings"
	"sync"

	"github.com/signal18/replication-manager/config"
)

// The settings of the replication plugins, for the GUI and the API (REPLICATION_INTERFACE.md
// "Settings: per plugin"): every plugin's manifest declares its own (native ones in repman,
// a CDC plugin in its binary's manifest), the cluster holds its values in one [[repl-plugin]]
// entry per plugin; repman shows, stores and hands them to the plugin (its environment,
// REPMAN_REPL_SETTING_<NAME>, or read by repman itself for a native plugin) without knowing
// what they mean.

// ReplicationPluginSettingsInfo is a plugin that declares settings, with the cluster's values.
type ReplicationPluginSettingsInfo struct {
	Name     string                 `json:"name"`
	Label    string                 `json:"label,omitempty"`
	Type     string                 `json:"type"`
	Settings config.PluginSettings  `json:"settings"`
	Entry    config.ReplPluginEntry `json:"entry"`
}

// ReplicationPluginSettingsList is the plugins of the cluster that declare settings; Pinned: a
// config file sets the entries (repl-plugin), the API refuses a change.
type ReplicationPluginSettingsList struct {
	Pinned  bool                            `json:"pinned"`
	Plugins []ReplicationPluginSettingsInfo `json:"plugins"`
}

// ReplicationPluginSettingsSpec is a change of a plugin's settings: the values to set, the
// names to unset (back to the manifest's default).
type ReplicationPluginSettingsSpec struct {
	Settings map[string]interface{} `json:"settings"`
	Unset    []string               `json:"unset"`
}

// ErrReplPluginSettingsPinned is the refusal of a change a config file pins.
var ErrReplPluginSettingsPinned = errors.New("the replication plugin settings are set by a config file (repl-plugin): change them there")

// ReplicationPluginSettingsPinned: a config file sets the entries.
func (cluster *Cluster) ReplicationPluginSettingsPinned() bool {
	_, pinned := cluster.Conf.GetImmuableFlag("repl-plugin")
	return pinned
}

// ReplicationPluginSettings lists the replication plugins that declare settings, each with
// the values the cluster holds (a secret never: its name in the entry's secretsSet).
func (cluster *Cluster) ReplicationPluginSettings() ReplicationPluginSettingsList {
	out := ReplicationPluginSettingsList{Pinned: cluster.ReplicationPluginSettingsPinned(), Plugins: []ReplicationPluginSettingsInfo{}}
	for _, name := range builtinReplicationPlugins() {
		m := cluster.ReplicationPlugin(name).Manifest()
		if len(m.Settings) == 0 {
			continue
		}
		out.Plugins = append(out.Plugins, ReplicationPluginSettingsInfo{Name: m.Name, Label: m.Label, Type: m.Type,
			Settings: m.Settings, Entry: cluster.Conf.ReplPluginEntryOf(replPluginNames(m.Name)...)})
	}
	return out
}

// ReplicationPluginSettingHasSecret: spec sets or unsets a secret of plugin (the API asks one
// more grant: removing a secret is as much the admin's as setting it).
func (cluster *Cluster) ReplicationPluginSettingHasSecret(plugin string, spec ReplicationPluginSettingsSpec) bool {
	ss := cluster.ReplicationPlugin(plugin).Manifest().Settings
	for k := range spec.Settings {
		if ss.HasSecret(k) {
			return true
		}
	}
	for _, k := range spec.Unset {
		if ss.HasSecret(k) {
			return true
		}
	}
	return false
}

// SetReplicationPluginSettings stores a change of a replication plugin's settings, under the
// plugin's canonical name; the save writes it into the cluster's TOML and the plugin gets it at
// its next run. A setting repman reads itself takes effect now (the native PostgreSQL plugin's
// DDL capture: installed or dropped on the servers of the logical replication).
func (cluster *Cluster) SetReplicationPluginSettings(plugin string, spec ReplicationPluginSettingsSpec) error {
	if cluster.ReplicationPluginSettingsPinned() {
		return ErrReplPluginSettingsPinned
	}
	m := cluster.ReplicationPlugin(plugin).Manifest()
	if err := cluster.Conf.PutReplPluginSettings(m.Name, m.Settings, spec.Settings, spec.Unset); err != nil {
		return err
	}
	names := make([]string, 0, len(spec.Settings)+len(spec.Unset))
	for k := range spec.Settings {
		names = append(names, k)
	}
	names = append(names, spec.Unset...)
	// the names only: a value may be a secret (F10)
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Replication plugin %s settings changed: %s", m.Name, strings.Join(names, ", "))
	cluster.Save()
	if m.Name == ReplicationPluginPostgreSQLNative && cluster.isPostgresLogical() && specTouches(spec, ReplPluginSettingCaptureDDL) {
		// on the servers, out of the API request (a slow server never holds it), one run at a
		// time (two quick changes never install and drop in parallel: the last one reads the
		// setting in force): each install or drop logged with its statements and its error
		// (LogSQL); the next bootstrap, subscription or promotion runs it again in any case
		servers := cluster.GetServers()
		go func() {
			pgCaptureApplyMu.Lock()
			defer pgCaptureApplyMu.Unlock()
			for _, s := range servers {
				if s != nil && !s.IsDown() {
					cluster.postgresInstallDDLReplication(s)
				}
			}
		}()
	}
	return nil
}

// pgCaptureApplyMu: one application of the native DDL capture setting at a time.
var pgCaptureApplyMu sync.Mutex

// specTouches: spec sets or unsets name.
func specTouches(spec ReplicationPluginSettingsSpec, name string) bool {
	if _, ok := spec.Settings[name]; ok {
		return true
	}
	for _, n := range spec.Unset {
		if n == name {
			return true
		}
	}
	return false
}
