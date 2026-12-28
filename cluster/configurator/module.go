// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package configurator

import (
	"encoding/json"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/signal18/replication-manager/config"
	v3 "github.com/signal18/replication-manager/repmanv3"
	"github.com/signal18/replication-manager/share"
)

// One configurator part per app type (doc/implementation/cluster/configurator/CONFIGURATOR_TYPES.md):
// the cluster's Configurator holds a Module per type present, db and proxy from the start, the
// others created by the first app of their type. Every type goes through the same code: its
// moduleset (the collector's export, embedded, or the back office's pull copy), its tag catalogue,
// its tags in force (prov-<type>-tags), the consumers that rely on each tag, and the accept flow of
// a new moduleset (its CRC).

// The app types.
const (
	TypeDB            = "db"
	TypeProxy         = "proxy"
	TypePostgres      = "postgres"
	TypePHP           = "php"
	TypeManticore     = "manticore"
	TypeClickHouse    = "clickhouse"
	TypeElasticsearch = "elasticsearch"
	TypeKafka         = "kafka"
	TypeValkey        = "valkey"
	TypeMemcached     = "memcached"
	TypeRabbitMQ      = "rabbitmq"
)

// moduleType is a type of the registry: its collector moduleset (the export
// share/opensvc/moduleset_<moduleset>.json) and whether its engine reads configuration fragments
// (one file per tag ruleset) or one file (the #1495 single-file deployment option).
type moduleType struct {
	Moduleset string
	Fragments bool
}

// moduleTypes is the registry of the types (fragments verified 08/12 on the catalogue images).
var moduleTypes = map[string]moduleType{
	TypeDB:            {Moduleset: "mariadb.svc.mrm.db", Fragments: true},
	TypeProxy:         {Moduleset: "mariadb.svc.mrm.proxy", Fragments: true},
	TypePostgres:      {Moduleset: "postgres.svc.mrm.db", Fragments: true},
	TypePHP:           {Moduleset: "php.svc.mrm.db", Fragments: true},
	TypeManticore:     {Moduleset: "manticore.svc.mrm.db", Fragments: false},
	TypeClickHouse:    {Moduleset: "clickhouse.svc.mrm.db", Fragments: true},
	TypeElasticsearch: {Moduleset: "elasticsearch.svc.mrm.db", Fragments: true},
	TypeKafka:         {Moduleset: "kafka.svc.mrm.db", Fragments: false},
	TypeValkey:        {Moduleset: "valkey.svc.mrm.db", Fragments: true},
	TypeMemcached:     {Moduleset: "memcached.svc.mrm.db", Fragments: false},
	TypeRabbitMQ:      {Moduleset: "rabbitmq.svc.mrm.db", Fragments: true},
}

// IsType tells whether t is a configurator type of the registry.
func IsType(t string) bool {
	_, ok := moduleTypes[t]
	return ok
}

// Types are the types of the registry, sorted.
func Types() []string {
	out := make([]string, 0, len(moduleTypes))
	for t := range moduleTypes {
		out = append(out, t)
	}
	sort.Strings(out)
	return out
}

// ModulesetOf is the collector moduleset of a type ("" for an unknown type).
func ModulesetOf(t string) string { return moduleTypes[t].Moduleset }

// Module is the configurator part of one app type.
type Module struct {
	Type       string            `json:"type"`
	Moduleset  string            `json:"moduleset"`
	Compliance config.Compliance `json:"-"`
	// Source: where Compliance was read: "embedded", "pull" (the back office's copy) or "accepted"
	// (the copy accepted on disk, approval mode)
	Source    string    `json:"source"`
	Catalogue []*v3.Tag `json:"catalogue"` // the tags the moduleset's filtersets define
	Tags      []string  `json:"tags"`      // the tags in force (prov-<type>-tags)
	// ActiveCRC: the moduleset last accepted; PendingCRC: a new one waiting for its accept (0 none)
	ActiveCRC  uint32 `json:"-"`
	PendingCRC uint32 `json:"pendingCRC,omitempty"`
	// Claims: the consumers that rely on each tag (an index "index:<name>"), re-derived at each start
	Claims map[string][]string `json:"claims,omitempty"`
}

// moduleFile is the file name of a type's moduleset (embedded and pull copy).
func moduleFile(t string) string { return "moduleset_" + ModulesetOf(t) + ".json" }

// Module returns the configurator part of type t, nil when the cluster has none yet.
func (configurator *Configurator) Module(t string) *Module {
	if configurator == nil || configurator.Modules == nil {
		return nil
	}
	return configurator.Modules[t]
}

