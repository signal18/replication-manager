// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"sync"
	"testing"

	"github.com/signal18/replication-manager/plugins/replication/wire"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/state"
)

// An engine app whose monitor is its database server (app-monitor-mode rdbms,
// DEPLOY_VS_MONITOR_MODEL.md step 1): one object checked once. Port 1 is closed, so an app
// check of its own would count a failure; with rdbms the app runs none and takes its
// server's state, silently (the server alerts on its own tick), and keeps its deployment
// states.
func newRDBMSTestCluster(mode string) (*Cluster, *App, *ServerMonitor) {
	cl := &Cluster{Name: "dm-dwh-pg", Conf: &config.Config{Timeout: 1, MaxFail: 1, AppErrorDebounceThreshold: 1}}
	srv := &ServerMonitor{Host: "db1", Port: "1", State: stateMaster, ClusterGroup: cl}
	app := &App{
		Id: "db1", Name: "db1", Host: "db1", Port: "1",
		Mutex:                &sync.Mutex{},
		ErrState:             make(map[string]state.State),
		AppErrConsecutiveMap: make(map[string]int),
		AppConfig:            &config.AppConfig{AppHost: "db1", AppPort: "1", AppMonitorMode: mode, Deployment: &config.Deployment{}},
		ClusterGroup:         cl,
		State:                stateMaster,
		PrevState:            stateMaster,
	}
	cl.Servers = []*ServerMonitor{srv}
	cl.Apps = []*App{app}
	return cl, app, srv
}

func TestEngineAppMonitoredOnceByItsServer(t *testing.T) {
	for _, mode := range []string{AppMonitorModeRDBMS, AppMonitorModePostgres} {
		cl, app, srv := newRDBMSTestCluster(mode)
		if cl.appMonitorServer(app) != srv {
			t.Fatalf("mode %q: the engine app's monitor is not its server", mode)
		}
		// a deployment state of the app (its service definition refused) stays open
		app.ErrState[ErrAppServiceDefinition] = state.State{ErrType: "ERROR", ErrKey: ErrAppServiceDefinition}

		srv.State = stateFailed
		if err := app.Refresh(); err != nil {
			t.Fatal(err)
		}
		if app.GetState() != stateFailed || !app.IsDown() {
			t.Fatalf("mode %q: app state %q, want its server's %q", mode, app.GetState(), stateFailed)
		}
		if app.PrevState != stateFailed {
			t.Fatalf("mode %q: the app's transition is committed silently (no app alert), PrevState %q", mode, app.PrevState)
		}
		if app.GetFailCount() != 0 || app.GetWarnCount() != 0 {
			t.Fatalf("mode %q: the app ran a check of its own (fail %d, warn %d)", mode, app.GetFailCount(), app.GetWarnCount())
		}
		if _, ok := app.ErrState[ErrAppServiceDefinition]; !ok {
			t.Fatalf("mode %q: the deployment state was cleared by the delegated refresh", mode)
		}

		srv.State = stateMaster
		app.Refresh()
		if app.GetState() != stateMaster || app.IsDown() {
			t.Fatalf("mode %q: app state %q after the server came back, want %q", mode, app.GetState(), stateMaster)
		}
	}
}

func TestAppCheckedItselfWithoutRDBMS(t *testing.T) {
	// an explicit probe mode on an engine app keeps the app's own check (the operator's choice)
	cl, app, _ := newRDBMSTestCluster("port")
	if cl.appMonitorServer(app) != nil {
		t.Fatal("app-monitor-mode port must keep the app's own check")
	}
	// an app that is not a server of the cluster has no server to delegate to
	cl2, app2, _ := newRDBMSTestCluster(AppMonitorModeRDBMS)
	cl2.Servers = nil
	if cl2.appMonitorServer(app2) != nil {
		t.Fatal("an app without an engine server has no rdbms monitor")
	}
	if err := app2.SetSetting("app-monitor-mode", "rdbms"); err == nil {
		t.Fatal("app-monitor-mode rdbms accepted on an app that is not a database server")
	}
}

// An engine app is one its monitor mode makes a server of the cluster (rdbms, postgres): the mode
// is its declaration (the template's, or the migration of prov-app-configurator), never set by the
// registration; a php or product app is an app.
func TestEngineAppDeclaredByItsMonitorMode(t *testing.T) {
	for mode, want := range map[string]bool{AppMonitorModeRDBMS: true, AppMonitorModePostgres: true, "php": false, "redis": false, "port": false, "": false} {
		if got := isDatabaseEngineApp(&config.AppConfig{AppMonitorMode: mode}); got != want {
			t.Fatalf("isDatabaseEngineApp(mode %q) = %v", mode, got)
		}
	}
	cl := &Cluster{Name: "c", Conf: &config.Config{}}
	php := &config.AppConfig{AppHost: "web", AppPort: "80", AppMonitorMode: "php"}
	cl.registerEngineAppAsServer(php)
	if php.AppMonitorMode != "php" || cl.Conf.Hosts != "" {
		t.Fatalf("a php app is not a server: mode %q hosts %q", php.AppMonitorMode, cl.Conf.Hosts)
	}
}

// A CDC plugin writing into an engine app (a PostgreSQL child's server deployed from its
// template) authenticates with the cluster's database credential, never as a product app.
func TestReplPluginTargetPassOfAnEngineApp(t *testing.T) {
	cl, app, _ := newRDBMSTestCluster(AppMonitorModeRDBMS)
	cl.Conf.Secrets = config.NewSecrets(map[string]config.Secret{"db-servers-credential": {Value: "postgres:pg-generated"}})
	c := wire.Config{Target: wire.Endpoint{Host: app.productHost(), Port: atoiPort(app.GetPort())}}
	if got := cl.replPluginTargetPass(c); got != "pg-generated" {
		t.Fatalf("the target password of an engine app is the cluster's database password, got %q", got)
	}
}
