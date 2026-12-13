// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package server

import (
	"fmt"
	"os"
	"sort"
	"time"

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
// path or its modification time changes, never every tick.
type pluginKeyCheck struct {
	path        string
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
	if c.path == path && c.modTime.Equal(info.ModTime()) {
		return c.fingerprint
	}
	c.path, c.modTime, c.fingerprint = path, info.ModTime(), ""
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

	repman.pullPluginStateMu.Lock()
	kept := make([]string, 0, len(repman.pullPluginKept))
	for name := range repman.pullPluginKept {
		kept = append(kept, name)
	}
	sort.Strings(kept)
	for _, name := range kept {
		k := repman.pullPluginKept[name]
		repman.SetState("GWARN033@"+name, state.State{ErrType: "WARNING", ErrKey: "GWARN033",
			ErrDesc: fmt.Sprintf(config.GlobalError["GWARN033"], k.File, name, k.Reason), ErrFrom: "PLUGIN"})
	}
	repman.pullPluginStateMu.Unlock()
}
