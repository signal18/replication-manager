// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package config

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// The upgrade to the orchestrator entries (#2657): every type gets its entry, a block named after
// the type, built from the instance's values ([Default], the /etc and runtime layers), and every
// cluster on a flat type is attached to an entry WITHOUT any change of behaviour:
//   - a cluster whose orchestrator values are those of the instance runs on the type's entry;
//   - a cluster with values of its own (another OpenSVC collector, another Proxmox API) gets an
//     extra instance built from its values, <type>-<cluster>, so a later edit of the type's entry
//     never overwrites what that cluster ran with.
// A type whose entry already exists is never migrated again: the plan is idempotent and, once
// applied, empty. Nothing of a cluster's file changes but its attachment (prov-orchestrator).

// OrchestratorMigrationPlan is what the migration does, built before anything changes: the
// server applies it (and logs each step, F11); a dry run prints it.
type OrchestratorMigrationPlan struct {
	// Entries are the type entries to create, each with its values (a secret in clear, for
	// putOrchestrator to encrypt: never printed)
	Entries map[string]map[string]string
	// Attach is the cluster -> the entry or extra instance it runs on from now on
	Attach map[string]string
	// Extras are the extra instances to create for the clusters with values of their own
	Extras map[string]OrchestratorMigrationExtra
	// Skipped are the clusters left as they are, with the reason
	Skipped map[string]string
	// Held are the types whose entry is not created this time, with the reason: a cluster of the
	// type with values of its own could not get its extra instance, and a flat cluster resolves
	// to its type's entry by name, so creating it would change what that cluster runs with. The
	// next start tries again.
	Held map[string]string
}

// OrchestratorMigrationExtra is an extra instance the migration creates for one cluster.
type OrchestratorMigrationExtra struct {
	Type    string
	Cluster string
	// Differ are the keys whose value differs from the type's entry (names only, F10)
	Differ []string
	// Values are the cluster's values (a secret in clear, for putOrchestrator to encrypt)
	Values map[string]string
}

// Empty: nothing to do.
func (p OrchestratorMigrationPlan) Empty() bool {
	return len(p.Entries) == 0 && len(p.Attach) == 0 && len(p.Extras) == 0
}

// IsEntry: target is a type entry the plan creates.
func (p OrchestratorMigrationPlan) IsEntry(target string) bool {
	_, ok := p.Entries[target]
	return ok
}

// TypeOf is the type of the entry or extra instance target, for the executor's holds.
func (p OrchestratorMigrationPlan) TypeOf(target string) string {
	if e, ok := p.Extras[target]; ok {
		return e.Type
	}
	return target
}

