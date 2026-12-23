// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Authors: Guillaume Lefranc <guillaume@signal18.io>
//          Stephane Varoqui  <svaroqui@gmail.com>
// This source code is licensed under the GNU General Public License, version 3.

package cluster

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
	"github.com/signal18/replication-manager/utils/state"
	ini "gopkg.in/ini.v1"
)

func (cluster *Cluster) GetDatabaseServiceConfig(s *ServerMonitor) []byte {
	agent, err := cluster.OpenSVCFoundDatabaseAgent(s)
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can't OpenSVCFoundDatabaseAgent in service config %s", err)
		return []byte("")
	}
	if cluster.Conf.ProvOpensvcUseCollectorAPI {
		svc := cluster.OpenSVCConnect()
		res, err := s.GenerateDBTemplate(svc, []string{s.Host}, []string{s.Port}, []opensvc.Host{agent}, s.Id, agent.Node_name)
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can't create OpenSVC config template %s", err)
			return []byte("")
		}
		return []byte(res)
	} else {
		res, err := s.GenerateDBTemplateV2()
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can't create OpenSVC config template  %s", err)
			return []byte("")
		}
		return res
	}
}

func (cluster *Cluster) OpenSVCProvisionDatabaseV1(s *ServerMonitor, svc opensvc.Collector, agent opensvc.Host) error {
	var taglist []string

	// Unprovision if already in OpenSVC
	var idsrv string
	mysrv, err := svc.GetServiceFromName(s.ServiceName)
	if err == nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo, "Found opensvc database service %s service %s", s.ServiceName, mysrv.Svc_id)
		idsrv = mysrv.Svc_id
	} else {
		idsrv, err = svc.CreateService(s.ServiceName, "MariaDB")
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can't create OpenSVC service %s", err)
			return err
		}
	}
	err = svc.DeleteServiceTags(idsrv)
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can't delete service tags: %s", err)
		return err
	}
	taglist = strings.Split(svc.ProvTags, ",")
	svctags, _ := svc.GetTags()
	for _, tag := range taglist {
		idtag, err := svc.GetTagIdFromTags(svctags, tag)
		if err != nil {
			idtag, _ = svc.CreateTag(tag)
		}
		svc.SetServiceTag(idtag, idsrv)
	}

	// create template && bootstrap
	res, err := s.GenerateDBTemplate(svc, []string{s.Host}, []string{s.Port}, []opensvc.Host{agent}, s.ServiceName, agent.Node_name)
	if err != nil {
		return err
	}
	idtemplate, _ := svc.CreateTemplate(s.ServiceName, string(res))
	idaction, _ := svc.ProvisionTemplate(idtemplate, agent.Node_id, s.ServiceName)
	err = cluster.OpenSVCWaitDequeue(svc, idaction)
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "%s", err)
		return err
	}
	task := svc.GetAction(strconv.Itoa(idaction))
	if task != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo, "%s", task.Stderr)
	} else {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can't fetch task")
	}

	return nil
}

func (cluster *Cluster) OpenSVCProvisionDatabaseV2(s *ServerMonitor, svc opensvc.Collector, agent opensvc.Host) error {
	err := cluster.OpenSVCCreateMaps(s.Agent)
	if err != nil {
		return err
	}
	if err := cluster.openSVCPublishJobsKey(svc); err != nil {
		return err
	}
	res, err := s.GenerateDBTemplateV2()
	if err != nil {
		return err
	}

	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo, "%s", templateForLog(string(res)))
	err = svc.CreateTemplateV2(cluster.Name, s.ServiceName, s.Agent, res)
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can not provision database:  %s ", err)
	}

	return nil
}

func (cluster *Cluster) OpenSVCProvisionDatabaseV3(s *ServerMonitor, svc opensvc.Collector, agent opensvc.Host) error {
	err := cluster.OpenSVCCreateMaps(s.Agent)
	if err != nil {
		return err
	}
	if err := cluster.openSVCPublishJobsKey(svc); err != nil {
		return err
	}
	res, err := s.GenerateDBTemplateV3()
	if err != nil {
		return err
	}

	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo, "%s", templateForLog(string(res)))
	body, err := svc.CreateTemplateV3(cluster.Name, s.ServiceName, s.Agent, res)
	if err != nil {
		if !isOpenSVCAlreadyExists(err) {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can not provision database:  %s ", err)
			return err
		}
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo, "Database template already exists, reusing existing template: %s", s.ServiceName)
	} else {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo, "Template created with response: %s", body)
	}

	delay := normalizeOpenSVCV3ProvisionDelay(cluster.Conf.ProvOpensvcV3ProvisionDelay)
	time.Sleep(time.Duration(delay) * time.Second)

	if err := svc.ProvisionServiceV3(cluster.Name, s.ServiceName); err != nil {
		return err
	}
	if cluster.dbFailoverPlacement() {
		// A failover service is left stopped by its provision, and its orchestrator does not
		// start it while the instance with the volume is in warn (the DRBD peer still
		// syncing): started here, as an app's after its provision (pg-dwh, RapidSpace
		// 2026-12-02: provisioned, stopped, "Timeout waiting for database to be connected")
		return cluster.openSVCStartOrRecoverV3(svc, s.ServiceName)
	}
	return nil
}

