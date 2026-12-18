// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"os"
	"path/filepath"
	"sync"
)

// Plugin refusals outside the log plugin reload (which keeps its own per cluster): a plugin of
// the pull not copied, a replication, archive or snapshot plugin not run, each because its
// signature check failed (unsigned, bad signature, signed for another plugin, another wire).
// The binaries are the process's (one shared plugin dir), so the refusals are too; every
// cluster shows them as WARN0206@<plugin> (CheckPluginRejectionStates) until the plugin passes.
// Bounded by the plugin names on disk (F4): an entry goes when its plugin passes, when its file
// is gone (a loader's refusal) or when the pull no longer holds it (the pull's). An archive or
// snapshot plugin is loaded once per process: its refusal stays until the restart that loads it
// again, which is what the state says.
const (
	PluginRefusalPull   = "pull"
	PluginRefusalLoader = "loader"
)

var pluginRefusals = struct {
	sync.Mutex
	bySource map[string]map[string]string
	// loaderPath is the file of each loader refusal, to drop it when the file is gone
	loaderPath map[string]string
}{bySource: map[string]map[string]string{}, loaderPath: map[string]string{}}

// SetPluginRefusals replaces the refusals of one source (the pull: every plugin it refused on
// its last pass, by name, with the reason).
func SetPluginRefusals(source string, refused map[string]string) {
	m := make(map[string]string, len(refused))
	for k, v := range refused {
		m[k] = v
	}
	pluginRefusals.Lock()
	pluginRefusals.bySource[source] = m
	pluginRefusals.Unlock()
}

// notePluginVerification records the outcome of a plugin's signature check: a refusal with its
// reason, or none.
func notePluginVerification(bin string, err error) {
	name := filepath.Base(bin)
	pluginRefusals.Lock()
	defer pluginRefusals.Unlock()
	m := pluginRefusals.bySource[PluginRefusalLoader]
	if m == nil {
		m = map[string]string{}
		pluginRefusals.bySource[PluginRefusalLoader] = m
	}
	if err != nil {
		m[name] = err.Error()
		pluginRefusals.loaderPath[name] = bin
	} else {
		delete(m, name)
		delete(pluginRefusals.loaderPath, name)
	}
}

// NotePluginVerification records the outcome of a check of a plugin the instance runs outside the
// clusters (Vigie's assistant plugin): a refusal (signature, wire) is WARN0206 on every cluster
// until the plugin passes, as for every family.
func NotePluginVerification(bin string, err error) {
	notePluginVerification(bin, err)
}

// pluginRefusalsCopy is every refusal by plugin name.
func pluginRefusalsCopy() map[string]string {
	out := map[string]string{}
	pluginRefusals.Lock()
	defer pluginRefusals.Unlock()
	for name, path := range pluginRefusals.loaderPath {
		if _, err := os.Stat(path); os.IsNotExist(err) {
			delete(pluginRefusals.bySource[PluginRefusalLoader], name)
			delete(pluginRefusals.loaderPath, name)
		}
	}
	for _, m := range pluginRefusals.bySource {
		for k, v := range m {
			out[k] = v
		}
	}
	return out
}
