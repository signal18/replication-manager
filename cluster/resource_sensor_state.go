// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"fmt"
	"time"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/state"
)

// resource_sensor_state: a resource sensor that never reports is a tracked state (F7), never only
// a line in its sidecar's log. The sensors (a database's jobs container, an app's sensor sidecar)
// push the cgroup maxima every minute; the graphs, the Resources page and the statement are built
// from those readings. When none arrives, the consumption reads 0 (an app) or the 1-DBU floor (a
// database) everywhere, and nothing said why: on one infrastructure every app sensor failed its
// login for six weeks (repman's name resolved to an address family the sidecar had no route for)
// and the database sensors never found their cgroup.

// resourceSensorGrace: how long an up object may go without any sensor reading before it is a
// state (several sensor intervals, and a fresh start's first push).
const resourceSensorGrace = 10 * time.Minute

// ErrAppSensorSilent: an app's resource sensor has not reported (config domain: an operator fixes
// the sensor or its access to repman).
const ErrAppSensorSilent = "APPERR026"

// checkResourceSensorSilent opens WARN0218 on a server that is up while monitoring-system-resources
// is on and whose sensor never pushed a reading for resourceSensorGrace (a stale reading is
// CheckResourceConsumed's own WARN0218).
func (server *ServerMonitor) checkResourceSensorSilent() {
	cluster := server.ClusterGroup
	if cluster == nil || cluster.Conf == nil || !cluster.Conf.MonitoringSystemResources || server.IsDown() || server.DBUConsumed != nil {
		server.resourceSilentSince = time.Time{}
		return
	}
	now := time.Now()
	if server.resourceSilentSince.IsZero() {
		server.resourceSilentSince = now
		return
	}
	if since := now.Sub(server.resourceSilentSince); since > resourceSensorGrace {
		cluster.SetState("WARN0218", state.State{ErrType: config.LvlWarn, ErrFrom: "MON", ServerUrl: server.URL,
			ErrDesc: fmt.Sprintf(clusterError["WARN0218"], server.URL,
				fmt.Sprintf("no reading received in %s: the DBU sensor of its jobs container never pushed (its cgroup not found, or repman not reachable from it); its consumption is counted at the 1-DBU floor", since.Round(time.Minute)))})
	}
}

// appHasResourceSensor: the app's service carries a resource sensor sidecar (prov_opensvc_app.go:
// an OpenSVC app, monitoring-system-resources on, not an engine that is a monitored server).
func (cluster *Cluster) appHasResourceSensor(app *App) bool {
	return cluster.Conf != nil && cluster.Conf.MonitoringSystemResources && cluster.Orchestrator().Traits().AppResourceSensor &&
		app != nil && app.AppConfig != nil && !app.AppConfig.IsMonitorOnly() && cluster.engineServerOfApp(app) == nil
}

// lastAppSensorReading: the end of the app's last pushed window (APU or, a stateful app, DBU),
// zero when none.
func (cluster *Cluster) lastAppSensorReading(app *App) time.Time {
	var last time.Time
	k := AppKey{Cluster: cluster.Name, App: app.Name, Kind: KindApp}
	if r := cluster.resources.GetAppConsumed(k); r != nil && r.WindowEnd.After(last) {
		last = r.WindowEnd
	}
	if r := cluster.resources.GetStatefulConsumed(k); r != nil {
		at := r.ReceivedAt
		if at.IsZero() {
			at = r.WindowEnd
		}
		if at.After(last) {
			last = at
		}
	}
	return last
}

// checkAppSensors opens APPERR026 on a running app with a sensor sidecar whose last reading is
// older than resourceSensorGrace (or that never pushed for that long), and closes it at the next
// reading.
func (cluster *Cluster) checkAppSensors() {
	if cluster.resources == nil {
		return
	}
	now := time.Now()
	for _, app := range cluster.GetAppsCopy() {
		if app == nil {
			continue
		}
		if !cluster.appHasResourceSensor(app) || app.IsDown() || app.GetState() == stateMaintenance {
			app.setSensorSilentSince(time.Time{})
			app.ResetAppError(ErrAppSensorSilent)
			continue
		}
		last := cluster.lastAppSensorReading(app)
		if !last.IsZero() && now.Sub(last) <= resourceSensorGrace {
			app.setSensorSilentSince(time.Time{})
			app.ResetAppError(ErrAppSensorSilent)
			continue
		}
		since := app.setSensorSilentSince(now)
		if now.Sub(since) <= resourceSensorGrace {
			continue
		}
		what := "never pushed since " + since.UTC().Format(time.RFC3339)
		if !last.IsZero() {
			what = "last reading at " + last.UTC().Format(time.RFC3339)
		}
		app.RecordAppError(ErrAppSensorSilent, state.State{ErrType: "WARN", ErrKey: ErrAppSensorSilent, ErrFrom: "APP", ServerUrl: app.Host,
			ErrDesc: fmt.Sprintf(config.ClusterError[ErrAppSensorSilent], app.GetId(), what)})
	}
}

// setSensorSilentSince keeps the first time the app's sensor was seen silent (zero resets it)
// and returns it.
func (app *App) setSensorSilentSince(t time.Time) time.Time {
	app.Lock()
	defer app.Unlock()
	if t.IsZero() || app.sensorSilentSince.IsZero() {
		app.sensorSilentSince = t
	}
	return app.sensorSilentSince
}

// ScrapeComputeSensors measures the apps and proxies of the cluster from the backend's own
// metrics (ScrapeResourceSensors: the om3 pg metrics of the agents), every 10 ticks.
func (cluster *Cluster) ScrapeComputeSensors() {
	if cluster == nil {
		return
	}
	cluster.serviceOrchestrator().ScrapeResourceSensors()
}
