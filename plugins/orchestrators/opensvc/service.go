// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package opensvc

import (
	"bytes"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/opensvc"
	"github.com/signal18/replication-manager/plugins/orchestrators"
	"gopkg.in/ini.v1"
)

// The lifecycle of a service on the agent: start, stop, restart, freeze, abort, clear, the pull
// policy refresh, the unprovision. One set of methods for every kind of service: what differs
// between a database, a proxy and an app is read from the description (its kind, its placement,
// its fields), never a method per kind (doc/implementation/cluster/SERVICE_DESCRIPTION.md
// section 8). The agent's calls are those of the cluster package before the move, in the same
// order: the goldens of the agent calls (cluster/testdata/render/opensvc/actions) prove it.

// ActionSettings are the cluster's settings the lifecycle actions read, copied at each call.
type ActionSettings struct {
	// UseCollectorAPI: the collector API (opensvc-use-collector-api).
	UseCollectorAPI bool
	// UseOrchestratedStart: a database start is an abort then a restart
	// (prov-opensvc-use-orchestrated-start).
	UseOrchestratedStart bool
	// V3ProvisionDelay is the pause between the creation of a v3 object and its provision
	// (prov-opensvc-v3-provision-delay).
	V3ProvisionDelay int
	// SphinxAgents are the agents of the Sphinx proxies (prov-sphinx-agents).
	SphinxAgents string
	// ClusterOrchestrator is the orchestrator type the cluster's services are dispatched on.
	ClusterOrchestrator string
	// ProvType is the database services' container runtime (prov-db-service-type).
	ProvType string
	// DBImage is the database image of the cluster's release (prov-db-image).
	DBImage string
	// DBDockerRunArgsLimit: the container cap is the docker run args' (prov-db-docker-run-args-limit).
	DBDockerRunArgsLimit bool
	// Cores and Mem are the database container's plan (prov-db-cpu-cores, prov-db-memory).
	Cores string
	Mem   string
	// NetCNI: the services get the CNI network (prov-net-cni); OrchestratorCluster is the
	// orchestrator's cluster name (prov-orchestrator-cluster), its DNS domain.
	NetCNI              bool
	OrchestratorCluster string
	// CollectorHost is the agent's address (prov-host).
	CollectorHost string
}

// Backend drives the services of one cluster on its agent, through one connection.
type Backend struct {
	Svc      opensvc.Collector
	Settings ActionSettings
	// Log is the orchestrator module's logger.
	Log func(level string, format string, args ...interface{})
	// LogModule logs in another module of the cluster's log (the app's, the general one): the
	// lines that were written there before the move stay there.
	LogModule func(module int, level string, format string, args ...interface{})
	// OpenState opens a cluster state of the orchestrator (WARN0045, WARN0046: a queued or
	// waiting collector action).
	OpenState func(code string)
	// SetVolumeRefusal records (r) or clears (nil) the refusal of a volume object's grow to the
	// size its pushed definition declares (WARN0384, the config domain).
	SetVolumeRefusal func(path string, r *VolumeRefusal)
}

// Handle is what the backend may ask of the service a description describes, besides the
// description: values the orchestrator itself is asked for when they are needed, never before
// (the agent calls stay in their order), and the marks of the service's own state.
type Handle interface {
	// RunningNode is the node the service runs on, asked to the orchestrator when it is not
	// known yet, its assigned agent otherwise: the instance actions go there.
	RunningNode() string
	// CollectorAgent is the agent of the service on the collector API (its round robin over the
	// agents of its kind); CollectorAgents every agent of an app there.
	CollectorAgent() (opensvc.Host, error)
	CollectorAgents() ([]opensvc.Host, error)
	// Started: the service was started or restarted (an app arms the pg update of its cap).
	Started()
}

// word is the kind of a service in the log lines.
func word(d orchestrators.ServiceDescription) string {
	switch d.Kind {
	case orchestrators.KindProxy:
		return "proxy"
	case orchestrators.KindApp:
		return "app"
	}
	return "database"
}

// logID names the service in the unprovision lines: a database by its service name, another
// service by its identifier.
func logID(d orchestrators.ServiceDescription) string {
	if d.Kind == orchestrators.KindDatabase {
		return d.ServiceName
	}
	return d.ID
}

// collectorName is the service's name on the collector API: a database's own service name, a
// proxy's or an app's <namespace>/svc/<name>.
func collectorName(d orchestrators.ServiceDescription) string {
	if d.Kind == orchestrators.KindDatabase {
		return d.ServiceName
	}
	return d.Namespace + "/svc/" + d.Name
}

