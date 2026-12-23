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
	"gopkg.in/ini.v1"
)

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
