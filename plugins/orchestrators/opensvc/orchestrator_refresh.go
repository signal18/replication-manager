// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package opensvc

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/opensvc"
	"github.com/signal18/replication-manager/plugins/orchestrators"
	"github.com/signal18/replication-manager/utils/misc"
)

// The definition of a running service: its refresh (the image and its pull policy, the whole
// definition re-rendered and pushed, the Galera bootstrap option, an app's maps), its render,
// its live resize and the pg update of its cap, an app's config keys and reload.

// DatabaseRefresh is what the refresh and the resize of a database ask of the server.
type DatabaseRefresh interface {
	// DeployImage is the image the cluster's release deploys.
	DeployImage() string
	// Galera: the cluster's topology is Galera.
	Galera() bool
	// OverrideImage makes the next render deploy img; restore undoes it.
	OverrideImage(img string) (restore func())
	// RenderV3On is the v3 definition placed for failover on nodes (nil: the server's agents),
	// or pinned to the server's agent.
	RenderV3On(failover bool, nodes []string) ([]byte, error)
	// CPUQuotaCores is the cores of the slice cap on the server's node.
	CPUQuotaCores() float64
	// DesiredPGCap are the pg keywords the server's definition must carry.
	DesiredPGCap() map[string]string
	// IsDown: the server does not answer.
	IsDown() bool
	// Heartbeats is the cluster's monitoring tick count.
	Heartbeats() int
	// ArmPGCap arms the pg update of the server's cap once it is up; PGCapPending tells it is
	// armed, ClearPGCapPending disarms it.
	ArmPGCap()
	PGCapPending() bool
	ClearPGCapPending()
	// TryPGCap takes the server's one pg update in flight; DonePGCap gives it back.
	TryPGCap() bool
	DonePGCap()
	// JobsCreateTable creates the jobs table the dbjobs container reads.
	JobsCreateTable() error
	// SetRestartCookie schedules a restart, SetDiskReprovCookie a reprovision for the disk size.
	SetRestartCookie()
	SetDiskReprovCookie()
	// DeploymentReady checks the dynamic resource deployment (its states).
	DeploymentReady()
	// SetDiskQuotaAbove records the volume a shrink left above the declared size (WARN0221);
	// ClearDiskQuotaAbove clears it.
	SetDiskQuotaAbove(declaredGB int, volumeBytes int64)
	ClearDiskQuotaAbove()
}

// EngineScript is a script an engine server's containers run from a config key of its app.
type EngineScript struct {
	Key string
	// Script is the script, rendered when it is written.
	Script func() (string, error)
}

// AppRefresh is what the refresh, the resize and the reload of an app ask of the app.
type AppRefresh interface {
	// Name is the app's name, its objects' name in the namespace.
	Name() string
	// MapsDigest is the digest of the maps the cluster renders now.
	MapsDigest() string
	// Sections is the app's definition as sections (a refusal kept on the app, APPERR012).
	Sections() (Sections, error)
	// SetTemplateMD5 records the definition pushed.
	SetTemplateMD5(md5 string)
	// EngineScripts are the scripts an engine server's containers run (the start script, the
	// configurator render).
	EngineScripts() []EngineScript
	// ReloadCommand is the template's reload command, "" none; HasConfigurator: the app's files
	// are rendered by a configurator.
	ReloadCommand() string
	HasConfigurator() bool
	// InstanceNodes are the nodes an instance runs on; anyNode: one of them is enough (a
	// failover app whose node is not known yet).
	InstanceNodes() (nodes []string, anyNode bool)
	// PGKeywords are the pg keywords of the app's plan; DiskVolumes the volumes that follow its
	// disk.
	PGKeywords() map[string]string
	DiskVolumes() []string
	// PGCapPending tells the pg update of its cap is armed, ClearPGCapPending disarms it.
	PGCapPending() bool
	ClearPGCapPending()
	// TryPGCap takes the app's one pg update in flight; DonePGCap gives it back.
	TryPGCap() bool
	DonePGCap()
	// PGCapFailed counts a failed pg update after start (its attempts so far);
	// PGCapSucceeded resets the count.
	PGCapFailed() int64
	PGCapSucceeded()
	// SetLiveResizeError records the failure of a live resize (APPERR011).
	SetLiveResizeError(msg string)
}

// ReloadTask is an app's reload task; ReloadCommandVariable its template's command.
const (
	ReloadTask            = "task#reload"
	ReloadCommandVariable = "APP_RELOAD_COMMAND"
)