// Lines is the plan as log or dry-run lines: names and keys, never a value (F10).
func (p OrchestratorMigrationPlan) Lines() []string {
	var out []string
	for _, t := range sortedKeys(p.Entries) {
		out = append(out, fmt.Sprintf("create the type entry %s from the instance's values", t))
	}
	for _, n := range sortedKeys(p.Extras) {
		e := p.Extras[n]
		out = append(out, fmt.Sprintf("create the extra instance %s (type %s) from cluster %s's values: they differ from the type entry on %s", n, e.Type, e.Cluster, strings.Join(e.Differ, ", ")))
	}
	for _, c := range sortedKeys(p.Attach) {
		out = append(out, fmt.Sprintf("attach cluster %s to %s", c, p.Attach[c]))
	}
	for _, c := range sortedKeys(p.Skipped) {
		out = append(out, fmt.Sprintf("leave cluster %s as it is: %s", c, p.Skipped[c]))
	}
	for _, t := range sortedKeys(p.Held) {
		out = append(out, fmt.Sprintf("hold the type entry %s: %s", t, p.Held[t]))
	}
	return out
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

var extraNameUnsafe = regexp.MustCompile(`[^a-z0-9_-]+`)

// orchestratorExtraName is the extra instance of a cluster: <type>-<cluster>, lower case, the
// characters a block name refuses replaced by -.
func orchestratorExtraName(typ, cluster string) string {
	return typ + "-" + strings.Trim(extraNameUnsafe.ReplaceAllString(strings.ToLower(cluster), "-"), "-")
}

// orchestratorBlockValues are the values of the block b, a secret decrypted: what a cluster
// on it runs with, for a comparison.
func orchestratorBlockValues(conf *Config, b *OrchestratorConfig) map[string]string {
	values := map[string]string{}
	for _, k := range OrchestratorBlockKeys(b.Type) {
		values[k] = conf.OrchestratorBlockValue(b, k)
	}
	return values
}

// orchestratorTypeEntryValues are the values of the type's entry built from conf (the
// instance): every key of the type, a secret decrypted. A type-scoped key of the instance's own
// type only (prov-orchestrator-cluster on an OpenSVC instance) starts at the setting's default
// in another type's entry (#2681).
func orchestratorTypeEntryValues(conf *Config, typ string) map[string]string {
	values := map[string]string{}
	for _, k := range OrchestratorBlockKeys(typ) {
		if !conf.InstanceOrchestratorKeyApplies(k, typ) {
			values[k] = conf.OrchestratorBlockKeyDefault(k)
			continue
		}
		values[k] = conf.OrchestratorKeyText(k)
	}
	return values
}

// orchestratorValuesDiffer are the keys whose cluster value differs from the entry's, in key
// order. A fallback key the entry leaves unset keeps the cluster's value anyway (the
// cluster still runs with its own): it never makes a difference.
func (conf *Config) orchestratorValuesDiffer(entry *OrchestratorConfig, entryValues map[string]string, cluster *Config) []string {
	var differ []string
	for _, f := range orchestratorFields {
		if f.twin < 0 || f.legacy || !f.of(entry.Type) {
			continue
		}
		if f.fallback && !conf.orchestratorBlockHolds(entry, f) {
			continue
		}
		if cluster.OrchestratorKeyText(f.key) != entryValues[f.key] {
			differ = append(differ, f.key)
		}
	}
	return differ
}

// PlanOrchestratorMigration plans the upgrade of conf (the instance) and its clusters (by name,
// their loaded configuration) given the blocks that exist. Only a type whose entry does not exist
// yet is migrated: its entry is created, and each cluster on that flat type is attached to it or
// to an extra instance of its own. A type is migrated when it is enabled on the instance or a
// cluster runs on it.
func (conf *Config) PlanOrchestratorMigration(clusters map[string]*Config, existing map[string]*OrchestratorConfig) OrchestratorMigrationPlan {
	plan := OrchestratorMigrationPlan{Entries: map[string]map[string]string{}, Attach: map[string]string{},
		Extras: map[string]OrchestratorMigrationExtra{}, Skipped: map[string]string{}, Held: map[string]string{}}
	used := map[string]bool{}
	for _, cl := range clusters {
		if cl != nil && cl.ProvOrchestratorName == "" {
			used[cl.ProvOrchestrator] = true
		}
	}
	entries := map[string]*OrchestratorConfig{}
	for _, t := range OrchestratorTypes() {
		if _, ok := existing[t]; ok {
			continue // migrated before: never again
		}
		if !used[t] && !strings.Contains(conf.ProvOrchestratorEnable, t) {
			continue
		}
		values := orchestratorTypeEntryValues(conf, t)
		e := conf.NewOrchestratorConfig(t, t)
		if err := ApplyOrchestratorSettings(e, values); err != nil {
			continue
		}
		plan.Entries[t] = values
		entries[t] = e
	}
	claimed := map[string]bool{} // the extra names given in this plan, new or resumed
	for _, name := range sortedKeys(clusters) {
		cl := clusters[name]
		if cl == nil || cl.ProvOrchestratorName != "" {
			continue // already on a block
		}
		entry, ok := entries[cl.ProvOrchestrator]
		if !ok {
			if _, migrated := existing[cl.ProvOrchestrator]; !migrated && IsOrchestratorType(cl.ProvOrchestrator) {
				plan.Skipped[name] = "its type " + cl.ProvOrchestrator + " gets no entry"
			}
			continue
		}
		differ := conf.orchestratorValuesDiffer(entry, plan.Entries[entry.Type], cl)
		if len(differ) == 0 {
			plan.Attach[name] = entry.Name
			continue
		}
		base := orchestratorExtraName(entry.Type, name)
		extra, resume := "", false
		for i := 1; i <= 9 && extra == ""; i++ {
			candidate := base
			if i > 1 {
				candidate = fmt.Sprintf("%s-%d", base, i)
			}
			if claimed[candidate] {
				continue // two clusters whose names give the same extra name
			}
			if b, taken := existing[candidate]; taken {
				// a migration stopped between creating this cluster's instance and attaching
				// it: the same type holding exactly the cluster's values is its own, reuse it
				if b.Type == entry.Type && len(conf.orchestratorValuesDiffer(b, orchestratorBlockValues(conf, b), cl)) == 0 {
					extra, resume = candidate, true
				}
				continue
			}
			extra = candidate
		}
		if extra == "" || ValidateOrchestratorIdentity(&OrchestratorConfig{Name: extra, Type: entry.Type}) != nil {
			reason := "no valid free name for its extra instance (" + base + ")"
			plan.Skipped[name] = reason
			if prev := plan.Held[entry.Type]; prev != "" {
				reason = prev + "; cluster " + name + " too"
			} else {
				reason = "cluster " + name + " has values of its own and " + reason
			}
			plan.Held[entry.Type] = reason
			continue
		}
		plan.Attach[name] = extra
		claimed[extra] = true
		if resume {
			continue
		}
		plan.Extras[extra] = OrchestratorMigrationExtra{Type: entry.Type, Cluster: name, Differ: differ,
			Values: orchestratorTypeEntryValues(cl, entry.Type)}
	}
	// a held type: its entry is not created, the clusters that would be attached to it stay flat
	// (they run with the same values either way), the extra instances still go ahead
	for t := range plan.Held {
		delete(plan.Entries, t)
		for c, target := range plan.Attach {
			if target == t {
				delete(plan.Attach, c)
			}
		}
	}
	return plan
}