// spread: a database service placed on several agents (its prov-db-agents): the orchestrator
// places it, an instance action on one node would fight its placement.
func spread(d orchestrators.ServiceDescription) bool {
	return d.Kind == orchestrators.KindDatabase && len(d.Placement.Agents) > 1
}

// Start starts the service: on node when one is given (an app's instance), else where it runs.
func (b *Backend) Start(d orchestrators.ServiceDescription, h Handle, node string) error {
	svc := b.Svc
	if d.Kind == orchestrators.KindApp {
		return b.startApp(d, h, node)
	}
	if b.Settings.UseCollectorAPI {
		service, err := svc.GetServiceFromName(collectorName(d))
		if err != nil {
			return err
		}
		agent, err := h.CollectorAgent()
		if err != nil {
			return err
		}
		svc.StartService(agent.Node_id, service.Svc_id)
		return nil
	}
	if !svc.IsV3() {
		if d.Kind == orchestrators.KindDatabase {
			b.Log(config.LvlInfo, "OpenSVC V2 start for %s", d.URL)
		}
		err := svc.StartServiceV2(d.Namespace, d.ServiceName, d.Placement.Agent)
		if err != nil {
			if d.Kind == orchestrators.KindDatabase {
				b.Log(config.LvlErr, "Can not start database: %s", err)
			} else {
				b.Log(config.LvlErr, "Can not start proxy:  %s ", err)
			}
			return err
		}
		return nil
	}
	if d.Kind == orchestrators.KindProxy {
		if err := b.startOrRecover(d.Namespace, d.ServiceName); err != nil {
			b.Log(config.LvlErr, "Can not start proxy:  %s ", err)
			return err
		}
		return nil
	}
	if err := b.syncGaleraBootstrapCommand(d); err != nil {
		b.Log(config.LvlWarn, "Galera bootstrap option of %s not checked before its start: %s", d.URL, err)
	}
	if b.Settings.UseOrchestratedStart {
		// HA-safe path: abort (clears warn + cancels pending orchestration)
		// then restart (atomic stop+start, avoids race with repman detecting
		// the service as down between stop and start).
		b.Log(config.LvlInfo, "OpenSVC V3 orchestrated start: abort + restart for %s", d.URL)
		if abortErr := svc.AbortServiceV3(d.Namespace, d.ServiceName); abortErr != nil {
			b.Log(config.LvlWarn, "OpenSVC V3 abort before start failed for %s: %s (proceeding)", d.URL, abortErr)
		}
		if err := b.restartWhenIdle(d.Namespace, d.ServiceName); err != nil {
			b.Log(config.LvlErr, "OpenSVC V3 orchestrated restart failed for %s: %s", d.URL, err)
			return err
		}
		return nil
	}
	// Default: instance-level start (om start --local). Bypasses the
	// orchestrator's global monitor state check so it works even when the
	// service is in warn state. Does not coordinate failover volumes.
	if spread(d) {
		// a service placed on several agents (its prov-db-agents): the orchestrator
		// picks the node, an instance start on one node would fight its placement
		b.Log(config.LvlInfo, "OpenSVC V3 orchestrated start for %s (failover placement)", d.URL)
		err := StartOrRecoverWarn(
			func() error { return svc.StartServiceV3(d.Namespace, d.ServiceName) },
			func(refusal error) error {
				b.Log(config.LvlInfo, "Start of %s refused (%s): abort then restart", d.URL, strings.TrimSpace(refusal.Error()))
				if abortErr := svc.AbortServiceV3(d.Namespace, d.ServiceName); abortErr != nil {
					b.Log(config.LvlWarn, "Abort of %s before restart failed: %s (proceeding)", d.URL, abortErr)
				}
				return b.restartWhenIdle(d.Namespace, d.ServiceName)
			},
			3*time.Minute, 5*time.Second)
		if err != nil {
			b.Log(config.LvlErr, "OpenSVC V3 start failed for %s: %s", d.URL, err)
		}
		return err
	}
	agent := h.RunningNode()
	b.Log(config.LvlInfo, "OpenSVC V3 instance start for %s on node %s", d.URL, agent)
	if err := svc.StartInstanceV3(agent, d.ServiceName); err != nil {
		b.Log(config.LvlErr, "OpenSVC V3 instance start failed for %s: %s", d.URL, err)
		return err
	}
	return nil
}

