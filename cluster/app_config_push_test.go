// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Author: Stephane Varoqui  <svaroqui@gmail.com>
// License: GNU General Public License, version 3. Redistribution/Reuse of this code is permitted under the GNU v3 license, as an additional term ALL code must carry the original Author(s) credit in comment form.
// See LICENSE in this directory for the integration of the GNU General Public License v3

package cluster

import (
	"sync"
	"testing"

	"github.com/signal18/replication-manager/config"
)

// pushRecordingOrchestrator holds, as an orchestrator does, the digest of the maps last pushed
// (its marker key), and records the pushes of a restart action.
type pushRecordingOrchestrator struct {
	unsupportedOrchestrator
	c                 *Cluster
	held              string
	refreshed, pushed int
}

func (o *pushRecordingOrchestrator) Name() string               { return "recorder" }
func (o *pushRecordingOrchestrator) Type() string               { return config.ConstOrchestratorOpenSVC }
func (o *pushRecordingOrchestrator) Traits() OrchestratorTraits { return OrchestratorTraits{} }
func (o *pushRecordingOrchestrator) Refresh(d ServiceDescription, how Refresh) error {
	if how.Scope == refreshConfig {
		o.pushed++
		o.held = o.c.appMapsDigest(o.c.serviceOf(d).app)
		return nil
	}
	o.refreshed++
	return nil
}
func (o *pushRecordingOrchestrator) ConfigCurrent(d ServiceDescription) (bool, error) {
	return o.held == o.c.appMapsDigest(o.c.serviceOf(d).app), nil
}

// The restart action pushes an app's variable maps (the configurator's script) when the ones the
// orchestrator holds differ from what repman renders now, read from the orchestrator: after a plan
// change (memory, cores), once; and also after a repman restart between the change and the restart
// (a fresh App object, nothing remembered). An Elasticsearch app resized to 64 GB and restarted kept
// its 8 GB heap (09/12).
func TestAppRestartPushesPlanChange(t *testing.T) {
	orch := &pushRecordingOrchestrator{}
	orch.unsupportedOrchestrator.orch = orch
	cl, app := stopTestApp(t, orch)
	orch.c = cl
	cl.Conf.WorkingDir = t.TempDir()
	app.AppConfig.ProvAppMem, app.AppConfig.ProvAppCpuCores = "16384", "16"
	orch.held = cl.appMapsDigest(app) // the maps pushed at its provisioning
	m := &appActionMember{c: cl, app: app}
	restart := func() {
		t.Helper()
		if err := m.Act(DeployAction{Kind: ActionRestart}); err != nil {
			t.Fatal(err)
		}
	}

	restart()
	if orch.refreshed != 1 || orch.pushed != 0 {
		t.Fatalf("a restart without a change: refreshed %d pushed %d", orch.refreshed, orch.pushed)
	}
	if err := app.SetSetting("prov-app-memory", "65536"); err != nil {
		t.Fatal(err)
	}
	restart()
	if orch.pushed != 1 {
		t.Fatalf("the restart after a memory change: pushed %d", orch.pushed)
	}
	restart()
	if orch.pushed != 1 {
		t.Fatalf("pushed again without a change: %d", orch.pushed)
	}
	if err := app.SetSetting("prov-app-cpu-cores", "8"); err != nil {
		t.Fatal(err)
	}
	restart()
	if orch.pushed != 2 {
		t.Fatalf("the restart after a cores change: pushed %d", orch.pushed)
	}

	// repman restarted between the change and the restart: a fresh App, the same configuration
	if err := app.SetSetting("prov-app-memory", "32768"); err != nil {
		t.Fatal(err)
	}
	fresh := &App{Id: app.Id, Name: app.Name, ClusterGroup: cl, AppConfig: app.AppConfig, Mutex: &sync.Mutex{}}
	m = &appActionMember{c: cl, app: fresh}
	restart()
	if orch.pushed != 3 {
		t.Fatalf("a change made before a repman restart: pushed %d", orch.pushed)
	}
}
