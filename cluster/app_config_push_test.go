// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Author: Stephane Varoqui  <svaroqui@gmail.com>
// License: GNU General Public License, version 3. Redistribution/Reuse of this code is permitted under the GNU v3 license, as an additional term ALL code must carry the original Author(s) credit in comment form.
// See LICENSE in this directory for the integration of the GNU General Public License v3

package cluster

import (
	"testing"

	"github.com/signal18/replication-manager/config"
)

// pushRecordingOrchestrator records the app pushes of a restart action.
type pushRecordingOrchestrator struct {
	unsupportedOrchestrator
	refreshed, pushed int
}

func (o *pushRecordingOrchestrator) Name() string               { return "recorder" }
func (o *pushRecordingOrchestrator) Type() string               { return config.ConstOrchestratorOpenSVC }
func (o *pushRecordingOrchestrator) Traits() OrchestratorTraits { return OrchestratorTraits{} }
func (o *pushRecordingOrchestrator) RefreshAppServiceDefinition(*App) error {
	o.refreshed++
	return nil
}
func (o *pushRecordingOrchestrator) UpdateAppConfig(*App) error { o.pushed++; return nil }

// A plan change of an app (memory, cores) marks its configuration to push; the next restart
// pushes the config and secret maps (the configurator's script) after the definition, once: an
// Elasticsearch app resized to 64 GB and restarted kept its 8 GB heap (09/12).
func TestAppRestartPushesPlanChange(t *testing.T) {
	orch := &pushRecordingOrchestrator{}
	orch.unsupportedOrchestrator.orch = orch
	cl, app := stopTestApp(t, orch)
	cl.Conf.WorkingDir = t.TempDir()
	app.AppConfig.ProvAppMem, app.AppConfig.ProvAppCpuCores = "16384", "16"
	m := &appActionMember{c: cl, app: app}

	if err := m.Act(DeployAction{Kind: ActionRestart}); err != nil {
		t.Fatal(err)
	}
	if orch.refreshed != 1 || orch.pushed != 0 {
		t.Fatalf("a restart without a plan change: refreshed %d pushed %d", orch.refreshed, orch.pushed)
	}
	if err := app.SetSetting("prov-app-memory", "65536"); err != nil {
		t.Fatal(err)
	}
	if !app.configPushPending.Load() {
		t.Fatal("a memory change does not mark the configuration to push")
	}
	if err := m.Act(DeployAction{Kind: ActionRestart}); err != nil {
		t.Fatal(err)
	}
	if orch.pushed != 1 || app.configPushPending.Load() {
		t.Fatalf("the restart after a memory change: pushed %d, still pending %v", orch.pushed, app.configPushPending.Load())
	}
	if err := m.Act(DeployAction{Kind: ActionRestart}); err != nil {
		t.Fatal(err)
	}
	if orch.pushed != 1 {
		t.Fatalf("pushed again without a change: %d", orch.pushed)
	}
	if err := app.SetSetting("prov-app-cpu-cores", "8"); err != nil {
		t.Fatal(err)
	}
	if !app.configPushPending.Load() {
		t.Fatal("a cores change does not mark the configuration to push")
	}
}
