// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"sync"
	"testing"

	"github.com/signal18/replication-manager/config"
)

// A monitor-only app has no service definition: hashing it never refuses it (APPERR012), which
// failed a monitor-only app on an OpenSVC cluster (backport of develop a2352459d).
func TestRefreshAppTemplateMD5MonitorOnly(t *testing.T) {
	cl := &Cluster{Conf: &config.Config{ProvOrchestrator: config.ConstOrchestratorOpenSVC}}
	app := &App{Id: "ap1", Name: "cache", ClusterGroup: cl, Mutex: &sync.Mutex{}, AppConfig: &config.AppConfig{AppHost: "127.0.0.1", AppPort: "6379", AppMonitorOnly: true}}
	if err := cl.RefreshAppTemplateMD5(app); err != nil || app.getServiceDefinitionError() != "" {
		t.Fatalf("monitor-only: %v %q", err, app.getServiceDefinitionError())
	}
}
