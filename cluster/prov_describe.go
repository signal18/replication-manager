// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/plugins/orchestrators"
	"github.com/signal18/replication-manager/share"
	"github.com/signal18/replication-manager/utils/misc"
)

// The service descriptions: the common code describes each service once per render, from the
// cluster and the service, as plain data; every backend translates it
// (doc/implementation/cluster/SERVICE_DESCRIPTION.md). One builder per kind, over shared parts.

// ServiceDescription and its parts are the orchestrators package's.
type ServiceDescription = orchestrators.ServiceDescription

// provDiskSizeGB is prov-db-disk-size in gigabytes, rounded down, at least 1: the setting carries
// its unit ("20G"), and a hard-coded "g" after it once gave "20Gg", a volume of size 0 (#1897).
func (cluster *Cluster) provDiskSizeGB() int {
	gb, err := config.ParseUnitMeasurementToInt("G,bytes,required", cluster.Conf.ProvDisk, true)
	if err != nil || gb < 1 {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlWarn, "prov-db-disk-size %q is not a size (%v): 1g used", cluster.Conf.ProvDisk, err)
		gb = 1
	}
	return gb
}

// describeDatabase is a database server's description. failover and nodes are its placement:
// placed for failover on nodes (a live service's node list), or on the server's agents when
// nodes is empty; pinned to its agent without failover.
func (cluster *Cluster) describeDatabase(server *ServerMonitor, failover bool, nodes []string) ServiceDescription {
	conf := cluster.Conf
	// A queue-full registry verdict is deliberately not cached, so resolve once and use that
	// answer throughout this description.
	xtrabackupImage := cluster.xtrabackupBundleImage()
	db := &orchestrators.DatabaseService{
		Port:               server.Port,
		Columnstore:        cluster.HasColumnstore(),
		XtrabackupImage:    xtrabackupImage,
		XtrabackupPath:     cluster.xtrabackupBundlePathForImage(xtrabackupImage),
		Engines:            cluster.enginesBundleEngines(),
		IdentityManaged:    cluster.dbIdentityManaged(),
		MySQLImage:         strings.Contains(strings.ToLower(conf.ProvDbImg), "mysql"),
		AutoUpgrade:        cluster.DBImageAutoUpgradeEnv(),
		JobsKey:            cluster.GetJobsKey() != "",
		ConfigDRURL:        cluster.bootstrapDRURLMapped(),
		SensorCgroup:       conf.MonitoringSystemResources,
		ZFSFlashback:       conf.ProvDiskPool == "zpool" && conf.AutorejoinZFSFlashback && server.IsPrefered(),
		Snapshot:           conf.ProvDiskSnapshot,
		SnapshotPreferred:  server.IsPrefered(),
		SnapshotKeep:       conf.ProvDiskSnapshotKeep,
		GaleraBootstrap:    cluster.isGaleraBootstrapNode(server),
		AllocatorPreload:   "",
		AllocatorArenaMax:  "",
		ColumnstorePrimary: "",
	}
	if xtrabackupImage != "" {
		command, err := cluster.xtrabackupBundleCommandForImage(xtrabackupImage)
		if err != nil {
			cluster.LogModulePrintf(conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "%s; the xtrabackup bundle is not rendered", err)
		}
		db.XtrabackupCommand = command
	}
	if len(db.Engines) > 0 {
		command, err := cluster.enginesBundleCommand(db.Engines)
		if err != nil {
			cluster.LogModulePrintf(conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "%s; the engines bundle is not rendered", err)
		}
		db.EnginesCommand = command
	}
	db.RunAsUID, db.RunAsGID, db.RunAsSet = cluster.dbRunAs()
	ownerUID, ownerGID, ownerManaged := cluster.dbVolumeOwner()
	db.VolumeOwnerManaged = ownerManaged
	db.AllocatorPreload, db.AllocatorArenaMax = cluster.GetDBAllocatorEnv()
	if primary := cluster.columnstorePrimary(); primary != nil && primary.URL != server.URL && primary.Host != "" {
		db.ColumnstorePrimary = primary.Host
	}
	if agent, err := cluster.GetDatabaseAgent(server); err == nil {
		db.EnvNode = agent.HostName
		db.HTTPProxyEnvironment = cluster.dbProxyEnvironment(agent.HostName)
	} else {
		db.EnvNodeErr = err
		cluster.LogModulePrintf(conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can not provision database:  %s ", err)
	}
	if cluster.GetTopologyTarget() == config.TopoMultiMasterWsrep {
		db.GaleraNameWait = galeraNameWaitCommand(server.Host, server.ServiceName)
	}
	if db.GaleraBootstrap && (conf.ProvType == "docker" || conf.ProvType == "podman") {
		// the node a full Galera start bootstraps from: the provision's virtual master
		cluster.vmaster = server
	}

	d := ServiceDescription{
		Kind:         orchestrators.KindDatabase,
		Name:         server.Name,
		ServiceName:  server.ServiceName,
		Namespace:    cluster.Name,
		URL:          server.URL,
		Host:         server.Host,
		StartTimeout: cluster.dbStartTimeout(),
		Delivery: orchestrators.Delivery{
			Kind:      orchestrators.DeliveryImage,
			Image:     server.deployImage(),
			ForcePull: conf.ProvOpensvcImageForcePull,
		},
		Placement: orchestrators.Placement{
			Node:         serverNode(server),
			Agent:        server.Agent,
			Failover:     failover,
			FailoverPool: conf.ProvVolumeDataFailover,
		},
		Resources: orchestrators.Resources{
			OnContainer: conf.ProvDBDockerRunArgsLimit,
			MemoryMB:    cluster.GetDBContainerMemoryCapMB(),
		},
		Volume: orchestrators.Volume{
			SizeGB: cluster.provDiskSizeGB(),
			Pool:   conf.ProvVolumeData,
			User:   ownerUID,
			Group:  ownerGID,
		},
		Database: db,
	}
	if failover {
		if len(nodes) == 0 {
			nodes = server.dbFailoverNodes()
		}
		d.Placement.Nodes = nodes
	}
	if d.Resources.OnContainer {
		d.Resources.DockerCPUs = cluster.dockerCPUsOnNode(server)
	} else {
		d.Resources.CPUQuotaCores = cluster.cpuQuotaCoresOnNode(serverNode(server), cluster.GetDBContainerCPUCapCores())
	}
	if cores, err := strconv.ParseFloat(conf.ProvCores, 64); err == nil && cores > 0 {
		d.Resources.CPURequestCores = cores
	}
	return d
}

// provDiskSizeForOpenSVC is prov-db-disk-size as an OpenSVC size (provDiskSizeGB).
func (cluster *Cluster) provDiskSizeForOpenSVC() string {
	return strconv.Itoa(cluster.provDiskSizeGB()) + "g"
}

// provProxyDiskSizeGB is prov-proxy-disk-size in gigabytes, rounded down, at least 1 (#1897 on
// the proxy side).
func (cluster *Cluster) provProxyDiskSizeGB() int {
	gb, err := config.ParseUnitMeasurementToInt("G,bytes,required", cluster.Conf.ProvProxDisk, true)
	if err != nil || gb < 1 {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlWarn, "prov-proxy-disk-size %q is not a size (%v): 1g used", cluster.Conf.ProvProxDisk, err)
		gb = 1
	}
	return gb
}