// startApp starts an app: the instance on node, unfrozen after (its stop on the node froze it),
// or every instance by orchestration.
func (b *Backend) startApp(d orchestrators.ServiceDescription, h Handle, node string) error {
	svc := b.Svc
	if svc.IsV3() && !AllNodes(node) {
		// a node given: that instance only, then unfrozen (its stop on the node froze it)
		if err := StartWhenStopped(func() error { return svc.StartInstanceV3(node, d.ServiceName) }, StartStoppingTimeout, StartStoppingPause); err != nil {
			b.Log(config.LvlErr, "Can not start app %s on %s: %s", d.Name, node, err)
			return err
		}
		if err := svc.UnfreezeInstanceV3(node, d.ServiceName); err != nil {
			b.Log(config.LvlWarn, "Can not unfreeze app %s on %s: %s", d.Name, node, err)
		}
		h.Started()
		return nil
	}
	if svc.IsV3() {
		err := StartWhenStopped(func() error { return b.startOrRecover(d.Namespace, d.ServiceName) }, StartStoppingTimeout, StartStoppingPause)
		if err != nil {
			b.Log(config.LvlErr, "Can not start app:  %s ", err)
			return err
		}
		h.Started()
		return nil
	}
	agent := d.Placement.Agent
	if strings.ToUpper(node) == "ALL" {
		for _, n := range strings.Split(d.App.Config.ProvAppAgents, ",") {
			if err := svc.StartServiceV2(d.Namespace, d.ServiceName, n); err != nil {
				b.Log(config.LvlErr, "Can not start app:  %s ", err)
				return err
			}
		}
		return nil
	}
	if node != "" {
		agent = node
	}
	if err := svc.StartServiceV2(d.Namespace, d.ServiceName, agent); err != nil {
		b.Log(config.LvlErr, "Can not start app:  %s ", err)
		return err
	}
	return nil
}

// Stop stops the service: on node when one is given (an app's instance, frozen first), else
// where it runs.
func (b *Backend) Stop(d orchestrators.ServiceDescription, h Handle, node string) error {
	svc := b.Svc
	if b.Settings.UseCollectorAPI {
		service, err := svc.GetServiceFromName(collectorName(d))
		if err != nil {
			return err
		}
		if d.Kind == orchestrators.KindApp && node != "" {
			agents, err := h.CollectorAgents()
			if err != nil {
				b.Log(config.LvlErr, "Can not find app agents:  %s ", err)
				return err
			}
			for _, agent := range agents {
				if strings.ToUpper(node) == "ALL" || strings.EqualFold(node, agent.Node_name) {
					if _, err := svc.StopService(agent.Node_id, service.Svc_id); err != nil {
						b.Log(config.LvlErr, "Can not stop app in %s:  %s ", agent.Node_name, err)
						return err
					}
				}
			}
			return nil
		}
		agent, err := h.CollectorAgent()
		if err != nil {
			return err
		}
		svc.StopService(agent.Node_id, service.Svc_id)
		return nil
	}
	if !svc.IsV3() {
		agent := d.Placement.Agent
		switch d.Kind {
		case orchestrators.KindDatabase:
			b.Log(config.LvlInfo, "OpenSVC V2 stop for %s", d.URL)
		case orchestrators.KindApp:
			if strings.ToUpper(node) == "ALL" {
				agent = "*"
			} else if node != "" {
				agent = node
			}
		}
		if err := svc.StopServiceV2(d.Namespace, d.ServiceName, agent); err != nil {
			b.logStopFailed(d, err)
			return err
		}
		return nil
	}
	switch d.Kind {
	case orchestrators.KindApp:
		if !AllNodes(node) {
			// a node given: that instance only, like the restart (#2223), frozen first so the
			// orchestrator does not start it again or move it while it is stopped; its start
			// on the node unfreezes it
			if err := svc.FreezeInstanceV3(node, d.ServiceName); err != nil {
				b.Log(config.LvlWarn, "Can not freeze app %s on %s: %s (stopping it unfrozen)", d.Name, node, err)
			}
			if err := svc.StopInstanceV3(node, d.ServiceName); err != nil {
				b.Log(config.LvlErr, "Can not stop app %s on %s: %s", d.Name, node, err)
				return err
			}
			return nil
		}
	case orchestrators.KindDatabase:
		if !spread(d) {
			// the instance to stop is where the service RUNS: not necessarily the agent the
			// round robin assigned (pg2 of pg-stream: the stop went to an idle node and
			// nothing stopped, 2026-10-06)
			agent := h.RunningNode()
			b.Log(config.LvlInfo, "OpenSVC V3 instance stop for %s on node %s", d.URL, agent)
			if err := svc.StopInstanceV3(agent, d.ServiceName); err != nil {
				b.Log(config.LvlErr, "Can not stop database: %s", err)
				return err
			}
			return nil
		}
		// a service placed on several agents (its prov-db-agents) is stopped by the
		// orchestration, which holds it down on every node, frozen or not (verified on
		// om3, 2026-10-06): an instance stop is undone by om3, which re-places the
		// service on another node (pg1 of pg-logical moved from s18-fr-4 to s18-fr-5,
		// then back, instead of stopping)
		b.Log(config.LvlInfo, "OpenSVC V3 orchestrated stop for %s (placed on several nodes)", d.URL)
	}
	if err := svc.StopServiceV3(d.Namespace, d.ServiceName); err != nil {
		b.logStopFailed(d, err)
		return err
	}
	return nil
}

