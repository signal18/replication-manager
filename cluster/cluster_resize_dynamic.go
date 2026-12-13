// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017 Signal 18 Cloud SAS
// Authors: Guillaume Lefranc <guillaume@signal18.io>
//          Stephane Varoqui  <stephane@signal18.io>
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/opensvc"
	"github.com/signal18/replication-manager/utils/dbhelper"
	"github.com/signal18/replication-manager/utils/state"
	logsql "github.com/sirupsen/logrus"
	"gopkg.in/ini.v1"
)

// ResizeFeasibility is the verdict returned by the can-change feasibility gate
// (prov-db-dynamic-resource-can-change-script) before any live resize is applied.
type ResizeFeasibility string

const (
	ResizeYes       ResizeFeasibility = "yes"       // resize possible in place
	ResizeNo        ResizeFeasibility = "no"        // not possible, keep current size
	ResizeMigration ResizeFeasibility = "migration" // not in place, needs relocating the instance to a host with capacity
)

// ResourceResizer is the orchestrator capability to resize a running instance's
// provisioned resources (mem/cpu/disk/io) live (T7). Each backend implements it;
// cluster.resourceResizer() selects the right one. A client resize script always
// overrides the native backend (F7).
type ResourceResizer interface {
	// CanConfigResize answers whether the resize is possible: yes (in place), no (keep
	// current size), or migration (needs relocating the instance).
	CanConfigResize(server *ServerMonitor, grow bool) (ResizeFeasibility, error)
	// ConfigResize applies the infra resize live and reports whether it was applied.
	ConfigResize(server *ServerMonitor, grow bool) (bool, error)
	// ResizeDisk grows the server's data volume to gb (prov-db-disk-size). Applied
	// reports whether the orchestrator took the request live; false with no error means
	// the backend has no live path and a reprovision was scheduled instead.
	ResizeDisk(server *ServerMonitor, gb int) (bool, error)
	// ConfigResizeApp moves the container cap of an app (prov-app-memory and
	// prov-app-cpu-cores) live, the app twin of ConfigResize (prov-app-dynamic-resource,
	// app_resize_dynamic.go). False with no error: no live path on this backend, the
	// caller keeps the reprovision.
	ConfigResizeApp(app *App, grow bool) (bool, error)
	// ResizeAppDisk moves the volumes of an app that follow its disk (prov-app-disk-size) to gb
	// live, the app twin of ResizeDisk (app_resize_disk.go). False with no error: no live path
	// on this backend, the caller keeps the reprovision.
	ResizeAppDisk(app *App, gb int) (bool, error)
}

// scriptResizer is the client-overridable backend (F7): used in every
// orchestrator case when prov-db-dynamic-resource-change-script is set.
type scriptResizer struct{ cluster *Cluster }

func (r scriptResizer) CanConfigResize(server *ServerMonitor, grow bool) (ResizeFeasibility, error) {
	return r.cluster.RunDynamicResourceCanChangeScript(server, grow)
}

func (r scriptResizer) ConfigResize(server *ServerMonitor, grow bool) (bool, error) {
	if r.cluster.Conf.ProvDBDynamicResourceChangeScript == "" {
		// No client script set: cannot resize the infra live here — schedule a
		// restart so the new size applies on the next boot (never grow DB memory
		// over an un-resized cgroup).
		r.cluster.LogModulePrintf(r.cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo,
			"no prov-db-dynamic-resource-change-script set, scheduling restart on %s", server.URL)
		server.SetRestartCookie()
		return false, nil
	}
	if err := r.cluster.RunDynamicResourceChangeScript(server, grow); err != nil {
		return false, err
	}
	return true, nil
}

// ConfigResizeApp: the change script resizes a database server (its arguments are a
// server's host and port, its values the prov-db-* plan); an app keeps its reprovision.
func (r scriptResizer) ConfigResizeApp(app *App, grow bool) (bool, error) {
	return false, nil
}

// ResizeAppDisk: no live disk move through the change script (it resizes a server); the app
// keeps its reprovision.
func (r scriptResizer) ResizeAppDisk(app *App, gb int) (bool, error) { return false, nil }

func (r scriptResizer) ResizeDisk(server *ServerMonitor, gb int) (bool, error) {
	r.cluster.LogModulePrintf(r.cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo,
		"no live disk resize through the change script, scheduling reprovision on %s", server.URL)
	server.SetReprovCookieFor(ReprovReasonDiskSize)
	return false, nil
}

// openSVCResizer resizes the container cgroup live through the OpenSVC PG update
// API (om3 v3). The client can-change script (if any) still gates feasibility.
type openSVCResizer struct{ cluster *Cluster }

func (r openSVCResizer) CanConfigResize(server *ServerMonitor, grow bool) (ResizeFeasibility, error) {
	return r.cluster.RunDynamicResourceCanChangeScript(server, grow)
}

func (r openSVCResizer) ConfigResize(server *ServerMonitor, grow bool) (bool, error) {
	return r.cluster.openSVCResize(server, grow)
}

func (r openSVCResizer) ConfigResizeApp(app *App, grow bool) (bool, error) {
	return r.cluster.openSVCResizeApp(app)
}

func (r openSVCResizer) ResizeDisk(server *ServerMonitor, gb int) (bool, error) {
	return r.cluster.openSVCResizeDisk(server, gb)
}

func (r openSVCResizer) ResizeAppDisk(app *App, gb int) (bool, error) {
	return r.cluster.openSVCResizeAppDisk(app, gb)
}

// restartResizer has no live resize path: it schedules a restart so the new size
// applies on the next boot (K8s in-place not wired yet, or an orchestrator with
// no live-resize primitive). Returns applied=false so the DB memory is not raised
// over a cgroup that has not grown.
type restartResizer struct {
	cluster *Cluster
	reason  string
}

func (r restartResizer) CanConfigResize(server *ServerMonitor, grow bool) (ResizeFeasibility, error) {
	return r.cluster.RunDynamicResourceCanChangeScript(server, grow)
}

func (r restartResizer) ConfigResize(server *ServerMonitor, grow bool) (bool, error) {
	r.cluster.LogModulePrintf(r.cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo,
		"%s, scheduling restart on %s", r.reason, server.URL)
	server.SetRestartCookie()
	return false, nil
}

func (r restartResizer) ConfigResizeApp(app *App, grow bool) (bool, error) {
	return false, nil
}

func (r restartResizer) ResizeAppDisk(app *App, gb int) (bool, error) { return false, nil }

func (r restartResizer) ResizeDisk(server *ServerMonitor, gb int) (bool, error) {
	r.cluster.LogModulePrintf(r.cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo,
		"%s, scheduling reprovision on %s for the disk", r.reason, server.URL)
	server.SetReprovCookieFor(ReprovReasonDiskSize)
	return false, nil
}

// resourceResizer returns the resizer for this cluster. A client change-script
// overrides in every orchestrator case (F7); otherwise the native per-orchestrator
// backend is used, following the prov.go orchestrator idiom (T7).
func (cluster *Cluster) resourceResizer() ResourceResizer {
	if cluster.resizerOverride != nil {
		return cluster.resizerOverride // tests
	}
	if cluster.Conf.ProvDBDynamicResourceChangeScript != "" {
		return scriptResizer{cluster}
	}
	switch cluster.GetOrchestrator() {
	case config.ConstOrchestratorOpenSVC:
		return openSVCResizer{cluster}
	case config.ConstOrchestratorKubernetes:
		// k8sResizer = native in-place Pod resize (cluster_resize_k8s.go), memory and
		// cpu in one patch. Selected only when the Pod actually carries the
		// Requests == Limits pair, i.e. prov-db-docker-run-args-limit is on
		// (k8sDatabaseContainerResources) -- the same opt-in that puts --memory/--cpus
		// on OpenSVC's container run_args; an uncapped Pod has nothing to resize and
		// keeps the script/restart path. The memory limit is the one OpenSVC renders on
		// container#db (GetDBContainerMemoryCapMB, k8sDatabaseMemoryMiB).
		if cluster.Conf.ProvDBDockerRunArgsLimit {
			return k8sResizer{cluster}
		}
		return scriptResizer{cluster}
	case config.ConstOrchestratorOnPremise, config.ConstOrchestratorLocalhost, config.ConstOrchestratorSlapOS:
		// For now these resize only through the client change-script; scriptResizer
		// falls back to a restart when no script is set.
		return scriptResizer{cluster}
	default:
		return restartResizer{cluster, "no live resource resize for this orchestrator"}
	}
}

// openSVCConfigSettleTimeout bounds the wait for an om3 node to LOAD a config we just
// pushed (WaitObjectConfigSettledV3). The reload is normally sub-second; 30s is a guard.
const openSVCConfigSettleTimeout = 30 * time.Second

// OpenSVCCPUQuotaKeyword renders `cores` as an om3 pg_cpu_quota value meaning exactly
// that many cores. Measured on om3 rc43 (s18-fr-4, 32 threads, 2026-10-06, systemd
// CPUQuotaPerSecUSec read back after `instance pg update`): "200%" = 2 cores, "100%@2" =
// 2 cores, "200%@1" = 2 cores, "100%@all" = 32 cores, "200%@all" = 64 cores -- the percent
// is of ONE core and "@N" multiplies it by N, "@all" by the node's thread count. The
// previous rendering "<cores*100>%@all" (written against the rc20-rc36 convention, where
// "@all" cancelled a division by maxCpus) therefore capped nothing on a 32-core node: belair
// and mahebourg ran uncapped on preprod. Returns "" for a non-positive value.
func OpenSVCCPUQuotaKeyword(cores float64) string {
	if cores <= 0 {
		return ""
	}
	return fmt.Sprintf("%d%%", int(math.Round(cores*100)))
}

// openSVCApplyPGKeywords writes process-group (cgroup) keywords into the service
// DEFAULT section, waits for the node to LOAD the new config, then re-applies the
// limits live via the om3 pg update action -- no restart. Shared by the memory and
// cpu live resizes. v3 only (the caller checks IsV3).
func (cluster *Cluster) openSVCApplyPGKeywords(server *ServerMonitor, kv map[string]string) error {
	return cluster.openSVCApplyServicePGKeywords(server.ServiceName, []string{server.Agent}, kv)
}