// OpenSVCUpdateDatabaseTemplate regenerates the service config for a single
// server and pushes it to OpenSVC via UpdateObjectV3.  It does not trigger
// provisioning or wait for the service to start — safe to run on a live node.
func (cluster *Cluster) OpenSVCUpdateDatabaseTemplate(s *ServerMonitor) error {
	svc := cluster.OpenSVCConnect()
	if !svc.IsV3() {
		return fmt.Errorf("update-opensvc-template requires OpenSVC v3 API")
	}
	// the refreshed definition maps the sensor keys; a namespace provisioned before
	// the sensor existed has none of them (#1944)
	cluster.openSVCEnsureSensorPrerequisitesLogged(svc, s.ServiceName)
	// the refreshed jobs volume maps JOBS_API_KEY: published before, never a definition
	// naming a key the secret does not hold
	if err := cluster.openSVCPublishJobsKey(svc); err != nil {
		return err
	}
	var res []byte
	var err error
	if app := cluster.engineAppOfServer(s); app != nil {
		// an engine server: its definition is the one its template renders (the same
		// object, the server's service); refreshed here like any server's, so the rolling
		// restart and the restart carry a changed mount or container without reprovisioning
		res, err = cluster.OpenSVCGetAppTemplateV3(app)
		if err != nil {
			return err
		}
		// and the scripts its containers run from config keys: the start script and the
		// configurator render, written at provision, follow the build like the definition
		// (pg1 of pg-active-passive restarted on an old start script, 2026-10-06); the
		// jobs script has its own upgrade (checkPostgresJobsVersion)
		if script := appStartScript(app); script != "" {
			if err := svc.CreateConfigKeyValue(cluster.Name, app.Name, appStartScriptKey, script); err != nil { // create updates an existing key
				return fmt.Errorf("config key %s of %s: %w", appStartScriptKey, app.Name, err)
			}
		}
		// the configurator of the type its monitor declares (App.ConfiguratorType)
		if app.ConfiguratorType() != "" {
			script, err := cluster.AppConfiguratorScript(app)
			if err != nil {
				return err
			}
			if err := svc.CreateConfigKeyValue(cluster.Name, app.Name, appConfiguratorScriptKey, script); err != nil {
				return fmt.Errorf("config key %s of %s: %w", appConfiguratorScriptKey, app.Name, err)
			}
		}
	} else {
		if _, err = cluster.OpenSVCFoundDatabaseAgent(s); err != nil {
			return err
		}
		// the live placement is kept: a service provisioned pinned to one node stays
		// pinned, its data is on that node only (#2004)
		var liveNodes []string
		if cluster.dbFailoverPlacement() {
			if liveNodes, err = cluster.openSVCServiceNodes(svc, s.ServiceName); err != nil {
				return err
			}
		}
		res, err = s.generateDBTemplateV3(len(liveNodes) > 1, liveNodes)
		if err != nil {
			return err
		}
	}
	svcparts := strings.SplitN(s.ServiceName, "/", 3)
	if len(svcparts) != 3 {
		return fmt.Errorf("invalid service name format %q, expected namespace/kind/name", s.ServiceName)
	}
	ns, kind, svcname := svcparts[0], svcparts[1], svcparts[2]
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo,
		"Refreshing OpenSVC template for %s", s.ServiceName)
	if _, err = svc.UpdateObjectV3(ns, kind, svcname, res); err != nil {
		return err
	}
	// om3 commits the file synchronously but reloads the instance config
	// asynchronously: the rolling restart's start issued right after this PUT ran
	// on the PREVIOUS config and recreated the containers without the pushed
	// change (#1792, belair 2026-09-14). Return only once the node has loaded it.
	if err := svc.WaitObjectConfigSettledV3(s.Agent, ns, kind, svcname, openSVCConfigSettleTimeout); err != nil {
		return err
	}
	// its volume objects follow the sizes it declares (a ColumnStore /dev/shm made at 512m)
	cluster.openSVCGrowDefinitionVolumes(svc, s.ServiceName, s.Agent, res, s.URL, s.URL, true)
	return nil
}

func (cluster *Cluster) OpenSVCProvisionDatabaseService(s *ServerMonitor) error {
	if app := cluster.engineAppOfServer(s); app != nil {
		// An engine server (PostgreSQL member rendered from an app template): its service
		// is the app's, provisioned from that template; the database template would deploy
		// the cluster's default image under the member's name (MariaDB 13 answering on
		// pg1:5432, pg-logical 2026-10-08). The app provision's result is the server's.
		return cluster.OpenSVCProvisionAppService(app)
	}
	cluster.warnDBRunAsVolumeMismatch()
	svc := cluster.OpenSVCConnect()
	agent, err := cluster.OpenSVCFoundDatabaseAgent(s)
	if err != nil {
		return err
	}
	cluster.ResolveDatabaseImage(false) // the service definition carries a release, not a pointer (#1862)

	if cluster.Conf.ProvOpensvcUseCollectorAPI {
		err = cluster.OpenSVCProvisionDatabaseV1(s, svc, agent)
	} else if svc.IsV3() {
		err = cluster.OpenSVCProvisionDatabaseV3(s, svc, agent)
	} else {
		err = cluster.OpenSVCProvisionDatabaseV2(s, svc, agent)
	}
	if err != nil {
		return err
	}
	cluster.WaitDatabaseStart(s)

	return nil
}

