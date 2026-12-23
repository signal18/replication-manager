// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"context"

	"github.com/signal18/replication-manager/config/credstore"
	"github.com/signal18/replication-manager/opensvc"
)

// seedOrchestratorPasswords writes the provisioning's password keys of the env secret through
// the store writer (#2356): REPLICATION_MANAGER_PASSWORD (the admin API password, copied to the
// orchestrator secret only, never to the Chain/Vault, rule 6), MYSQL_ROOT_PASSWORD and
// SHARDPROXY_ROOT_PASSWORD. A reprovision over an existing secret keeps the superseded value in
// <KEY>_OLD, as a rotation does. The database and proxy passwords then go to the stores as a
// version (reportOrchestratorSecret). It returns the error of each key it could not write.
func (cluster *Cluster) seedOrchestratorPasswords(svc opensvc.Collector) map[string]error {
	values := []struct{ key, value string }{
		{"REPLICATION_MANAGER_PASSWORD", cluster.GetAPIUsers()["admin"].Password},
		{"MYSQL_ROOT_PASSWORD", cluster.GetDbPass()},
		{"SHARDPROXY_ROOT_PASSWORD", cluster.GetShardPass()},
	}
	items := make([]credstore.StoreItem, 0, len(values))
	for _, kv := range values {
		// written even when empty, as before: a service template may reference the key
		items = append(items, credstore.StoreItem{Entry: orchestratorStoreEntry, Key: kv.key, Version: cluster.selfVersion(kv.value)})
	}
	// one budget for the three keys, as a queue pass (#2357 review)
	failed, err := cluster.openSVCStore().WriteWith(context.Background(), svc, items, cluster.storeTimeout())
	errs := make(map[string]error)
	for _, it := range failed {
		errs[it.Key] = err
	}
	for _, kv := range values {
		if _, ko := errs[kv.key]; ko {
			// not written: the version queue retries it, as it does a Vault entry; the direct
			// write it replaced was followed by an unconditional queue push (#2357 review)
			cluster.queueOrchestrator(kv.key, kv.value)
			continue
		}
		if kv.key != "REPLICATION_MANAGER_PASSWORD" {
			cluster.reportOrchestratorSecret("env", kv.key, kv.value)
		}
	}
	return errs
}