// openSVCApplyServicePGKeywords is openSVCApplyPGKeywords for any service and the nodes
// its instances run on: a database server has one, a flex app one per agent. Every node is
// attempted; the errors come back together.
func (cluster *Cluster) openSVCApplyServicePGKeywords(serviceName string, nodes []string, kv map[string]string) error {
	svc := cluster.OpenSVCConnect()
	// 1. Write the PG keywords into the service config.
	ns, kind, svcname, err := cluster.openSVCWriteObjectKeywords(serviceName, "DEFAULT", kv)
	if err != nil {
		return err
	}
	var errs []error
	for _, node := range nodes {
		if err := cluster.openSVCSettleAndPGUpdate(svc, ns, kind, svcname, node); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// openSVCSettleAndPGUpdate applies the pg keywords already written to the object on one
// node: the pg update reads the node's LOADED config; fired right after the PUT it would
// re-apply the previous limits (#1792), so it waits for the reload first.
func (cluster *Cluster) openSVCSettleAndPGUpdate(svc opensvc.Collector, ns, kind, svcname, node string) error {
	if err := svc.WaitObjectConfigSettledV3(node, ns, kind, svcname, openSVCConfigSettleTimeout); err != nil {
		return err
	}
	if err := svc.PGUpdateInstanceV3(node, ns+"/"+kind+"/"+svcname, ""); err != nil {
		return fmt.Errorf("pg update on %s: %w", node, err)
	}
	return nil
}

// openSVCWriteServiceKeywords rewrites keywords of one section of the server's service
// config and PUTs it back (the om3 config is the source of truth; the daemon reloads it).
// Returns the namespace, kind and name of the service for the caller's next action.
func (cluster *Cluster) openSVCWriteServiceKeywords(server *ServerMonitor, section string, kv map[string]string) (ns, kind, svcname string, err error) {
	return cluster.openSVCWriteObjectKeywords(server.ServiceName, section, kv)
}

// openSVCWriteObjectKeywords is openSVCWriteServiceKeywords for any object path
// (<namespace>/<kind>/<name>): a database server's service, an app's.
func (cluster *Cluster) openSVCWriteObjectKeywords(serviceName string, section string, kv map[string]string) (ns, kind, svcname string, err error) {
	return cluster.openSVCEditObjectConfig(serviceName, func(cfg *ini.File) bool {
		for k, v := range kv {
			cfg.Section(section).Key(k).SetValue(v)
		}
		return true
	})
}

// openSVCEditObjectConfig reads the configuration of the object <namespace>/<kind>/<name>,
// lets edit change it, and writes it back when edit reports a change (UpdateObjectV3, the
// whole file): the one read-modify-write of an om3 object's configuration.
func (cluster *Cluster) openSVCEditObjectConfig(serviceName string, edit func(cfg *ini.File) bool) (ns, kind, svcname string, err error) {
	svc := cluster.OpenSVCConnect()
	svcparts := strings.SplitN(serviceName, "/", 3)
	if len(svcparts) != 3 {
		return "", "", "", fmt.Errorf("invalid service name %q, expected namespace/kind/name", serviceName)
	}
	ns, kind, svcname = svcparts[0], svcparts[1], svcparts[2]
	raw, err := svc.GetObjectConfigFileV3(ns, kind, svcname)
	if err != nil {
		return ns, kind, svcname, err
	}
	cfg, err := ini.LoadSources(ini.LoadOptions{IgnoreInlineComment: true}, bytes.NewReader(raw))
	if err != nil {
		return ns, kind, svcname, fmt.Errorf("failed to parse service config for %s: %w", serviceName, err)
	}
	if !edit(cfg) {
		return ns, kind, svcname, nil
	}
	var buf bytes.Buffer
	if _, err = cfg.WriteTo(&buf); err != nil {
		return ns, kind, svcname, err
	}
	if _, err = svc.UpdateObjectV3(ns, kind, svcname, buf.Bytes()); err != nil {
		return ns, kind, svcname, err
	}
	return ns, kind, svcname, nil
}

// openSVCResizeDisk moves the server's data volume live (#1854): env.size on the service
// (what volume#01 declares, so a later provision agrees) then the om3 resize action on the
// volume object <ns>/vol/<svcname>, which writes the size into the volume config and moves
// the chain down to the head dataset. Up or down: rc40 grows only, so a shrink comes back
// with the volume untouched and is tracked (WARN0221) until the om3 release that lowers a
// quota down to the used data. The cap that the tree really gets follows the zfs quota
// keyword and moves with that same release; until then the action moves the head's
// refquota. v3 only: v2 has no resize action, reprovision instead.
func (cluster *Cluster) openSVCResizeDisk(server *ServerMonitor, gb int) (bool, error) {
	svc := cluster.OpenSVCConnect()
	if !svc.IsV3() {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo,
			"OpenSVC v2 has no volume resize, scheduling reprovision on %s", server.URL)
		server.SetReprovCookieFor(ReprovReasonDiskSize)
		return false, nil
	}
	size := strconv.Itoa(gb) + "g"
	ns, _, svcname, err := cluster.openSVCWriteServiceKeywords(server, "env", map[string]string{"size": size})
	if err != nil {
		return false, err
	}
	applied, above, err := cluster.openSVCResizeVolume(svc, ns, svcname, gb, server.URL)
	if err != nil {
		return false, err
	}
	if above != 0 {
		// rc40 grows only: the declaration moved (env.size), the volume did not -- tracked as
		// WARN0221 until the om3 release that lowers a quota down to the used data
		server.DiskResizeRefused = nil
		server.DiskQuotaAbove = &DiskQuotaAbove{DeclaredGB: gb, VolumeBytes: above, Since: time.Now()}
		return false, nil
	}
	if applied {
		server.DiskQuotaAbove = nil
	}
	return applied, nil
}

// openSVCResizeVolume moves the om3 volume object <ns>/vol/<volname> to gb (its resize action,
// a queued orchestration followed through the instance monitors): a database server's volume
// (openSVCResizeDisk) or an app's (openSVCResizeAppDisk). above is the volume's size in bytes
// when it stays above the size asked (rc40 grows only: a shrink answered "resize only grows",
// or idle with the volume untouched; -1 when its size could not be read), 0 otherwise. A
// refusal ("resize failed") or a resize that does not settle is an error. who names the owner
// in the logs.
func (cluster *Cluster) openSVCResizeVolume(svc opensvc.Collector, ns, volname string, gb int, who string) (applied bool, above int64, err error) {
	return cluster.openSVCResizeVolumeTo(svc, ns, volname, strconv.Itoa(gb)+"g", int64(gb)*1024*1024*1024, who)
}

// openSVCResizeVolumeTo is openSVCResizeVolume for any size: size as om3 reads it ("2g",
// "512m"), want the same in bytes (a volume of a pushed service definition, whose size is
// not always whole GB: openSVCGrowDefinitionVolumes). svc is the caller's connection.
func (cluster *Cluster) openSVCResizeVolumeTo(svc opensvc.Collector, ns, volname, size string, want int64, who string) (applied bool, above int64, err error) {
	id, err := svc.ResizeVolumeV3(ns, volname, size)
	if err != nil {
		// rc40 answers a shrink with 400 "<vol> is configured to hold Xgi, and a resize
		// only grows": not a refusal of the move but the orchestrator not shrinking yet
		if strings.Contains(err.Error(), "resize only grows") {
			volBytes, verr := svc.GetVolumeSizeV3(ns, volname)
			if verr != nil || volBytes == 0 {
				volBytes = -1
			}
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo,
				"OpenSVC volume %s/vol/%s stays at %s above the declared %s on %s: the orchestrator does not shrink yet", ns, volname, humanBytes(volBytes), size, who)
			return false, volBytes, nil
		}
		return false, 0, err
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo,
		"OpenSVC volume resize queued on %s: %s/vol/%s -> %s (orchestration %s)", who, ns, volname, size, id)
	// The action is a queued orchestration: read its outcome from the instance monitors
	// so a refusal is tracked (WARN0226 for a server), not assumed applied.
	outcome, err := svc.WaitVolumeResizeV3(ns, volname, openSVCVolumeResizeTimeout)
	if err != nil {
		return false, 0, fmt.Errorf("resize queued (%s) but its outcome could not be read: %w", id, err)
	}
	switch outcome {
	case "idle":
		// Read the size back: rc40's action grows only ("asking for less is nothing to
		// do"), so a shrink comes back "idle" with the volume untouched.
		if volBytes, verr := svc.GetVolumeSizeV3(ns, volname); verr == nil && volBytes > want {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo,
				"OpenSVC volume %s/vol/%s stays at %s above the declared %s on %s: the orchestrator does not shrink yet", ns, volname, humanBytes(volBytes), size, who)
			return false, volBytes, nil
		}
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo,
			"OpenSVC volume resize done on %s: %s/vol/%s is %s", who, ns, volname, size)
		return true, 0, nil
	case "resize failed":
		return false, 0, fmt.Errorf("the orchestrator's instance resize of %s/vol/%s to %s failed (see: om %s/vol/%s logs)", ns, volname, size, ns, volname)
	default:
		return false, 0, fmt.Errorf("the resize of %s/vol/%s to %s did not settle within %s (orchestration %s)", ns, volname, size, openSVCVolumeResizeTimeout, id)
	}
}

// openSVCVolumeResizeTimeout bounds how long a disk step waits for the queued volume
// resize to settle: a zfs refquota move is instantaneous, a replicated chain a few seconds.
const openSVCVolumeResizeTimeout = 60 * time.Second

// openSVCResize moves the container MEMORY cap on the om3 PG slice live (pg_mem_limit
// + pg update) — no restart. Only available on OpenSVC v3 (pg update is a v3 action);
// on v2 it falls back to a restart. Grow safety is enforced by the caller ordering
// (infra before the DB memory raise).
func (cluster *Cluster) openSVCResize(server *ServerMonitor, grow bool) (bool, error) {
	if cluster.Conf.ProvDBDockerRunArgsLimit {
		// the container is capped at the docker scope (--memory in its run args, WARN0214): a
		// pg_mem_limit on the om3 slice would not raise that cap, and reporting the resize applied
		// would grow the database's buffers (innodb_buffer_pool_size) inside the unchanged cap: an
		// OOM. Not applied: the new size takes effect at a restart (the run args rendered again),
		// as the cpu path does (ResizeDynamicResources: OpenSVC && !ProvDBDockerRunArgsLimit).
		cluster.CheckDynamicResourceDeploymentReady()
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlWarn,
			"Live memory resize not applied on %s: the container's memory is capped by its docker run args (prov-db-docker-run-args-limit), which a live cgroup change does not move; the database memory is kept as it is and a restart is scheduled to apply the new size", server.URL)
		server.SetRestartCookie()
		return false, nil
	}
	svc := cluster.OpenSVCConnect()
	if !svc.IsV3() {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo,
			"OpenSVC v2 has no live pg update, scheduling restart on %s", server.URL)
		server.SetRestartCookie()
		return false, nil
	}
	memMB, err := config.ParseUnitMeasurementToInt("M,bytes,required", cluster.Conf.ProvMem, true)
	if err != nil {
		return false, err
	}
	kv := map[string]string{"pg_mem_limit": strconv.FormatInt(int64(memMB)*1024*1024, 10)}
	if err := cluster.openSVCApplyPGKeywords(server, kv); err != nil {
		return false, err
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo,
		"OpenSVC live cgroup resize applied on %s (pg_mem_limit=%dMB)", server.URL, memMB)
	return true, nil
}

// openSVCResizeCPU moves the container CPU cap on the om3 PG slice live (pg_cpu_quota
// + pg update), the cpu twin of openSVCResize. Only meaningful when the cap lives on
// the slice (prov-db-docker-run-args-limit off, see WARN0214): under a docker --cpus
// cap the tighter docker scope binds and the slice change has no effect.
func (cluster *Cluster) openSVCResizeCPU(server *ServerMonitor) error {
	if _, err := strconv.ParseFloat(cluster.Conf.ProvCores, 64); err != nil {
		return fmt.Errorf("invalid prov-db-cpu-cores %q", cluster.Conf.ProvCores)
	}
	// the slice cap is the plan's contract (tier x cores per DBU), never below the
	// technical cores the resize just moved (GetDBContainerCPUCapCores)
	// in logical CPUs on the server's node: an SMT node gets threads-per-core/gain per core (smt.go)
	cores := cluster.cpuQuotaCoresOnNode(serverNode(server), cluster.GetDBContainerCPUCapCores())
	q := OpenSVCCPUQuotaKeyword(cores)
	if err := cluster.openSVCApplyPGKeywords(server, map[string]string{"pg_cpu_quota": q}); err != nil {
		return err
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo,
		"OpenSVC live cgroup resize applied on %s (pg_cpu_quota=%s = %.2f cores)", server.URL, q, cores)
	return nil
}

// resizeDimension is the provisioned resource that changed; each drives its own
// SET GLOBALs. A memory change must not re-apply io tuning and vice-versa.
type resizeDimension int

const (
	resizeMemory resizeDimension = iota // prov-db-memory
	resizeIO                            // prov-db-disk-iops
	resizeCPU                           // prov-db-cpu-cores
	resizeDisk                          // prov-db-disk-size (the configuration follows the measured datadir; no live volume resize yet)
)

func (dim resizeDimension) String() string {
	switch dim {
	case resizeMemory:
		return "memory"
	case resizeIO:
		return "io"
	case resizeDisk:
		return "disk"
	case resizeCPU:
		return "cpu"
	}
	return "unknown"
}

// logResize appends one structured event to the rotating resource_resize.log
// (JSON, one event per line). It records the paramétré-axis change so that (a) the
// BO can reconcile it against the DBU (autorisé/facturé), and (b) the workload
// plugin can decide whether to return the freed resources to the shared pool or
// reclaim from it (consommé vs autorisé).
func (cluster *Cluster) logResize(server *ServerMonitor, dim resizeDimension, grow, applied bool, feas ResizeFeasibility, statements []string) {
	if cluster.ResourceResizeLog == nil {
		return
	}
	dir := "shrink"
	if grow {
		dir = "grow"
	}
	cluster.ResourceResizeLog.WithFields(logsql.Fields{
		"cluster":      cluster.Name,
		"server":       server.URL,
		"dimension":    dim.String(),
		"direction":    dir,
		"applied":      applied,
		"feasibility":  string(feas),
		"orchestrator": cluster.GetOrchestrator(),
		"prov_mem":     cluster.Conf.ProvMem,
		"prov_cores":   cluster.Conf.ProvCores,
		"prov_iops":    cluster.Conf.ProvIops,
		"statements":   statements,
	}).Info("resource resize")
}

