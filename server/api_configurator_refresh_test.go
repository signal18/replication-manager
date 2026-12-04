// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package server

import (
	"testing"

	"github.com/signal18/replication-manager/config"
)

// A setting the configurator renders the servers' config files from reaches its copy at once
// (prov-db-memory-shared-pct set through the API left the rendered cnf on the old share until a
// restart of replication-manager); a switch too.
func TestSettingReachesTheConfigurator(t *testing.T) {
	cl := newTestClusterForAPI(t)
	cl.Conf.Secrets = config.NewSecrets(nil)
	cl.ConfigManager = newConfigManagerForTest()
	repman := newTestRepmanWithCluster(t, cl.Name, cl)
	cl.Configurator.SetConfig(*cl.Conf)
	for name, value := range map[string]string{
		"prov-db-memory-shared-pct":   "threads:10,innodb:40,s3:25",
		"prov-db-memory-threaded-pct": "tmp:60,join:30,sort:10",
	} {
		if err := repman.setClusterSetting(cl, name, value); err != nil {
			t.Fatal(name, err)
		}
	}
	if got := cl.Configurator.ClusterConfig.ProvMemSharedPct; got != "threads:10,innodb:40,s3:25" {
		t.Fatalf("the configurator's shared memory shares: %q", got)
	}
	if got := cl.Configurator.ClusterConfig.ProvMemThreadedPct; got != "tmp:60,join:30,sort:10" {
		t.Fatalf("the configurator's per-thread memory: %q", got)
	}
	before := cl.Configurator.ClusterConfig.ProvDbColumnstoreThreads
	if err := repman.switchClusterSettings(cl, "prov-db-columnstore-threads"); err != nil {
		t.Fatal(err)
	}
	if cl.Configurator.ClusterConfig.ProvDbColumnstoreThreads == before {
		t.Fatal("a switch reaches the configurator too")
	}
}