// ErrNoReload: the app's template has no reload command. ErrNoReloadTask: the app's service was
// written before its template had a reload command.
var (
	ErrNoReload     = errors.New("its template has no " + ReloadCommandVariable)
	ErrNoReloadTask = errors.New("its service has no " + ReloadTask + " yet (update-opensvc-template or a reprovision adds it)")
	// ErrDiskStaysAbove: a volume the orchestrator does not shrink.
	ErrDiskStaysAbove = errors.New("the orchestrator does not shrink the volume: it stays above the declared disk")
)

// OnNodes runs fn on each node: every node must succeed, or at least one when anyNode.
func OnNodes(nodes []string, anyNode bool, fn func(node string) error) error {
	var errs []error
	for _, node := range nodes {
		if err := fn(node); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", node, err))
		}
	}
	if anyNode && len(errs) < len(nodes) {
		return nil
	}
	return errors.Join(errs...)
}

// Refresh: a database's image and pull policy (RefreshImage); its full re-render and push, live
// on the v3 API only (the collector API has no such call) or inert until its restart (the
// rolling upgrade's push); the v3 patch of container#db.command that removes the Galera
// bootstrap option (v2 keeps the option in a per-pod section, not covered, as at a start,
// #2350). An app's config maps (update-opensvc-config) or its whole definition. KeepImage is
// the restart rule of UpgradeDatabaseDeploymentOnStart (#1861): the image the service runs, read
// from its configuration.
func (o *Orchestrator) Refresh(d orchestrators.ServiceDescription, how orchestrators.Refresh) error {
	switch d.Kind {
	case orchestrators.KindDatabase:
		h := o.seam.Database(d)
		switch how.Scope {
		case orchestrators.RefreshImage:
			return o.SetPullPolicy(h, how.ForcePull)
		case orchestrators.RefreshBootstrapOption:
			svc := o.seam.Connect()
			if o.seam.Settings().UseCollectorAPI || !svc.IsV3() {
				return o.notSupported("RemoveDatabaseBootstrapOption")
			}
			return o.RemoveGaleraBootstrapOption(svc, h)
		case orchestrators.RefreshDefinition:
			if how.Inert {
				return o.UpdateDatabaseTemplate(h)
			}
			svc := o.seam.Connect()
			if !svc.IsV3() {
				return o.notSupported("RefreshDatabaseServiceDefinition")
			}
			if how.KeepImage {
				if img := o.backend().CurrentImage(h.Identity()); img != "" && img != o.seam.Settings().DBImage {
					o.seam.Log(config.LvlInfo,
						"Restart keeps the image %s runs (%s), prov-db-image %s is for the rolling upgrade", h.Identity().URL, img, o.seam.Settings().DBImage)
					defer h.OverrideImage(img)()
				}
			}
			return o.UpdateDatabaseTemplate(h)
		}
	case orchestrators.KindApp:
		h := o.seam.App(d)
		switch how.Scope {
		case orchestrators.RefreshConfig:
			return o.UpdateAppConfig(h)
		case orchestrators.RefreshDefinition:
			return o.UpdateAppTemplate(h)
		}
	}
	return o.seam.Unsupported.Refresh(d, how)
}

// RemoveGaleraBootstrapOption removes the bootstrap option from the live service config of a
// Galera node that runs in its cluster (OpenSVC v3, #2636). Nothing restarts.
func (o *Orchestrator) RemoveGaleraBootstrapOption(svc opensvc.Collector, h DatabaseHandle) error {
	d := h.Identity()
	d.Database.Galera = h.Galera()
	return o.backendWith(svc).RemoveGaleraBootstrapCommand(d)
}

// SetPullPolicy is the pull phase of an upgrade on the live definition, once the service's agent
// is found.
func (o *Orchestrator) SetPullPolicy(h DatabaseHandle, forcePull bool) error {
	b := o.backend()
	if _, err := o.DatabaseAgent(h); err != nil {
		return err
	}
	d := h.Identity()
	d.Delivery.Image = h.DeployImage()
	return b.SetPullPolicy(d, forcePull)
}