// resizeMemorySQL builds the memory-driven SET GLOBALs, valued from the
// configurator % model. Anti-OOM ordered: grow puts the buffer pool LAST (after
// the cgroup grew), shrink puts it FIRST (freeing memory before the cgroup
// shrinks). max_connections is deliberately NOT here: the connection count is
// client workload, not ours to cap.
func (server *ServerMonitor) resizeMemorySQL(grow bool) []string {
	cfg := &server.ClusterGroup.Configurator
	bufferPool := fmt.Sprintf("SET GLOBAL innodb_buffer_pool_size = %s*1024*1024", cfg.GetConfigInnoDBBPSize())

	others := []string{
		fmt.Sprintf("SET GLOBAL key_buffer_size = %s*1024*1024", cfg.GetConfigMyISAMKeyBufferSize()),
		// per-thread buffers, %-driven from the threads budget × prov-db-memory-threaded-pct
		fmt.Sprintf("SET GLOBAL tmp_table_size = %s*1024*1024", cfg.GetConfigTmpTableSize()),
		fmt.Sprintf("SET GLOBAL max_heap_table_size = %s*1024*1024", cfg.GetConfigTmpTableSize()),
		fmt.Sprintf("SET GLOBAL join_buffer_size = %s*1024*1024", cfg.GetConfigJoinBufferSize()),
	}
	if server.IsMariaDB() {
		// join_buffer_space_limit (total join memory per query) + mrr_buffer_size
		// (Multi-Range Read / BKA, the modern indexed-join buffer) are MariaDB-only.
		others = append(others,
			fmt.Sprintf("SET GLOBAL join_buffer_space_limit = %s*1024*1024", cfg.GetConfigJoinBufferSpaceLimit()),
			fmt.Sprintf("SET GLOBAL mrr_buffer_size = %s*1024*1024", cfg.GetConfigMRRBufferSize()))
		// max_session_mem_used: the native per-session cap (#1749). MariaDB-only —
		// MySQL/Percona do not have it and would error 1193. 0 = disabled (threads:0
		// share) — leave MariaDB's unlimited default untouched.
		if v := cfg.GetConfigMaxSessionMemUsedMB(); v > 0 {
			others = append(others, fmt.Sprintf("SET GLOBAL max_session_mem_used = %d*1024*1024", v))
		}
	}
	// query_cache_size: 0 = off by default (never silently enable it), and the
	// query cache was removed in MySQL/Percona 8.0, so skip it there.
	mysql8 := server.IsMySQL() && server.DBVersion != nil && server.DBVersion.Major >= 8
	if qc := cfg.GetConfigQueryCacheSize(); qc != "0" && !mysql8 {
		others = append(others, fmt.Sprintf("SET GLOBAL query_cache_size = %s*1024*1024", qc))
	}

	// The redo log is NOT in this list: applyRedoLogResize runs it on its own, after
	// these statements, so its failure is seen and falls back to the restart cookie
	// (ExecScriptSQL only reports error 1238).
	if grow {
		return append(others, bufferPool)
	}
	return append([]string{bufferPool}, others...)
}

// applyRedoLogResize makes the redo log follow the memory model (BP/4 as a power of
// two, #1749) right after the memory statements, on both grow and shrink (a redo
// shrink waits for the checkpoint and must not sit in front of the memory release).
// Releases that resize it online get the statement, executed on its own and read
// back; any failure, or a runtime that did not take the value, falls back to the
// restart cookie, so a silently failed resize can never leave an oversized redo in a
// shrunk cgroup. Older releases get the cookie straight away. Returns the statement
// issued, for the resize log.
func (server *ServerMonitor) applyRedoLogResize() []string {
	cluster := server.ClusterGroup
	stmt, live := server.redoLogResizeSQL()
	if !live {
		if server.redoLogRestartOnly() {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo,
				"Redo log of %s follows the memory step at the next restart (release cannot resize it live)", server.URL)
			server.SetRestartCookie()
		}
		return nil
	}
	if server.Conn == nil || server.State == stateFailed {
		return nil
	}
	if _, err := server.Conn.Exec(stmt); err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlWarn,
			"Live redo log resize failed on %s, scheduling restart: %s: %s", server.URL, stmt, err)
		server.SetRestartCookie()
		return []string{stmt}
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Apply dynamic config: %s", stmt)
	// Read the value back: the variable reflects the new size at once on both flavors
	// (MySQL/Percona finish the file move asynchronously, the capacity is set).
	name := "INNODB_LOG_FILE_SIZE"
	if server.DBVersion.IsMySQLOrPercona() {
		name = "INNODB_REDO_LOG_CAPACITY"
	}
	wantMB, _ := strconv.ParseInt(cluster.Configurator.GetConfigInnoDBLogFileSize(), 10, 64)
	got, _, err := dbhelper.GetVariableByName(server.Conn, name, server.DBVersion)
	if gotBytes, perr := strconv.ParseInt(got, 10, 64); err != nil || perr != nil || gotBytes != wantMB*1024*1024 {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlWarn,
			"Live redo log resize on %s not taken (%s=%s, wanted %dMB), scheduling restart", server.URL, name, got, wantMB)
		server.SetRestartCookie()
	}
	return []string{stmt}
}

// redoLogResizeSQL returns the live redo-log resize statement valued from the
// configurator (GetConfigInnoDBLogFileSize, MB) and true when the release resizes
// the redo online: MariaDB 10.9+ (innodb_log_file_size became dynamic, MDEV-27812),
// MySQL/Percona 8.0.30+ (innodb_redo_log_capacity; innodb_log_file_size is
// deprecated there). False otherwise: the generated config already carries the new
// size, a restart applies it.
func (server *ServerMonitor) redoLogResizeSQL() (string, bool) {
	v := server.DBVersion
	if v == nil {
		return "", false
	}
	mb := server.ClusterGroup.Configurator.GetConfigInnoDBLogFileSize()
	switch {
	case v.IsMariaDB() && v.GreaterEqual("10.9"):
		return fmt.Sprintf("SET GLOBAL innodb_log_file_size = %s*1024*1024", mb), true
	case v.IsMySQLOrPercona() && v.GreaterEqual("8.0.30"):
		return fmt.Sprintf("SET GLOBAL innodb_redo_log_capacity = %s*1024*1024", mb), true
	}
	return "", false
}

// redoLogRestartOnly is true when the release is known and cannot resize the redo
// log online: a memory step then leaves the redo at its boot-time size until the
// next restart, which the caller signals with the restart cookie.
func (server *ServerMonitor) redoLogRestartOnly() bool {
	if server.DBVersion == nil {
		return false
	}
	_, live := server.redoLogResizeSQL()
	return !live
}

// resizeIOSQL builds the iops-driven SET GLOBALs. io capacity is settable on both
// flavors; the InnoDB io threads are dynamic on MariaDB (verified 11.4) but
// restart-only on MySQL/Percona, hence the MariaDB gate.
func (server *ServerMonitor) resizeIOSQL() []string {
	cfg := &server.ClusterGroup.Configurator
	sql := []string{
		fmt.Sprintf("SET GLOBAL innodb_io_capacity = %s", cfg.GetConfigInnoDBIOCapacity()),
		fmt.Sprintf("SET GLOBAL innodb_io_capacity_max = %s", cfg.GetConfigInnoDBIOCapacityMax()),
		fmt.Sprintf("SET GLOBAL innodb_max_dirty_pages_pct = %s", cfg.GetConfigInnoDBMaxDirtyPagePct()),
		fmt.Sprintf("SET GLOBAL innodb_max_dirty_pages_pct_lwm = %s", cfg.GetConfigInnoDBMaxDirtyPagePctLwm()),
	}
	// innodb_write_io_threads is iops-driven and dynamic on MariaDB (restart-only
	// on MySQL/Percona, hence the gate). read_io_threads is cores-driven -> CPU;
	// purge_threads is a fixed constant, so neither belongs here.
	if server.IsMariaDB() {
		sql = append(sql, fmt.Sprintf("SET GLOBAL innodb_write_io_threads = %s", cfg.GetConfigInnoDBWriteIoThreads()))
	}
	return sql
}

// resizeCPUSQL builds the cores-driven SET GLOBALs. The real CPU-concurrency lever
// is thread_pool_size (thread_handling=pool-of-threads): MariaDB defaults it to the
// HOST core count (not cgroup-aware), so it must be pinned to the cpu allocation and
// re-tuned on a resize. It is a dynamic GLOBAL, harmless when thread_handling=
// one-thread-per-connection. innodb_read_io_threads is also cores-driven and dynamic
// on MariaDB (restart-only on MySQL, hence the gate).
func (server *ServerMonitor) resizeCPUSQL() []string {
	cfg := &server.ClusterGroup.Configurator
	if server.IsMariaDB() {
		return []string{
			fmt.Sprintf("SET GLOBAL thread_pool_size = %s", cfg.GetConfigThreadPoolSize(server.ClusterGroup.HasSemiSyncObserved())),
			fmt.Sprintf("SET GLOBAL innodb_read_io_threads = %s", cfg.GetConfigInnoDBReadIoThreads()),
		}
	}
	return nil
}

// ResizeDynamicResources applies a live resource resize to every monitored server,
// gated by prov-db-dynamic-resource. It sequences the infra resize (orchestrator
// backend, via resourceResizer) and the DB resize (SET GLOBAL) anti-OOM:
//   - grow: check feasibility -> infra grow (must report applied) -> raise DB memory
//   - shrink: lower DB memory first -> infra shrink
//
// On a "no"/"migration" verdict, or when the infra could not resize live, the DB
// memory is not raised (never OOM). Restart-only SET GLOBALs (error 1238) fall
// back to a restart cookie.
// dynamicResizeWindowMinutes is how long the daily window stays open after
// prov-db-dynamic-resize-daily-time, so the driver can WAIT for an off-peak dbjob (backups run
// at the same hour) to finish before resizing, instead of skipping the day.
const dynamicResizeWindowMinutes = 60

// isDynamicResizeDailyWindowNow reports whether the server-local clock is within the daily
// window [prov-db-dynamic-resize-daily-time (HH:MM), + dynamicResizeWindowMinutes). The width
// gives the driver time to wait out a running job; the once-per-day guard (LastDynamicResizeDay)
// still applies it at most once. An empty/invalid time never matches.
func (cluster *Cluster) isDynamicResizeDailyWindowNow() bool {
	t, err := time.Parse("15:04", strings.TrimSpace(cluster.Conf.ProvDBDynamicResizeDailyTime))
	if err != nil {
		return false
	}
	now := time.Now()
	start := t.Hour()*60 + t.Minute()
	cur := now.Hour()*60 + now.Minute()
	return cur >= start && cur < start+dynamicResizeWindowMinutes
}

// resizeServers lists the servers a resize of this cluster may act on: its own, never a
// replica of another cluster that this cluster's topology lists (a child or staging
// cluster replicating from it, SourceClusterName != cluster.Name). That server belongs
// to its own cluster, which sizes it from its own plan through its own orchestrator
// service; resizing it from here would apply this cluster's targets and address this
// cluster's service of the same name. A server with no source cluster known is this
// cluster's own (the rule of the PostgreSQL election, cluster_fail_postgres.go).
func (cluster *Cluster) resizeServers() []*ServerMonitor {
	return cluster.ownServers()
}

// restoreInFlight names a server of this cluster being restored or reseeded (a reseed, a
// flashback, a restore of a backup: its stream or its load), "" when none: no resource shrink
// while it runs (#2557).
func (cluster *Cluster) restoreInFlight() string {
	for _, s := range cluster.resizeServers() {
		if s == nil {
			continue
		}
		if info, _ := s.reseedInfo.Load().(*ReseedProgress); s.HasAnyReseedingState() || info != nil {
			return s.URL
		}
	}
	return ""
}