// provProxyDiskSizeForOpenSVC is prov-proxy-disk-size as an OpenSVC size (provProxyDiskSizeGB).
func (cluster *Cluster) provProxyDiskSizeForOpenSVC() string {
	return strconv.Itoa(cluster.provProxyDiskSizeGB()) + "g"
}

// describeProxy is a proxy's description; servers are the database servers it routes to.
func (cluster *Cluster) describeProxy(pri DatabaseProxy, servers string) ServiceDescription {
	conf := cluster.Conf
	px := &orchestrators.ProxyService{
		Type:          pri.GetType(),
		Port:          pri.GetPort(),
		WritePort:     pri.GetWritePort(),
		ReadWritePort: pri.GetReadWritePort(),
		ReadPort:      pri.GetReadPort(),
		User:          pri.GetUser(),
		Backends:      servers,
		Sensor:        conf.MonitoringSystemResources,
		ConfigDRURL:   cluster.bootstrapDRURLMapped(),
	}
	if conf.ProvProxDiskPool == "zpool" && conf.ProvProxAgentsFailover != "" {
		px.LegacyFailover = conf.ProvProxAgentsFailover
	}
	if c, ok := pri.(ContainerProxy); ok {
		container := orchestratorProxyContainer(c.ProxyContainer())
		px.Container = &container
	}
	if b, ok := pri.(EnginesBundleProxy); ok {
		px.Engines = b.EnginesBundle()
		px.EnginesImage = b.EnginesBundleImage()
		if len(px.Engines) > 0 {
			command, err := cluster.enginesBundleCommand(px.Engines)
			if err != nil {
				cluster.LogModulePrintf(conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "%s; the engines bundle is not rendered", err)
			}
			px.EnginesCommand = command
		}
	}
	if t, ok := pri.(ScheduledTaskProxy); ok {
		task := orchestratorProxyTask(t.ScheduledTask())
		px.Task = &task
	}
	if cluster.proxyFailoverPlacement() {
		px.SingleFailover = true
	}
	d := ServiceDescription{
		Kind:         orchestrators.KindProxy,
		Name:         pri.GetName(),
		ServiceName:  pri.GetServiceName(),
		Namespace:    cluster.Name,
		URL:          pri.GetURL(),
		Host:         pri.GetHost(),
		StartTimeout: cluster.proxyStartTimeout(),
		Delivery:     orchestrators.Delivery{Kind: orchestrators.DeliveryImage, ForcePull: conf.ProvOpensvcImageForcePull},
		Placement:    orchestrators.Placement{Agent: pri.GetAgent(), Node: pri.GetAgent()},
		Volume:       orchestrators.Volume{SizeGB: cluster.provProxyDiskSizeGB(), Pool: conf.ProvProxVolumeData},
		Proxy:        px,
	}
	if px.SingleFailover {
		d.Placement.Failover = true
		d.Placement.Nodes = cluster.proxyFailoverNodes(pri.GetAgent())
	}
	return d
}