// OpenSVCUpdateDatabaseServiceConfig patches image_pull_policy in the live service config on
// OpenSVC without touching any other keys, cfg objects, or secret objects.
func (cluster *Cluster) OpenSVCUpdateDatabaseServiceConfig(s *ServerMonitor, forcePull bool) error {
	svc := cluster.OpenSVCConnect()
	_, err := cluster.OpenSVCFoundDatabaseAgent(s)
	if err != nil {
		return err
	}

	if !svc.IsV3() {
		const dbSection = "container#db"
		const jobsSection = "container#jobs"
		const key = "image_pull_policy"
		if forcePull {
			return svc.SetServiceConfigKeysV2(s.ServiceName, s.Agent, []string{
				"env.docker_image=" + cluster.deployImage(), // the release the upgrade pins (#1862)
				dbSection + "." + key + "=always",
				jobsSection + "." + key + "=always",
			})
		}
		return svc.UnsetServiceConfigKeysV2(s.ServiceName, s.Agent, []string{
			dbSection + "." + key,
			jobsSection + "." + key,
		})
	}

	svcparts := strings.SplitN(s.ServiceName, "/", 3)
	if len(svcparts) != 3 {
		return fmt.Errorf("invalid service name format %q, expected namespace/kind/name", s.ServiceName)
	}
	ns, kind, svcname := svcparts[0], svcparts[1], svcparts[2]

	raw, err := svc.GetObjectConfigFileV3(ns, kind, svcname)
	if err != nil {
		return err
	}

	cfg, err := ini.LoadSources(ini.LoadOptions{IgnoreInlineComment: true}, bytes.NewReader(raw))
	if err != nil {
		return fmt.Errorf("failed to parse service config for %s: %w", s.ServiceName, err)
	}

	for _, section := range cfg.Sections() {
		name := section.Name()
		if name == "env" && forcePull {
			// The pull phase of the upgrade pins the release the declared image resolved
			// to (#1862); the file keeps every other key as it is.
			section.Key("docker_image").SetValue(cluster.deployImage())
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
		return fmt.Errorf("failed to serialize patched service config for %s: %w", s.ServiceName, err)
	}

	_, err = svc.UpdateObjectV3(ns, kind, svcname, buf.Bytes())
	return err
}

func (cluster *Cluster) OpenSVCStopDatabaseService(server *ServerMonitor) error {
	svc := cluster.OpenSVCConnect()
	if cluster.Conf.ProvOpensvcUseCollectorAPI {
		service, err := svc.GetServiceFromName(server.ServiceName)
		if err != nil {
			return err
		}
		agent, err := cluster.OpenSVCFoundDatabaseAgent(server)
		if err != nil {
			return err
		}
		svc.StopService(agent.Node_id, service.Svc_id)
	} else if svc.IsV3() {
		if len(cluster.GetDatabaseAgentNames(server)) > 1 {
			// a service placed on several agents (its prov-db-agents) is stopped by the
			// orchestration, which holds it down on every node, frozen or not (verified on
			// om3, 2026-10-06): an instance stop is undone by om3, which re-places the
			// service on another node (pg1 of pg-logical moved from s18-fr-4 to s18-fr-5,
			// then back, instead of stopping)
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo,
				"OpenSVC V3 orchestrated stop for %s (placed on several nodes)", server.URL)
			if err := svc.StopServiceV3(cluster.Name, server.ServiceName); err != nil {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can not stop database: %s", err)
				return err
			}
			return nil
		}
		// the instance to stop is where the service RUNS: not necessarily the agent the
		// round robin assigned (pg2 of pg-stream: the stop went to an idle node and
		// nothing stopped, 2026-10-06)
		agent := server.placementNode()
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo,
			"OpenSVC V3 instance stop for %s on node %s", server.URL, agent)
		err := svc.StopInstanceV3(agent, server.ServiceName)
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can not stop database: %s", err)
			return err
		}
	} else {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo,
			"OpenSVC V2 stop for %s", server.URL)
		err := svc.StopServiceV2(cluster.Name, server.ServiceName, server.Agent)
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can not stop database: %s", err)
			return err
		}
	}
	return nil
}

// galeraCommandPatch says what a Galera node's container#db.command must become for this start
// (#2350): the bootstrap option on the bootstrap node of a cluster entirely down
// (isGaleraBootstrapNode), nothing on any other start. The provision wrote the option on the node
// it bootstrapped and nothing removed it: every later start of that node bootstrapped a new
// cluster. A command other than the bootstrap option is the operator's and is left alone.
// changed is false when the section already says it.
func galeraCommandPatch(section *ini.Section, bootstrap bool) (changed bool) {
	current := strings.TrimSpace(section.Key("command").String())
	switch {
	case bootstrap && current == "":
		section.Key("command").SetValue(galeraBootstrapCommand)
		return true
	case !bootstrap && current == galeraBootstrapCommand:
		section.DeleteKey("command")
		return true
	}
	return false
}

// openSVCSyncGaleraBootstrapCommandV3 brings the live service config of a Galera node in line
// with the start about to run (OpenSVC v3): galeraCommandPatch for that start, and the wait for
// its own name (galeraNameWaitPatch). Not a Galera cluster, nothing to change: no write.
func (cluster *Cluster) openSVCSyncGaleraBootstrapCommandV3(svc opensvc.Collector, server *ServerMonitor) error {
	var bootstrap, commandChanged, waitChanged bool
	err := cluster.openSVCPatchGaleraDBContainerV3(svc, server, func(section *ini.Section) bool {
		bootstrap = cluster.isGaleraBootstrapNode(server)
		commandChanged = galeraCommandPatch(section, bootstrap)
		waitChanged = galeraNameWaitPatch(section, server.Host, server.ServiceName)
		return commandChanged || waitChanged
	})
	if err != nil {
		return err
	}
	if waitChanged {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo,
			"Galera: %s waits for its own name before its database starts (blocking_pre_start set on its container#db)", server.URL)
	}
	if commandChanged {
		cluster.logGaleraBootstrapCommand(server, bootstrap)
	}
	return nil
}