func (b *Backend) logStopFailed(d orchestrators.ServiceDescription, err error) {
	switch d.Kind {
	case orchestrators.KindDatabase:
		b.Log(config.LvlErr, "Can not stop database: %s", err)
	default:
		b.Log(config.LvlErr, "Can not stop %s:  %s ", word(d), err)
	}
}

// Restart restarts the service: a database's whole service (rid "" or the jobs container, which
// v3 cannot restart alone), an app's instance on node when one is given (#2223), else every
// instance, which the orchestrator restarts one at a time. The caller validated the rid.
func (b *Backend) Restart(d orchestrators.ServiceDescription, h Handle, node, rid string) error {
	svc := b.Svc
	if d.Kind == orchestrators.KindApp {
		return b.restartApp(d, h, node, rid)
	}
	agent := d.Placement.Agent
	if node != "" {
		agent = node
	}
	if b.Settings.UseCollectorAPI {
		b.Log(config.LvlErr, "Restart with collector API not supported, use V2 API")
		return errors.New("Restart with collector API not supported")
	}
	if svc.IsV3() {
		if rid != "" {
			b.Log(config.LvlWarn, "RID restart is not supported in OpenSVC v3, falling back to full service restart")
		}
		// Optimistic clear before restart
		b.ClearInstanceState(d, agent)
		return svc.RestartServiceV3(d.Namespace, d.ServiceName)
	}
	if err := svc.RestartServiceV2(d.Namespace, d.ServiceName, agent, rid); err != nil {
		b.Log(config.LvlErr, "Can not restart database:  %s ", err)
		return err
	}
	return nil
}

func (b *Backend) restartApp(d orchestrators.ServiceDescription, h Handle, node, rid string) error {
	svc := b.Svc
	if svc.IsV3() {
		if rid != "" {
			scope := "every instance"
			if !AllNodes(node) {
				scope = "the instance on " + node
			}
			b.Log(config.LvlWarn, "RID restart is not supported in OpenSVC v3, restarting %s of app %s", scope, d.Name)
		}
		if !AllNodes(node) {
			// a node given: that instance only (#2223)
			if err := svc.RestartInstanceV3(node, d.ServiceName); err != nil {
				b.Log(config.LvlErr, "Can not restart app %s on %s: %s", d.Name, node, err)
				return err
			}
			h.Started()
			return nil
		}
		// every instance: the orchestrator restarts them one at a time, each after the
		// prior instance is back up
		if err := svc.RestartServiceV3(d.Namespace, d.ServiceName); err != nil {
			b.Log(config.LvlErr, "Can not restart app:  %s ", err)
			return err
		}
		h.Started()
		return nil
	}
	agent := d.Placement.Agent
	// not AllNodes: on v2 no node means the default agent, not every node
	if strings.ToUpper(node) == "ALL" || node == "*" {
		agent = "*"
	} else if node != "" {
		agent = node
	}
	if err := svc.RestartServiceV2(d.Namespace, d.ServiceName, agent, rid); err != nil {
		b.Log(config.LvlErr, "Can not restart app:  %s ", err)
		return err
	}
	return nil
}

// Freeze holds the orchestrator off a database instance for the duration of a rolling stop and
// start. On om3 rc40 a status refresh racing an instance stop clears the stopped flag and the HA
// orchestration restarts the instance ~8 s later (opensvc/om3#1142); a frozen instance stays down
// whatever the refresh sees (proven on dev3). Nothing on the collector API nor on v2.
func (b *Backend) Freeze(d orchestrators.ServiceDescription, h Handle) error {
	if b.Settings.UseCollectorAPI || !b.Svc.IsV3() {
		return nil
	}
	// the running node is read for the line and for the call, as before: a node unknown at the
	// first read is asked to the orchestrator again
	b.Log(config.LvlInfo, "OpenSVC V3 instance freeze for %s on node %s (rolling operation)", d.URL, h.RunningNode())
	if err := b.Svc.FreezeInstanceV3(h.RunningNode(), d.ServiceName); err != nil {
		return err
	}
	// The freeze is an asynchronous daemon action: a stop posted right behind it races it
	// (om3 logs "progress instance monitor for wrong session_id", the stop lands while the
	// instance is still "freezing", the daemon then sees the instance up and idle and
	// restarts the resources, opensvc/om3#1142). Let the freeze settle before the stop.
	time.Sleep(5 * time.Second)
	return nil
}

