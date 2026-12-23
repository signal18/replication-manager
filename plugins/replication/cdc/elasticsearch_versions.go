// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"

	"github.com/signal18/replication-manager/plugins/replication/wire"
	"github.com/signal18/replication-manager/utils/dbhelper"
)

// An Elasticsearch index built beside the live one (VersionTables, the core's lifecycle as for
// ClickHouse and Manticore): a build is the version <t>_<uuid>, its own documents' index and its
// own meta index (<t>_<uuid>-rm-meta), written from the version's sub-stream while <t> keeps
// applying the live stream. <t> and <t>-rm-meta are aliases: the switch moves both onto the
// version's indexes in one _aliases call (Elasticsearch applies its actions atomically: a reader
// sees the old index or the new one, never none); the old indexes keep the alias <t>_<old uuid>
// until the core drops that version. A reload no longer deletes the live index (its count was 0
// for the whole load). An index made before versions (a concrete index named <t>) is replaced by
// the first switch: deleted then aliased, the one time a reader can miss it.

// kvVersionStore is a key-value store whose tables the core can version (VersionTables).
type kvVersionStore interface {
	TableExists(ctx context.Context, schema, table string) (bool, error)
	TablesWithSuffix(ctx context.Context, schema, suffix string) ([]string, error)
	DropTable(ctx context.Context, schema, table string) (string, error)
	RenameTables(ctx context.Context, schema string, renames []dbhelper.TableRename) (string, error)
	SpaceForVersion(ctx context.Context, schema, table string) string
}

// VersionsTables says whether the destination versions its tables: Elasticsearch without a
// fixed target_name (Configure, known before the store is opened: the capture decides at its
// start whether a reload builds beside the live index); Valkey and Memcached build in place.
func (k *KeyValue) VersionsTables() bool { return k.versions }

// Configure is Configurable: Elasticsearch versions its indexes unless the index writes a fixed
// target_name.
func (k *KeyValue) Configure(cfg wire.Config) {
	k.versions = k.name == "elasticsearch" && strings.TrimSpace(cfg.TargetName) == ""
}

func (k *KeyValue) versionStore() (kvVersionStore, error) {
	vs, ok := k.store.(kvVersionStore)
	if !ok {
		return nil, fmt.Errorf("the %s store keeps no versions", k.name)
	}
	return vs, nil
}

// TableExists is VersionTables (the store's).
func (k *KeyValue) TableExists(ctx context.Context, schema, table string) (bool, error) {
	vs, err := k.versionStore()
	if err != nil {
		return false, err
	}
	return vs.TableExists(ctx, schema, table)
}

// TablesWithSuffix is VersionTables (the store's).
func (k *KeyValue) TablesWithSuffix(ctx context.Context, schema, suffix string) ([]string, error) {
	vs, err := k.versionStore()
	if err != nil {
		return nil, err
	}
	return vs.TablesWithSuffix(ctx, schema, suffix)
}

// DropTable is VersionTables (the store's).
func (k *KeyValue) DropTable(ctx context.Context, schema, table string) (string, error) {
	vs, err := k.versionStore()
	if err != nil {
		return "", err
	}
	k.forgetSchema(table)
	return vs.DropTable(ctx, schema, table)
}

// RenameTables is VersionTables (the store's); the schemas kept for the names moved are read
// again from the store.
func (k *KeyValue) RenameTables(ctx context.Context, schema string, renames []dbhelper.TableRename) (string, error) {
	vs, err := k.versionStore()
	if err != nil {
		return "", err
	}
	for _, r := range renames {
		k.forgetSchema(r.From)
		k.forgetSchema(r.To)
	}
	return vs.RenameTables(ctx, schema, renames)
}

// SpaceForVersion is VersionTables (the store's).
func (k *KeyValue) SpaceForVersion(ctx context.Context, schema, table string) string {
	vs, err := k.versionStore()
	if err != nil {
		return ""
	}
	return vs.SpaceForVersion(ctx, schema, table)
}