// describeApp is an app's description. The git clones' and S3 mounts' volumes and the S3
// endpoints are resolved here, their error kept for the translation (StorageErr), as before.
func (cluster *Cluster) describeApp(app *App) ServiceDescription {
	conf := cluster.Conf
	appcnf := app.AppConfig
	deployment := appcnf.Deployment
	if deployment == nil {
		deployment = config.NewDeploymentConfig()
	}
	engineServer := cluster.engineServerOfApp(app)
	a := &orchestrators.AppService{
		Config:          appcnf,
		Port:            app.Port,
		Agents:          cluster.GetAppAgents(appcnf),
		Disk:            cluster.GetAppDisk(appcnf),
		Engine:          isDatabaseEngineApp(appcnf),
		DockerLimits:    conf.ProvDBDockerRunArgsLimit && engineServer == nil,
		WalArchiveMount: postgresWalArchiveMount(app),
		JobsScript:      appJobsScript(app) != "",
		JobsMount:       appJobsVolumeMount(app),
		JobsInitCommand: appJobsInitCommand(),
		Reload:          appReloadCommand(app) != "",
		Nofile:          conf.ProvAppDockerNofile,
		Sensor:          conf.MonitoringSystemResources && engineServer == nil,
		SensorScriptKey: appJobScriptKey(),
		GitPassword:     map[string]bool{},
		MemberPool:      cluster.engineMemberVolumePool(appcnf),
		APIAddr:         conf.MonitorAddress + ":" + conf.HttpPort,
		ClusterName:     cluster.GetClusterName(),
	}
	if engineServer != nil {
		// a monitored engine: its cap lives on the om3 PG slice like a database server's
		// (GenerateDBTemplateV3), from prov-db-*, moved live by the dynamic resize
		a.PGKeywords = map[string]string{"pg_mem_limit": strconv.FormatInt(int64(cluster.GetDBContainerMemoryCapMB())*1024*1024, 10)}
		if q := OpenSVCCPUQuotaKeyword(cluster.cpuQuotaCoresOnNode(serverNode(engineServer), cluster.GetDBContainerCPUCapCores())); q != "" {
			a.PGKeywords["pg_cpu_quota"] = q
		}
	} else if cluster.appCapOnSlice(app) {
		// a live-resized app (prov-app-dynamic-resource) without a docker cap: its cap lives
		// on the om3 PG slice like a database server's, moved live by openSVCResizeApp
		a.PGKeywords = cluster.appPGKeywords(app)
	}
	var resources orchestrators.Resources
	if engineServer != nil {
		// a monitored engine is sized by the database plan
		resources = cluster.describeContainerResources()
	} else if a.DockerLimits {
		if resources, a.DockerLimitsErr = cluster.appPlanResources(app); a.DockerLimitsErr == nil {
			a.DockerLimitsArgs = appRunArgsLimits(resources)
		}
	}
	if appcnf.ProvAppDockerCmd != "" {
		a.DockerCommand, _ = cluster.ParseAppTemplate(appcnf.ProvAppDockerCmd, app.AppClusterSubstitute)
	}
	a.Runtime, a.RuntimeErr = cluster.appDockerRuntime(app)
	if a.Reload && a.RuntimeErr == nil && a.Runtime != "" {
		a.ReloadSandboxCommand = appReloadSandboxCommand(a.Runtime)
	}
	if ports := cluster.appIPv6ForwardPorts(app); len(ports) > 0 {
		a.IPv6ForwardPorts = ports
		a.IPv6ForwardScript = appIPv6ForwardScript(ports)
	}
	for _, gc := range deployment.Storages.GitClones {
		a.GitPassword[gc.Name] = conf.GetDecryptedPassword(gc.Name, gc.GitPass) != ""
		if a.StorageErr == nil && gc.Volume == nil {
			if vol, err := deployment.GetVolumeByName(gc.VolumeName); err == nil {
				gc.Volume = vol
			} else {
				a.StorageErr = fmt.Errorf("Git clone volume %s not found in deployment", gc.VolumeName)
			}
		}
	}
	for _, s3m := range deployment.Storages.S3Mounts {
		if a.StorageErr != nil {
			break
		}
		if s3m.Volume == nil {
			if vol, err := deployment.GetVolumeByName(s3m.VolumeName); err == nil {
				s3m.Volume = vol
			} else {
				a.StorageErr = fmt.Errorf("S3 mount volume %s not found in deployment", s3m.VolumeName)
				break
			}
		}
		if _, err := cluster.resolveS3MountProvisioningEndpoint(app, s3m); err != nil {
			a.StorageErr = err
		}
	}
	return ServiceDescription{
		Kind:         orchestrators.KindApp,
		Name:         app.Name,
		ServiceName:  app.ServiceName,
		Namespace:    cluster.Name,
		Host:         app.Host,
		StartTimeout: app.GetStartTimeout(),
		Delivery:     orchestrators.Delivery{Kind: orchestrators.DeliveryImage, Image: appcnf.ProvAppDockerImg},
		Placement:    orchestrators.Placement{Agent: app.Agent},
		Resources:    resources,
		App:          a,
	}
}