// Unfreeze gives the instance back to the orchestration after the start.
func (b *Backend) Unfreeze(d orchestrators.ServiceDescription, h Handle) error {
	if b.Settings.UseCollectorAPI || !b.Svc.IsV3() {
		return nil
	}
	b.Log(config.LvlInfo, "OpenSVC V3 instance unfreeze for %s on node %s", d.URL, h.RunningNode())
	return b.Svc.UnfreezeInstanceV3(h.RunningNode(), d.ServiceName)
}

// Abort aborts the orchestration in progress on the service, v3 only.
func (b *Backend) Abort(d orchestrators.ServiceDescription) error {
	if b.Settings.UseCollectorAPI || !b.Svc.IsV3() {
		err := ErrAbortNotSupported
		b.Log(config.LvlErr, "Can not abort %s: %s", word(d), err)
		return err
	}
	if d.Kind == orchestrators.KindDatabase {
		b.Log(config.LvlInfo, "Aborting orchestration for %s", d.ServiceName)
	}
	if err := b.Svc.AbortServiceV3(d.Namespace, d.ServiceName); err != nil {
		b.Log(config.LvlErr, "Can not abort %s: %s", word(d), err)
		return err
	}
	return nil
}

// ClearInstanceState clears the instance's monitor state on node (its assigned agent when ""),
// v3 only.
func (b *Backend) ClearInstanceState(d orchestrators.ServiceDescription, node string) error {
	if b.Settings.UseCollectorAPI || !b.Svc.IsV3() {
		err := ErrClearNotSupported
		b.Log(config.LvlErr, "Can not clear %s instance state: %s", word(d), err)
		return err
	}
	agent := d.Placement.Agent
	if node != "" {
		agent = node
	}
	if d.Kind == orchestrators.KindDatabase {
		b.Log(config.LvlInfo, "Clearing instance state for %s on node %s", d.ServiceName, agent)
	}
	if err := b.Svc.ClearInstanceV3(agent, d.ServiceName); err != nil {
		b.Log(config.LvlErr, "Can not clear %s instance state: %s", word(d), err)
		return err
	}
	return nil
}

// SetPullPolicy is the pull phase of a database upgrade on the live definition: with forcePull,
// the image the upgrade pins (the description's, #1862) and the pull policy always on the
// database and jobs containers; without, the pull policy removed. Every other key is left as it
// is. The caller checked the service's agent.
func (b *Backend) SetPullPolicy(d orchestrators.ServiceDescription, forcePull bool) error {
	svc := b.Svc
	if !svc.IsV3() {
		const dbSection = "container#db"
		const jobsSection = "container#jobs"
		const key = "image_pull_policy"
		if forcePull {
			return svc.SetServiceConfigKeysV2(d.ServiceName, d.Placement.Agent, []string{
				"env.docker_image=" + d.Delivery.Image, // the release the upgrade pins (#1862)
				dbSection + "." + key + "=always",
				jobsSection + "." + key + "=always",
			})
		}
		return svc.UnsetServiceConfigKeysV2(d.ServiceName, d.Placement.Agent, []string{
			dbSection + "." + key,
			jobsSection + "." + key,
		})
	}

	ns, kind, svcname, err := SplitServiceName(d.ServiceName)
	if err != nil {
		return err
	}
	raw, err := svc.GetObjectConfigFileV3(ns, kind, svcname)
	if err != nil {
		return err
	}
	cfg, err := ini.LoadSources(ini.LoadOptions{IgnoreInlineComment: true}, bytes.NewReader(raw))
	if err != nil {
		return fmt.Errorf("failed to parse service config for %s: %w", d.ServiceName, err)
	}
	for _, section := range cfg.Sections() {
		name := section.Name()
		if name == "env" && forcePull {
			// The pull phase of the upgrade pins the release the declared image resolved
			// to (#1862); the file keeps every other key as it is.
			section.Key("docker_image").SetValue(d.Delivery.Image)
			continue
		}
		if name != "container#db" && name != "container#jobs" {
			continue
		}
		if forcePull {
			section.Key("image_pull_policy").SetValue("always")
		} else {
			section.DeleteKey("image_pull_policy")
		}
	}
	var buf bytes.Buffer
	if _, err = cfg.WriteTo(&buf); err != nil {
		return fmt.Errorf("failed to serialize patched service config for %s: %w", d.ServiceName, err)
	}
	_, err = svc.UpdateObjectV3(ns, kind, svcname, buf.Bytes())
	return err
}

