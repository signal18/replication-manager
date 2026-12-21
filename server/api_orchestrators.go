// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strings"

	"github.com/codegangsta/negroni"
	"github.com/gorilla/mux"
	"github.com/signal18/replication-manager/config"
	"github.com/spf13/viper"
)

// The named orchestrators (doc/implementation/cluster/ORCHESTRATOR_INTERFACE.md section 3):
// [orchestrator.<name>] blocks, a server-scope setting. Those of a configuration file are
// read-only; those set through this API are written by the global save into default.toml,
// their secrets encrypted with the local key (F9), and are never returned (F10).

var (
	errOrchestratorImmutable = errors.New("set in a configuration file: change it there")
	errOrchestratorInUse     = errors.New("used by a cluster: point the cluster at another orchestrator first")
	errOrchestratorNotFound  = errors.New("no such orchestrator")
)

// OrchestratorKeyInfo is a key a block of a type may set, for the GUI form.
type OrchestratorKeyInfo struct {
	Key     string `json:"key"`
	Type    string `json:"type"` // secret, bool, int or string
	Secret  bool   `json:"secret"`
	Default string `json:"default"`
}

// OrchestratorBlockView is a block as the API shows it: the keys of its type by name, every
// secret masked (config.MaskSecretFields), the names of those set in SecretsSet.
type OrchestratorBlockView struct {
	Name       string            `json:"name"`
	Type       string            `json:"type"`
	Immutable  bool              `json:"immutable"`
	Keys       map[string]string `json:"keys"`
	SecretsSet []string          `json:"secretsSet"`
	Clusters   []string          `json:"clusters"`
	// TypeEntry: the type's own entry (named after the type), which every cluster of the type
	// inherits; never removed (#2657)
	TypeEntry bool `json:"typeEntry"`
	// LockedKeys are the keys of a type entry set in the configuration file, the command line or
	// the environment of the instance: they win and are not changed here (T16)
	LockedKeys []string `json:"lockedKeys"`
}

// OrchestratorListResult is the answer of GET /api/orchestrators.
type OrchestratorListResult struct {
	Orchestrators []OrchestratorBlockView          `json:"orchestrators"`
	Types         map[string][]OrchestratorKeyInfo `json:"types"`
}

// OrchestratorSpec is the body of POST /api/orchestrators/{name}: the type, the keys to set
// (an empty or masked secret keeps the one held) and the keys to put back to their default.
type OrchestratorSpec struct {
	Type  string            `json:"type"`
	Keys  map[string]string `json:"keys"`
	Unset []string          `json:"unset,omitempty"`
}

func (repman *ReplicationManager) apiOrchestratorsHandler(router *mux.Router) {
	router.Handle("/api/orchestrators", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxOrchestratorList)),
	)).Methods(http.MethodGet)
	router.Handle("/api/orchestrators/{orchestratorName}", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxOrchestratorGet)),
	)).Methods(http.MethodGet)
	router.Handle("/api/orchestrators/{orchestratorName}", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxOrchestratorPut)),
	)).Methods(http.MethodPost)
	router.Handle("/api/orchestrators/{orchestratorName}", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxOrchestratorDelete)),
	)).Methods(http.MethodDelete)
}

// orchestratorACL: the caller passes the ACL of the orchestrators URL (GrantGlobalSettings) on
// a cluster of the instance, as the global settings do.
func (repman *ReplicationManager) orchestratorACL(w http.ResponseWriter, r *http.Request) (string, bool) {
	for _, cl := range repman.clustersSnapshot() {
		if cl == nil {
			continue
		}
		valid, user := repman.IsValidClusterACL(r, cl)
		if !valid {
			http.Error(w, "No valid ACL", http.StatusForbidden)
			return "", false
		}
		return user, true
	}
	http.Error(w, "No cluster", http.StatusInternalServerError)
	return "", false
}

// orchestratorView is b redacted, with the clusters using it.
func (repman *ReplicationManager) orchestratorView(b *config.OrchestratorConfig) OrchestratorBlockView {
	r, set := config.RedactedOrchestratorBlock(b)
	if set == nil {
		set = []string{}
	}
	v := OrchestratorBlockView{Name: r.Name, Type: r.Type, Immutable: r.Immutable, Keys: r.Values(), SecretsSet: set, Clusters: []string{},
		TypeEntry: config.IsOrchestratorTypeEntry(b), LockedKeys: repman.orchestratorLockedKeys(b)}
	for _, cl := range repman.clustersSnapshot() {
		if cl != nil && cl.Conf.ProvOrchestratorName == b.Name {
			v.Clusters = append(v.Clusters, cl.Name)
		}
	}
	sort.Strings(v.Clusters)
	return v
}

