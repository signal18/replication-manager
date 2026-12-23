// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package server

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/signal18/replication-manager/cluster/logplugin"
	"github.com/signal18/replication-manager/cluster/pluginsig"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/state"
)

// pullPluginKeptFile is a pulled plugin file refused while the installed copy of the plugin
// verifies and runs (GWARN033): the pulled file and why it was refused.
type pullPluginKeptFile struct {
	File   string
	Reason string
}

// pluginKeyCheck caches the check of the plugin signing public key: read again only when its
// path, size or modification time changes, never every tick. Read and written by the tick only
// (ProducePluginKeyStates): no lock.
type pluginKeyCheck struct {
	path        string
	size        int64
	modTime     time.Time
	fingerprint string // empty: unreadable or the official key
}

// localPluginKeyFingerprint is the fingerprint of the public key at path when it is readable and
// not the official one, else "" (no key configured, unreadable: WARN0207 and the loaders say so).
func (repman *ReplicationManager) localPluginKeyFingerprint(path string) string {
	if path == "" {
		return ""
	}
	info, err := os.Stat(path)
	if err != nil {
		return ""
	}
	c := &repman.pluginKeyCheck
	if c.path == path && c.size == info.Size() && c.modTime.Equal(info.ModTime()) {
		return c.fingerprint
	}
	c.path, c.size, c.modTime, c.fingerprint = path, info.Size(), info.ModTime(), ""
	pub, err := pluginsig.ReadPublicKey(path)
	if err != nil || pluginsig.IsOfficialKey(pub) {
		return ""
	}
	c.fingerprint = pluginsig.KeyFingerprint(pub)
	return c.fingerprint
}

// ProducePluginKeyStates opens the instance-level plugin states on every tick:
//   - GWARN032 while the plugin signing public key is not the official Signal18 key (a source
//     build without the signer credentials ships its local key): every delivered plugin is refused;
//   - GWARN033@<plugin> per pulled plugin file refused while its installed copy verifies and runs
//     (syncPluginsFromPull): once for the instance, never a WARN0206 on every cluster.
func (repman *ReplicationManager) ProducePluginKeyStates() {
	if repman.Conf == nil {
		return
	}
	key := repman.Conf.PluginSigningPublicKey
	if fp := repman.localPluginKeyFingerprint(key); fp != "" {
		repman.SetState("GWARN032", state.State{ErrType: "WARNING", ErrKey: "GWARN032",
			ErrDesc: fmt.Sprintf(config.GlobalError["GWARN032"], key, fp, pluginsig.OfficialKeyFingerprint), ErrFrom: "PLUGIN"})
	}

	// a copy under the lock, the states set after it: the tick never calls out holding it
	repman.pullPluginStateMu.Lock()
	kept := maps.Clone(repman.pullPluginKept)
	unknownFamily := repman.pullPluginUnknownFamily // replaced whole by the pull, never mutated
	repman.pullPluginStateMu.Unlock()
	if len(unknownFamily) > 0 {
		repman.SetState("GINF009", state.State{ErrType: "INFO", ErrKey: "GINF009",
			ErrDesc: fmt.Sprintf(config.GlobalError["GINF009"], strings.Join(unknownFamily, ", ")), ErrFrom: "PLUGIN"})
	}
	for _, name := range slices.Sorted(maps.Keys(kept)) {
		k := kept[name]
		repman.SetState("GWARN033@"+name, state.State{ErrType: "WARNING", ErrKey: "GWARN033",
			ErrDesc: fmt.Sprintf(config.GlobalError["GWARN033"], k.File, name, k.Reason), ErrFrom: "PLUGIN"})
	}
}

// installedCopyCheck is the last signature check of an installed plugin copy, by path, size and
// modification time: a copy is verified again only when it changed.
type installedCopyCheck struct {
	stamp string // the copy, its legacy .sig and the public key: size and mtime of each
	valid bool
}

// fileStamp is a file's size and modification time, "-" when it is absent.
func fileStamp(path string) string {
	info, err := os.Stat(path)
	if err != nil {
		return "-"
	}
	return fmt.Sprintf("%d@%d", info.Size(), info.ModTime().UnixNano())
}

// installedPluginValid says whether a valid copy of the plugin is installed where its loader runs
// it: the shared plugin dir (<WorkingDir>/plugins, every family); for the replication, archive and
// snapshot families also the plugins built next to this binary (a source build,
// replPluginDirs/archivePluginDirs), which the log plugin loader (plugin-*) never reads. A copy is
// verified again when it, its legacy .sig or the public key changes. Called by syncPluginsFromPull
// only (one pull at a time): the cache needs no lock, and is bounded by the plugin names (F4).
func (repman *ReplicationManager) installedPluginValid(name, sharedDir, sigDir string) bool {
	dirs := []string{sharedDir}
	if exe, err := os.Executable(); err == nil && !strings.HasPrefix(name, "plugin-") {
		if real, err := filepath.EvalSymlinks(exe); err == nil {
			exe = real
		}
		dirs = append(dirs, filepath.Join(filepath.Dir(exe), "..", "plugins"))
	}
	if repman.installedCopyChecks == nil {
		repman.installedCopyChecks = map[string]installedCopyCheck{}
	}
	for _, dir := range dirs {
		path := filepath.Join(dir, name)
		info, err := os.Stat(path)
		if err != nil || !info.Mode().IsRegular() {
			delete(repman.installedCopyChecks, path)
			continue
		}
		key := repman.Conf.PluginSigningPublicKey
		stamp := fileStamp(path) + " " + fileStamp(filepath.Join(sigDir, name+".sig")) + " " + key + " " + fileStamp(key)
		c, ok := repman.installedCopyChecks[path]
		if !ok || c.stamp != stamp {
			c = installedCopyCheck{stamp: stamp, valid: logplugin.VerifyPluginSignature(path, sigDir, key) == nil}
			repman.installedCopyChecks[path] = c
		}
		if c.valid {
			return true
		}
	}
	return false
}