// UpdateDatabaseTemplate regenerates the service definition of a single server and pushes it via
// UpdateObjectV3. It does not trigger provisioning or wait for the service to start: safe to run
// on a live node.
func (o *Orchestrator) UpdateDatabaseTemplate(h DatabaseHandle) error {
	svc := o.seam.Connect()
	if !svc.IsV3() {
		return fmt.Errorf("update-opensvc-template requires OpenSVC v3 API")
	}
	id := h.Identity()
	// the refreshed definition maps the sensor keys; a namespace provisioned before the sensor
	// existed has none of them (#1944)
	o.ensureSensorPrerequisitesLogged(svc, id.ServiceName)
	// the refreshed jobs volume maps JOBS_API_KEY: published before, never a definition naming a
	// key the secret does not hold
	if err := o.PublishJobsKey(svc); err != nil {
		return err
	}
	var res []byte
	var err error
	if app, ok := h.EngineApp(); ok {
		// an engine server: its definition is the one its template renders (the same object,
		// the server's service); refreshed here like any server's, so the rolling restart and
		// the restart carry a changed mount or container without reprovisioning
		res, err = app.RenderV3()
		if err != nil {
			return err
		}
		// and the scripts its containers run from config keys: the start script and the
		// configurator render, written at provision, follow the build like the definition
		// (pg1 of pg-active-passive restarted on an old start script, 2026-10-06); the jobs
		// script has its own upgrade
		for _, e := range app.EngineScripts() {
			script, err := e.Script()
			if err != nil {
				return err
			}
			if err := svc.CreateConfigKeyValue(o.seam.Cluster.ClusterName(), app.Name(), e.Key, script); err != nil { // create updates an existing key
				return fmt.Errorf("config key %s of %s: %w", e.Key, app.Name(), err)
			}
		}
	} else {
		if _, err = o.DatabaseAgent(h); err != nil {
			return err
		}
		// the live placement is kept: a service provisioned pinned to one node stays pinned,
		// its data is on that node only (#2004)
		var liveNodes []string
		if h.FailoverPlacement() {
			if liveNodes, err = o.backendWith(svc).ServiceNodes(id.ServiceName); err != nil {
				return err
			}
		}
		res, err = h.RenderV3On(len(liveNodes) > 1, liveNodes)
		if err != nil {
			return err
		}
	}
	// pushed in place, returned once the node loaded it (#1792); its volume objects follow the
	// sizes it declares (a ColumnStore /dev/shm made at 512m)
	return o.backendWith(svc).PushDefinition(h.Identity(), res, id.URL, id.URL, true, nil)
}

// UpdateAppTemplate regenerates the service definition of an app and pushes it in place
// (UpdateObjectV3), as UpdateDatabaseTemplate does for a database server before a rolling
// restart: a changed mount, environment or container reaches the live object without a
// reprovisioning, the next restart runs the new definition. Returns once the node has loaded it
// (#1792).
func (o *Orchestrator) UpdateAppTemplate(h AppHandle) error {
	// a monitor-only app's service is not ours: replacing its definition with our template
	// would break it (it was written by hand, with containers our template does not have)
	if err := h.RefuseMonitorOnly(); err != nil {
		return err
	}
	svc := o.seam.Connect()
	if !svc.IsV3() {
		return fmt.Errorf("the service definition update requires the OpenSVC v3 API")
	}
	// the refreshed definition carries the sensor sidecar, whose keys only the provisioning
	// published: an app got a sidecar without SENSOR_API_KEY nor its APP_JOB_SCRIPT key and the
	// instance ended warn (#1944)
	obj := h.Object()
	o.ensureSensorPrerequisitesLogged(svc, obj.ServiceName)
	res, err := h.RenderV3()
	if err != nil {
		return err
	}
	// pushed in place, returned once the node loaded it; its volume objects follow the sizes it
	// declares (PushDefinition)
	d := h.Object() // the object the template was rendered for
	return o.backendWith(svc).PushDefinition(d, res, d.Name, d.ID, false,
		func() { h.SetTemplateMD5(misc.GetMD5HashFromBytes(res)) })
}