// CurrentImage reads env.docker_image from the service's current definition on the agent: the
// image the service runs today, "" when it cannot be read.
func (b *Backend) CurrentImage(d orchestrators.ServiceDescription) string {
	ns, kind, name, err := SplitServiceName(d.ServiceName)
	if err != nil {
		return ""
	}
	raw, err := b.Svc.GetObjectConfigFileV3(ns, kind, name)
	if err != nil {
		return ""
	}
	return ConfigValue(string(raw), "env", "docker_image")
}

// Objects are the objects a database or proxy service is deployed with: the service, its volume
// and its -sec volume (the templates' {name}-sec, #1995), and with ColumnStore the /dev/shm
// volume {name}-shm of a database (#2007).
func Objects(d orchestrators.ServiceDescription) []string {
	objects := []string{d.ServiceName, d.Namespace + "/vol/" + d.Name, d.Namespace + "/vol/" + d.Name + "-sec"}
	if d.Database != nil && d.Database.Columnstore {
		objects = append(objects, d.Namespace+"/vol/"+d.Name+"-shm")
	}
	return objects
}

// NotFound: the agent answered that the object does not exist (a 404 whose body says the OBJECT
// is missing; any other 404, a wrong API path, an om2/om3 mismatch, is a failure, never a
// removal, #1998 review).
func NotFound(err error) bool {
	return err != nil && strings.Contains(err.Error(), "status code: 404") && strings.Contains(err.Error(), "object not found")
}

// PurgeObjects purges objects (namespace/kind/name) through the agent's API version. An object
// the agent does not have is already gone: not an error, so the caller only sees real failures
// (#1995, #1994 reads not-found as removed).
func (b *Backend) PurgeObjects(namespace, agent string, paths ...string) error {
	var opErr error
	for _, path := range paths {
		var err error
		if b.Svc.IsV3() {
			err = b.Svc.PurgeServiceV3(namespace, path)
		} else {
			err = b.Svc.PurgeServiceV2(namespace, path, agent)
		}
		switch {
		case err == nil:
		case NotFound(err):
			b.Log(config.LvlInfo, "Unprovision %s: the orchestrator answers object not found, counted as removed", path)
		default:
			opErr = errors.Join(opErr, fmt.Errorf("%s: %w", path, err))
		}
	}
	return opErr
}

// Unprovision purges the service and its volume objects (a database's or a proxy's: Objects; an
// app's: its own volumes, App.Volumes), or unprovisions it through the collector API.
func (b *Backend) Unprovision(d orchestrators.ServiceDescription, h Handle) error {
	svc := b.Svc
	w := word(d)
	var opErr error
	if b.Settings.UseCollectorAPI {
		node, err := h.CollectorAgent()
		if err != nil {
			b.Log(config.LvlErr, "Can't find %s agent %s, %s", w, logID(d), err)
			return err
		}
		for _, service := range node.Svc {
			if d.ServiceName != service.Svc_name {
				continue
			}
			idaction, err := svc.UnprovisionService(node.Node_id, service.Svc_id)
			if err != nil {
				b.Log(config.LvlErr, "Can't queue unprovision %s %s, %s", w, logID(d), err)
				opErr = errors.Join(opErr, err)
				continue
			}
			if err = b.WaitDequeue(idaction); err != nil {
				b.Log(config.LvlErr, "Can't unprovision %s %s, %s", w, logID(d), err)
				opErr = errors.Join(opErr, err)
			}
		}
		return opErr
	}
	if d.Kind != orchestrators.KindApp {
		if err := b.PurgeObjects(d.Namespace, d.Placement.Agent, Objects(d)...); err != nil {
			b.Log(config.LvlErr, "Can not unprovision %s:  %s ", w, err)
			return err
		}
		return nil
	}
	purge := func(path string) error { return svc.PurgeServiceV2(d.Namespace, path, d.Placement.Agent) }
	var err error
	if svc.IsV3() {
		purge = func(path string) error { return svc.PurgeServiceV3(d.Namespace, path) }
		err = b.ActionWhenIdle(d.Namespace, d.ServiceName, func() error { return svc.PurgeServiceV3(d.Namespace, d.ServiceName) })
	} else {
		err = svc.PurgeServiceV2(d.Namespace, d.ServiceName, d.Placement.Agent)
	}
	if err != nil {
		b.Log(config.LvlErr, "Can not unprovision app service:  %s ", err)
		opErr = errors.Join(opErr, err)
	}
	for _, volumename := range d.App.Volumes {
		if verr := config.ValidateVolumeName(volumename); verr != nil {
			b.Log(config.LvlErr, "Not unprovisioning app volume: %s", verr)
			opErr = errors.Join(opErr, verr)
			continue
		}
		if err := purge(d.Namespace + "/vol/" + volumename); err != nil {
			b.Log(config.LvlErr, "Can not unprovision app volume:  %s ", err)
			opErr = errors.Join(opErr, err)
		}
	}
	return opErr
}