// anyServerRunningJobs reports whether a dbjob (backup, optimize, reseed, ...) is executing on
// any monitored server — the gate that keeps a live resize from colliding with a job.
func (cluster *Cluster) anyServerRunningJobs() bool {
	for _, s := range cluster.resizeServers() {
		if s != nil && s.IsRunningJobs {
			return true
		}
	}
	return false
}

// dynamicMemoryResizeApplyAllowedNow gates the APPLY step of a live MEMORY resize on the
// timing policy. scale-speed (default): always allowed, apply immediately (its cadence is the
// prov-db-scale-*-speed timeframe upstream). daily-time: allowed only inside the daily window,
// so any InnoDB buffer-pool-resize stall is contained to an off-peak hour; outside the window
// the apply is skipped and DriveDailyDynamicResize re-applies it when the window opens.
// CPU/IO tuning never routes through here (no stall), so it is unaffected by the policy.
func (cluster *Cluster) dynamicMemoryResizeApplyAllowedNow() bool {
	if cluster.Conf.ProvDBDynamicResizePolicy != config.ConstResizePolicyDailyTime {
		return true
	}
	return cluster.isDynamicResizeDailyWindowNow()
}

// resourceManagerAllowsGrow is the ResourceManager AUTHORITY gate on a live grow (step 1 of
// wiring the resize to the pool). Growth WITHIN the plan is always allowed and skips the gate.
// Growth PAST the plan is gated on two things, in order: the commercial overcommit budget
// (CanGrowBeyondPlan, prov-db-overcommit-pct) and -- when the node's physical capacity is known
// -- the free pool on that node (the usable ceiling must cover the per-agent consumed plus the
// extra DBU this grow claims over the plan, so we never physically exceed the metal). Best
// effort: no manager, or unknown capacity, does not block. Returns allowed + a short reason.
func (cluster *Cluster) resourceManagerAllowsGrow(server *ServerMonitor) (bool, string) {
	if cluster.resources == nil {
		return true, ""
	}
	return cluster.resourceManagerAllowsGrowTo(server, cluster.GetConfigDBUPerNode().Dbu) // the config target, per node
}

// resourceManagerAllowsGrowTo is resourceManagerAllowsGrow for an EXPLICIT per-node target (the
// projection of a config the caller has not applied yet -- the dynamic +1 step deciding whether
// it may go past the plan). Same three gates: overcommit envelope, node free pool, client hook.
func (cluster *Cluster) resourceManagerAllowsGrowTo(server *ServerMonitor, target float64) (bool, string) {
	if ok, reason := cluster.resourceManagerGrowCheck(server, target); !ok {
		return false, reason
	}
	if cluster.resources == nil || target <= cluster.GetPlanDBUPerNode().Dbu {
		return true, "" // within the contract -- always free, never gated, no hook
	}
	// The RM has GRANTED the borrow (target > plan, budget + pool OK). Fire the per-service
	// client over-plan hook; a veto (non-zero exit) refuses the borrow.
	return cluster.RunResourceRaisedOverPlanScript(server, cluster.GetPlanDBUPerNode().Dbu, target)
}

// resourceManagerGrowCheck is the DECISION half of the over-plan gate, side-effect free:
// the overcommit envelope and the node's free pool for one server (never the plan ledger). The client hook is the
// ACT half (RunResourceRaisedOverPlanScript) and must only fire once the whole cluster is
// known to pass -- see overPlanGrowAllowed.
func (cluster *Cluster) resourceManagerGrowCheck(server *ServerMonitor, target float64) (bool, string) {
	if cluster.resources == nil {
		return true, ""
	}
	plan := cluster.GetPlanDBUPerNode().Dbu
	if target <= plan {
		return true, "" // within the contract -- always free, never gated
	}
	// Commercial budget: the overcommit ceiling the client accepted (plan × (1+pct/100)).
	if ok, reason := cluster.resources.CanGrowBeyondPlan(target, plan, cluster.Conf.ProvDBOvercommitPct); !ok {
		return false, reason
	}
	// The physical ledger does NOT gate a resource grow: it gates a PLAN increase (a sale,
	// CanPlanIncrease). A step above the plan is a loan the running node can afford or not,
	// which the free-pool check below answers from real consumption; the sum of every plan
	// sold on the infrastructure says nothing about that (preprod had 85 cores of plans on 64
	// and the pot at -49 refused a 0.3 DBU IO grow belair could run, 2026-10-07; Stéphane:
	// "gate the plan grow, not the resource"). The ledger still shows what is borrowed.
	// Physical free pool on the node -- only gate when the agent capacity is known.
	if ceiling, ok := cluster.resources.UsableCeilingDBU(server.Agent); ok {
		used := cluster.resources.ConsumedByAgent(server.Agent).Dbu
		extra := target - plan
		if used+extra > ceiling {
			return false, fmt.Sprintf("no free pool on node %s: consumed %.2f + grow %.2f > usable %.2f DBU/node",
				server.Agent, used, extra, ceiling)
		}
	}
	return true, ""
}

// isMemoryResizeInFlight reports whether a live memory resize on this server has NOT yet
// converged, so a new one must not be stacked. Guards all three races: (1) an async InnoDB
// buffer-pool resize still running (runtime INNODB_BUFFER_POOL_SIZE not yet at the configured
// target, within a tolerance for chunk-size rounding), (2) a grow issued while a shrink's cgroup
// step is still pending (PendingCgroupShrink), (3) a second SET GLOBAL while the first is running.
// The gate turns the dynamic-resize cooldown from "wait 1 minute" into "wait until the pool has
// actually reached its new size".
func (server *ServerMonitor) isMemoryResizeInFlight() bool {
	if server.PendingCgroupShrink {
		return true
	}
	// Only a buffer-pool target that was actually ISSUED can be converging. The
	// configurator's current wish is NOT that target: the setter moves the wish before
	// ResizeDynamicResources runs, so comparing the runtime with it declared every real
	// memory move "still converging" before it started and deferred it forever (#1822).
	targetBytes := server.IssuedBufferPoolBytes
	if targetBytes <= 0 {
		return false
	}
	if server.Variables == nil {
		return true
	}
	runtime, err := strconv.ParseInt(server.Variables.Get("INNODB_BUFFER_POOL_SIZE"), 10, 64)
	if err != nil || runtime <= 0 {
		return true // issued, not yet observed
	}
	diff := runtime - targetBytes
	if diff < 0 {
		diff = -diff
	}
	if diff > targetBytes/20 { // >5% off the issued target => still converging
		return true
	}
	server.IssuedBufferPoolBytes = 0 // converged: nothing in flight any more
	return false
}

// markBufferPoolIssued records the buffer-pool target a live memory resize just sent
// to the database, the value isMemoryResizeInFlight converges on.
func (server *ServerMonitor) markBufferPoolIssued() {
	mb, err := strconv.ParseInt(server.ClusterGroup.Configurator.GetConfigInnoDBBPSize(), 10, 64)
	if err != nil || mb <= 0 {
		return
	}
	server.IssuedBufferPoolBytes = mb * 1024 * 1024
}

func (cluster *Cluster) ResizeDynamicResources(dim resizeDimension, grow bool) {
	// Live resize is gated only by its own opt-in toggle (T14): when
	// prov-db-dynamic-resource is on, a resource change is applied live
	// (SET GLOBAL + orchestrator/script feasibility) instead of a container
	// recreation — with or without a service plan. The plan is only a
	// provisioning bootstrap and does not authorize/gate the resize.
	if !cluster.Conf.ProvDBDynamicResource {
		return
	}
	dir := "shrink"
	if grow {
		dir = "grow"
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo,
		"Live resource resize: %s %s (prov-db-dynamic-resource)", dim.String(), dir)

	for _, server := range cluster.resizeServers() {
		if server == nil || server.State == stateFailed || server.State == stateUnconn {
			continue
		}
		// The live resize builds MySQL/MariaDB SET GLOBAL statements. PostgreSQL is
		// a different world (ALTER SYSTEM + pg_reload_conf, and shared_buffers is
		// restart-only): fall back to a restart so the regenerated config applies.
		// A live PG backend (work_mem / effective_cache_size) is a follow-up.
		if server.DBVersion != nil && server.DBVersion.IsPostgreSQL() {
			server.SetRestartCookie()
			continue
		}
		// IO and CPU tuning are DB SET GLOBALs — no feasibility gate, no grow/shrink
		// ordering. Restart-only vars fall back via error 1238. The CPU cap additionally
		// moves on the om3 PG slice live when the cap lives there (docker run-args cap
		// off, v3); IO has no cgroup primitive (om3's pg has no io.max), so it stays a
		// DB-side tuning.
		if dim != resizeMemory {
			var sql []string
			switch dim {
			case resizeIO:
				sql = server.resizeIOSQL()
			case resizeCPU:
				sql = server.resizeCPUSQL()
			}
			if len(sql) > 0 {
				if _, needRestart := server.ExecScriptSQL(sql); needRestart {
					server.SetRestartCookie()
				}
			}
			if dim == resizeCPU {
				switch {
				case cluster.GetOrchestrator() == config.ConstOrchestratorOpenSVC && !cluster.Conf.ProvDBDockerRunArgsLimit:
					if svc := cluster.OpenSVCConnect(); svc.IsV3() {
						if err := cluster.openSVCResizeCPU(server); err != nil {
							cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlWarn,
								"Live cpu cgroup resize failed on %s (DB tuning applied, container cap unchanged): %s", server.URL, err)
						}
					}
				case cluster.GetOrchestrator() == config.ConstOrchestratorKubernetes:
					// k8sResizer (or the client change script): the Pod resize patch carries
					// the whole prov-db-* pair, so the cpu step lands with it; confirmation is
					// asynchronous (completePendingK8sMemoryResize on the tick).
					if _, err := cluster.resourceResizer().ConfigResize(server, grow); err != nil {
						cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlWarn,
							"Live cpu Pod resize failed on %s (DB tuning applied, container cap unchanged): %s", server.URL, err)
					}
				}
			}
			cluster.logResize(server, dim, grow, true, ResizeYes, sql)
			continue
		}

		// resizeMemory timing policy: under daily-time, the live memory resize (the
		// stall-prone InnoDB buffer-pool part) is applied only inside the daily window.
		// Outside it, skip -- the config target is already set and DriveDailyDynamicResize
		// re-applies it when the window opens.
		if !cluster.dynamicMemoryResizeApplyAllowedNow() {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo,
				"Live memory resize on %s deferred to the daily window %s (prov-db-dynamic-resize-policy=daily-time)", server.URL, cluster.Conf.ProvDBDynamicResizeDailyTime)
			cluster.logResize(server, dim, grow, false, ResizeYes, nil)
			continue
		}

		// Gated by jobs execution: never resize memory while a dbjob (backup, optimize,
		// reseed, ...) is running on this server -- a live buffer-pool resize or cgroup
		// change under a heavy job risks OOM/contention and could fail the job. Skip; the
		// next trigger (scale-speed) or the daily driver (which waits for idle) retries.
		if server.IsRunningJobs {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo,
				"Live memory resize on %s deferred: a dbjob is running (gated by jobs execution)", server.URL)
			cluster.logResize(server, dim, grow, false, ResizeYes, nil)
			continue
		}

		// In-flight gate: never stack a memory resize on one that has not converged (async
		// InnoDB buffer-pool resize, or a pending cgroup shrink). Skip; the next tick retries
		// once the previous resize has actually reached its new size.
		if server.isMemoryResizeInFlight() {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo,
				"Live memory resize on %s deferred: a previous resize is still converging (in-flight gate)", server.URL)
			cluster.logResize(server, dim, grow, false, ResizeYes, nil)
			continue
		}

		// resizeMemory: sequence the infra (cgroup) and the DB memory anti-OOM.
		rz := cluster.resourceResizer()
		if grow {
			// ResourceManager authority (step 1): gate a grow PAST the plan on the
			// commercial budget + the node's physical free pool, BEFORE the infra
			// feasibility. A within-plan grow passes through untouched. A refusal here
			// means the client must raise the plan (the IsNeedResourceCapUp claim).
			if ok, reason := cluster.resourceManagerAllowsGrow(server); !ok {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo,
					"Resource grow on %s refused by ResourceManager: %s", server.URL, reason)
				cluster.logResize(server, dim, true, false, ResizeNo, nil)
				continue
			}
			feas, err := rz.CanConfigResize(server, true)
			if err != nil {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr,
					"Resource grow feasibility check failed on %s: %s", server.URL, err)
				cluster.logResize(server, dim, true, false, feas, nil)
				continue
			}
			if feas == ResizeNo {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr,
					"Resource grow not possible on %s, keeping current size", server.URL)
				cluster.logResize(server, dim, true, false, feas, nil)
				continue
			}
			if feas == ResizeMigration {
				// Host lacks capacity: the instance would need relocating. In-place
				// resize is skipped; migration orchestration + tracked state (T5) is
				// a follow-up (#1765/#1760 §10).
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo,
					"Resource grow needs migration on %s (host lacks capacity); in-place skipped", server.URL)
				cluster.logResize(server, dim, true, false, feas, nil)
				continue
			}
			applied, err := rz.ConfigResize(server, true)
			if err != nil {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr,
					"Resource grow on %s failed, keeping current DB memory: %s", server.URL, err)
				cluster.logResize(server, dim, true, false, feas, nil)
				continue
			}
			if !applied {
				// Either the native path gave up and scheduled a restart (e.g. no
				// client script, OpenSVC v2), or -- Kubernetes only -- it is
				// genuinely still pending kubelet confirmation: k8sResizer.Resize
				// sets server.PendingK8sMemoryResize instead of a restart cookie in
				// that case, and completePendingK8sMemoryResize (monitor tick)
				// raises the DB memory once confirmed. Either way, DB memory must
				// not be raised on this tick.
				cluster.logResize(server, dim, true, false, feas, nil)
				continue
			}
			cluster.applyConfirmedMemoryGrow(server, feas)
		} else {
			// Feasibility gate applies to shrink too: a can-change verdict of no/
			// migration must stop a live shrink (e.g. a maintenance window).
			feas, err := rz.CanConfigResize(server, false)
			if err != nil {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr,
					"Resource shrink feasibility check failed on %s: %s", server.URL, err)
				cluster.logResize(server, dim, false, false, feas, nil)
				continue
			}
			if feas == ResizeNo {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr,
					"Resource shrink not possible on %s, keeping current size", server.URL)
				cluster.logResize(server, dim, false, false, feas, nil)
				continue
			}
			if feas == ResizeMigration {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo,
					"Resource shrink needs migration on %s; in-place skipped", server.URL)
				cluster.logResize(server, dim, false, false, feas, nil)
				continue
			}
			// Phase 1: free DB memory (SET GLOBAL, buffer pool down). InnoDB resizes
			// the pool ASYNCHRONOUSLY, so we DEFER the cgroup shrink — phase 2
			// (completePendingCgroupShrink, on a later monitor tick) shrinks the
			// cgroup only once the pool has actually shrunk, so we never lower the
			// cgroup below live memory (OOM). Non-blocking: a per-tick comparison.
			sql := server.resizeMemorySQL(false)
			if _, needRestart := server.ExecScriptSQL(sql); needRestart {
				server.SetRestartCookie()
			}
			sql = append(sql, server.applyRedoLogResize()...)
			server.markBufferPoolIssued()
			server.PendingCgroupShrink = true
			// applied=false: the DB side is done but the cgroup shrink is deferred.
			cluster.logResize(server, dim, false, false, feas, sql)
		}
	}
}