// PushAppVariableMaps pushes the app's maps and records the rendering they were pushed from in
// the app's config object.
func (o *Orchestrator) PushAppVariableMaps(h AppHandle) error {
	// a monitor-only app has no config or secret object of ours: creating them would write
	// into the namespace of a service that is not ours
	if err := h.RefuseMonitorOnly(); err != nil {
		return err
	}
	// Agent is used only for the object-creation step (CreateSecret/CreateConfig). On V3 the
	// agent argument is ignored entirely; on V2 it becomes the o-node header, with an empty
	// string falling back to "ANY". Key-value writes always use ANY. So we try to resolve the
	// agent but do not block on failure.
	agentName := ""
	if agent, err := o.AppAgent(h); err != nil {
		o.seam.Log(config.LvlWarn,
			"Could not resolve agent for app %q (configured agents: %s): %v — proceeding with agent=ANY",
			h.Name(), h.Agents(), err)
	} else {
		agentName = agent.Node_name
	}
	if err := o.PushAppMaps(agentName, h); err != nil {
		return err
	}
	// the rendering the maps were pushed from, recorded in the app's config object
	return o.backend().MarkAppMaps(o.seam.Cluster.ClusterName(), h.Name(), h.MapsDigest())
}

// UpdateAppConfig is update-opensvc-config: it pushes the app's config/secret maps, then
// refreshes the definition of a provisioned app: on v3 in place, on v2 its environment keywords
// (#2282).
func (o *Orchestrator) UpdateAppConfig(h AppHandle) error {
	if err := o.PushAppVariableMaps(h); err != nil {
		return err
	}
	obj := h.Object()
	return o.backend().RefreshAppConfig(AppConfigRefresh{
		ServiceName: obj.ServiceName,
		Agent:       obj.Placement.Agent,
		ProvType:    o.seam.Settings().ProvType,
		Render:      h.Sections,
		Refresh:     func() error { return o.UpdateAppTemplate(h) },
	})
}

// ConfigCurrent: the app's config object holds the marker of what the cluster renders now.
func (o *Orchestrator) ConfigCurrent(d orchestrators.ServiceDescription) (bool, error) {
	if d.Kind != orchestrators.KindApp {
		return o.seam.Unsupported.ConfigCurrent(d)
	}
	h := o.seam.App(d)
	if o.seam.Settings().UseCollectorAPI {
		return false, orchestrators.ErrOrchestratorNotSupported
	}
	b := o.backend()
	return b.AppMapsCurrent(o.seam.Cluster.ClusterName(), h.Name(), h.MapsDigest())
}

// Definition renders the database template of the API version in use, without pushing it.
func (o *Orchestrator) Definition(d orchestrators.ServiceDescription) ([]byte, []byte, error) {
	if d.Kind != orchestrators.KindDatabase {
		return o.seam.Unsupported.Definition(d)
	}
	h := o.seam.Database(d)
	var rendered []byte
	var err error
	if svc := o.seam.Connect(); svc.IsV3() {
		rendered, err = h.RenderV3()
	} else {
		rendered, err = h.RenderV2()
	}
	return nil, rendered, err
}

// Resize moves a database's pg_cpu_quota on the PG slice, v3 only, when the cap lives on the
// slice (prov-db-docker-run-args-limit off).
func (o *Orchestrator) Resize(d orchestrators.ServiceDescription) error {
	if d.Kind != orchestrators.KindDatabase {
		return o.seam.Unsupported.Resize(d)
	}
	h := o.seam.Database(d)
	if o.seam.Settings().DBDockerRunArgsLimit {
		return o.notSupported("ResizeDatabaseCPU")
	}
	if svc := o.seam.Connect(); svc.IsV3() {
		if err := o.ResizeCPU(h); err != nil {
			return fmt.Errorf("Live cpu cgroup resize failed on %s (DB tuning applied, container cap unchanged): %s", h.Identity().URL, err)
		}
	}
	return nil
}

// ApplyPGKeywords writes process-group (cgroup) keywords into the server's service DEFAULT
// section, waits for the node to LOAD the new config, then re-applies the limits live via the
// om3 pg update action, no restart. Shared by the memory and cpu live resizes. v3 only (the
// caller checks IsV3).
func (o *Orchestrator) ApplyPGKeywords(h DatabaseHandle, kv map[string]string) error {
	id := h.Identity()
	return o.backend().ApplyPGKeywords(id.ServiceName, []string{h.Agent()}, kv)
}