// WaitDequeue waits for a collector API action to be done (status T), opening WARN0045 while it
// is queued and WARN0046 while it waits, 30 min at most.
func (b *Backend) WaitDequeue(idaction int) error {
	ct := 0
	if idaction == 0 {
		return errors.New("Error Timout idaction 0")
	}
	for {
		time.Sleep(2 * time.Second)
		status := b.Svc.GetActionStatus(strconv.Itoa(idaction))
		if status == "Q" {
			b.OpenState("WARN0045")
		}
		if status == "W" {
			b.OpenState("WARN0046")
		}
		if status == "T" {
			return nil
		}
		ct++
		if ct > 900 {
			break
		}

	}
	return errors.New("Waiting to long more 400s for OpenSVC dequeue")
}

// startOrRecover starts a service by orchestration and, when the orchestrator refuses because
// the failover object sits in warn state (an instance whose last start failed: 409 "failover
// object is warn state") or because an orchestration is already in progress (a restart the
// daemon keeps retrying), recovers the way OpenSVC advises: abort (clears the warn and the
// pending orchestration) then restart (atomic). A start from the GUI was refused for hours after
// a 5 s pause-container timeout at boot (2026-10-08); clear alone does not lift the warn.
func (b *Backend) startOrRecover(namespace, service string) error {
	err := b.Svc.StartServiceV3(namespace, service)
	if err == nil || !(IsWarnObjectRefusal(err) || IsOrchestrationInProgress(err)) {
		return err
	}
	// A warn-state object, or an orchestration the daemon keeps retrying on a start that
	// fails every time (a "restarted" global expect stuck on a 5 s pause timeout kept
	// two apps refusing every action, 2026-10-08): abort it, then restart once the abort
	// has settled.
	b.Log(config.LvlInfo, "Start of %s refused (%s): abort then restart", service, strings.TrimSpace(err.Error()))
	if abortErr := b.Svc.AbortServiceV3(namespace, service); abortErr != nil {
		b.Log(config.LvlWarn, "Abort of %s before restart failed: %s (proceeding)", service, abortErr)
	}
	if restartErr := b.restartWhenIdle(namespace, service); restartErr != nil {
		return fmt.Errorf("start refused (%w), restart after abort failed: %w", err, restartErr)
	}
	return nil
}

// restartWhenIdle restarts a service by orchestration, retrying while the orchestrator answers
// that another orchestration (the abort just sent) is still in progress: the abort is
// asynchronous, a restart sent right behind it is refused with 409 "orchestration ... already in
// progress" (2026-10-08).
func (b *Backend) restartWhenIdle(namespace, service string) error {
	var err error
	deadline := time.Now().Add(OrchestrationSettleTimeout)
	for {
		err = b.Svc.RestartServiceV3(namespace, service)
		if err == nil || !IsOrchestrationInProgress(err) || time.Now().After(deadline) {
			return err
		}
		time.Sleep(2 * time.Second)
	}
}

// ActionWhenIdle runs an object action (purge, create) and, when the orchestrator answers that
// an orchestration is already in progress (a restart the daemon keeps retrying), aborts it and
// retries the action until it settles (OrchestrationSettleTimeout). An app could be neither
// unprovisioned nor provisioned behind a stuck restart (2026-10-08).
func (b *Backend) ActionWhenIdle(namespace, service string, action func() error) error {
	return RetryWhenIdle(func() error { return b.Svc.AbortServiceV3(namespace, service) }, action, OrchestrationSettleTimeout)
}

// StartOrRecover is startOrRecover for the callers of the cluster package not moved yet (the
// app's own restart workflows).
func (b *Backend) StartOrRecover(namespace, service string) error {
	return b.startOrRecover(namespace, service)
}

// RestartWhenIdle is restartWhenIdle for the callers of the cluster package not moved yet.
func (b *Backend) RestartWhenIdle(namespace, service string) error {
	return b.restartWhenIdle(namespace, service)
}

// GaleraNameWaitMark identifies the name wait replication-manager writes in a Galera node's
// blocking_pre_start (the cluster's galeraNameWaitCommand).
const GaleraNameWaitMark = "not resolvable after"

// GaleraCommandPatch says what a Galera node's container#db.command must become for this start
// (#2350): the bootstrap option on the bootstrap node of a cluster entirely down, nothing on any
// other start. The provision wrote the option on the node it bootstrapped and nothing removed
// it: every later start of that node bootstrapped a new cluster. A command other than the
// bootstrap option is the operator's and is left alone. changed is false when the section
// already says it.
func GaleraCommandPatch(section *ini.Section, bootstrap bool) (changed bool) {
	current := strings.TrimSpace(section.Key("command").String())
	switch {
	case bootstrap && current == "":
		section.Key("command").SetValue(orchestrators.GaleraBootstrapCommand)
		return true
	case !bootstrap && current == orchestrators.GaleraBootstrapCommand:
		section.DeleteKey("command")
		return true
	}
	return false
}