// openSVCRemoveGaleraBootstrapCommandV3 removes the bootstrap option from the live service config
// of a Galera node that runs in its cluster (OpenSVC v3, #2636): galeraCommandPatch for a start
// that joins, applied now rather than at the next start by replication-manager. Nothing restarts.
// An operator's own command is left alone; no option, no write.
func (cluster *Cluster) openSVCRemoveGaleraBootstrapCommandV3(svc opensvc.Collector, server *ServerMonitor) error {
	removed := false
	err := cluster.openSVCPatchGaleraDBContainerV3(svc, server, func(section *ini.Section) bool {
		removed = galeraCommandPatch(section, false)
		return removed
	})
	if err == nil && removed {
		cluster.logGaleraBootstrapCommand(server, false)
	}
	return err
}

// openSVCPatchGaleraDBContainerV3 reads the live service config of a Galera node (OpenSVC v3),
// lets patch change its container#db section and writes the config back when patch says it
// changed it. Not a Galera cluster, or a service without container#db: nothing is written.
func (cluster *Cluster) openSVCPatchGaleraDBContainerV3(svc opensvc.Collector, server *ServerMonitor, patch func(section *ini.Section) (changed bool)) error {
	if cluster.GetTopologyTarget() != config.TopoMultiMasterWsrep {
		return nil
	}
	parts := strings.SplitN(server.ServiceName, "/", 3)
	if len(parts) != 3 {
		return fmt.Errorf("invalid service name format %q, expected namespace/kind/name", server.ServiceName)
	}
	raw, err := svc.GetObjectConfigFileV3(parts[0], parts[1], parts[2])
	if err != nil {
		return err
	}
	cfg, err := ini.LoadSources(ini.LoadOptions{IgnoreInlineComment: true}, bytes.NewReader(raw))
	if err != nil {
		return fmt.Errorf("failed to parse service config for %s: %w", server.ServiceName, err)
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
		return fmt.Errorf("failed to serialize patched service config for %s: %w", server.ServiceName, err)
	}
	_, err = svc.UpdateObjectV3(parts[0], parts[1], parts[2], buf.Bytes())
	return err
}

// logGaleraBootstrapCommand says in the orchestrator's log what the change of a node's bootstrap
// option (container#db.command) means for its next start.
func (cluster *Cluster) logGaleraBootstrapCommand(server *ServerMonitor, bootstrap bool) {
	if bootstrap {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo,
			"Galera: %s bootstraps the cluster (entirely down): %s set on its container#db", server.URL, galeraBootstrapCommand)
		return
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo,
		"Galera: %s joins the cluster at its next start: %s removed from its container#db (left by its bootstrap, #2350)", server.URL, galeraBootstrapCommand)
}

func (cluster *Cluster) OpenSVCStartDatabaseService(server *ServerMonitor) error {
	svc := cluster.OpenSVCConnect()
	if cluster.Conf.ProvOpensvcUseCollectorAPI {
		service, err := svc.GetServiceFromName(server.ServiceName)
		if err != nil {
			return err
		}
		agent, err := cluster.OpenSVCFoundDatabaseAgent(server)
		if err != nil {
			return err
		}
		svc.StartService(agent.Node_id, service.Svc_id)
	} else if svc.IsV3() {
		if err := cluster.openSVCSyncGaleraBootstrapCommandV3(svc, server); err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlWarn,
				"Galera bootstrap option of %s not checked before its start: %s", server.URL, err)
		}
		if cluster.Conf.ProvOpensvcUseOrchestratedStart {
			// HA-safe path: abort (clears warn + cancels pending orchestration)
			// then restart (atomic stop+start, avoids race with repman detecting
			// the service as down between stop and start).
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo,
				"OpenSVC V3 orchestrated start: abort + restart for %s", server.URL)
			if abortErr := svc.AbortServiceV3(cluster.Name, server.ServiceName); abortErr != nil {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlWarn,
					"OpenSVC V3 abort before start failed for %s: %s (proceeding)", server.URL, abortErr)
			}
			err := cluster.openSVCRestartWhenIdleV3(svc, server.ServiceName)
			if err != nil {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr,
					"OpenSVC V3 orchestrated restart failed for %s: %s", server.URL, err)
				return err
			}
		} else {
			// Default: instance-level start (om start --local). Bypasses the
			// orchestrator's global monitor state check so it works even when the
			// service is in warn state. Does not coordinate failover volumes.
			if len(cluster.GetDatabaseAgentNames(server)) > 1 {
				// a service placed on several agents (its prov-db-agents): the orchestrator
				// picks the node, an instance start on one node would fight its placement
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo,
					"OpenSVC V3 orchestrated start for %s (failover placement)", server.URL)
				err := startOrRecoverWarn(
					func() error { return svc.StartServiceV3(cluster.Name, server.ServiceName) },
					func(refusal error) error {
						cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo,
							"Start of %s refused (%s): abort then restart", server.URL, strings.TrimSpace(refusal.Error()))
						if abortErr := svc.AbortServiceV3(cluster.Name, server.ServiceName); abortErr != nil {
							cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlWarn,
								"Abort of %s before restart failed: %s (proceeding)", server.URL, abortErr)
						}
						return cluster.openSVCRestartWhenIdleV3(svc, server.ServiceName)
					},
					3*time.Minute, 5*time.Second)
				if err != nil {
					cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr,
						"OpenSVC V3 start failed for %s: %s", server.URL, err)
				}
				return err
			}
			agent := server.placementNode()
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo,
				"OpenSVC V3 instance start for %s on node %s", server.URL, agent)
			err := svc.StartInstanceV3(agent, server.ServiceName)
			if err != nil {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr,
					"OpenSVC V3 instance start failed for %s: %s", server.URL, err)
				return err
			}
		}
	} else {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo,
			"OpenSVC V2 start for %s", server.URL)
		err := svc.StartServiceV2(cluster.Name, server.ServiceName, server.Agent)
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can not start database: %s", err)
			return err
		}
	}

	return nil
}

