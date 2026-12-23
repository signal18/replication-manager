// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Authors: Guillaume Lefranc <guillaume@signal18.io>
//          Stephane Varoqui  <svaroqui@gmail.com>
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/opensvc"
	"github.com/signal18/replication-manager/plugins/orchestrators"
	"github.com/signal18/replication-manager/utils/state"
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
	err = cluster.openSVCBackendWith(svc).WaitDequeue(idaction)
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
		return cluster.openSVCBackendWith(svc).StartOrRecover(cluster.Name, s.ServiceName)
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

// OpenSVCUpdateDatabaseServiceConfig is the pull phase of an upgrade on the live definition (the
// backend's SetPullPolicy), once the service's agent is found.
func (cluster *Cluster) OpenSVCUpdateDatabaseServiceConfig(s *ServerMonitor, forcePull bool) error {
	b := cluster.openSVCBackend()
	if _, err := cluster.OpenSVCFoundDatabaseAgent(s); err != nil {
		return err
	}
	d := cluster.describeServiceIdentity(s)
	d.Delivery.Image = cluster.deployImage()
	return b.SetPullPolicy(d, forcePull)
}

func (cluster *Cluster) OpenSVCStopDatabaseService(server *ServerMonitor) error {
	return cluster.openSVCBackend().Stop(cluster.describeOpenSVCDatabase(server), openSVCDatabaseHandle(server), "")
}

// openSVCRemoveGaleraBootstrapCommandV3 removes the bootstrap option from the live service config
// of a Galera node that runs in its cluster (OpenSVC v3, #2636): the backend's
// RemoveGaleraBootstrapCommand. Nothing restarts.
func (cluster *Cluster) openSVCRemoveGaleraBootstrapCommandV3(svc opensvc.Collector, server *ServerMonitor) error {
	d := cluster.describeServiceIdentity(server)
	d.Database.Galera = cluster.GetTopologyTarget() == config.TopoMultiMasterWsrep
	return cluster.openSVCBackendWith(svc).RemoveGaleraBootstrapCommand(d)
}

func (cluster *Cluster) OpenSVCStartDatabaseService(server *ServerMonitor) error {
	return cluster.openSVCBackend().Start(cluster.describeOpenSVCDatabase(server), openSVCDatabaseHandle(server), "")
}

func (cluster *Cluster) OpenSVCRestartDatabaseService(server *ServerMonitor, node string, rid string) error {
	b := cluster.openSVCBackend()
	if err := validateRestartRid(rid); err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Database restart validation failed: %s", err)
		return err
	}
	return b.Restart(cluster.describeServiceIdentity(server), openSVCDatabaseHandle(server), node, rid)
}

func (cluster *Cluster) OpenSVCAbortDatabaseService(server *ServerMonitor) error {
	return cluster.openSVCBackend().Abort(cluster.describeServiceIdentity(server))
}

func (cluster *Cluster) OpenSVCClearDatabaseInstanceState(server *ServerMonitor, node string) error {
	return cluster.openSVCBackend().ClearInstanceState(cluster.describeServiceIdentity(server), node)
}

func (cluster *Cluster) OpenSVCUnprovisionDatabaseService(server *ServerMonitor) error {
	if app := cluster.engineAppOfServer(server); app != nil {
		// An engine server: the app unprovision purges its service and the volume objects
		// of its template (pg1-drbd, not a database volume named pg1 that answers 404 and
		// leaves the member's DRBD volumes provisioned on every node, 2026-10-08).
		return cluster.OpenSVCUnprovisionAppService(app)
	}
	return cluster.openSVCBackend().Unprovision(cluster.describeOpenSVCUnprovision(server), openSVCDatabaseHandle(server))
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

// openSVCCurrentDatabaseImage reads env.docker_image from the service's current
// configuration on the orchestrator: the image the service runs today.
func (cluster *Cluster) openSVCCurrentDatabaseImage(server *ServerMonitor) string {
	return cluster.openSVCBackend().CurrentImage(cluster.describeServiceIdentity(server))
}

// openSVCFreezeDatabaseService holds the orchestrator off a database instance for the duration of
// a rolling stop/start (the backend's Freeze).
func (cluster *Cluster) openSVCFreezeDatabaseService(server *ServerMonitor) error {
	if cluster.Conf.ProvOpensvcUseCollectorAPI {
		return nil
	}
	return cluster.openSVCBackend().Freeze(cluster.describeServiceIdentity(server), openSVCDatabaseHandle(server))
}

// openSVCUnfreezeDatabaseService gives the instance back to the orchestration after the start.
func (cluster *Cluster) openSVCUnfreezeDatabaseService(server *ServerMonitor) error {
	if cluster.Conf.ProvOpensvcUseCollectorAPI {
		return nil
	}
	return cluster.openSVCBackend().Unfreeze(cluster.describeServiceIdentity(server), openSVCDatabaseHandle(server))
}
