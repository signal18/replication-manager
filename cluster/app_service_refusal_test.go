// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/state"
)

// refusalTestApp is an app of a cluster on the orchestrator typ, whose prov-app-provision-pre-script
// leaves the file ran.
func refusalTestApp(t *testing.T, typ string) (cl *Cluster, app *App, ran string) {
	t.Helper()
	dir := t.TempDir()
	ran = filepath.Join(dir, "ran")
	script := filepath.Join(dir, "pre.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\ntouch "+ran+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cl = &Cluster{Name: "c1", WorkingDir: dir, Conf: &config.Config{ProvOrchestrator: typ, WorkingDir: dir, ProvAppProvisionPreScript: script}}
	app = &App{Id: "ap1", Name: "web", Host: "web", Port: "80", Datadir: dir, ClusterGroup: cl, Mutex: &sync.Mutex{},
		AppConfig: &config.AppConfig{AppHost: "web", AppPort: "80", ProvAppDockerImg: "nginx:1"}}
	cl.Apps = []*App{app}
	return cl, app, ran
}

// An orchestrator without app services refuses every action on an app's service, visibly and before
// anything is done (#2639): the error is ErrOrchestratorNotSupported, the app has the state
// APPERR027, no provision cookie, and the client's pre-script did not run. The interface called
// directly (the paths that do not pass by the refusal) answers the same error.
func TestAppActionsRefusedWithoutAppServices(t *testing.T) {
	for _, typ := range []string{config.ConstOrchestratorOpenSVC, config.ConstOrchestratorKubernetes, config.ConstOrchestratorSlapOS,
		config.ConstOrchestratorLocalhost, config.ConstOrchestratorOnPremise, config.ConstOrchestratorProxmox, config.ConstOrchestratorScript,
		config.ConstOrchestratorOpenStack, "unknown"} {
		t.Run(typ, func(t *testing.T) {
			cl, app, ran := refusalTestApp(t, typ)
			runsApps := typ == config.ConstOrchestratorOpenSVC || typ == config.ConstOrchestratorKubernetes
			if got := cl.rawOrchestrator().Traits().AppServices; got != runsApps {
				t.Fatalf("AppServices %v, want %v", got, runsApps)
			}
			if runsApps {
				// the state of a former orchestrator goes with the next action
				app.RecordAppError(ErrAppNotSupported, state.State{ErrKey: ErrAppNotSupported})
				if err := cl.RefuseAppAction(app, "start"); err != nil {
					t.Fatalf("refused: %v", err)
				}
				if _, ok := app.ErrState[ErrAppNotSupported]; ok {
					t.Fatal("APPERR027 still open")
				}
				return
			}
			d := cl.describeAppIdentity(app)
			for _, c := range []struct {
				action         string
				refused, iface func() error
			}{
				{"provision", func() error { return cl.InitAppService(app) }, func() error { return cl.rawOrchestrator().Provision(d) }},
				{"start", func() error { return cl.StartAppService(app, "") }, func() error { return cl.rawOrchestrator().Start(d, "") }},
				{"stop", func() error { return cl.StopAppService(app, "") }, func() error { return cl.rawOrchestrator().Stop(d, "") }},
				{"restart", func() error { return cl.RestartAppService(app, "") }, func() error { return cl.rawOrchestrator().Restart(d, "", "") }},
				{"unprovision", func() error { return cl.UnprovisionAppService(app) }, func() error { return cl.rawOrchestrator().Unprovision(d) }},
			} {
				app.ClearAppError()
				if err := c.refused(); !errors.Is(err, ErrOrchestratorNotSupported) || !strings.Contains(err.Error(), c.action) {
					t.Errorf("%s: %v", c.action, err)
				}
				if st, ok := app.ErrState[ErrAppNotSupported]; !ok || st.ErrType != config.LvlWarn || !strings.Contains(st.ErrDesc, c.action+" refused") {
					t.Errorf("%s: state %+v", c.action, app.ErrState)
				}
				if err := c.iface(); !errors.Is(err, ErrOrchestratorNotSupported) {
					t.Errorf("%s through the interface: %v", c.action, err)
				}
			}
			if app.HasProvisionCookie() {
				t.Error("a refused provision left the provision cookie")
			}
			if _, err := os.Stat(ran); err == nil {
				t.Error("the client's pre-script ran for a refused provision")
			}

			// a monitor-only app runs elsewhere: its own error, no state
			app.AppConfig.AppMonitorOnly = true
			app.ClearAppError()
			if err := cl.StartAppService(app, ""); err == nil || errors.Is(err, ErrOrchestratorNotSupported) || !strings.Contains(err.Error(), "monitor-only") {
				t.Errorf("monitor-only: %v", err)
			}
			if len(app.ErrState) != 0 {
				t.Errorf("monitor-only: state %+v", app.ErrState)
			}
		})
	}
	// a refusal is not the app's health
	if appProductStateDomain(ErrAppNotSupported) != AppProductDomainConfig {
		t.Error("APPERR027 is a state of the configuration domain")
	}
}