// ResizeCPU moves the container CPU cap on the om3 PG slice live (pg_cpu_quota + pg update), the
// cpu twin of ResizeMemory. Only meaningful when the cap lives on the slice
// (prov-db-docker-run-args-limit off, see WARN0214): under a docker --cpus cap the tighter docker
// scope binds and the slice change has no effect.
func (o *Orchestrator) ResizeCPU(h DatabaseHandle) error {
	cores := o.seam.Settings().Cores
	if _, err := strconv.ParseFloat(cores, 64); err != nil {
		return fmt.Errorf("invalid prov-db-cpu-cores %q", cores)
	}
	// the slice cap is the plan's contract (tier x cores per DBU), never below the technical
	// cores the resize just moved, in logical CPUs on the server's node
	c := h.CPUQuotaCores()
	q := CPUQuotaKeyword(c)
	if err := o.ApplyPGKeywords(h, map[string]string{"pg_cpu_quota": q}); err != nil {
		return err
	}
	o.seam.Log(config.LvlInfo,
		"OpenSVC live cgroup resize applied on %s (pg_cpu_quota=%s = %.2f cores)", h.Identity().URL, q, c)
	return nil
}

// ResizeMemory moves the container MEMORY cap on the om3 PG slice live (pg_mem_limit + pg
// update), no restart. Only available on OpenSVC v3 (pg update is a v3 action); on v2 it falls
// back to a restart. Grow safety is enforced by the caller ordering (infra before the DB memory
// raise).
func (o *Orchestrator) ResizeMemory(h DatabaseHandle) (bool, error) {
	url := h.Identity().URL
	if o.seam.Settings().DBDockerRunArgsLimit {
		// the container is capped at the docker scope (--memory in its run args, WARN0214): a
		// pg_mem_limit on the om3 slice would not raise that cap, and reporting the resize
		// applied would grow the database's buffers (innodb_buffer_pool_size) inside the
		// unchanged cap: an OOM. Not applied: the new size takes effect at a restart (the run
		// args rendered again), as the cpu path does.
		h.DeploymentReady()
		o.seam.Log(config.LvlWarn,
			"Live memory resize not applied on %s: the container's memory is capped by its docker run args (prov-db-docker-run-args-limit), which a live cgroup change does not move; the database memory is kept as it is and a restart is scheduled to apply the new size", url)
		h.SetRestartCookie()
		return false, nil
	}
	svc := o.seam.Connect()
	if !svc.IsV3() {
		o.seam.Log(config.LvlInfo, "OpenSVC v2 has no live pg update, scheduling restart on %s", url)
		h.SetRestartCookie()
		return false, nil
	}
	memMB, err := config.ParseUnitMeasurementToInt("M,bytes,required", o.seam.Settings().Mem, true)
	if err != nil {
		return false, err
	}
	kv := map[string]string{"pg_mem_limit": strconv.FormatInt(int64(memMB)*1024*1024, 10)}
	if err := o.ApplyPGKeywords(h, kv); err != nil {
		return false, err
	}
	o.seam.Log(config.LvlInfo, "OpenSVC live cgroup resize applied on %s (pg_mem_limit=%dMB)", url, memMB)
	return true, nil
}

// ResizeDisk moves the server's data volume live (#1854): env.size on the service (what
// volume#01 declares, so a later provision agrees) then the om3 resize action on the volume
// object <ns>/vol/<svcname>, which writes the size into the volume config and moves the chain
// down to the head dataset. Up or down: rc40 grows only, so a shrink comes back with the volume
// untouched and is tracked (WARN0221) until the om3 release that lowers a quota down to the used
// data. v3 only: v2 has no resize action, reprovision instead.
func (o *Orchestrator) ResizeDisk(h DatabaseHandle, gb int) (bool, error) {
	svc := o.seam.Connect()
	id := h.Identity()
	if !svc.IsV3() {
		o.seam.Log(config.LvlInfo, "OpenSVC v2 has no volume resize, scheduling reprovision on %s", id.URL)
		h.SetDiskReprovCookie()
		return false, nil
	}
	size := strconv.Itoa(gb) + "g"
	ns, _, svcname, err := o.backend().WriteObjectKeywords(id.ServiceName, "env", map[string]string{"size": size})
	if err != nil {
		return false, err
	}
	applied, above, err := o.backendWith(svc).ResizeVolume(ns, svcname, gb, id.URL)
	if err != nil {
		return false, err
	}
	if above != 0 {
		// rc40 grows only: the declaration moved (env.size), the volume did not; tracked as
		// WARN0221 until the om3 release that lowers a quota down to the used data
		h.SetDiskQuotaAbove(gb, above)
		return false, nil
	}
	if applied {
		h.ClearDiskQuotaAbove()
	}
	return applied, nil
}