// MarkInitTable is InitTableMarker: table is loaded by its init (the core's tracked state).
func (k *KeyValue) MarkInitTable(table string) { k.setFresh(table, true) }

func (k *KeyValue) forgetSchema(table string) {
	k.mu.Lock()
	delete(k.schemas, strings.ToLower(table))
	k.mu.Unlock()
}

// esAliases is every alias and the indexes it names (GET /_alias), names lowered.
func (e *esStore) esAliases(ctx context.Context) (map[string][]string, error) {
	_, b, err := e.do(ctx, http.MethodGet, "/_alias", "", nil)
	if err != nil {
		return nil, err
	}
	var m map[string]struct {
		Aliases map[string]json.RawMessage `json:"aliases"`
	}
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, fmt.Errorf("the aliases: %w", err)
	}
	out := map[string][]string{}
	for idx, a := range m {
		for name := range a.Aliases {
			out[strings.ToLower(name)] = append(out[strings.ToLower(name)], strings.ToLower(idx))
		}
	}
	for _, v := range out {
		sort.Strings(v)
	}
	return out, nil
}

// esIndexes are the concrete indexes, names lowered.
func (e *esStore) esIndexes(ctx context.Context) (map[string]bool, error) {
	_, b, err := e.do(ctx, http.MethodGet, "/_cat/indices?format=json&h=index&expand_wildcards=all", "", nil)
	if err != nil {
		return nil, err
	}
	var rows []struct {
		Index string `json:"index"`
	}
	if err := json.Unmarshal(b, &rows); err != nil {
		return nil, fmt.Errorf("the indexes: %w", err)
	}
	out := map[string]bool{}
	for _, r := range rows {
		out[strings.ToLower(r.Index)] = true
	}
	return out, nil
}

// TableExists is kvVersionStore: the table's documents' index, an alias or an index.
func (e *esStore) TableExists(ctx context.Context, _, table string) (bool, error) {
	st, _, err := e.do(ctx, http.MethodHead, "/"+url.PathEscape(e.index(table)), "", nil, http.StatusNotFound)
	if err != nil {
		return false, err
	}
	return st != http.StatusNotFound, nil
}

// TablesWithSuffix is kvVersionStore: the tables (documents' indexes or aliases, not their meta)
// whose name ends with suffix.
func (e *esStore) TablesWithSuffix(ctx context.Context, _, suffix string) ([]string, error) {
	idx, err := e.esIndexes(ctx)
	if err != nil {
		return nil, err
	}
	al, err := e.esAliases(ctx)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	for n := range idx {
		seen[n] = true
	}
	for n := range al {
		seen[n] = true
	}
	var out []string
	s := strings.ToLower(suffix)
	for n := range seen {
		if strings.HasSuffix(n, s) && !strings.HasSuffix(n, "-rm-meta") {
			out = append(out, n)
		}
	}
	sort.Strings(out)
	return out, nil
}

// DropTable is kvVersionStore: the table's documents' and meta indexes, or the indexes its
// aliases name, deleted, never an index another alias names (a switch gave it to the front).
func (e *esStore) DropTable(ctx context.Context, _, table string) (string, error) {
	al, err := e.esAliases(ctx)
	if err != nil {
		return "", err
	}
	idx, err := e.esIndexes(ctx)
	if err != nil {
		return "", err
	}
	var ran []string
	for _, name := range []string{e.index(table), e.meta(table)} {
		n := strings.ToLower(name)
		targets := al[n]
		if idx[n] {
			targets = append(targets, n)
		}
		for _, t := range targets {
			held := false
			for a, ts := range al {
				if a != n && contains(ts, t) {
					held = true
				}
			}
			if held {
				continue
			}
			q := "DELETE /" + t
			ran = append(ran, q)
			if _, _, err := e.do(ctx, http.MethodDelete, "/"+url.PathEscape(t), "", nil, http.StatusNotFound); err != nil {
				return strings.Join(ran, "; "), err
			}
		}
		if len(al[n]) > 0 {
			// the alias of a version whose indexes another alias keeps: only the name goes
			q := "DELETE /_all/_alias/" + n
			ran = append(ran, q)
			if _, _, err := e.do(ctx, http.MethodDelete, "/_all/_alias/"+url.PathEscape(n), "", nil, http.StatusNotFound); err != nil {
				return strings.Join(ran, "; "), err
			}
		}
	}
	e.forgetFields()
	return strings.Join(ran, "; "), nil
}