// describeServiceIdentity is a database server's identity and placement only: what a lifecycle
// action of a backend that renders nothing reads (SlapOS, localhost), and the description every
// Service method gets from the common code; the backend resolves it to the server (serviceOf).
func (cluster *Cluster) describeServiceIdentity(server *ServerMonitor) ServiceDescription {
	d := ServiceDescription{Kind: orchestrators.KindDatabase, Namespace: cluster.Name}
	if server != nil {
		d.ID, d.Name, d.ServiceName, d.URL, d.Host = server.Id, server.Name, server.ServiceName, server.URL, server.Host
		d.Placement = orchestrators.Placement{Agent: server.Agent, Node: serverNode(server)}
		d.Database = &orchestrators.DatabaseService{Port: server.Port}
	}
	cluster.registerService(serviceKey(d), serviceRef{server: server})
	return d
}

// describeProxyIdentity is a proxy's identity and placement only.
func (cluster *Cluster) describeProxyIdentity(prx DatabaseProxy) ServiceDescription {
	d := ServiceDescription{Kind: orchestrators.KindProxy, Namespace: cluster.Name}
	if prx != nil {
		d.ID, d.Name, d.ServiceName, d.URL, d.Host = prx.GetId(), prx.GetName(), prx.GetServiceName(), prx.GetURL(), prx.GetHost()
		d.Placement = orchestrators.Placement{Agent: prx.GetAgent(), Node: prx.GetAgent()}
		d.Proxy = &orchestrators.ProxyService{Type: prx.GetType(), Port: prx.GetPort()}
	}
	ref := serviceRef{proxy: prx}
	if prx != nil {
		ref.workingProxy = prx
	}
	cluster.registerService(serviceKey(d), ref)
	return d
}