// GaleraNameWaitPatch sets the wait want on a service provisioned before it existed, or with an
// older version of it. Any other blocking_pre_start is the operator's and is left alone.
func GaleraNameWaitPatch(section *ini.Section, want string) (changed bool) {
	if want == "" {
		return false
	}
	if section.HasKey("blocking_pre_start") {
		current := section.Key("blocking_pre_start").String()
		if current == want || !strings.Contains(current, GaleraNameWaitMark) {
			return false
		}
	}
	section.Key("blocking_pre_start").SetValue(want)
	return true
}

// syncGaleraBootstrapCommand brings the live definition of a Galera node in line with the start
// about to run: GaleraCommandPatch for that start, and the wait for its own name. Not a Galera
// cluster, nothing to change: no write.
func (b *Backend) syncGaleraBootstrapCommand(d orchestrators.ServiceDescription) error {
	var commandChanged, waitChanged bool
	err := b.patchGaleraDBContainer(d, func(section *ini.Section) bool {
		commandChanged = GaleraCommandPatch(section, d.Database.GaleraBootstrap)
		waitChanged = GaleraNameWaitPatch(section, d.Database.GaleraNameWait)
		return commandChanged || waitChanged
	})
	if err != nil {
		return err
	}
	if waitChanged {
		b.Log(config.LvlInfo, "Galera: %s waits for its own name before its database starts (blocking_pre_start set on its container#db)", d.URL)
	}
	if commandChanged {
		b.logGaleraBootstrapCommand(d, d.Database.GaleraBootstrap)
	}
	return nil
}

// RemoveGaleraBootstrapCommand removes the bootstrap option from the live definition of a Galera
// node that runs in its cluster (#2636): GaleraCommandPatch for a start that joins, applied now
// rather than at the next start. Nothing restarts. An operator's own command is left alone; no
// option, no write. v3 only, not on the collector API.
func (b *Backend) RemoveGaleraBootstrapCommand(d orchestrators.ServiceDescription) error {
	removed := false
	err := b.patchGaleraDBContainer(d, func(section *ini.Section) bool {
		removed = GaleraCommandPatch(section, false)
		return removed
	})
	if err == nil && removed {
		b.logGaleraBootstrapCommand(d, false)
	}
	return err
}

// patchGaleraDBContainer reads the live definition of a Galera node, lets patch change its
// container#db section and writes the definition back when patch says it changed it. Not a
// Galera cluster, or a service without container#db: nothing is written.
func (b *Backend) patchGaleraDBContainer(d orchestrators.ServiceDescription, patch func(section *ini.Section) (changed bool)) error {
	if d.Database == nil || !d.Database.Galera {
		return nil
	}
	ns, kind, name, err := SplitServiceName(d.ServiceName)
	if err != nil {
		return err
	}
	raw, err := b.Svc.GetObjectConfigFileV3(ns, kind, name)
	if err != nil {
		return err
	}
	cfg, err := ini.LoadSources(ini.LoadOptions{IgnoreInlineComment: true}, bytes.NewReader(raw))
	if err != nil {
		return fmt.Errorf("failed to parse service config for %s: %w", d.ServiceName, err)
	}
	section, err := cfg.GetSection("container#db")
	if err != nil {
		return nil // not a database container service: nothing to do
	}
	if !patch(section) {
		return nil
	}
	var buf bytes.Buffer
	if _, err := cfg.WriteTo(&buf); err != nil {
		return fmt.Errorf("failed to serialize patched service config for %s: %w", d.ServiceName, err)
	}
	_, err = b.Svc.UpdateObjectV3(ns, kind, name, buf.Bytes())
	return err
}

// logGaleraBootstrapCommand says in the orchestrator's log what the change of a node's bootstrap
// option (container#db.command) means for its next start.
func (b *Backend) logGaleraBootstrapCommand(d orchestrators.ServiceDescription, bootstrap bool) {
	if bootstrap {
		b.Log(config.LvlInfo, "Galera: %s bootstraps the cluster (entirely down): %s set on its container#db", d.URL, orchestrators.GaleraBootstrapCommand)
		return
	}
	b.Log(config.LvlInfo, "Galera: %s joins the cluster at its next start: %s removed from its container#db (left by its bootstrap, #2350)", d.URL, orchestrators.GaleraBootstrapCommand)
}
