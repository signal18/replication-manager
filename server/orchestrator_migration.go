// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package server

import (
	"sort"

	"github.com/signal18/replication-manager/config"
)

// runOrchestratorMigration upgrades the instance to the orchestrator entries (#2657) once its
// clusters are loaded and before they run: config.PlanOrchestratorMigration says what, this
// applies it and logs each step (F11: names and keys, never a value, F10). It is idempotent: a
// type whose entry exists is never migrated again, so a later start does nothing.
//
// Order: the extra instances first, each cluster with values of its own attached to it, then the
// type entries. A block's creation re-resolves and saves every cluster (setOrchestratorBlocks):
// created first, a type entry would have a cluster on that flat type, still waiting for its own
// extra instance, write the entry's values into its file for a moment.
func (repman *ReplicationManager) runOrchestratorMigration() {
	if !repman.Conf.ConfRewrite {
		// the blocks set at runtime are saved by the global save only with conf-rewrite
		repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo,
			"Orchestrator migration skipped: conf-rewrite is off, a runtime orchestrator entry would not be saved")
		return
	}
	clusters := map[string]*config.Config{}
	for name, cl := range repman.Clusters {
		if cl != nil {
			clusters[name] = cl.Conf
		}
	}
	plan := repman.Conf.PlanOrchestratorMigration(clusters, repman.Conf.OrchestratorBlocks())
	for _, line := range plan.Lines() {
		repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo, "Orchestrator migration: %s", line)
	}
	if plan.Empty() {
		return
	}
	failed := map[string]bool{}
	// a type whose cluster with values of its own did not get its instance: its entry is not
	// created this time (a flat cluster resolves to it by name and would run with its values)
	heldType := map[string]bool{}
	typeOf := func(target string) string {
		if b := repman.Conf.OrchestratorBlocks()[target]; b != nil {
			return b.Type
		}
		return plan.TypeOf(target)
	}
	create := func(name, typ string, values map[string]string) {
		if _, err := repman.putOrchestrator(name, OrchestratorSpec{Type: typ, Keys: values}); err != nil {
			failed[name] = true
			repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr,
				"Orchestrator migration: %s not created, its clusters stay as they are: %s", name, err)
		}
	}
	attach := func(target string) {
		names := make([]string, 0, len(plan.Attach))
		for c, t := range plan.Attach {
			if t == target {
				names = append(names, c)
			}
		}
		sort.Strings(names)
		for _, c := range names {
			cl := repman.Clusters[c]
			if cl == nil || failed[target] {
				heldType[typeOf(target)] = true
				continue
			}
			if err := cl.MigrateToOrchestrator(target); err != nil {
				heldType[typeOf(target)] = true
				repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr,
					"Orchestrator migration: cluster %s not attached to %s: %s", c, target, err)
			}
		}
	}
	// the extra instances to create, and those a stopped migration created already (resumed)
	extras := []string{}
	seen := map[string]bool{}
	for n := range plan.Extras {
		extras, seen[n] = append(extras, n), true
	}
	for _, target := range plan.Attach {
		if !seen[target] && repman.Conf.OrchestratorBlocks()[target] != nil && !plan.IsEntry(target) {
			extras, seen[target] = append(extras, target), true
		}
	}
	sort.Strings(extras)
	for _, n := range extras {
		if e, ok := plan.Extras[n]; ok {
			create(n, e.Type, e.Values)
		}
		if failed[n] {
			heldType[plan.TypeOf(n)] = true
		}
		attach(n)
	}
	types := make([]string, 0, len(plan.Entries))
	for t := range plan.Entries {
		types = append(types, t)
	}
	sort.Strings(types)
	for _, t := range types {
		if heldType[t] {
			repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr,
				"Orchestrator migration: the type entry %s is held: a cluster of the type with values of its own is not on its own instance; its clusters stay as they are, the next start tries again", t)
			continue
		}
		create(t, t, plan.Entries[t])
		attach(t)
	}
}