// applyConfirmedMemoryGrow raises the DB-side memory (SET GLOBALs, buffer pool
// LAST) once the infra grow is confirmed applied -- shared by the synchronous
// grow path above and by completePendingK8sMemoryResize (cluster_resize_k8s.go),
// which calls this asynchronously once kubelet confirms a native Pod resize.
func (cluster *Cluster) applyConfirmedMemoryGrow(server *ServerMonitor, feas ResizeFeasibility) {
	sql := server.resizeMemorySQL(true)
	if _, needRestart := server.ExecScriptSQL(sql); needRestart {
		server.SetRestartCookie()
	}
	sql = append(sql, server.applyRedoLogResize()...)
	server.markBufferPoolIssued()
	cluster.logResize(server, resizeMemory, true, true, feas, sql)
}

// completePendingCgroupShrink is phase 2 of a live memory shrink. Phase 1 lowered
// the buffer pool via SET GLOBAL; InnoDB resizes it asynchronously, so this shrinks
// the container cgroup only once the pool has actually reached its target — never
// below live memory (anti-OOM). Called every monitor tick; when nothing is pending
// it is a single comparison, so it does not burden the monitor (F2).
func (cluster *Cluster) completePendingCgroupShrink(server *ServerMonitor) {
	if server == nil || !server.PendingCgroupShrink {
		return
	}
	if server.State == stateFailed || server.State == stateUnconn {
		return
	}
	targetMB, err := strconv.ParseInt(server.ClusterGroup.Configurator.GetConfigInnoDBBPSize(), 10, 64)
	if err != nil {
		server.PendingCgroupShrink = false
		return
	}
	runtime, _ := strconv.ParseInt(server.Variables.Get("INNODB_BUFFER_POOL_SIZE"), 10, 64)
	if runtime > targetMB*1024*1024 {
		return // buffer pool still shrinking asynchronously — wait for the next tick
	}
	// The pool has reached its target: it is now safe to shrink the cgroup.
	server.PendingCgroupShrink = false
	applied, rerr := cluster.resourceResizer().ConfigResize(server, false)
	if rerr != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr,
			"Deferred cgroup shrink on %s failed: %s", server.URL, rerr)
	}
	cluster.logResize(server, resizeMemory, false, applied, ResizeYes, nil)
}

// DriveDailyDynamicResize is the daily-time policy's per-tick driver (called from SetStatus).
// Under prov-db-dynamic-resize-policy=daily-time it reconciles live memory to the provisioned
// target ONCE per day, when the server-local clock reaches prov-db-dynamic-resize-daily-time,
// so a resize that came due during the day (or was deferred by the apply gate) lands in the
// off-peak window instead of at an arbitrary moment. No-op for scale-speed, off outside the
// window, and at most one apply per day (LastDynamicResizeDay).
func (cluster *Cluster) DriveDailyDynamicResize() {
	// A standby never resizes (GH-1847): the dynamic resource driver is the active's decision.
	if !cluster.IsActive() {
		return
	}
	if !cluster.Conf.ProvDBDynamicResource || cluster.Conf.ProvDBDynamicResizePolicy != config.ConstResizePolicyDailyTime {
		return
	}
	if !cluster.isDynamicResizeDailyWindowNow() {
		return
	}
	today := time.Now().Format("2006-01-02")
	if cluster.LastDynamicResizeDay == today {
		return // already reconciled in today's window
	}
	grow, due := cluster.dynamicMemoryResizeDue()
	if !due {
		cluster.LastDynamicResizeDay = today // nothing to reconcile today; done
		return
	}
	// A resize is due. Gated by jobs execution: wait for any running dbjob (a backup often
	// runs at this same off-peak hour) to finish before applying -- do NOT mark the day done,
	// so we retry on the next tick within the window and land at the first idle moment. A
	// shrink also waits for a restore or a reseed of a server of the cluster (#2557).
	if cluster.anyServerRunningJobs() || (!grow && cluster.restoreInFlight() != "") {
		return
	}
	cluster.LastDynamicResizeDay = today
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo,
		"Daily-time window (%s), servers idle: reconciling live memory to the provisioned target", cluster.Conf.ProvDBDynamicResizeDailyTime)
	cluster.ResizeDynamicResources(resizeMemory, grow)
}

// dynamicMemoryResizeDue reports whether any up server's live InnoDB buffer pool differs from
// the provisioned target (prov-db-memory -> GetConfigInnoDBBPSize, in MB), and the direction.
// Lets the daily driver skip a no-op reconcile and decide grow vs shrink.
func (cluster *Cluster) dynamicMemoryResizeDue() (grow bool, due bool) {
	targetMB, err := strconv.ParseInt(cluster.Configurator.GetConfigInnoDBBPSize(), 10, 64)
	if err != nil {
		return false, false
	}
	for _, s := range cluster.resizeServers() {
		if s == nil || s.State == stateFailed || s.State == stateUnconn {
			continue
		}
		liveBytes, _ := strconv.ParseInt(s.Variables.Get("INNODB_BUFFER_POOL_SIZE"), 10, 64)
		liveMB := liveBytes / (1024 * 1024)
		if liveMB != targetMB {
			return targetMB > liveMB, true
		}
	}
	return false, false
}

// dynamicResizeQPSMarginPct is the throughput improvement a memory step must buy
// to count as "memory still helps". Below this, the last memory grow is treated as
// a plateau and the hill-climb escalates to IOPS (the genuine-IO bottleneck).
const dynamicResizeQPSMarginPct = 5.0

// currentClusterQPS returns a per-cycle query rate proxy for the cluster, taken from
// the master's Queries counter delta (GetStatusDeltaValue is already per monitor tick).
// It is a proxy, not an absolute QPS: only before/after comparisons over equal-length
// cycles are meaningful, which is exactly what the hill-climb needs.
func (cluster *Cluster) currentClusterQPS() float64 {
	m := cluster.GetMaster()
	if m == nil {
		return 0
	}
	return float64(m.GetStatusDeltaValue("QUERIES"))
}

// DriveDynamicResize is the QPS-driven in-plan escalation. It grows the axis the
// database is actually binding on, one +1 DBU step per scale-up window, using QPS as
// the objective so the DB tells us which resource is short instead of us guessing:
//
//	Priority 1  CPU  -- if cores are pinned, nothing else moves QPS; grow CPU.
//	Priority 2  MEM  -- the first throughput lever: a bigger buffer pool cuts BOTH
//	                    read misses (disk reads) and forced eviction (disk writes),
//	                    so IO pressure is usually relieved by memory, not IOPS. Keep
//	                    growing memory while each step buys >dynamicResizeQPSMarginPct QPS.
//	Priority 3  IOPS -- the last resort: taken only once another memory step stops
//	                    improving QPS (the working set now fits / the cache is no
//	                    longer the bottleneck), i.e. the IO is genuine, not eviction.
//
// The cap also follows the load DOWN: when nothing is saturated, driveDynamicShrink aligns
// an axis every live server under-uses to the DBU the load needs, floor 1 DBU (see there).
//
// A step within the plan is always free. A step PAST the plan is not refused outright: it
// goes through the ResourceManager over-plan gate (resourceManagerAllowsGrowTo) -- the
// overcommit envelope rounded up to a whole DBU, the node's free pool, the client hook --
// on EVERY server, so the cluster grows symmetrically or not at all. The plan itself is
// never touched here (we raise resources, not the plan). Gated by prov-db-dynamic-resource;
// never runs during a failover, never stacks on an unconverged memory resize.
func (cluster *Cluster) DriveDynamicResize() {
	// A standby never resizes (GH-1847): the dynamic resource driver is the active's decision.
	if !cluster.IsActive() {
		return
	}
	if !cluster.Conf.ProvDBDynamicResource || cluster.IsInFailover() {
		return
	}
	d, err := time.ParseDuration(cluster.Conf.ScaleUpConfigInPlanSpeed)
	if err != nil || d < time.Minute {
		d = time.Minute
	}
	if !cluster.lastDynamicResize.IsZero() && time.Since(cluster.lastDynamicResize) < d {
		return // cooldown: at most one +1 DBU step per scale-up window (also the QPS-feedback window)
	}
	// Observe which axes are saturated against config, cluster-wide. Also honour the
	// in-flight gate: never start another step while a memory resize is still converging.
	cpuDue, memDue, ioDue, diskDue := false, false, false, false
	for _, s := range cluster.resizeServers() {
		if s == nil {
			continue
		}
		if s.isMemoryResizeInFlight() {
			return
		}
		for _, a := range s.CanScaleConfigInPlan(true) {
			switch a {
			case "cpu":
				cpuDue = true
			case "mem":
				memDue = true
			case "io":
				ioDue = true
			case "disk":
				diskDue = true
			}
		}
	}
	// Disk is not a throughput lever and never competes with the others: the configured
	// disk follows what the datadir really holds (#1825). Applied first and on its own; the
	// cpu/mem/io hill-climb below is untouched by it.
	if diskDue && cluster.followDiskUsage() {
		return
	}
	if !cpuDue && !memDue && !ioDue {
		cluster.lastDynamicGrowAxis = ""  // nothing constrained: reset the hill-climb memory
		cluster.ResourceGrowRefused = nil // and a past refusal is moot once nothing is saturated
		cluster.driveDynamicShrink()      // nothing saturated: the cap may follow the load DOWN
		return
	}

	qps := cluster.currentClusterQPS()

	// Priority 1 -- CPU is binding: neither memory nor IOPS moves QPS while cores are pinned.
	if cpuDue {
		if cluster.growAxisInPlan("cpu", qps) {
			return
		}
		// CPU already at the plan ceiling: fall through -- a memory/IO step may still help.
	}

	// Priority 2/3 -- throughput-limited. Memory first; IOPS only on a memory plateau.
	escalateToIO := false
	if cluster.lastDynamicGrowAxis == "mem" {
		threshold := cluster.qpsBeforeDynamicGrow * (1.0 + dynamicResizeQPSMarginPct/100.0)
		if qps <= threshold {
			escalateToIO = true // the previous memory step did not buy throughput -> genuine IO
		}
	}
	if !escalateToIO && (memDue || ioDue) {
		if cluster.growAxisInPlan("mem", qps) {
			return
		}
		escalateToIO = ioDue // memory exhausted at the plan ceiling: escalate to IOPS
	}
	if escalateToIO && ioDue {
		cluster.growAxisInPlan("io", qps)
	}
}