func (cluster *Cluster) OpenSVCRestartDatabaseService(server *ServerMonitor, node string, rid string) error {
	svc := cluster.OpenSVCConnect()
	agent := server.Agent
	if node != "" {
		agent = node
	}

	if err := validateRestartRid(rid); err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Database restart validation failed: %s", err)
		return err
	}

	if cluster.Conf.ProvOpensvcUseCollectorAPI {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Restart with collector API not supported, use V2 API")
		return errors.New("Restart with collector API not supported")
	}

	if svc.IsV3() {
		if rid != "" {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlWarn, "RID restart is not supported in OpenSVC v3, falling back to full service restart")
		}
		// Optimistic clear before restart
		cluster.OpenSVCClearDatabaseInstanceState(server, agent)

		err := svc.RestartServiceV3(cluster.Name, server.ServiceName)
		if err != nil {
			return err
		}
		return nil
	}

	err := svc.RestartServiceV2(cluster.Name, server.ServiceName, agent, rid)
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can not restart database:  %s ", err)
		return err
	}

	return nil
}

func (cluster *Cluster) OpenSVCAbortDatabaseService(server *ServerMonitor) error {
	svc := cluster.OpenSVCConnect()
	if cluster.Conf.ProvOpensvcUseCollectorAPI || !svc.IsV3() {
		err := ErrOpenSVCAbortNotSupported
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can not abort database: %s", err)
		return err
	}

	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo,
		"Aborting orchestration for %s", server.ServiceName)
	err := svc.AbortServiceV3(cluster.Name, server.ServiceName)
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can not abort database: %s", err)
		return err
	}

	return nil
}

func (cluster *Cluster) OpenSVCClearDatabaseInstanceState(server *ServerMonitor, node string) error {
	svc := cluster.OpenSVCConnect()
	if cluster.Conf.ProvOpensvcUseCollectorAPI || !svc.IsV3() {
		err := ErrOpenSVCClearNotSupported
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can not clear database instance state: %s", err)
		return err
	}

	agent := server.Agent
	if node != "" {
		agent = node
	}

	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo,
		"Clearing instance state for %s on node %s", server.ServiceName, agent)
	err := svc.ClearInstanceV3(agent, server.ServiceName)
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can not clear database instance state: %s", err)
		return err
	}

	return nil
}

func (cluster *Cluster) OpenSVCUnprovisionDatabaseService(server *ServerMonitor) error {
	if app := cluster.engineAppOfServer(server); app != nil {
		// An engine server: the app unprovision purges its service and the volume objects
		// of its template (pg1-drbd, not a database volume named pg1 that answers 404 and
		// leaves the member's DRBD volumes provisioned on every node, pg-logical 2026-10-08).
		return cluster.OpenSVCUnprovisionAppService(app)
	}
	svc := cluster.OpenSVCConnect()
	var opErr error
	if cluster.Conf.ProvOpensvcUseCollectorAPI {
		node, err := cluster.OpenSVCFoundDatabaseAgent(server)
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can't find database agent %s, %s", server.ServiceName, err)
			opErr = errors.Join(opErr, err)
		} else {
			for _, service := range node.Svc {
				if server.ServiceName == service.Svc_name {
					idaction, err := svc.UnprovisionService(node.Node_id, service.Svc_id)
					if err != nil {
						cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can't queue unprovision database %s, %s", server.ServiceName, err)
						opErr = errors.Join(opErr, err)
						continue
					}

					err = cluster.OpenSVCWaitDequeue(svc, idaction)
					if err != nil {
						cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can't unprovision database %s, %s", server.ServiceName, err)
						opErr = errors.Join(opErr, err)
					}
				}
			}
		}
	} else if err := cluster.openSVCPurgeObjects(svc, server.Agent, cluster.openSVCDBServiceObjects(server.ServiceName, server.Name)...); err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can not unprovision database:  %s ", err)
		opErr = err
	}
	return opErr
}

func (cluster *Cluster) OpenSVCFoundDatabaseAgent(server *ServerMonitor) (opensvc.Host, error) {
	var clusteragents []opensvc.Host
	var agent opensvc.Host
	svc := cluster.OpenSVCConnect()
	agents, err := svc.GetNodes()
	if err != nil {
		cluster.SetState("ERR00082", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["ERR00082"], err), ErrFrom: "TOPO"})
	}
	if agents == nil {
		return agent, errors.New("Error getting OpenSVC node list")
	}
	names := cluster.GetDatabaseAgentNames(server)
	for _, node := range agents {
		// the server's agent list (engine app, prov-db-agents), every node when none
		if len(names) == 0 {
			clusteragents = append(clusteragents, node)
			continue
		}
		for _, n := range names {
			if n == node.Node_name {
				clusteragents = append(clusteragents, node)
				break
			}
		}
	}
	for i, srv := range cluster.Servers {

		if srv.Id == server.Id {
			if len(clusteragents) == 0 {
				return agent, errors.New("Indice not found in database node list")
			}
			return clusteragents[i%len(clusteragents)], nil
		}
	}
	return agent, errors.New("Indice not found in database node list")
}

