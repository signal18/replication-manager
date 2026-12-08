// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/state"
)

// The disk of an app moved live (the app twin of a database server's disk, #1854): with
// prov-app-dynamic-resource on, a change of prov-app-disk-size moves the app's volumes that
// follow it (its deployment volumes without a size of their own, rendered size = {env.size})
// through the orchestrator's volume resize, the data kept. Without a live path (OpenSVC v2, the
// collector API, a change script, Kubernetes) the app keeps its reprovision, as before. A grow
// the orchestrator refuses is a tracked state of the app (ErrAppDiskResize), cleared by the next
// disk move that goes through; a shrink the orchestrator does not honour leaves the volume above
// the declared size, never a reprovision (it is data).

// ErrAppDiskResize: the orchestrator refused (or did not settle) the move of the app's volumes to
// its declared disk.
const ErrAppDiskResize = "APPERR023"

// errAppDiskStaysAbove: a volume stays above the declared size (the orchestrator does not shrink).
var errAppDiskStaysAbove = errors.New("the orchestrator does not shrink the volume: it stays above the declared disk")

// appDiskVolumes are the names of the app's volumes that follow its disk (prov-app-disk-size):
// its deployment volumes with no size of their own, whose volume#N renders size = {env.size}
// (openSVCAppVolumeSection); the OpenSVC volume object is <namespace>/vol/<name>.
func appDiskVolumes(app *App) []string {
	if app == nil || app.AppConfig == nil || app.AppConfig.Deployment == nil {
		return nil
	}
	var out []string
	for _, v := range app.AppConfig.Deployment.Storages.Volumes {
		if v != nil && strings.TrimSpace(v.Name) != "" && strings.TrimSpace(v.Size) == "" {
			out = append(out, v.Name)
		}
	}
	return out
}

// appDiskGB is a prov-app-disk-size in GB, 0 when it does not parse.
func appDiskGB(value string) int {
	gb, err := config.ParseUnitMeasurementToInt("G,bytes,required", strings.TrimSpace(value), true)
	if err != nil {
		return 0
	}
	return int(gb)
}

// onAppDiskResize moves the app's volumes to its new declared disk, in the background (a volume
// resize is a queued orchestration). It reports whether the move is the live path's: false when
// the app has no live disk move (dynamic resource off, an engine server, no volume following the
// disk) and the caller keeps the reprovision.
func (app *App) onAppDiskResize(oldValue, newValue string) bool {
	cluster := app.ClusterGroup
	if cluster == nil || !cluster.AppLiveResizeEnabled(app) || len(appDiskVolumes(app)) == 0 {
		return false
	}
	oldGB, newGB := appDiskGB(oldValue), appDiskGB(newValue)
	if newGB <= 0 {
		return false
	}
	if newGB == oldGB {
		return true // nothing moves
	}
	go func() {
		defer func() {
			if r := recover(); r != nil {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModApp, config.LvlErr, "App %s: live disk resize panicked: %v", app.Name, r)
			}
		}()
		cluster.resizeAppDisk(app, oldGB, newGB)
	}()
	return true
}

// resizeAppDisk asks the orchestrator to move the app's volumes to newGB and tracks the outcome.
func (cluster *Cluster) resizeAppDisk(app *App, oldGB, newGB int) {
	app.liveResizeMutex.Lock()
	defer app.liveResizeMutex.Unlock()
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModApp, config.LvlInfo,
		"App %s: live disk resize %dGB -> %dGB of %s (prov-app-dynamic-resource)", app.Name, oldGB, newGB, strings.Join(appDiskVolumes(app), ", "))
	applied, err := cluster.resourceResizer().ResizeAppDisk(app, newGB)
	switch {
	case errors.Is(err, errAppDiskStaysAbove):
		app.ResetAppError(ErrAppDiskResize)
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModApp, config.LvlInfo, "App %s: %s", app.Name, err)
	case err != nil:
		app.RecordAppError(ErrAppDiskResize, state.State{ErrType: config.LvlWarn, ErrKey: ErrAppDiskResize, ErrFrom: "APP", ServerUrl: app.Host,
			ErrDesc: fmt.Sprintf(config.ClusterError[ErrAppDiskResize], app.GetId(), strconv.Itoa(oldGB), strconv.Itoa(newGB), err)})
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModApp, config.LvlErr, "App %s: disk resize %dGB -> %dGB refused: %s", app.Name, oldGB, newGB, err)
	case applied:
		app.ResetAppError(ErrAppDiskResize)
	default:
		// no live path on this backend: the disk moves at the reprovision, as before
		if app.effectiveSizingMode() == config.AppSizingModeManual {
			app.SetReprovCookie()
		}
	}
}

// openSVCResizeAppDisk moves each volume of the app that follows its disk to gb: env.size on the
// app's service (what volume#N declares, so a later provision agrees), then the om3 resize action
// on each volume object (openSVCResizeVolume, the database server path). A volume not made yet
// (the app not provisioned) is left to its provision. v3 only, not through the collector API.
func (cluster *Cluster) openSVCResizeAppDisk(app *App, gb int) (bool, error) {
	svc := cluster.OpenSVCConnect()
	if !svc.IsV3() || cluster.Conf.ProvOpensvcUseCollectorAPI {
		return false, nil
	}
	ns, _, _ := strings.Cut(app.ServiceName, "/")
	// the volumes made already: an app not provisioned yet (no service, no volume) takes its
	// declared disk at its provision, nothing to move
	var vols []string
	for _, v := range appDiskVolumes(app) {
		if _, err := svc.GetVolumeSizeV3(ns, v); err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModApp, config.LvlInfo,
				"App %s: volume %s/vol/%s not readable (%s): left to its provision at the declared disk", app.Name, ns, v, err)
			continue
		}
		vols = append(vols, v)
	}
	if len(vols) == 0 {
		return false, nil
	}
	if _, _, _, err := cluster.openSVCWriteObjectKeywords(app.ServiceName, "env", map[string]string{"size": strconv.Itoa(gb) + "g"}); err != nil {
		return false, err
	}
	applied, above := true, false
	for _, v := range vols {
		ok, over, err := cluster.openSVCResizeVolume(ns, v, gb, app.Name)
		if err != nil {
			return false, err
		}
		if over != 0 {
			above = true
		}
		applied = applied && ok
	}
	if above {
		return false, errAppDiskStaysAbove
	}
	return applied, nil
}