// ResizeApp moves the app's container cap live: the pg keywords of its plan in the service
// DEFAULT section, then a pg update on each node (the database primitive). False with no error
// when no live path exists: OpenSVC v2, or the docker run_args cap binds.
func (o *Orchestrator) ResizeApp(h AppHandle) (bool, error) {
	b := o.backend()
	s := o.seam.Settings()
	if !b.Svc.IsV3() || s.UseCollectorAPI {
		return false, nil
	}
	name, serviceName := h.Name(), h.Object().ServiceName
	if s.DBDockerRunArgsLimit {
		o.seam.LogModule(config.ConstLogModApp, config.LvlInfo,
			"App %s: the container cap is the docker --memory/--cpus of run_args (prov-db-docker-run-args-limit), moved by the reprovision only", name)
		return false, nil
	}
	kv := h.PGKeywords()
	if len(kv) == 0 {
		return false, fmt.Errorf("no memory or cores in the plan of %s", name)
	}
	nodes, anyNode := h.InstanceNodes()
	o.seam.LogModule(config.ConstLogModApp, config.LvlInfo,
		"App %s: container cap pg_mem_limit=%s pg_cpu_quota=%s written to %s, applying with om %s instance pg update --node %s",
		name, kv["pg_mem_limit"], kv["pg_cpu_quota"], serviceName, serviceName, strings.Join(nodes, ","))
	if !anyNode {
		if err := o.backend().ApplyPGKeywords(serviceName, nodes, kv); err != nil {
			return false, err
		}
		return true, nil
	}
	// a failover app on an unknown node: the keywords once, the pg update where it runs
	ns, kind, svcname, err := o.backend().WriteObjectKeywords(serviceName, "DEFAULT", kv)
	if err != nil {
		return false, err
	}
	if err := OnNodes(nodes, true, func(node string) error {
		return b.SettleAndPGUpdate(ns, kind, svcname, node)
	}); err != nil {
		return false, err
	}
	return true, nil
}

// ResizeAppDisk moves each volume of the app that follows its disk to gb; a volume the
// orchestrator does not shrink is ErrDiskStaysAbove.
func (o *Orchestrator) ResizeAppDisk(h AppHandle, gb int) (bool, error) {
	applied, above, err := o.backend().ResizeAppDisk(h.Object().ServiceName, h.DiskVolumes(), gb, h.Name())
	if err != nil {
		return false, err
	}
	if above {
		return false, ErrDiskStaysAbove
	}
	return applied, nil
}

// ReloadAppConfiguration makes the running app take its new plan: the configurator files
// rendered again and pushed with the app's keys, then task#reload on each node once the node
// loaded the new keys.
func (o *Orchestrator) ReloadAppConfiguration(h AppHandle) error {
	// any configurator type, not only a database engine: a php app's files follow its plan too
	hasConfigurator := h.HasConfigurator()
	if !hasConfigurator && h.ReloadCommand() == "" {
		return nil // nothing in the app follows its size
	}
	b := o.backend()
	nodes, anyNode := h.InstanceNodes()
	if hasConfigurator {
		if err := o.PushAppVariableMaps(h); err != nil {
			return fmt.Errorf("configuration not pushed: %w", err)
		}
		if b.Svc.IsV3() {
			if err := OnNodes(nodes, anyNode, func(node string) error {
				return b.WaitAppConfigSettled(node, o.seam.Cluster.ClusterName(), h.Name())
			}); err != nil {
				return fmt.Errorf("configuration not loaded: %w", err)
			}
		}
	}
	if err := o.ReloadApp(h); err != nil {
		if errors.Is(err, ErrNoReload) || errors.Is(err, ErrNoReloadTask) {
			// the new configuration applies at its next start
			o.seam.LogModule(config.ConstLogModApp, config.LvlWarn, "App %s: %s: the new configuration applies at its next start", h.Name(), err)
			return nil
		}
		return err
	}
	return nil
}

// ReloadApp runs the app's task#reload (its template's APP_RELOAD_COMMAND) on each node: the
// last step of a live resize (ReloadAppConfiguration) and the operator's Reload. ErrNoReload,
// ErrNoReloadTask: nothing to run.
func (o *Orchestrator) ReloadApp(h AppHandle) error {
	if h.ReloadCommand() == "" {
		return ErrNoReload
	}
	b := o.backend()
	serviceName := h.Object().ServiceName
	if !b.HasSection(serviceName, ReloadTask) {
		return ErrNoReloadTask
	}
	nodes, anyNode := h.InstanceNodes()
	return OnNodes(nodes, anyNode, func(node string) error {
		o.seam.LogModule(config.ConstLogModApp, config.LvlInfo,
			"App %s: reloading with om %s instance run --rid %s --node %s", h.Name(), serviceName, ReloadTask, node)
		return b.RunTask(o.seam.Cluster.ClusterName(), serviceName, node, ReloadTask)
	})
}