// Start priority of the services in the orchestrator (DEFAULT.priority, smaller first,
// default 50): when a node boots and hits node.max_parallel, databases are served before
// the proxies that route to them and before the apps that connect through the proxies;
// the cluster's system services (dns at 5) keep going first. An engine server rendered
// from an app template is a database. The key is honoured only for an API identity holding
// the orchestrator's "prioritizer" grant (silently dropped otherwise).
const openSVCPriorityApp = "30"

// columnstorePrimary: the server the others of a ColumnStore cluster join (#2021): the
// master, else the preferred master, else the first server (the one the replication
// bootstrap makes master); nil outside the columnstore topology.
func (cluster *Cluster) columnstorePrimary() *ServerMonitor {
	if !cluster.HasConfigTopoColumnstore() || len(cluster.Servers) == 0 {
		return nil
	}
	if m := cluster.GetMaster(); m != nil {
		return m
	}
	if p := cluster.getOnePreferedMaster(); p != nil {
		return p
	}
	return cluster.Servers[0]
}

// columnstoreVolumeDir: ColumnStore's storage (dbroots, block map, system catalog) on the
// data volume, mounted at /var/lib/columnstore: it moves with the server like /var/lib/mysql
// (#2002; in the container, a switch to the other node lost every ColumnStore table)
const columnstoreVolumeDir = orchestrators.ColumnstoreVolumeDir

// columnstoreEtcVolumeDir: ColumnStore's configuration (Columnstore.xml, CMAPI's) on the
// data volume, mounted at /etc/columnstore: the cluster a CMAPI join writes there must
// come back with the server after a switch
const columnstoreEtcVolumeDir = orchestrators.ColumnstoreEtcVolumeDir

// columnstoreShmSize: the /dev/shm of a ColumnStore node, which holds its BRM (extent map,
// VSS, VBBM): Docker's 64 MB default is 87% used by a 2-node cluster and a third node's
// load_brm fails with "No space left on device" (#2007); under a CDC load 512 MB
// was not enough either, the workernode died ("DBRM is in READ-ONLY mode", 08/12): 2 GB, a cap
// of the tmpfs (its memory is taken as the BRM grows, never ahead). The cpimport task checks for
// 1 GB at least (dbjobs_new.sh cpimport_preflight).
const columnstoreShmSize = orchestrators.ColumnstoreShmSize

// openSVCPublishJobsKey publishes the cluster's jobs key (GetJobsKey) as env/JOBS_API_KEY,
// which the jobs volume maps; nothing without a persistent key (the volume then maps the
// database password only).
func (cluster *Cluster) openSVCPublishJobsKey(svc opensvc.Collector) error {
	k := cluster.GetJobsKey()
	if k == "" {
		return nil
	}
	if err := cluster.openSVCPublishEnvSecret(svc, "JOBS_API_KEY", k); err != nil {
		return fmt.Errorf("publish the jobs key: %w", err)
	}
	return nil
}

/*func (cluster *Cluster) OpenSVCGetVolumeSystemSection() map[string]string {
	svcvol := make(map[string]string)
	svcvol["name"] = "{name}-system"
	svcvol["pool"] = cluster.Conf.ProvVolumeSystem
	svcvol["size"] = cluster.Conf.ProvDiskSystemSize + "g"
	return svcvol
}*/