// mod returns the part of type t, made empty when absent (the tag operations of a type whose
// moduleset is not loaded yet act on an empty part, read again when it loads). A new part goes into
// a copy of the map, swapped in: a reader ranging over the map it took is never written under.
func (configurator *Configurator) mod(t string) *Module {
	if m := configurator.Modules[t]; m != nil {
		return m
	}
	m := &Module{Type: t, Moduleset: ModulesetOf(t)}
	modules := make(map[string]*Module, len(configurator.Modules)+1)
	for k, v := range configurator.Modules {
		modules[k] = v
	}
	modules[t] = m
	configurator.Modules = modules
	return m
}

// EnsureModule loads the configurator part of type t when the cluster has none (the first app of
// a type): its moduleset, the pull copy preferred when it parses, its tags from the configuration.
// The accept flow is the one of every type: in approval mode (prov-auto-update-compliance off) the
// copy accepted on disk wins and a newer moduleset waits for its accept (WARN0168); in trust mode
// the moduleset loaded becomes the accepted copy.
func (configurator *Configurator) EnsureModule(t string) (*Module, error) {
	if !IsType(t) {
		return nil, fmt.Errorf("configurator type %q: unknown", t)
	}
	if m := configurator.Module(t); m != nil && len(m.Compliance.Rulesets) > 0 {
		return m, nil
	}
	configurator.complianceMu.Lock()
	defer configurator.complianceMu.Unlock()
	if m := configurator.Module(t); m != nil && len(m.Compliance.Rulesets) > 0 {
		return m, nil // loaded by a concurrent caller
	}
	if err := configurator.loadModule(t); err != nil {
		return nil, err
	}
	m := configurator.mod(t)
	if configurator.PluginDataDir != "" {
		configurator.reloadModuleFromDataDir(t, configurator.PluginDataDir)
	}
	if configurator.ClusterConfig.ProvAutoUpdateCompliance {
		configurator.saveAcceptedModule(t)
	} else if configurator.WorkingDir != "" {
		if module := configurator.loadComplianceFile(filepath.Join(configurator.WorkingDir, acceptedFile(t))); module != nil {
			m.Compliance, m.Source = *module, "accepted"
			m.Catalogue = catalogueOf(*module)
		} else {
			configurator.saveAcceptedModule(t) // the first moduleset of the type is its baseline
		}
	}
	m.ActiveCRC = complianceCRC(m.Compliance)
	return m, nil
}

// loadModule reads the embedded moduleset of type t (in test mode the share directory's file, or
// prov-db-compliance / prov-proxy-compliance) into its part.
func (configurator *Configurator) loadModule(t string) error {
	module, err := configurator.embeddedModule(t)
	if err != nil {
		return err
	}
	m := configurator.mod(t)
	m.Compliance, m.Source = module, "embedded"
	m.Catalogue = catalogueOf(module)
	return nil
}

// embeddedModule reads the moduleset of type t the binary carries (loadModule's source).
func (configurator *Configurator) embeddedModule(t string) (config.Compliance, error) {
	var module config.Compliance
	var b []byte
	name := moduleFile(t)
	if configurator.ClusterConfig.Test && (t == TypeDB || t == TypeProxy) {
		file := configurator.ClusterConfig.ShareDir + "/opensvc/" + name
		if t == TypeDB && configurator.ClusterConfig.ProvDBCompliance != "" {
			file = configurator.ClusterConfig.ProvDBCompliance
		}
		if t == TypeProxy && configurator.ClusterConfig.ProvProxyCompliance != "" {
			file = configurator.ClusterConfig.ProvProxyCompliance
		}
		f, err := os.Open(file)
		if err != nil {
			return module, fmt.Errorf("Failed opened module %s %s", file, err)
		}
		defer f.Close()
		b, _ = io.ReadAll(f)
	} else {
		var err error
		if b, err = share.EmbededDbModuleFS.ReadFile("opensvc/" + name); err != nil {
			return module, fmt.Errorf("configurator type %s: no moduleset opensvc/%s", t, name)
		}
	}
	if err := json.Unmarshal(b, &module); err != nil {
		return module, fmt.Errorf("Failed unmarshal file %s %s", "opensvc/"+name, err)
	}
	return module, nil
}

// candidateModule is the moduleset type t would take at an accept: the back office's pull copy when
// it parses and carries rulesets, else the one the binary carries.
func (configurator *Configurator) candidateModule(t, pluginDataDir string) (config.Compliance, bool) {
	if data, err := os.ReadFile(filepath.Join(pluginDataDir, moduleFile(t))); err == nil {
		var module config.Compliance
		if json.Unmarshal(data, &module) == nil && len(module.Rulesets) > 0 {
			return module, true
		}
	}
	module, err := configurator.embeddedModule(t)
	return module, err == nil
}

// SetModule sets type t's moduleset (a moduleset read elsewhere: a test, a file given).
func (configurator *Configurator) SetModule(t string, module config.Compliance) {
	m := configurator.mod(t)
	m.Compliance, m.Catalogue = module, catalogueOf(module)
}