// orchestratorList is the answer of the list: the blocks and every type's keys.
func (repman *ReplicationManager) orchestratorList() OrchestratorListResult {
	res := OrchestratorListResult{Orchestrators: []OrchestratorBlockView{}, Types: map[string][]OrchestratorKeyInfo{}}
	blocks := repman.Conf.OrchestratorBlocks()
	names := make([]string, 0, len(blocks))
	for name := range blocks {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		res.Orchestrators = append(res.Orchestrators, repman.orchestratorView(blocks[name]))
	}
	for _, t := range config.OrchestratorTypes() {
		keys := []OrchestratorKeyInfo{}
		for _, k := range config.OrchestratorBlockKeys(t) {
			keys = append(keys, OrchestratorKeyInfo{Key: k, Type: config.OrchestratorBlockKeyType(k), Secret: config.IsOrchestratorBlockSecret(k), Default: repman.orchestratorDefaults().OrchestratorBlockKeyDefault(k)})
		}
		res.Types[t] = keys
	}
	return res
}

// orchestratorLockedKeys are the keys of a type entry the instance's configuration file, command
// line or environment sets (T16): shown locked, refused by putOrchestrator. None for an extra
// instance (a block of a configuration file is immutable as a whole).
func (repman *ReplicationManager) orchestratorLockedKeys(b *config.OrchestratorConfig) []string {
	locked := []string{}
	if !config.IsOrchestratorTypeEntry(b) {
		return locked
	}
	for _, k := range config.OrchestratorBlockKeys(b.Type) {
		if _, ok := repman.Conf.GetImmuableFlag(k); ok && repman.Conf.InstanceOrchestratorKeyApplies(k, b.Type) {
			locked = append(locked, k)
		}
	}
	return locked
}

// errOrchestratorTypeEntryRemoved refuses removing a type's entry: every cluster of the type
// inherits it (#2657).
var errOrchestratorTypeEntryRemoved = errors.New("a type's own entry is never removed: every cluster of the type inherits it")

// orchestratorBlockName is a block's name as stored: trimmed, lower case (the blocks of a
// configuration file are read so, ReadOrchestratorBlocks). Every handler looks a block up by it.
func orchestratorBlockName(name string) string {
	return strings.ToLower(strings.TrimSpace(name))
}