func contains(s []string, v string) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}

// esAliasAction is one action of an _aliases call.
type esAliasAction map[string]map[string]string

// RenameTables is kvVersionStore: each To (documents' and meta index) made the alias of the
// indexes From names, in one _aliases call (atomic: a reader sees the former indexes or the
// version's), the aliases of a From that is no To removed. A To that is a concrete index (an index
// made before versions) is deleted first, and a From that is a concrete index hands no alias (its
// documents go with it): the one time a reader can miss the index.
func (e *esStore) RenameTables(ctx context.Context, _ string, renames []dbhelper.TableRename) (string, error) {
	al, err := e.esAliases(ctx)
	if err != nil {
		return "", err
	}
	idx, err := e.esIndexes(ctx)
	if err != nil {
		return "", err
	}
	type pair struct{ from, to string }
	var pairs []pair
	tos := map[string]bool{}
	for _, r := range renames {
		pairs = append(pairs, pair{strings.ToLower(e.index(r.From)), strings.ToLower(e.index(r.To))},
			pair{strings.ToLower(e.meta(r.From)), strings.ToLower(e.meta(r.To))})
		tos[strings.ToLower(e.index(r.To))], tos[strings.ToLower(e.meta(r.To))] = true, true
	}
	// what each From names before anything moves
	names := map[string][]string{}
	for _, p := range pairs {
		if len(al[p.from]) > 0 {
			names[p.from] = al[p.from]
		}
	}
	var ran []string
	var actions []esAliasAction
	for _, p := range pairs {
		if idx[p.to] && contains(names[p.from], p.to) {
			// the front switched out to its own version's name: that index is already named so
			continue
		}
		if idx[p.to] {
			// an index made before versions holds the name: deleted, its documents with it
			q := "DELETE /" + p.to
			ran = append(ran, q)
			if _, _, err := e.do(ctx, http.MethodDelete, "/"+url.PathEscape(p.to), "", nil, http.StatusNotFound); err != nil {
				return strings.Join(ran, "; "), err
			}
		}
		if len(al[p.to]) > 0 {
			actions = append(actions, esAliasAction{"remove": {"index": "*", "alias": p.to}})
		}
		for _, t := range names[p.from] {
			actions = append(actions, esAliasAction{"add": {"index": t, "alias": p.to}})
		}
	}
	for _, p := range pairs {
		if !tos[p.from] && len(al[p.from]) > 0 {
			actions = append(actions, esAliasAction{"remove": {"index": "*", "alias": p.from}})
		}
	}
	// a version's own indexes are concrete, named after it: they become the To's
	for i, p := range pairs {
		if len(names[p.from]) == 0 && idx[p.from] && !tos[p.from] {
			actions = append(actions, esAliasAction{"add": {"index": p.from, "alias": p.to}})
			pairs[i].from = ""
		}
	}
	if len(actions) > 0 {
		b, _ := json.Marshal(map[string]interface{}{"actions": actions})
		ran = append(ran, "POST /_aliases "+string(b))
		if _, _, err := e.do(ctx, http.MethodPost, "/_aliases", "application/json", b); err != nil {
			return strings.Join(ran, "; "), err
		}
	}
	e.forgetFields()
	return strings.Join(ran, "; "), nil
}

// SpaceForVersion is kvVersionStore: the app's disk is the monitor's.
func (e *esStore) SpaceForVersion(context.Context, string, string) string { return "" }

// forgetFields: the fields kept per index name are read again (a name now names another index).
func (e *esStore) forgetFields() {
	e.mu.Lock()
	e.fields = nil
	e.mu.Unlock()
}