func (server *ServerMonitor) GenerateDBTemplate(collector opensvc.Collector, servers []string, ports []string, agents []opensvc.Host, name string, agent string) (string, error) {

	ipPods := ""
	portPods := ""

	conf := ""
	//if zfs snap
	if collector.ProvFSPool == "zpool" && server.ClusterGroup.GetConf().AutorejoinZFSFlashback && server.IsPrefered() {

		conf = `
[DEFAULT]
nodes = {env.nodes}
cluster_type = failover
rollback = true
orchestrate = start
`
	} else {
		conf = `
[DEFAULT]
nodes = {env.nodes}
flex_primary = {env.nodes[0]}
topology = flex
rollback = false
`
	}
	conf += "app = " + server.ClusterGroup.Conf.ProvCodeApp
	conf = conf + server.ClusterGroup.GetDockerDiskTemplate(collector)
	//main loop over db instances
	for i, host := range servers {
		pod := fmt.Sprintf("%02d", i+1)
		conf = conf + server.ClusterGroup.GetPodDiskTemplate(collector, pod, agent)
		conf = conf + server.GetInitContainer(collector)
		//		conf = conf + `post_provision =  {svcmgr} -s  {svcpath} push status;{svcmgr} -s {svcpath} compliance fix --attach --moduleset mariadb.svc.mrm.db;
		//	`
		conf = conf + server.GetSnapshot(collector)
		conf = conf + server.ClusterGroup.GetPodNetTemplate(collector, pod, i)
		conf = conf + server.GetPodDockerDBTemplate(collector, pod, i)
		conf = conf + server.ClusterGroup.GetPodPackageTemplate(collector, pod)
		ipPods = ipPods + `ip_pod` + fmt.Sprintf("%02d", i+1) + ` = ` + host + `
	`
		portPods = portPods + `port_pod` + fmt.Sprintf("%02d", i+1) + ` = ` + ports[i] + `
	`
	}

	conf = conf + `[task#01]
schedule = @1
command = svcmgr -s {svcpath} docker exec -i {namespace}..{svcname}.container.2001 /bin/bash /docker-entrypoint-initdb.d/dbjobs
user = root
run_requires = fs#01(up,stdby up) container#01(up,stdby up)

`
	ips := strings.Split(collector.ProvNetGateway, ".")
	masks := strings.Split(collector.ProvNetMask, ".")
	for i, mask := range masks {
		if mask == "0" {
			ips[i] = "0"
		}
	}
	network := strings.Join(ips, ".")
	conf = conf + `
[env]
nodes = ` + agent + `
size = ` + server.ClusterGroup.provDiskSizeForOpenSVC() + `
docker_imgage = ` + collector.ProvDockerImg + `
` + ipPods + `
` + portPods + `
mysql_root_password = ` + server.ClusterGroup.GetDbPass() + `
mysql_root_user = ` + server.ClusterGroup.GetDbUser() + `
network = ` + network + `
gateway =  ` + collector.ProvNetGateway + `
netmask =  ` + collector.ProvNetMask + `
base_dir = /srv/{namespace}-{svcname}
max_iops = ` + collector.ProvIops + `
max_mem = ` + collector.ProvMem + `
max_cores = ` + collector.ProvCores + `
micro_srv = ` + collector.ProvMicroSrv + `
gcomm	 = ` + server.ClusterGroup.GetGComm(server) + `
mrm_api_addr = ` + server.ClusterGroup.Conf.MonitorAddress + ":" + server.ClusterGroup.Conf.HttpPort + `
mrm_cluster_name = ` + server.ClusterGroup.GetClusterName() + `
safe_ssl_ca_uuid = ` + server.ClusterGroup.Conf.ProvSSLCaUUID + `
safe_ssl_cert_uuid = ` + server.ClusterGroup.Conf.ProvSSLCertUUID + `
safe_ssl_key_uuid = ` + server.ClusterGroup.Conf.ProvSSLKeyUUID + `
server_id = ` + string(server.Id[2:10]) + `

`
	server.ClusterGroup.LogModulePrintf(server.ClusterGroup.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlDbg, conf)

	return conf, nil
}

func (server *ServerMonitor) GetInitContainer(collector opensvc.Collector) string {
	var vm string
	if collector.ProvMicroSrv == "docker" {
		vm = vm + `
[container#02]
detach = false
type = docker
image = alpine
netns = container#01
rm = true
start_timeout = 30s
volume_mounts = /etc/localtime:/etc/localtime:ro {env.base_dir}/pod01:/data
command = sh -c 'wget -qO- http://{env.mrm_api_addr}/api/clusters/{env.mrm_cluster_name}/servers/{env.ip_pod01}/{env.port_pod01}/config|tar xzvf - -C /data'

 `
	}
	return vm
}

func (server *ServerMonitor) GetPodDockerDBTemplate(collector opensvc.Collector, pod string, i int) string {
	var vm string
	if collector.ProvMicroSrv == "docker" {
		vm = vm + `
[container#00` + pod + `]
type = docker
hostname = {svcname}.{namespace}.svc.{clustername}
image = ghcr.io/opensvc/pause
rm = true


[container#20` + pod + `]
tags = pod` + pod + `
type = docker
rm = true
netns = container#01
run_image = {env.docker_image}
run_args = -e MYSQL_ROOT_PASSWORD={env.mysql_root_password}
 -e MYSQL_INITDB_SKIP_TZINFO=yes
 -v /etc/localtime:/etc/localtime:ro
 -v {env.base_dir}/data:/var/lib/mysql:rw
 -v {env.base_dir}/etc/mysql:/etc/mysql:rw
 -v {env.base_dir}/init:/docker-entrypoint-initdb.d:rw

`
		if server.ClusterGroup.isGaleraBootstrapNode(server) {
			//Proceed with galera specific
			server.ClusterGroup.vmaster = server
			vm = vm + "run_command = " + galeraBootstrapCommand + "\n"
		}
	}
	return vm
}

// deployImage is the image a deployment render uses: the running image a rolling restart
// keeps on the server (#1861), else the explicit release prov-db-image resolved to
// (cluster.deployImage, #1862).
func (server *ServerMonitor) deployImage() string {
	if server.DeployImageOverride != "" {
		return server.DeployImageOverride
	}
	return server.ClusterGroup.deployImage()
}

// dbStartTimeout is the start timeout written on the database containers and their jobs
// sidecar: prov-db-start-timeout, 2m when unset. The orchestrator's own default is 5s,
// which a container whose image was purged exceeds (#1924). The image pull has its own
// pull_timeout in the orchestrator (2m by default).
func (cluster *Cluster) dbStartTimeout() string {
	return startTimeoutOrDefault(cluster.Conf.ProvDbStartTimeout)
}

// sensorStartTimeout: the sensor sidecar follows its kind's container start timeout.
func (cluster *Cluster) sensorStartTimeout(kind string) string {
	switch kind {
	case string(KindProxy):
		return cluster.proxyStartTimeout()
	case string(KindApp):
		return startTimeoutOrDefault(cluster.Conf.ProvAppStartTimeout)
	}
	return cluster.dbStartTimeout()
}

// proxyStartTimeout is the same for the proxy containers: prov-proxy-start-timeout (#1924).
func (cluster *Cluster) proxyStartTimeout() string {
	return startTimeoutOrDefault(cluster.Conf.ProvProxyStartTimeout)
}