// driveDynamicShrink is the step-DOWN half of DriveDynamicResize: with dynamic capping the
// cap must follow the load down as well, or every grow accumulates into permanent
// over-allocation (dev3 sat a full day at 0.2 core with 2 cores configured while CINF0008
// said "scale down possible" every tick). Once per scale-down window
// (prov-db-scale-down-config-in-plan-speed, slower than up by default), on an axis EVERY live
// server reports under-used for that window (CanScaleConfigInPlan(false): consumed <= config
// x prov-db-cap-shrink-pct) -- symmetric with the grow, which any one server can force -- the
// axis is ALIGNED TO THE DBU (decision 2026-09-16): it lands in one move on the smallest whole
// number of DBU that still keeps every server's peak consumption under the high-water mark
// (consumed <= target x (1 - prov-db-cap-safety-pct)), bounded below by the UNDERCOMMIT floor
// (prov-db-undercommit-pct, the pendant of the overcommit ceiling: floor(plan x (1 - pct/100)),
// never under 1 DBU). Aligning instead of stepping -1 avoids both the slow descent (4 -> 3 ->
// 2 -> 1 over four windows for a load of 0.2 core) and the flap a blind -1 step can cause
// (2 -> 1 with 1.0 core consumed lands at 100% and grows right back). Only reached when no
// axis is saturated (grow always wins). cpu and mem only: io has no shrink primitive worth a
// move. The memory move reuses the existing anti-OOM shrink (buffer pool first, deferred
// cgroup) through SetDBMemorySize; the cpu move re-tunes and moves the cgroup via SetDBCores.
func (cluster *Cluster) driveDynamicShrink() {
	d, err := time.ParseDuration(cluster.Conf.ScaleDownConfigInPlanSpeed)
	if err != nil || d < time.Minute {
		d = time.Minute
	}
	if !cluster.lastDynamicResize.IsZero() && time.Since(cluster.lastDynamicResize) < d {
		return // one move per scale-down window, up or down
	}
	if cluster.raiseCPUToPlan() {
		return
	}
	// Never down while a server of the cluster is restored or reseeded (#2557): the restore's
	// own consumption is not the load to size for, and a cap lowered under it slows it down or
	// stops it. The next scale-down window decides again once it is over.
	if url := cluster.restoreInFlight(); url != "" {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlDbg,
			"Dynamic resource shrink deferred: a restore runs on %s", url)
		return
	}
	cpuUnder, memUnder, diskUnder, ioUnder := true, true, true, true
	live := 0
	for _, s := range cluster.resizeServers() {
		if s == nil || s.State == stateFailed || s.State == stateUnconn {
			continue
		}
		live++
		under := map[string]bool{}
		for _, a := range s.CanScaleConfigInPlan(false) {
			under[a] = true
		}
		cpuUnder = cpuUnder && under["cpu"]
		memUnder = memUnder && under["mem"]
		diskUnder = diskUnder && under["disk"]
		ioUnder = ioUnder && under["io"]
	}
	if live == 0 {
		return
	}
	// Memory first (the larger cost, and the pool axis that binds most often), then cpu.
	if memUnder && cluster.shrinkAxisInPlan("mem") {
		return
	}
	if cpuUnder && cluster.shrinkAxisInPlan("cpu") {
		return
	}
	// Disk and IOPS last: declaration moves, no runtime impact on the DB.
	if diskUnder && cluster.shrinkAxisInPlan("disk") {
		return
	}
	if ioUnder {
		cluster.shrinkAxisInPlan("io")
	}
}

// raiseCPUToPlan brings prov-db-cpu-cores up to the plan's cores (per-node plan DBU x cores
// per DBU) when the config sits under it, after a past shrink or a manual set. The om3 slice
// already holds the plan's cores (GetDBContainerCPUCapCores): the config is what sizes
// thread_pool_size and the IO threads, so under the plan the engine is throttled inside a
// cgroup it paid for (belair at 1 core under a 2-core plan, 2026-10-07, #1903). The raise is
// the symmetric of the shrink floor and goes through the same setter (live resize, one move
// per scale-down window). The cores above the plan are the grow path's business.
func (cluster *Cluster) raiseCPUToPlan() bool {
	planDbu := cluster.GetPlanDBUPerNode().Dbu
	if planDbu <= 0 {
		return false
	}
	coresPerDBU, _ := cluster.dbuRatioInts()
	planCores := int(math.Ceil(planDbu-1e-9)) * coresPerDBU
	cur, _ := strconv.Atoi(strings.TrimSpace(cluster.Conf.ProvCores))
	if planCores <= 0 || cur >= planCores || cluster.resourceAxisPinned("cpu") {
		return false
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo,
		"Dynamic CPU raise to the plan (the slice already holds the plan's cores): prov-db-cpu-cores %d -> %d", cur, planCores)
	cluster.lastDynamicResize = time.Now()
	cluster.lastDynamicGrowAxis = ""
	cluster.SetDBCores(strconv.Itoa(planCores))
	return true
}

// oneDBU is what one DBU reserves (the one DBU definition, ResourceManager.DBUReservation),
// the unit step of every dynamic move. The built-in default without a manager.
func (cluster *Cluster) oneDBU() DBUReading {
	var m *ResourceManager
	if cluster != nil {
		m = cluster.resources
	}
	return m.DBUReservation(time.Now(), 1)
}

// dbuRatioInts is one DBU as whole cores / MB for the dynamic moves (oneDBU), never a constant.
// An axis the ratio leaves at 0 keeps the built-in default step, as before.
func (cluster *Cluster) dbuRatioInts() (coresPerDBU, memMBPerDBU int) {
	u := cluster.oneDBU()
	if u.CpuMaxCores <= 0 && u.MemMaxBytes <= 0 {
		u = (*ResourceManager)(nil).DBUReservation(time.Now(), 1)
	}
	return int(u.CpuMaxCores + 0.5), int(float64(u.MemMaxBytes)/(1024*1024) + 0.5)
}

// dynamicShrinkTarget is the pure decision of the aligned move down on an axis: from the
// current config to the smallest whole number of DBU that keeps the peak consumption of every
// live server under the high-water mark (1 - prov-db-cap-safety-pct), never under the
// undercommit floor (UndercommitFloorDBU of the plan per node, itself >= 1 DBU) -- for the
// disk axis never under the PLAN itself (data is the guarantee). ok=false when
// the aligned target is not below the current config (already aligned, or the load needs
// what is configured). Servers without a consumed reading are ignored (no evidence, no move
// on their behalf); if none has one, nothing moves.
func (cluster *Cluster) dynamicShrinkTarget(axis string) (from, to string, ok bool) {
	headroom := 1 - clampPct(cluster.Conf.ProvDBCapSafetyPct)/100.0 // 0.85 by default
	if headroom <= 0 {
		headroom = 1
	}
	peakDbu, seen := 0.0, false
	for _, s := range cluster.resizeServers() {
		if s == nil || s.State == stateFailed || s.State == stateUnconn || s.DBUConsumed == nil {
			continue
		}
		v := 0.0
		switch axis {
		case "cpu":
			v = s.DBUConsumed.DbuCpu
		case "mem":
			v = s.DBUConsumed.DbuMem
		case "disk":
			v = s.DBUConsumed.DbuDisk
		case "io":
			v = s.DBUConsumed.DbuIo
		}
		if v > peakDbu {
			peakDbu = v
		}
		seen = true
	}
	if !seen {
		return "", "", false
	}
	targetDbu := math.Ceil(peakDbu/headroom - 1e-9) // align to the DBU grid
	if floor := UndercommitFloorDBU(cluster.GetPlanDBUPerNode().Dbu, cluster.Conf.ProvDBUndercommitPct); targetDbu < floor {
		targetDbu = floor // the commercial scalability-down floor (>= 1 DBU)
	}
	switch axis {
	case "cpu":
		// The cores never shrink under the PLAN: the container cap on the om3 slice is the
		// plan's contract (tier x cores per DBU, GetDBContainerCPUCapCores) and stays there,
		// so a config under it frees nothing and only lowers thread_pool_size and the IO
		// threads inside a cgroup that keeps the plan's cores (belair 2 -> 1 twice on
		// 2026-10-07, #1903). Same clamp as the io axis.
		if planDbu := cluster.GetPlanDBUPerNode().Dbu; targetDbu < planDbu {
			targetDbu = math.Ceil(planDbu - 1e-9)
		}
		cur, _ := strconv.Atoi(cluster.Conf.ProvCores)
		coresPerDBU, _ := cluster.dbuRatioInts()
		newC := int(targetDbu) * coresPerDBU
		if cur <= newC {
			return strconv.Itoa(cur), strconv.Itoa(cur), false
		}
		return strconv.Itoa(cur), strconv.Itoa(newC), true
	case "mem":
		curMB, _ := config.ParseUnitMeasurementToInt("M,bytes,required", cluster.Conf.ProvMem, true)
		_, memMBPerDBU := cluster.dbuRatioInts()
		newMB := int(targetDbu) * memMBPerDBU
		if int(curMB) <= newMB {
			return strconv.Itoa(int(curMB)), strconv.Itoa(int(curMB)), false
		}
		return strconv.Itoa(int(curMB)), strconv.Itoa(newMB), true
	case "disk":
		// The disk shrinks toward the PLAN, never under it (Stéphane 2026-09-30: "downsizing
		// the disk based on real usage to the plan DBU"): the plan is the guarantee, the
		// undercommit floor does not apply to data. Target = the larger of the plan's disk
		// and the peak datadir + headroom, on the DBU grid.
		if planDbu := cluster.GetPlanDBUPerNode().Dbu; targetDbu < planDbu {
			targetDbu = math.Ceil(planDbu - 1e-9)
		}
		curGB, _ := config.ParseUnitMeasurementToInt("G,bytes,required", cluster.Conf.ProvDisk, true)
		diskGBPerDBU := cluster.dbuDiskGBPerUnit()
		newGB := int(targetDbu) * diskGBPerDBU
		if int(curGB) <= newGB {
			return strconv.Itoa(int(curGB)), strconv.Itoa(int(curGB)), false
		}
		return strconv.Itoa(int(curGB)), strconv.Itoa(newGB), true
	case "io":
		// IOPS is a cap, not consumption: like the disk it shrinks toward the PLAN and never
		// under it (the IO grow is the only way above, on a genuine bottleneck).
		if planDbu := cluster.GetPlanDBUPerNode().Dbu; targetDbu < planDbu {
			targetDbu = math.Ceil(planDbu - 1e-9)
		}
		cur, _ := strconv.Atoi(strings.TrimSpace(cluster.Conf.ProvIops))
		iopsPerDBU := cluster.dbuIopsPerUnit()
		newI := int(targetDbu) * iopsPerDBU
		if cur <= newI {
			return strconv.Itoa(cur), strconv.Itoa(cur), false
		}
		return strconv.Itoa(cur), strconv.Itoa(newI), true
	}
	return "", "", false
}

