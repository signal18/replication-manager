// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"sync"
	"testing"
	"time"

	"github.com/signal18/replication-manager/config"
)

// TestAppSensorSilent: an app with a sensor sidecar and no reading for resourceSensorGrace gets
// APPERR026; a fresh reading closes it; an app without a sensor never gets it.
func TestAppSensorSilent(t *testing.T) {
	cl := &Cluster{Name: "dm", Conf: &config.Config{MonitoringSystemResources: true, ProvOrchestrator: config.ConstOrchestratorOpenSVC}, resources: NewResourceManager()}
	app := &App{Name: "valkey1", Host: "valkey1", Port: "6379", State: stateAppRunning, Mutex: &sync.Mutex{}, AppConfig: &config.AppConfig{AppMonitorMode: "redis"}}
	cl.Apps = []*App{app}
	cl.checkAppSensors()
	if _, ok := app.ErrState[ErrAppSensorSilent]; ok {
		t.Fatal("silent for less than the grace: no state yet")
	}
	app.sensorSilentSince = time.Now().Add(-2 * resourceSensorGrace)
	cl.checkAppSensors()
	if _, ok := app.ErrState[ErrAppSensorSilent]; !ok {
		t.Fatalf("silent past the grace: APPERR026 expected, %v", app.ErrState)
	}
	cl.resources.SetAppConsumed(AppKey{Cluster: "dm", App: "valkey1", Kind: KindApp}, &APUReading{WindowEnd: time.Now(), Apu: 1})
	cl.checkAppSensors()
	if _, ok := app.ErrState[ErrAppSensorSilent]; ok {
		t.Fatal("a fresh reading closes APPERR026")
	}
	if appProductStateDomain(ErrAppSensorSilent) != AppProductDomainConfig || config.ClusterError[ErrAppSensorSilent] == "" {
		t.Fatal("APPERR026: config domain, described")
	}
	cl.Conf.MonitoringSystemResources = false
	app.sensorSilentSince = time.Now().Add(-2 * resourceSensorGrace)
	cl.resources.SetAppConsumed(AppKey{Cluster: "dm", App: "valkey1", Kind: KindApp}, nil)
	cl.checkAppSensors()
	if _, ok := app.ErrState[ErrAppSensorSilent]; ok {
		t.Fatal("no sensor (monitoring-system-resources off): no state")
	}
}