// galeraBootstrapCommand starts the Galera bootstrap node: the option only, the official
// MariaDB / MySQL / Percona entrypoints prepend their own server binary to an argument list
// that starts with an option, so it is right whatever the image's binary is called.
const galeraBootstrapCommand = orchestrators.GaleraBootstrapCommand

// openSVCAlreadyStarted reports the orchestrator's 409 "already started": the start asked
// for is the state the service is already in, a success. Any other 409 (an action still
// in progress) is not (#1981).
// startOrRecoverWarn starts a database service by orchestration: "already started" is a
// success; a 409, an orchestration in progress or a 408 "is stopping" (the stop that
// preceded still running: a restart of a database already failed does not wait for it, the
// failed state is there before the stop ends) is retried every pause until the deadline; a warn-state object (the database exited, e.g. on
// a full data disk) is recovered once by abort then restart, the recovery OpenSVC advises,
// since a start alone is refused as long as the warn stands (dev3, 2026-10-21: the start of
// the three crashed databases was refused for 3 minutes each).
func startOrRecoverWarn(start func() error, recoverWarn func(refusal error) error, deadline, pause time.Duration) error {
	until := time.Now().Add(deadline)
	for {
		err := start()
		if err == nil || openSVCAlreadyStarted(err) {
			return nil
		}
		if isWarnObjectRefusal(err) {
			if rerr := recoverWarn(err); rerr != nil {
				return fmt.Errorf("start refused (%w), restart after abort failed: %w", err, rerr)
			}
			return nil
		}
		if !(strings.Contains(err.Error(), "409") || strings.Contains(err.Error(), "in progress") || isStopStillRunning(err)) || time.Now().After(until) {
			return err
		}
		time.Sleep(pause)
	}
}

// isStopStillRunning: the orchestrator's answer to a start sent while the instance stops
// (408 "<svc> is stopping on <node>: the instance monitor reads the request when the action
// ends, and may refuse it").
func isStopStillRunning(err error) bool {
	return err != nil && strings.Contains(err.Error(), " is stopping on ")
}

func openSVCAlreadyStarted(err error) bool {
	return err != nil && strings.Contains(err.Error(), "409") && strings.Contains(err.Error(), "already started")
}

// openSVCCurrentDatabaseImage reads env.docker_image from the service's current
// configuration on the orchestrator: the image the service runs today.
func (cluster *Cluster) openSVCCurrentDatabaseImage(server *ServerMonitor) string {
	svc := cluster.OpenSVCConnect()
	parts := strings.SplitN(server.ServiceName, "/", 3)
	if len(parts) != 3 {
		return ""
	}
	raw, err := svc.GetObjectConfigFileV3(parts[0], parts[1], parts[2])
	if err != nil {
		return ""
	}
	return openSVCConfigValue(string(raw), "env", "docker_image")
}

// openSVCConfigValue reads key under [section] of an om3 config file (INI, "key = value").
// The keys above the first section header are DEFAULT's: om3 writes its DEFAULT section
// without a header once it rewrote the file (a pg keyword set, a config update), so
// "DEFAULT" matches both that leading block and an explicit [DEFAULT].
func openSVCConfigValue(raw, section, key string) string {
	in := section == "DEFAULT"
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "[") {
			in = line == "["+section+"]"
			continue
		}
		if !in || strings.HasPrefix(line, "#") {
			continue
		}
		kv := strings.SplitN(line, "=", 2)
		if len(kv) == 2 && strings.TrimSpace(kv[0]) == key {
			return strings.TrimSpace(kv[1])
		}
	}
	return ""
}

// openSVCFreezeDatabaseService holds the orchestrator off a database instance for the duration of
// a rolling stop/start. On om3 rc40 a status refresh racing an instance stop clears the
// stopped flag and the HA orchestration restarts the instance ~8 s later (opensvc/om3#1142,
// curepipe 2026-10-01); a frozen instance stays down whatever the refresh sees (proven on
// dev3). No-op on OpenSVC v2.
func (cluster *Cluster) openSVCFreezeDatabaseService(server *ServerMonitor) error {
	if cluster.Conf.ProvOpensvcUseCollectorAPI {
		return nil
	}
	svc := cluster.OpenSVCConnect()
	if !svc.IsV3() {
		return nil
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo,
		"OpenSVC V3 instance freeze for %s on node %s (rolling operation)", server.URL, server.placementNode())
	if err := svc.FreezeInstanceV3(server.placementNode(), server.ServiceName); err != nil {
		return err
	}
	// The freeze is an asynchronous daemon action: a stop posted right behind it races it
	// (om3 logs "progress instance monitor for wrong session_id", the stop lands while the
	// instance is still "freezing", the daemon then sees the instance up and idle and
	// restarts the resources, opensvc/om3#1142). Let the freeze settle before the stop.
	time.Sleep(5 * time.Second)
	return nil
}

// openSVCUnfreezeDatabaseService gives the instance back to the orchestration after the start.
func (cluster *Cluster) openSVCUnfreezeDatabaseService(server *ServerMonitor) error {
	if cluster.Conf.ProvOpensvcUseCollectorAPI {
		return nil
	}
	svc := cluster.OpenSVCConnect()
	if !svc.IsV3() {
		return nil
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo,
		"OpenSVC V3 instance unfreeze for %s on node %s", server.URL, server.placementNode())
	return svc.UnfreezeInstanceV3(server.placementNode(), server.ServiceName)
}