// Reload runs an app's task#reload on each node.
func (o *Orchestrator) Reload(d orchestrators.ServiceDescription) error {
	if d.Kind != orchestrators.KindApp {
		return o.seam.Unsupported.Reload(d)
	}
	return o.ReloadApp(o.seam.App(d))
}

// ConfigKey and SetConfigKey read and write a config key of an app's config object.
func (o *Orchestrator) ConfigKey(d orchestrators.ServiceDescription, key string) ([]byte, error) {
	if d.Kind != orchestrators.KindApp {
		return o.seam.Unsupported.ConfigKey(d, key)
	}
	h := o.seam.App(d)
	svc := o.seam.Connect()
	return svc.GetConfigKeyValueV3(o.seam.Cluster.ClusterName(), h.Name(), key)
}

func (o *Orchestrator) SetConfigKey(d orchestrators.ServiceDescription, key string, value string) error {
	if d.Kind != orchestrators.KindApp {
		return o.seam.Unsupported.SetConfigKey(d, key, value)
	}
	h := o.seam.App(d)
	svc := o.seam.Connect()
	return svc.CreateConfigKeyValue(o.seam.Cluster.ClusterName(), h.Name(), key, value)
}

// ResourceCap is the cap an app's service runs under as its definition on the v3 agent says.
func (o *Orchestrator) ResourceCap(d orchestrators.ServiceDescription) (int, int, error) {
	if d.Kind != orchestrators.KindApp {
		return o.seam.Unsupported.ResourceCap(d)
	}
	serviceName := o.seam.App(d).Object().ServiceName
	parts := strings.SplitN(serviceName, "/", 3)
	if o.seam.Settings().UseCollectorAPI || len(parts) != 3 {
		return 0, 0, ErrAppCapNotRead
	}
	return o.backend().AppResourceCap(serviceName)
}

// PrepareTestDatabase creates the jobs table the dbjobs container reads.
func (o *Orchestrator) PrepareTestDatabase(d orchestrators.ServiceDescription) error {
	return o.seam.Database(d).JobsCreateTable()
}

// The container cap on the om3 PG slice (prov-db-docker-run-args-limit = false) is written as
// pg_cpu_quota/pg_mem_limit keywords, but om3 (rc43) applies them to the systemd slice ONLY on
// an `instance pg update`, never at instance start (2026-10-06). A start or provision therefore
// arms the pg update, and the first refresh that sees the service running runs it.

// ArmResourceCap arms the pg update of a database's PG slice.
func (o *Orchestrator) ArmResourceCap(d orchestrators.ServiceDescription) error {
	if d.Kind != orchestrators.KindDatabase {
		return o.seam.Unsupported.ArmResourceCap(d)
	}
	o.seam.Database(d).ArmPGCap()
	return nil
}

// ApplyResourceCap runs the armed pg update (and a database's cap reconciliation), off the tick.
func (o *Orchestrator) ApplyResourceCap(d orchestrators.ServiceDescription) error {
	switch d.Kind {
	case orchestrators.KindDatabase:
		o.ApplyDatabaseCap(o.seam.Database(d))
		return nil
	case orchestrators.KindApp:
		o.ApplyAppCap(o.seam.App(d))
		return nil
	}
	return o.seam.Unsupported.ApplyResourceCap(d)
}

// ApplyDatabaseCap runs the pg update armed on a connected server, then disarms it; a failure
// keeps it for the next tick. It also reconciles the keywords themselves: when the object's
// pg_cpu_quota/pg_mem_limit differ from what prov-db-* say (a renderer change, a plan change
// applied elsewhere, a hand edit), they are rewritten and applied: no definition stays stale
// until the next restart (2026-10-07). Checked once a minute.
func (o *Orchestrator) ApplyDatabaseCap(h DatabaseHandle) {
	if s := o.seam.Settings(); s.ClusterOrchestrator != config.ConstOrchestratorOpenSVC || s.UseCollectorAPI || h.IsDown() {
		return
	}
	if !h.PGCapPending() {
		if h.Heartbeats()%30 == 0 && h.TryPGCap() {
			go func() {
				defer h.DonePGCap()
				o.reconcileDatabaseCap(h)
			}()
		}
		return
	}
	// Off the monitor tick: the om3 calls are bounded by the client's context timeout but a
	// slow daemon must not stall this server's refresh (PR #1899 review); one run at a time.
	if !h.TryPGCap() {
		return
	}
	go func() {
		defer h.DonePGCap()
		o.applyDatabaseCap(h)
	}()
}