// describeDatabaseBaseForKubernetes is a database server's description as the Kubernetes backend
// reads it, the bundles aside (describeDatabaseForKubernetes): its identity (describeServiceIdentity), the image of the cluster's release, the
// container caps, the identity and volume owner, the environment, the jobs key and the bundles.
// It is not describeDatabase: that one places the service (the Galera bootstrap node it records,
// the agent lookup it logs, the OpenSVC size in gigabytes), which a Kubernetes render never did.
// The engines are the ones a Kubernetes server is given: all but ColumnStore, which needs its
// processes started before the server, its volumes and its /dev/shm (OpenSVC only so far).
func (cluster *Cluster) describeDatabaseBaseForKubernetes(server *ServerMonitor) ServiceDescription {
	conf := cluster.Conf
	d := cluster.describeServiceIdentity(server)
	if d.Database == nil {
		d.Database = &orchestrators.DatabaseService{}
	}
	db := d.Database
	d.Delivery = orchestrators.Delivery{Kind: orchestrators.DeliveryImage, Image: cluster.deployImage(), ForcePull: conf.ProvKubeImageForcePull}
	d.Resources = cluster.describeContainerResources()
	db.RunAsUID, db.RunAsGID, db.RunAsSet = cluster.dbRunAs()
	d.Volume.User, d.Volume.Group, db.VolumeOwnerManaged = cluster.dbVolumeOwner()
	db.IdentityManaged = cluster.dbIdentityManaged()
	db.AutoUpgrade = cluster.DBImageAutoUpgradeEnv()
	db.AllocatorPreload, db.AllocatorArenaMax = cluster.GetDBAllocatorEnv()
	db.JobsKey = cluster.GetJobsKey() != ""
	return d
}

// describeDatabaseForKubernetes is describeDatabaseBaseForKubernetes with the bundles.
func (cluster *Cluster) describeDatabaseForKubernetes(server *ServerMonitor) ServiceDescription {
	conf := cluster.Conf
	d := cluster.describeDatabaseBaseForKubernetes(server)
	db := d.Database
	if image := cluster.xtrabackupBundleImage(); image != "" {
		command, err := cluster.xtrabackupBundleCommandForImage(image)
		if err != nil {
			cluster.LogModulePrintf(conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "%s; the xtrabackup bundle is not rendered", err)
		} else {
			db.XtrabackupImage, db.XtrabackupCommand, db.XtrabackupPath = image, command, cluster.xtrabackupBundlePathForImage(image)
		}
	}
	for _, e := range cluster.enginesBundleEngines() {
		if e != "columnstore" {
			db.Engines = append(db.Engines, e)
		}
	}
	if len(db.Engines) > 0 {
		command, err := cluster.enginesBundleCommand(db.Engines)
		if err != nil {
			cluster.LogModulePrintf(conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "%s; the engines bundle is not rendered", err)
		}
		db.EnginesCommand = command
	}
	return d
}

// describeContainerResources are the database container's caps as a container backend renders
// them on the container itself: prov-db-docker-run-args-limit, the memory cap
// (GetDBContainerMemoryCapMB) and prov-db-cpu-cores.
func (cluster *Cluster) describeContainerResources() orchestrators.Resources {
	r := orchestrators.Resources{OnContainer: cluster.Conf.ProvDBDockerRunArgsLimit, MemoryMB: cluster.GetDBContainerMemoryCapMB()}
	if cores, err := strconv.ParseFloat(cluster.Conf.ProvCores, 64); err == nil && cores > 0 {
		r.CPURequestCores = cores
	}
	return r
}

// describeProxyForKubernetes is what the Kubernetes backend renders a proxy from: its name,
// type, host and listeners, read from the proxy alone (no service name, agent nor URL: a
// Kubernetes render never read them).
func (cluster *Cluster) describeProxyForKubernetes(prx DatabaseProxy) ServiceDescription {
	d := ServiceDescription{Kind: orchestrators.KindProxy, Namespace: cluster.Name}
	if prx != nil {
		d.Name, d.Host = prx.GetName(), prx.GetHost()
		d.Delivery = orchestrators.Delivery{Kind: orchestrators.DeliveryImage, ForcePull: cluster.Conf.ProvKubeImageForcePull}
		d.Proxy = &orchestrators.ProxyService{Type: prx.GetType(), Port: prx.GetPort(),
			WritePort: prx.GetWritePort(), ReadWritePort: prx.GetReadWritePort(), ReadPort: prx.GetReadPort()}
	}
	return d
}

// appJobScriptKey names the `env` config key carrying the embedded app_job.sh for app
// sensor sidecars: APP_JOB_SCRIPT_<8 hex of the content hash>. A key is never rewritten --
// a new script version is a new key, and the sidecar command references the key it was
// provisioned with.
func appJobScriptKey() string {
	b, err := share.EmbededDbModuleFS.ReadFile("scripts/app_job.sh")
	if err != nil {
		return "APP_JOB_SCRIPT"
	}
	return "APP_JOB_SCRIPT_" + misc.GetMD5HashFromBytes(b)[:8]
}