// putOrchestrator creates or changes the block name from spec. A block of a configuration
// file is refused. The new set replaces the old one (copy on write) on the instance and on
// every cluster.
func (repman *ReplicationManager) putOrchestrator(name string, spec OrchestratorSpec) (*config.OrchestratorConfig, error) {
	repman.orchestratorBlocksMu.Lock()
	defer repman.orchestratorBlocksMu.Unlock()
	current := repman.Conf.OrchestratorBlocks()
	name = orchestratorBlockName(name)
	old, exists := current[name]
	if exists && old.Immutable {
		return nil, fmt.Errorf("orchestrator %s: %w", name, errOrchestratorImmutable)
	}
	var b *config.OrchestratorConfig
	switch {
	case exists && (spec.Type == "" || spec.Type == old.Type):
		b = old.Clone()
	case exists:
		// a type changed: the new type's keys at their default, those both types carry kept
		b = repman.orchestratorDefaults().NewOrchestratorConfig(name, spec.Type)
		oldKeys := map[string]bool{}
		for _, k := range config.OrchestratorBlockKeys(old.Type) {
			oldKeys[k] = true
		}
		for _, k := range config.OrchestratorBlockKeys(spec.Type) {
			if oldKeys[k] {
				b.Set(k, old.Get(k))
			}
		}
	default:
		b = repman.orchestratorDefaults().NewOrchestratorConfig(name, spec.Type)
	}
	if err := config.ValidateOrchestratorIdentity(b); err != nil {
		return nil, err
	}
	// a type entry's key locked by the instance's configuration file (T16): never changed here
	// (the same value is accepted: the migration builds the entry from the instance's values)
	for _, k := range repman.orchestratorLockedKeys(b) {
		v, set := spec.Keys[k]
		if set && v == repman.Conf.OrchestratorKeyText(k) {
			set = false
		}
		if set || slices.Contains(spec.Unset, k) {
			return nil, fmt.Errorf("orchestrator %s: %s is set in the configuration file, the command line or the environment: %w", name, k, errOrchestratorImmutable)
		}
	}
	typeKeys := map[string]bool{}
	for _, k := range config.OrchestratorBlockKeys(b.Type) {
		typeKeys[k] = true
	}
	for _, k := range spec.Unset {
		// back to its default, a secret cleared; a legacy key (the SSH identity a block written
		// before holds) may be cleared, never set (orchestratorSpecRefusal)
		if !typeKeys[k] && !config.IsOrchestratorLegacyKey(k) {
			return nil, fmt.Errorf("orchestrator %s: key %s is not a setting of type %s", name, k, b.Type)
		}
		if err := b.Set(k, repman.orchestratorDefaults().OrchestratorBlockKeyDefault(k)); err != nil {
			return nil, err
		}
	}
	if err := config.ApplyOrchestratorSettings(b, spec.Keys); err != nil {
		return nil, err
	}
	if err := config.ValidateOrchestratorBlock(b); err != nil {
		return nil, err
	}
	if err := repman.Conf.EncryptOrchestratorBlockSecrets(b); err != nil {
		// no key: refused, never held to be written in clear (F9)
		return nil, err
	}
	next := make(map[string]*config.OrchestratorConfig, len(current)+1)
	for k, v := range current {
		next[k] = v
	}
	next[name] = b
	repman.setOrchestratorBlocks(next)
	return b, nil
}

// deleteOrchestrator removes the block name: refused for a block of a configuration file and
// for a block a cluster uses.
func (repman *ReplicationManager) deleteOrchestrator(name string) error {
	name = orchestratorBlockName(name)
	repman.orchestratorBlocksMu.Lock()
	defer repman.orchestratorBlocksMu.Unlock()
	current := repman.Conf.OrchestratorBlocks()
	b, ok := current[name]
	if !ok {
		return fmt.Errorf("orchestrator %s: %w", name, errOrchestratorNotFound)
	}
	if b.Immutable {
		return fmt.Errorf("orchestrator %s: %w", name, errOrchestratorImmutable)
	}
	if config.IsOrchestratorTypeEntry(b) {
		return fmt.Errorf("orchestrator %s: %w", name, errOrchestratorTypeEntryRemoved)
	}
	if repman.isDefaultOrchestratorBlock(name) {
		return fmt.Errorf("orchestrator %s: %w", name, errDefaultOrchestratorRemoved)
	}
	for _, cl := range repman.clustersSnapshot() {
		if cl != nil && cl.Conf.ProvOrchestratorName == name {
			return fmt.Errorf("orchestrator %s: %w (%s)", name, errOrchestratorInUse, cl.Name)
		}
	}
	next := make(map[string]*config.OrchestratorConfig, len(current))
	for k, v := range current {
		if k != name {
			next[k] = v
		}
	}
	repman.setOrchestratorBlocks(next)
	return nil
}

// setOrchestratorBlocks installs a new set of blocks on the instance and on every cluster,
// and asks the global save (T25: the save callback writes default.toml).
func (repman *ReplicationManager) setOrchestratorBlocks(next map[string]*config.OrchestratorConfig) {
	repman.Conf.SetOrchestratorBlocks(next)
	repman.Lock()
	repman.ServiceOrchestrators = repman.Conf.GetOrchestratorsProv()
	repman.DefaultOrchestrator = repman.defaultOrchestrator()
	repman.Unlock()
	for _, cl := range repman.clustersSnapshot() {
		if cl == nil {
			continue
		}
		if err := cl.SetOrchestratorBlocks(next); err != nil {
			cl.LogModulePrintf(cl.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "%s", err)
		}
		cl.Save()
	}
	repman.Save()
}