// applyDatabaseCap is the pg update of a pending cap, run off the tick.
func (o *Orchestrator) applyDatabaseCap(h DatabaseHandle) {
	svc := o.seam.Connect()
	if !svc.IsV3() {
		h.ClearPGCapPending()
		return
	}
	id := h.Identity()
	node := h.PlacementNode()
	if err := svc.PGUpdateInstanceV3(node, id.ServiceName, ""); err != nil {
		o.seam.Log(config.LvlWarn, "OpenSVC pg update after start failed on %s (node %s), retried next tick: %s", id.URL, node, err)
		return
	}
	o.seam.Log(config.LvlInfo, "OpenSVC pg update after start on %s (node %s): container cap applied on the PG slice", id.URL, node)
	h.ClearPGCapPending()
}

// reconcileDatabaseCap compares the object's pg keywords with the desired cap and, when they
// differ, writes and applies them live (ApplyPGKeywords). Servers whose cap is a docker limit
// (plain database servers with prov-db-docker-run-args-limit) are left alone.
func (o *Orchestrator) reconcileDatabaseCap(h DatabaseHandle) {
	if _, engine := h.EngineApp(); o.seam.Settings().DBDockerRunArgsLimit && !engine {
		return
	}
	b := o.backend()
	if !b.Svc.IsV3() {
		return
	}
	id := h.Identity()
	desired := h.DesiredPGCap()
	keys := make([]string, 0, len(desired))
	for k := range desired {
		keys = append(keys, k)
	}
	current := b.DefinitionKeywords(id.ServiceName, "DEFAULT", keys)
	if current == nil {
		return
	}
	stale := map[string]string{}
	for k, v := range desired {
		if cur := current[k]; cur != v {
			stale[k] = cur
		}
	}
	if len(stale) == 0 {
		return
	}
	if err := o.ApplyPGKeywords(h, desired); err != nil {
		o.seam.Log(config.LvlWarn, "OpenSVC PG cap of %s could not be reconciled: %s", id.URL, err)
		return
	}
	o.seam.Log(config.LvlInfo, "OpenSVC PG cap of %s reconciled to %v (was %v)", id.URL, desired, stale)
}

// AppPGCapMaxAttempts bounds the retries of the pg update after start (F4: nothing is retried to
// infinity): past it the app is disarmed and APPERR011 says the cap is not on the slice until
// the next start or resize.
const AppPGCapMaxAttempts = 5

// ApplyAppCap runs the armed pg update on the nodes of the app, off the refresh (one at a time),
// and keeps it armed until they took it, at most AppPGCapMaxAttempts times.
func (o *Orchestrator) ApplyAppCap(h AppHandle) {
	if !h.PGCapPending() || !h.TryPGCap() {
		return
	}
	go func() {
		defer h.DonePGCap()
		defer func() {
			if r := recover(); r != nil {
				o.seam.LogModule(config.ConstLogModApp, config.LvlErr, "App %s: pg update after start panicked: %v", h.Name(), r)
			}
		}()
		b := o.backend()
		if !b.Svc.IsV3() {
			h.ClearPGCapPending()
			return
		}
		serviceName := h.Object().ServiceName
		nodes, anyNode := h.InstanceNodes()
		err := OnNodes(nodes, anyNode, func(node string) error { return b.PGUpdateInstance(node, serviceName) })
		if err != nil {
			if n := h.PGCapFailed(); n >= AppPGCapMaxAttempts {
				h.PGCapSucceeded()
				h.ClearPGCapPending()
				h.SetLiveResizeError(fmt.Sprintf("container cap not applied on the PG slice after start (%d attempts): %s", n, err))
				return
			}
			o.seam.LogModule(config.ConstLogModApp, config.LvlWarn, "App %s: pg update after start failed, retried next refresh: %s", h.Name(), err)
			return
		}
		h.PGCapSucceeded()
		o.seam.LogModule(config.ConstLogModApp, config.LvlInfo,
			"App %s: container cap applied on the PG slice after start (om %s instance pg update)", h.Name(), serviceName)
		h.ClearPGCapPending()
	}()
}