// reloadModuleFromDataDir reads the back office's copy of type t's moduleset when it parses and
// carries rulesets; it reports whether it replaced the module.
func (configurator *Configurator) reloadModuleFromDataDir(t, pluginDataDir string) bool {
	data, err := os.ReadFile(filepath.Join(pluginDataDir, moduleFile(t)))
	if err != nil {
		return false
	}
	var module config.Compliance
	if json.Unmarshal(data, &module) != nil || len(module.Rulesets) == 0 {
		return false
	}
	m := configurator.mod(t)
	m.Compliance, m.Source = module, "pull"
	m.Catalogue = catalogueOf(module)
	return true
}

// catalogueOf is the tags a moduleset's filtersets define (<engine>.<category>.<tag>).
func catalogueOf(module config.Compliance) []*v3.Tag {
	tags := make([]*v3.Tag, 0, len(module.Filtersets))
	for _, value := range module.Filtersets {
		s := strings.Split(value.Name, ".")
		t := &v3.Tag{Id: uint64(value.ID), Name: s[len(s)-1]}
		if len(s) > 1 {
			t.Category = s[len(s)-2]
		}
		tags = append(tags, t)
	}
	return tags
}

// complianceCRC is the CRC32 of a moduleset re-serialised to JSON (change detection).
func complianceCRC(module config.Compliance) uint32 {
	data, err := json.Marshal(module)
	if err != nil {
		return 0
	}
	return crc32.ChecksumIEEE(data)
}

// sortedModuleTypes are the types the cluster has, sorted (a deterministic order of work).
func (configurator *Configurator) sortedModuleTypes() []string {
	out := make([]string, 0, len(configurator.Modules))
	for t := range configurator.Modules {
		out = append(out, t)
	}
	sort.Strings(out)
	return out
}

// Catalogue is the tag catalogue of type t.
func (configurator *Configurator) Catalogue(t string) []*v3.Tag {
	if m := configurator.Module(t); m != nil {
		return m.Catalogue
	}
	return nil
}

// Categories maps each category of type t's catalogue to one of its tags.
func (configurator *Configurator) Categories(t string) map[string]string {
	cats := make(map[string]string)
	for _, tag := range configurator.Catalogue(t) {
		cats[tag.Category] = tag.Name
	}
	return cats
}

// Rulesets are the rulesets of type t's moduleset.
func (configurator *Configurator) Rulesets(t string) []config.ComplianceRuleset {
	if m := configurator.Module(t); m != nil {
		return m.Compliance.Rulesets
	}
	return nil
}

// Tags are the tags in force of type t.
func (configurator *Configurator) Tags(t string) []string {
	if m := configurator.Module(t); m != nil {
		return m.Tags
	}
	return nil
}

// renamedTags are tags whose filterset was renamed in the moduleset tree: a cluster whose
// configuration still carries the old name gets the new one when its tags are loaded.
// backhole: the typo of the blackhole engine filterset (mariadb.engine.backhole until 24/12/2026),
// which the BLACKHOLE discovery (AddTag "blackhole") never matched.
var renamedTags = map[string]string{"backhole": "blackhole"}

// SetTags replaces the tags in force of type t (renamedTags applied).
func (configurator *Configurator) SetTags(t string, tags []string) {
	out := make([]string, 0, len(tags))
	for _, tag := range tags {
		if n, ok := renamedTags[tag]; ok {
			if slices.Contains(tags, n) {
				continue // the new name is there already
			}
			tag = n
		}
		out = append(out, tag)
	}
	configurator.mod(t).Tags = out
}

// AddTag adds a tag to type t.
func (configurator *Configurator) AddTag(t, tag string) {
	m := configurator.mod(t)
	m.Tags = append(m.Tags, tag)
}

// DropTag removes a tag of type t, reporting whether it was there.
func (configurator *Configurator) DropTag(t, dtag string) bool {
	m := configurator.mod(t)
	var kept []string
	for _, tag := range m.Tags {
		if tag != dtag {
			kept = append(kept, tag)
		}
	}
	changed := len(kept) != len(m.Tags)
	m.Tags = kept
	return changed
}

// HaveTag tells whether type t has the tag in force.
func (configurator *Configurator) HaveTag(t, tag string) bool {
	for _, have := range configurator.Tags(t) {
		if have == tag {
			return true
		}
	}
	return false
}

// TagsString is the tags of type t as the configuration writes them (comma separated).
func (configurator *Configurator) TagsString(t string) string {
	return strings.Join(configurator.Tags(t), ",")
}

// IsFilterInTags tells whether a ruleset filter (its filterset's name) matches a tag in force of
// type t.
func (configurator *Configurator) IsFilterInTags(t, filter string) bool {
	for _, tag := range configurator.Tags(t) {
		if filterMatchesTag(filter, tag) {
			return true
		}
	}
	return false
}