// handlerMuxOrchestratorList lists the orchestrators.
// @Summary List the named orchestrators
// @Description The [orchestrator.<name>] blocks of the instance (ORCHESTRATOR_INTERFACE.md section 3): each one's type, its keys (secrets never returned, their names listed in secretsSet), whether a configuration file sets it (immutable) and the clusters using it; and, per type, the keys a block may set.
// @Tags GlobalSetting
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Success 200 {object} OrchestratorListResult
// @Failure 403 {string} string "No valid ACL"
// @Router /api/orchestrators [get]
func (repman *ReplicationManager) handlerMuxOrchestratorList(w http.ResponseWriter, r *http.Request) {
	if _, ok := repman.orchestratorACL(w, r); !ok {
		return
	}
	writeArchiveJSON(w, repman.orchestratorList())
}

// handlerMuxOrchestratorGet shows one orchestrator.
// @Summary Show a named orchestrator
// @Description One [orchestrator.<name>] block: its type, its keys (secrets never returned, their names listed in secretsSet), whether a configuration file sets it and the clusters using it.
// @Tags GlobalSetting
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param orchestratorName path string true "Orchestrator name"
// @Success 200 {object} OrchestratorBlockView
// @Failure 403 {string} string "No valid ACL"
// @Failure 404 {string} string "No such orchestrator"
// @Router /api/orchestrators/{orchestratorName} [get]
func (repman *ReplicationManager) handlerMuxOrchestratorGet(w http.ResponseWriter, r *http.Request) {
	if _, ok := repman.orchestratorACL(w, r); !ok {
		return
	}
	b, ok := repman.Conf.OrchestratorBlocks()[orchestratorBlockName(mux.Vars(r)["orchestratorName"])]
	if !ok {
		http.Error(w, errOrchestratorNotFound.Error(), http.StatusNotFound)
		return
	}
	writeArchiveJSON(w, repman.orchestratorView(b))
}

// handlerMuxOrchestratorPut creates or changes an orchestrator.
// @Summary Create or change a named orchestrator
// @Description Creates the [orchestrator.<name>] block, or changes it: type, keys to set (the keys of the flat configuration of that type, under the same names; an empty secret keeps the one held), keys to clear. A block holds the infrastructure (access, templates and image, network and DNS, SSH port and scripts, host upgrade); the SSH identity (onpremise-ssh, onpremise-ssh-private-key, onpremise-ssh-credential) is the cluster's and is refused here (it may be cleared). The name is lowercase letters, digits, - and _, never a type. A block of a configuration file is refused. The clusters using it take the change at once; the block is saved in the instance's default.toml, its secrets encrypted with the local key. Only the local admin account changes it.
// @Tags GlobalSetting
// @Accept json
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param orchestratorName path string true "Orchestrator name"
// @Param body body OrchestratorSpec true "type, keys, unset"
// @Success 200 {object} OrchestratorBlockView
// @Failure 400 {string} string "Invalid orchestrator"
// @Failure 403 {string} string "No valid ACL, or not the local admin account"
// @Failure 409 {string} string "Set in a configuration file"
// @Failure 500 {string} string "No encryption key: a secret is never stored in clear"
// @Router /api/orchestrators/{orchestratorName} [post]
func (repman *ReplicationManager) handlerMuxOrchestratorPut(w http.ResponseWriter, r *http.Request) {
	// the instance administrator only (#2657), checked first: no other account, whatever its
	// grants, reaches a block's change
	name := orchestratorBlockName(mux.Vars(r)["orchestratorName"])
	if !repman.isGlobalSettingsAdmin(w, r, "orchestrator."+name) {
		return
	}
	user, ok := repman.orchestratorACL(w, r)
	if !ok {
		return
	}
	var spec OrchestratorSpec
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&spec); err != nil {
		http.Error(w, "Decode error: "+err.Error(), http.StatusBadRequest)
		return
	}
	if err := orchestratorSpecRefusal(spec); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	b, err := repman.putOrchestrator(name, spec)
	if err != nil {
		code := http.StatusBadRequest
		switch {
		case errors.Is(err, errOrchestratorImmutable):
			code = http.StatusConflict
		case errors.Is(err, config.ErrOrchestratorSecretNoKey):
			code = http.StatusInternalServerError
		}
		http.Error(w, err.Error(), code)
		return
	}
	repman.logSecurityEvent("orchestrator_changed", user, r.RemoteAddr, fmt.Sprintf("Orchestrator %s (%s) changed by %s", b.Name, b.Type, user))
	writeArchiveJSON(w, repman.orchestratorView(b))
}