// dbuIopsPerUnit is one DBU's IOPS (oneDBU); a ratio without iops keeps the built-in default step.
func (cluster *Cluster) dbuIopsPerUnit() int {
	u := cluster.oneDBU()
	if u.IoMaxIops <= 0 {
		u = (*ResourceManager)(nil).DBUReservation(time.Now(), 1)
	}
	return int(u.IoMaxIops + 0.5)
}

// dbuDiskGBPerUnit is one DBU's disk in whole GB (oneDBU); a ratio without disk keeps the
// built-in default step.
func (cluster *Cluster) dbuDiskGBPerUnit() int {
	u := cluster.oneDBU()
	if u.DiskMaxBytes <= 0 {
		u = (*ResourceManager)(nil).DBUReservation(time.Now(), 1)
	}
	return int(float64(u.DiskMaxBytes)/(1024*1024*1024) + 0.5)
}

// shrinkAxisInPlan applies the aligned move down on an axis through its setter (which runs
// the live shrink: SET GLOBAL re-tune + cgroup for cpu, buffer pool then deferred cgroup for
// mem), records it as the last dynamic resize (cooldown) and clears the hill-climb memory
// (a shrink is not a grow step to measure QPS against). Returns false without acting when
// the config is already aligned to the load (or at the undercommit floor).
func (cluster *Cluster) shrinkAxisInPlan(axis string) bool {
	if cluster.resourceAxisPinned(axis) { // set in /etc: ERR00119 / WARN0266 (#2142)
		return false
	}
	from, to, ok := cluster.dynamicShrinkTarget(axis)
	if !ok {
		return false
	}
	cluster.lastDynamicResize = time.Now()
	cluster.lastDynamicGrowAxis = ""
	switch axis {
	case "cpu":
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo,
			"Dynamic CPU shrink (all servers under-used for %s, aligned to the DBU): prov-db-cpu-cores %s -> %s", cluster.Conf.ScaleDownConfigInPlanSpeed, from, to)
		cluster.SetDBCores(to)
	case "mem":
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo,
			"Dynamic MEMORY shrink (all servers under-used for %s, aligned to the DBU): prov-db-memory %sMB -> %sMB", cluster.Conf.ScaleDownConfigInPlanSpeed, from, to)
		cluster.SetDBMemorySize(to)
	case "disk":
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo,
			"Dynamic DISK shrink (all servers under-used for %s, toward the plan, aligned to the DBU): prov-db-disk-size %sGB -> %sGB", cluster.Conf.ScaleDownConfigInPlanSpeed, from, to)
		cluster.SetDBDiskSize(to)
	case "io":
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo,
			"Dynamic IO shrink (all servers under-used for %s, toward the plan, aligned to the DBU): prov-db-disk-iops %s -> %s", cluster.Conf.ScaleDownConfigInPlanSpeed, from, to)
		cluster.SetDBDiskIOPS(to)
	}
	return true
}

// growAxisInPlan raises one config axis by +1 DBU, records it as the last dynamic grow
// (with the pre-grow QPS for the next window's plateau check), and applies it live via the
// axis setter. Returns false without acting when the step is refused. Memory is clamped
// to the container cgroup cap and gated over-plan by ResizeDynamicResources itself; cpu
// and io are gated here through overPlanGrowAllowed (free within the plan, else the
// overcommit envelope + node pool + client hook on every server). The cpu step moves the
// container cgroup live (openSVCResizeCPU) on top of the SET GLOBAL re-tune; io has no
// cgroup primitive and stays a DB-side tuning.
func (cluster *Cluster) growAxisInPlan(axis string, qps float64) bool {
	if cluster.resourceAxisPinned(axis) { // set in /etc: ERR00119 / WARN0266 (#2142)
		return false
	}
	planPerNode := cluster.GetPlanDBUPerNode().Dbu
	switch axis {
	case "mem":
		curMB, _ := config.ParseUnitMeasurementToInt("M,bytes,required", cluster.Conf.ProvMem, true)
		ceilMB := cluster.GetDBContainerMemoryCapMB()
		if int(curMB) >= ceilMB {
			return false
		}
		_, memMBPerDBU := cluster.dbuRatioInts()
		newMB := int(curMB) + memMBPerDBU // +1 DBU of memory
		if newMB > ceilMB {
			newMB = ceilMB
		}
		cluster.recordDynamicGrow("mem", qps)
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo,
			"Dynamic in-plan MEMORY grow (first throughput lever, relieves read misses + eviction): prov-db-memory %dMB -> %dMB (ceiling %dMB)", curMB, newMB, ceilMB)
		cluster.SetDBMemorySize(strconv.Itoa(newMB))
		return true
	case "cpu":
		cur, _ := strconv.Atoi(cluster.Conf.ProvCores)
		if cur < 0 {
			cur = 0
		}
		coresPerDBU, _ := cluster.dbuRatioInts()
		newC := cur + coresPerDBU // +1 DBU of cpu
		target := cluster.projectConfigDBUPerNode(float64(newC), -1).Dbu
		if ok, reason := cluster.overPlanGrowAllowed(target); !ok {
			cluster.refuseDynamicGrow("cpu", resizeCPU, strconv.Itoa(cur), strconv.Itoa(newC), target, reason)
			return false
		}
		cluster.recordDynamicGrow("cpu", qps)
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo,
			"Dynamic %s CPU grow (cores pinned, cpu-bound): prov-db-cpu-cores %d -> %d (plan %.2f DBU/node)", growScope(target, planPerNode), cur, newC, planPerNode)
		cluster.SetDBCores(strconv.Itoa(newC))
		return true
	case "io":
		cur, _ := strconv.Atoi(cluster.Conf.ProvIops)
		if cur < 0 {
			cur = 0
		}
		newI := cur + cluster.dbuIopsPerUnit() // +1 DBU of IOPS
		target := cluster.projectConfigDBUPerNode(-1, float64(newI)).Dbu
		if ok, reason := cluster.overPlanGrowAllowed(target); !ok {
			cluster.refuseDynamicGrow("io", resizeIO, strconv.Itoa(cur), strconv.Itoa(newI), target, reason)
			return false
		}
		cluster.recordDynamicGrow("io", qps)
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo,
			"Dynamic %s IO grow (memory plateaued, genuine IO bottleneck): prov-db-disk-iops %d -> %d (plan %.2f DBU/node)", growScope(target, planPerNode), cur, newI, planPerNode)
		cluster.SetDBDiskIOPS(strconv.Itoa(newI))
		return true
	}
	return false
}

// diskFollowTargetGB is the configured disk the measured datadir calls for: the usage itself,
// in whole gigabytes (the unit of prov-db-disk-size), ceiling. No grid: cpu, memory and iops
// are not rounded to the DBU either.
func diskFollowTargetGB(usedBytes int64) int {
	if usedBytes <= 0 {
		return 0
	}
	return int(math.Ceil(float64(usedBytes) / (1024 * 1024 * 1024)))
}

// diskFollowNeedBytes is the disk a datadir calls for: its usage without its binlogs, plus the
// plan's binlog share (prov-db-binlog-total-size-pct of the disk), so binlogs never grow the
// plan and the disk keeps their room: the follow used the whole datadir, binlogs included, and
// grew the plan and the volume to exactly that, full (#2142).
func diskFollowNeedBytes(usedBytes, binlogBytes int64, binlogPct int) int64 {
	data := usedBytes - binlogBytes
	if binlogBytes < 0 || data < 0 {
		data = usedBytes
	}
	if binlogPct <= 0 || binlogPct >= 90 {
		return data
	}
	return int64(math.Ceil(float64(data) * 100 / float64(100-binlogPct)))
}

// followDiskUsage is the disk axis of the dynamic driver. There is no live disk resize:
// prov-db-disk-size only sized the volume at provisioning and the datadir is not bounded
// by it (dev3 2026-09-23: 2 GB declared, 19 GB used). So when the measured datadir of any
// node is over the configured disk, the CONFIGURATION follows reality: prov-db-disk-size
// becomes the largest node's usage in whole GB, within the plan for free, past the plan
// through the same over-plan gate as cpu/io (borrow or ERR00112). Persisted like the other
// dynamic settings, no reprovision cookie (nothing to recreate: the value is bookkeeping
// until the volume resize action follows it). Returns true when a step landed.
func (cluster *Cluster) followDiskUsage() bool {
	if cluster.resources == nil || cluster.resourceAxisPinned("disk") {
		return false
	}
	unitGB := cluster.resources.Ratios(ProfileDatabase).DiskGBPerUnit
	var maxUsed, maxNeed int64
	for _, s := range cluster.resizeServers() {
		if s == nil || s.IsDown() || s.DBUConsumed == nil {
			continue
		}
		if s.DBUConsumed.DiskMaxBytes > maxUsed {
			maxUsed = s.DBUConsumed.DiskMaxBytes
		}
		if need := diskFollowNeedBytes(s.DBUConsumed.DiskMaxBytes, s.binlogFilesBytes(), cluster.Conf.ProvBinlogTotalSizePct); need > maxNeed {
			maxNeed = need
		}
	}
	newGB := diskFollowTargetGB(maxNeed)
	cur, _ := config.ParseUnitMeasurementToInt("G,bytes,required", cluster.Conf.ProvDisk, true)
	if newGB <= int(cur) {
		return false
	}
	planPerNode := cluster.GetPlanDBUPerNode().Dbu
	target := cluster.GetConfigDBUPerNode().Dbu
	if unitGB > 0 {
		target = math.Max(target, float64(newGB)/unitGB)
	}
	if ok, reason := cluster.overPlanGrowAllowed(target); !ok {
		cluster.refuseDynamicGrow("disk", resizeDisk, strconv.Itoa(cur), strconv.Itoa(newGB), target, reason)
		return false
	}
	cluster.recordDynamicGrow("disk", cluster.currentClusterQPS())
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo,
		"Dynamic %s DISK follow (datadir %s over the configured disk): prov-db-disk-size %dGB -> %dGB (plan %.2f DBU/node)", growScope(target, planPerNode), humanBytes(maxUsed), cur, newGB, planPerNode)
	cluster.Configurator.SetDBDisk(strconv.Itoa(newGB))
	cluster.Conf.ProvDisk = cluster.Configurator.GetConfigDBDisk()
	cluster.ConfigManager.SaveConfig(cluster, false)
	cluster.applyDiskResize(int(cur), newGB)
	return true
}

// DiskResizeRefusal is the tracked state of a volume grow the orchestrator refused on one
// server (no quota on the volume, a target under what the datasets hold, a pool without
// room, a v2 daemon): set by applyDiskResize, cleared by the next step that goes through
// on that server, surfaced each tick as WARN0226 (checkResourceScaleWorkloadStates).
type DiskResizeRefusal struct {
	From   string    `json:"from"`
	To     string    `json:"to"`
	Reason string    `json:"reason"`
	Since  time.Time `json:"since"`
}

// DiskQuotaAbove is the tracked state of a volume the orchestrator did not shrink to the
// declared disk (rc40's resize only grows): the declaration moved down, the volume's size
// did not. Surfaced each tick as WARN0221, cleared when a later resize lands the volume
// at or under the declaration.
type DiskQuotaAbove struct {
	DeclaredGB  int       `json:"declaredGb"`
	VolumeBytes int64     `json:"volumeBytes"`
	Since       time.Time `json:"since"`
}

// applyDiskResize is the glue between the declared disk (prov-db-disk-size, just moved
// from fromGB to toGB by the follow rule, the setter or a plan change) and the volumes:
// every server's data volume is asked to grow to the new size through the resizer, a
// down one too: a full data disk crashes the database, and that is when the grow is
// needed; the volume resize does not need the database running. A refusal is a tracked
// state, never a retry loop: the next move asks again.
func (cluster *Cluster) applyDiskResize(fromGB, toGB int) {
	if toGB == fromGB {
		return
	}
	grow := toGB > fromGB
	rz := cluster.resourceResizer()
	for _, s := range cluster.resizeServers() {
		if s == nil {
			continue
		}
		applied, err := rz.ResizeDisk(s, toGB)
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlWarn,
				"Disk resize %dGB -> %dGB refused on %s: %s", fromGB, toGB, s.URL, err)
			s.DiskResizeRefused = &DiskResizeRefusal{From: strconv.Itoa(fromGB), To: strconv.Itoa(toGB), Reason: err.Error(), Since: time.Now()}
			// The declaration moved back at or above the volume: the quota-above state no
			// longer describes anything, whatever the orchestrator said about this move.
			if q := s.DiskQuotaAbove; q != nil && int64(toGB)*1024*1024*1024 >= q.VolumeBytes {
				s.DiskQuotaAbove = nil
			}
			cluster.logResize(s, resizeDisk, grow, false, ResizeNo, nil)
			continue
		}
		s.DiskResizeRefused = nil
		cluster.logResize(s, resizeDisk, grow, applied, ResizeYes, nil)
	}
}