// orchestratorSpecRefusal refuses, from the API, a value for a key a block no longer carries:
// the SSH identity is the cluster's (#2657), set on the cluster. A block written before that
// holds one is still read (the replay of the config event log goes through putOrchestrator, not
// here), and the key may be cleared (unset).
func orchestratorSpecRefusal(spec OrchestratorSpec) error {
	for k := range spec.Keys {
		if config.IsOrchestratorLegacyKey(k) {
			return fmt.Errorf("%s is the cluster's (its SSH identity), not an orchestrator's: set it on the cluster", k)
		}
	}
	return nil
}

// handlerMuxOrchestratorDelete removes an orchestrator.
// @Summary Remove a named orchestrator
// @Description Removes the [orchestrator.<name>] block. Refused for a block of a configuration file and for a block a cluster uses. Only the local admin account removes it.
// @Tags GlobalSetting
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param orchestratorName path string true "Orchestrator name"
// @Success 200 {object} map[string]string "name"
// @Failure 403 {string} string "No valid ACL, or not the local admin account"
// @Failure 404 {string} string "No such orchestrator"
// @Failure 409 {string} string "Set in a configuration file, or used by a cluster"
// @Router /api/orchestrators/{orchestratorName} [delete]
func (repman *ReplicationManager) handlerMuxOrchestratorDelete(w http.ResponseWriter, r *http.Request) {
	// the instance administrator only (#2657), checked first: no other account, whatever its
	// grants, reaches a block's change
	name := orchestratorBlockName(mux.Vars(r)["orchestratorName"])
	if !repman.isGlobalSettingsAdmin(w, r, "orchestrator."+name) {
		return
	}
	user, ok := repman.orchestratorACL(w, r)
	if !ok {
		return
	}
	if err := repman.deleteOrchestrator(name); err != nil {
		code := http.StatusConflict
		if errors.Is(err, errOrchestratorNotFound) {
			code = http.StatusNotFound
		}
		http.Error(w, err.Error(), code)
		return
	}
	repman.logSecurityEvent("orchestrator_removed", user, r.RemoteAddr, fmt.Sprintf("Orchestrator %s removed by %s", name, user))
	writeArchiveJSON(w, map[string]string{"name": name})
}

// orchestratorDefaults is a config holding only the flags' defaults: a new block's keys start
// there (repman.Conf does not carry DefaultFlagMap).
func (repman *ReplicationManager) orchestratorDefaults() *config.Config {
	return &config.Config{DefaultFlagMap: repman.DefaultFlagMap}
}

// loadOrchestratorBlocks reads the blocks at load: those of the configuration files (etc,
// read before the working directory's saved file, immutable) and those set at runtime, each
// secret held encrypted (F9). An invalid block is left out with an error line.
func (repman *ReplicationManager) loadOrchestratorBlocks(conf *config.Config, merged *viper.Viper, etc map[string]*config.OrchestratorConfig, etcErrs []error) map[string]*config.OrchestratorConfig {
	all, errs := repman.orchestratorDefaults().ReadOrchestratorBlocks(merged, false)
	for name, b := range etc {
		all[name] = b
	}
	seen := map[string]bool{}
	for _, err := range append(etcErrs, errs...) {
		if !seen[err.Error()] {
			seen[err.Error()] = true
			repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlErr, "Orchestrator block left out: %s", err)
		}
	}
	// a type's entry (#2657): a key the instance's configuration file, command line or environment
	// sets wins over the entry's saved value (T16), as it wins over a cluster's
	for _, b := range all {
		if !config.IsOrchestratorTypeEntry(b) || b.Immutable {
			continue
		}
		for _, k := range config.OrchestratorBlockKeys(b.Type) {
			if !conf.InstanceOrchestratorKeyApplies(k, b.Type) {
				continue // the instance's own type's value, not this type's (#2681)
			}
			if v, ok := conf.GetImmuableFlag(k); ok && v != nil {
				if err := b.Set(k, fmt.Sprintf("%v", v)); err != nil {
					repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlErr, "Orchestrator %s: %s", b.Name, err)
				}
			}
		}
	}
	for _, b := range all {
		if err := conf.EncryptOrchestratorBlockSecrets(b); err != nil {
			// kept in memory for the backend; the save never writes it (OrchestratorBlocksToml)
			repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlErr, "%s", err)
		}
	}
	return all
}