// GrowRefusal is the tracked state of a dynamic over-plan step the ResourceManager
// gate refused: which axis, from/to, the projected per-node DBU, why, and when. It is a
// STATE, not a log: set by growAxisInPlan on refusal, cleared when a later step is applied
// (recordDynamicGrow) or when no axis is constrained any more (DriveDynamicResize), and
// surfaced by checkResourceScaleWorkloadStates as ERR00112 in the workload channel.
type GrowRefusal struct {
	Axis      string    `json:"axis"`
	From      string    `json:"from"`
	To        string    `json:"to"`
	TargetDbu float64   `json:"targetDbu"`
	Reason    string    `json:"reason"`
	Since     time.Time `json:"since"`
}

// refuseDynamicGrow materializes a refused step: tracked state on the cluster (ERR00112 rides
// it), and -- only when the refusal is NEW (axis or reason changed) -- an orchestrator log line
// and a resize-log entry per live server (feasibility no), the same trail the memory path
// leaves. A standing refusal is re-evaluated once per scale-up window (the cooldown is stamped
// here too), never per tick: on dev3 the per-tick re-evaluation wrote the same WARN line every
// 2s (53 lines in 2 minutes) -- the state is the signal, the log is the transition.
func (cluster *Cluster) refuseDynamicGrow(axis string, dim resizeDimension, from, to string, target float64, reason string) {
	cluster.lastDynamicResize = time.Now() // one evaluation per window, refused or not
	if r := cluster.ResourceGrowRefused; r != nil && r.Axis == axis && r.Reason == reason {
		return // same standing refusal: nothing new to say
	}
	cluster.ResourceGrowRefused = &GrowRefusal{Axis: axis, From: from, To: to, TargetDbu: target, Reason: reason, Since: time.Now()}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlWarn,
		"Dynamic %s grow %s -> %s refused: %s", axis, from, to, reason)
	for _, s := range cluster.resizeServers() {
		if s == nil || s.State == stateFailed || s.State == stateUnconn {
			continue
		}
		cluster.logResize(s, dim, true, false, ResizeNo, nil)
	}
}

// growScope labels a dynamic step for the log: within the plan or borrowing past it.
func growScope(target, planPerNode float64) string {
	if planPerNode > 0 && target > planPerNode {
		return "over-plan"
	}
	return "in-plan"
}

// overPlanGrowAllowed decides whether the cluster may move its per-node config to `target`
// DBU. Free when target <= plan. Past the plan, EVERY monitored server must pass the
// ResourceManager gate (resourceManagerAllowsGrowTo: overcommit envelope rounded up to a
// whole DBU, node free pool, client hook) -- the grow is symmetric, so one refusal refuses
// the step for the whole cluster. Pure decision; the plan is never changed.
func (cluster *Cluster) overPlanGrowAllowed(target float64) (bool, string) {
	plan := cluster.GetPlanDBUPerNode().Dbu
	if plan <= 0 || target <= plan {
		return true, ""
	}
	live := make([]*ServerMonitor, 0, len(cluster.Servers))
	for _, s := range cluster.resizeServers() {
		if s == nil || s.State == stateFailed || s.State == stateUnconn {
			continue
		}
		live = append(live, s)
	}
	// Phase 1 -- DECIDE on every server (envelope + pool), no side effect: one refusal
	// refuses the step before any client hook has fired for a grow that will not happen.
	for _, s := range live {
		if ok, reason := cluster.resourceManagerGrowCheck(s, target); !ok {
			return false, fmt.Sprintf("%s: %s", s.URL, reason)
		}
	}
	// Phase 2 -- ACT: the cluster-wide step is granted by the RM, fire the per-service client
	// hook (prov-db-resource-raised-over-plan-script). A veto on any server refuses the step;
	// hooks already fired on earlier servers saw a borrow that is then not applied -- that
	// residual is inherent to a per-service hook with a cluster-wide decision, and is bounded
	// to one call per server per scale-up window by the cooldown.
	for _, s := range live {
		if ok, reason := cluster.RunResourceRaisedOverPlanScript(s, plan, target); !ok {
			return false, fmt.Sprintf("%s: %s", s.URL, reason)
		}
	}
	return true, ""
}

func (cluster *Cluster) recordDynamicGrow(axis string, qps float64) {
	cluster.lastDynamicResize = time.Now()
	cluster.lastDynamicGrowAxis = axis
	cluster.qpsBeforeDynamicGrow = qps
	cluster.ResourceGrowRefused = nil // a step went through: the refusal no longer stands
}

// CheckDynamicResourceDeploymentReady raises WARN0214 when the live resize is enabled
// (prov-db-dynamic-resource) but the container is still capped at the DOCKER SCOPE
// (prov-db-docker-run-args-limit on) instead of the om3 PG SLICE. In that shape a live
// cgroup resize (pg update) cannot take effect -- cgroup v2 binds on the tightest limit
// in the path, and the docker run-arg limit (--cpus/--memory) is tighter than the slice.
// The fix is to move the cap onto the PG slice (prov-db-docker-run-args-limit off, cap
// written as pg_mem_limit/pg_cpu_quota) and rolling-restart to recreate the container
// resize-ready. The state is config-derived (stable, no flap) and clears when the
// deployment is reconciled. The v3 template now writes the PG-slice cap on both axes
// (pg_mem_limit + pg_cpu_quota in the om3 "<cores*100>%" syntax, see
// OpenSVCCPUQuotaKeyword) when the docker cap is off, so a rolling restart lands a
// resize-ready container. It is still NOT auto-triggered: that is an operator decision
// (two switchovers per cluster), and the restart must be issued only after the pushed
// config is loaded (WaitObjectConfigSettledV3, #1792).
func (cluster *Cluster) CheckDynamicResourceDeploymentReady() {
	if !cluster.Conf.ProvDBDynamicResource {
		return
	}
	if cluster.Conf.ProvDBDockerRunArgsLimit {
		cluster.StateMachine.AddState("WARN0214", state.State{
			ErrType: "WARNING",
			ErrKey:  "WARN0214",
			ErrDesc: fmt.Sprintf(clusterError["WARN0214"], cluster.Name),
			ErrFrom: "PROV",
		})
	}
}

// The container cap on the om3 PG slice (prov-db-docker-run-args-limit = false) is written
// as pg_cpu_quota/pg_mem_limit keywords, but om3 (rc43) applies them to the systemd slice
// ONLY on an `instance pg update`, never at instance start: belair and mahebourg ran with
// CPUQuotaPerSecUSec=infinity on preprod although their definitions carried the keywords
// (2026-10-06). A start or provision therefore arms this cookie, and the first tick that
// sees the server connected runs the pg update on its node.
const cookiePGCapPending = "cookie_pgcap"

// ArmOpenSVCPGCap marks the server for a pg update once it is up (no-op when the cap lives
// in the docker run args or outside OpenSVC v3).
func (server *ServerMonitor) ArmOpenSVCPGCap() {
	cluster := server.ClusterGroup
	if cluster.GetOrchestrator() != config.ConstOrchestratorOpenSVC || cluster.Conf.ProvOpensvcUseCollectorAPI || cluster.Conf.ProvDBDockerRunArgsLimit {
		return
	}
	server.createCookie(cookiePGCapPending)
}

// ApplyOpenSVCPGCapIfPending runs the pg update armed by ArmOpenSVCPGCap on a connected
// server, then drops the cookie; a failure keeps it for the next tick. It also reconciles
// the keywords themselves: when the object's pg_cpu_quota/pg_mem_limit differ from what
// prov-db-* say (a renderer change, a plan change applied elsewhere, a hand edit), they are
// rewritten and applied -- no definition stays stale until the next restart (mahebourg kept
// "200%@all" = 64 cores after the quota unit fix, 2026-10-07). Checked once a minute.
func (server *ServerMonitor) ApplyOpenSVCPGCapIfPending() {
	cluster := server.ClusterGroup
	if cluster.GetOrchestrator() != config.ConstOrchestratorOpenSVC || cluster.Conf.ProvOpensvcUseCollectorAPI || server.IsDown() {
		return
	}
	if !server.hasCookie(cookiePGCapPending) {
		if cluster.StateMachine.GetHeartbeats()%30 == 0 && atomic.CompareAndSwapInt32(&server.pgCapInFlight, 0, 1) {
			go func() {
				defer atomic.StoreInt32(&server.pgCapInFlight, 0)
				server.reconcileOpenSVCPGCap()
			}()
		}
		return
	}
	// Off the monitor tick: the om3 calls are bounded by the client's context timeout but a
	// slow daemon must not stall this server's refresh (PR #1899 review); one run at a time.
	if !atomic.CompareAndSwapInt32(&server.pgCapInFlight, 0, 1) {
		return
	}
	go func() {
		defer atomic.StoreInt32(&server.pgCapInFlight, 0)
		server.applyOpenSVCPGCap()
	}()
}

// applyOpenSVCPGCap is the pg update of a pending cap, run off the tick.
func (server *ServerMonitor) applyOpenSVCPGCap() {
	cluster := server.ClusterGroup
	svc := cluster.OpenSVCConnect()
	if !svc.IsV3() {
		server.delCookie(cookiePGCapPending)
		return
	}
	node := server.placementNode()
	if err := svc.PGUpdateInstanceV3(node, server.ServiceName, ""); err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlWarn, "OpenSVC pg update after start failed on %s (node %s), retried next tick: %s", server.URL, node, err)
		return
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo, "OpenSVC pg update after start on %s (node %s): container cap applied on the PG slice", server.URL, node)
	server.delCookie(cookiePGCapPending)
}

// openSVCDesiredPGCap is the cap the server's definition must carry when it lives on the
// PG slice: the same values GenerateDBTemplateV3 and the engine app template render.
func (cluster *Cluster) openSVCDesiredPGCap(server *ServerMonitor) map[string]string {
	kv := map[string]string{"pg_mem_limit": strconv.FormatInt(int64(cluster.GetDBContainerMemoryCapMB())*1024*1024, 10)}
	if q := OpenSVCCPUQuotaKeyword(cluster.cpuQuotaCoresOnNode(serverNode(server), cluster.GetDBContainerCPUCapCores())); q != "" {
		kv["pg_cpu_quota"] = q
	}
	return kv
}

// reconcileOpenSVCPGCap compares the object's pg keywords with the desired cap and, when
// they differ, writes and applies them live (openSVCApplyPGKeywords). Servers whose cap is
// a docker limit (plain database servers with prov-db-docker-run-args-limit) are left alone.
func (server *ServerMonitor) reconcileOpenSVCPGCap() {
	cluster := server.ClusterGroup
	if cluster.Conf.ProvDBDockerRunArgsLimit && cluster.engineAppOfServer(server) == nil {
		return
	}
	svc := cluster.OpenSVCConnect()
	if !svc.IsV3() {
		return
	}
	svcparts := strings.SplitN(server.ServiceName, "/", 3)
	if len(svcparts) != 3 {
		return
	}
	raw, err := svc.GetObjectConfigFileV3(svcparts[0], svcparts[1], svcparts[2])
	if err != nil {
		return
	}
	cfg, err := ini.LoadSources(ini.LoadOptions{IgnoreInlineComment: true}, bytes.NewReader(raw))
	if err != nil {
		return
	}
	desired := cluster.openSVCDesiredPGCap(server)
	stale := map[string]string{}
	for k, v := range desired {
		if cur := strings.TrimSpace(cfg.Section("DEFAULT").Key(k).String()); cur != v {
			stale[k] = cur
		}
	}
	if len(stale) == 0 {
		return
	}
	if err := cluster.openSVCApplyPGKeywords(server, desired); err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlWarn, "OpenSVC PG cap of %s could not be reconciled: %s", server.URL, err)
		return
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo, "OpenSVC PG cap of %s reconciled to %v (was %v)", server.URL, desired, stale)
}
