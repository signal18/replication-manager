// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Authors: Guillaume Lefranc <guillaume@signal18.io>
//          Stephane Varoqui  <svaroqui@gmail.com>
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"time"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/opensvc"
)

var dockerMinusRm bool

const defaultOpenSVCPoolInfoCacheTTL = 5 * time.Minute

func (cluster *Cluster) GetGottyServer(srv string, rid string, agent string) (string, string, string) {
	var url, node, ver string
	var err error
	svc := cluster.OpenSVCConnect()
	if svc.IsV3() {
		ver = "v3"
		node = agent
		url, err = svc.GetGottyServerV3(agent, srv, rid)
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can not GetGottyServer: %s ,Params: %s %s", err, srv, rid)
			return "", "", ver
		}
	} else {
		ver = "v2"
		url, node, err = svc.GetGottyServer(srv, rid)
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can not GetGottyServer: %s ,Params: %s %s", err, srv, rid)
			return "", "", ver
		}
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo, "Response from GetGottyServer: %s %s", url, node)

	return url, node, ver
}

func (cluster *Cluster) OpenSVCGetNodes() ([]Agent, error) {
	svc := cluster.OpenSVCConnect()
	hosts, err := svc.GetNodes()
	if err != nil {
		cluster.CanInitNodes = false
		return nil, err
	} else {
		cluster.CanInitNodes = true
	}
	if hosts == nil {
		return nil, errors.New("Empty Opensvc Agent list")
	}
	agents := []Agent{}
	for _, n := range hosts {
		var agent Agent
		agent.Id = n.Node_id
		agent.OsName = n.Os_name
		agent.OsKernel = n.Os_kernel
		agent.CpuCores = n.Cpu_cores
		agent.CpuThreads = n.Cpu_threads
		agent.CpuFreq = n.Cpu_freq
		agent.MemBytes = n.Mem_bytes
		agent.HostName = n.Node_name
		agents = append(agents, agent)
	}
	return agents, nil
}

func (cluster *Cluster) OpenSVCGetPoolList() ([]string, error) {
	pools, err := cluster.OpenSVCGetPoolInfoList()
	if err != nil {
		return nil, err
	}

	names := make([]string, 0, len(pools))
	for _, pool := range pools {
		if pool.Name == "" {
			continue
		}
		names = append(names, pool.Name)
	}

	return names, nil
}

func (cluster *Cluster) OpenSVCGetPoolInfoList() ([]opensvc.PoolInfo, error) {
	return cluster.openSVCGetPoolInfoList(defaultOpenSVCPoolInfoCacheTTL, false)
}

func (cluster *Cluster) OpenSVCGetPoolInfoListFresh() ([]opensvc.PoolInfo, error) {
	return cluster.openSVCGetPoolInfoList(defaultOpenSVCPoolInfoCacheTTL, true)
}

func cloneOpenSVCPoolInfoList(pools []opensvc.PoolInfo) []opensvc.PoolInfo {
	if len(pools) == 0 {
		return nil
	}

	cloned := make([]opensvc.PoolInfo, len(pools))
	for i, p := range pools {
		caps := make([]string, len(p.Capabilities))
		copy(caps, p.Capabilities)
		p.Capabilities = caps
		cloned[i] = p
	}
	return cloned
}

func (cluster *Cluster) openSVCGetPoolInfoList(ttl time.Duration, forceRefresh bool) ([]opensvc.PoolInfo, error) {
	if !forceRefresh && ttl > 0 {
		cluster.opensvcPoolInfoCacheMu.RLock()
		cacheFresh := !cluster.opensvcPoolInfoCacheAt.IsZero() && time.Since(cluster.opensvcPoolInfoCacheAt) < ttl
		if cacheFresh {
			cached := cloneOpenSVCPoolInfoList(cluster.opensvcPoolInfoCache)
			cluster.opensvcPoolInfoCacheMu.RUnlock()
			return cached, nil
		}
		cluster.opensvcPoolInfoCacheMu.RUnlock()
	}

	// Multiple goroutines may reach here concurrently after the read-lock window.
	// The last writer wins; results are deterministic, so this is benign for a long TTL.
	svc := cluster.OpenSVCConnect()
	pools, err := svc.GetPoolInfoList()
	if err != nil {
		return nil, err
	}

	cluster.opensvcPoolInfoCacheMu.Lock()
	cluster.opensvcPoolInfoCache = cloneOpenSVCPoolInfoList(pools)
	cluster.opensvcPoolInfoCacheAt = time.Now()
	cluster.opensvcPoolInfoCacheMu.Unlock()

	return cloneOpenSVCPoolInfoList(pools), nil
}

func (cluster *Cluster) OpenSVCCreateMaps(agent string) error {
	if cluster.Conf.ProvOpensvcUseCollectorAPI {
		return errors.New("No support of Maps in Collector API")
	}

	svc := cluster.OpenSVCConnect()
	if !svc.IsV3() {
		return cluster.openSVCCreateMapsV2(svc, agent)
	}

	return cluster.openSVCCreateMapsV3(svc, agent)
}

func (cluster *Cluster) openSVCCreateMapsV2(svc opensvc.Collector, agent string) error {
	err := svc.CreateSecretV2(cluster.Name, "env", agent)
	if err != nil {
		if errors.Is(err, opensvc.ErrObjectAlreadyExists) && cluster.Conf.ProvObjectAllowOverwrite {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo, "Secret object already exists; updating individual keys in place (not recreating object)")
		} else {
			return err
		}
	}

	// the password seeds go through the store writer, the single writer of these keys (#2356):
	// a direct write first left the queue nothing to save, so a reprovision lost <KEY>_OLD
	for key, err := range cluster.seedOrchestratorPasswords(svc) {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can not add key to secrets: %s %s ", key, err)
	}
	// APU (Compute) sensor credential -- see openSVCCreateMapsV3 for the rationale.
	err = svc.CreateSecretKeyValueV2(cluster.Name, "env", "SENSOR_API_KEY", cluster.GetSystemAPIKey())
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can not add key to secrets: %s %s ", "SENSOR_API_KEY", err)
	}

	err = svc.CreateConfigV2(cluster.Name, "env", agent)
	if err != nil {
		if errors.Is(err, opensvc.ErrObjectAlreadyExists) && cluster.Conf.ProvObjectAllowOverwrite {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo, "Config object already exists; updating individual keys in place (not recreating object)")
		} else {
			return err
		}
	}

	err = svc.CreateConfigKeyValueV2(cluster.Name, "env", "REPLICATION_MANAGER_USER", "admin")
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can not add key to config: %s %s ", "REPLICATION_MANAGER_USER", err)
	}
	err = svc.CreateConfigKeyValueV2(cluster.Name, "env", "REPLICATION_MANAGER_URL", cluster.Conf.MonitorAPIURL())
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can not add key to config: %s %s ", "REPLICATION_MANAGER_URL", err)
	}
	err = svc.CreateConfigKeyValueV2(cluster.Name, "env", "REPLICATION_MANAGER_CLUSTER_NAME", cluster.GetClusterName())
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can not add key to config: %s %s ", "REPLICATION_MANAGER_CLUSTER_NAME", err)
	}

	return nil
}

func (cluster *Cluster) openSVCCreateMapsV3(svc opensvc.Collector, agent string) error {
	var allErr error

	err := svc.CreateSecret(cluster.Name, "env", agent)
	if err != nil {
		if isOpenSVCAlreadyExists(err) {
			if cluster.Conf.ProvObjectAllowOverwrite {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo, "Secret object already exists; updating individual keys in place (not recreating object)")
			} else {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can not create secret: %s", err)
				return err
			}
		} else {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can not create secret: %s", err)
			return err
		}
	}

	errs := make(map[string]error)
	// the password seeds go through the store writer, the single writer of these keys (#2356):
	// a direct write first left the queue nothing to save, so a reprovision lost <KEY>_OLD
	for key, e := range cluster.seedOrchestratorPasswords(svc) {
		errs[key] = e
	}
	// APU (Compute) sensor credential: the derived `system` API key, delivered via the
	// OpenSVC SECRET channel (never svcenv/git). app_job.sh logs in as `system` with it
	// so stateless proxies/apps -- which have no DB password -- can push /apu. Rotatable
	// with the repman private key (GetSystemAPIKey = HMAC(SecretKey, cluster)).
	err = svc.CreateSecretKeyValue(cluster.Name, "env", "SENSOR_API_KEY", cluster.GetSystemAPIKey())
	if err != nil {
		errs["SENSOR_API_KEY"] = err
	}

	if len(errs) > 0 {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can not add key to secrets: %v", errs)
		for key, e := range errs {
			allErr = errors.Join(allErr, fmt.Errorf("set secret key %s: %w", key, e))
		}
	}

	err = svc.CreateConfig(cluster.Name, "env", agent)
	if err != nil {
		if isOpenSVCAlreadyExists(err) {
			if cluster.Conf.ProvObjectAllowOverwrite {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo, "Config object already exists; updating individual keys in place (not recreating object)")
			} else {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can not create config: %s", err)
				return err
			}
		} else {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can not create config: %s", err)
			return err
		}
	}

	errs = make(map[string]error)
	err = svc.CreateConfigKeyValue(cluster.Name, "env", "REPLICATION_MANAGER_USER", "admin")
	if err != nil {
		errs["REPLICATION_MANAGER_USER"] = err
	}
	err = svc.CreateConfigKeyValue(cluster.Name, "env", "REPLICATION_MANAGER_URL", cluster.Conf.MonitorAPIURL())
	if err != nil {
		errs["REPLICATION_MANAGER_URL"] = err
	}
	err = svc.CreateConfigKeyValue(cluster.Name, "env", "REPLICATION_MANAGER_CLUSTER_NAME", cluster.GetClusterName())
	if err != nil {
		errs["REPLICATION_MANAGER_CLUSTER_NAME"] = err
	}
	if len(errs) > 0 {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can not add key to config: %v", errs)
		for key, e := range errs {
			allErr = errors.Join(allErr, fmt.Errorf("set config key %s: %w", key, e))
		}
	}

	if allErr != nil {
		return allErr
	}

	return nil
}

// OpenSVCSeviceStatus 0 not provision , 1 prov and up ,2 on error error
func (cluster *Cluster) GetOpenSVCSeviceStatus() (int, error) {

	svc := cluster.OpenSVCConnect()
	srvStatus, err := svc.GetServiceStatus(cluster.GetName())
	if err != nil {
		return 0, err
	}
	return srvStatus, nil
}

func (server *ServerMonitor) GetSnapshot(collector opensvc.Collector) string {
	cluster := server.ClusterGroup
	if !server.IsPrefered() || !cluster.Conf.ProvDiskSnapshot {
		return ""
	}
	conf := ""
	if cluster.Conf.ProvDiskPool == "zpool" {
		conf = `
[sync#2]
type = zfssnap
dataset = {disk#1001.name}
recursive = true
name = daily
schedule = 00:01-02:00@120
keep =  ` + strconv.Itoa(cluster.Conf.ProvDiskSnapshotKeep) + `
sync_max_delay = 1440

`
		conf = conf + `[task2]
 schedule = @1
 command = {env.base_dir}/init/snapback
 user = root

`
	}
	return conf
}

func (cluster *Cluster) GetPodNetTemplate(collector opensvc.Collector, pod string, i int) string {
	var net string

	net = net + `
[ip#01]
`
	if collector.ProvNetCNI {
		net = net + `type = cni
netns = container#01
network =  ` + cluster.Conf.ProvNetCNICluster + `
`
		return net

	} else if collector.ProvMicroSrv == "docker" {
		net = net + `type = docker

netns = container#01
`

	}
	net = net + `
ipdev = ` + collector.ProvNetIface + `
ipname = {env.ip_pod` + fmt.Sprintf("%02d", i+1) + `}
netmask = {env.netmask}
network = {env.network}
gateway = {env.gateway}
`

	return net
}

func (cluster *Cluster) GetPodDiskTemplate(collector opensvc.Collector, pod string, agent string) string {

	var disk string
	var fs string
	fs = ""
	disk = ""
	//cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator,config.LvlErr, "%s", collector.ProvFSMode)
	//cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator,config.LvlErr, "%s", collector.ProvFSPool)
	if collector.ProvFSMode == "loopback" {

		disk = disk + "\n"
		disk = disk + "[disk#01]\n"
		disk = disk + "type = loop\n"
		disk = disk + "file = " + collector.ProvFSPath + "/{namespace}-{svcname}.dsk\n"
		disk = disk + "size = {env.size}g\n"
		disk = disk + "standby = true\n"
		disk = disk + "\n"

		if collector.ProvFSPool == "lvm" {
			disk = disk + "\n"
			disk = disk + "[disk#1001]\n"
			disk = disk + "name = {namespace}-{svcname}\n"
			disk = disk + "type = lvm\n"
			disk = disk + "pvs = {disk#01.file}\n"
			disk = disk + "standby = true\n"
			disk = disk + "\n"

		}
		if collector.ProvFSPool == "zpool" {
			disk = disk + "\n"
			disk = disk + "[disk#1001]\n"
			disk = disk + "name = zp{namespace}-{svcname}\n"
			disk = disk + "type = zpool\n"
			disk = disk + "vdev  = {disk#01.file}\n"
			disk = disk + "standby = true\n"
			disk = disk + "\n"

		}
	}

	if collector.ProvFSType == "directory" {
		fs = fs + "\n"
		fs = fs + "[fs#01]\n"
		fs = fs + "type = directory\n"
		fs = fs + "path = {env.base_dir}\n"
		fs = fs + "pre_provision = docker network create {env.subnet_name} --subnet {env.subnet_cidr}\n"
		fs = fs + "\n"
		fs = fs + "\n"
	} else {
		podpool := pod
		if collector.ProvFSPool == "lvm" || collector.ProvFSPool == "zpool" {
			podpool = "10" + pod
		}
		fs = fs + "\n"
		fs = fs + "[fs#01]\n"
		fs = fs + "type = " + collector.ProvFSType + "\n"
		if collector.ProvFSPool == "lvm" {
			fs = fs + "dev = /dev/{namespace}-{svcname}\n"
			fs = fs + "vg = {namespace}-{svcname}\n"
			fs = fs + "size = 100%FREE\n"
		} else if collector.ProvFSPool == "zpool" {
			if collector.ProvFSMode == "loopback" || collector.ProvFSMode == "physical" {
				fs = fs + "dev = {disk#" + podpool + ".name}\n"
			} else if collector.ProvFSMode == "pool" {
				fs = fs + "dev =" + cluster.Conf.ProvDiskDevice + "/{namespace}-{svcname\n"
			}
			fs = fs + "size = {env.size}\n"
			fs = fs + "mkfs_opt = -o recordsize=16K -o primarycache=metadata -o atime=off -o compression=" + cluster.Conf.ProvDiskFSCompress + " -o mountpoint=legacy\n"
		} else { //no pool
			fs = fs + "dev = {disk#" + podpool + ".file}\n"
			fs = fs + "size = {env.size}\n"
		}
		fs = fs + "mnt = {env.base_dir}\n"
		fs = fs + "standby = true\n"
	} // not a directory
	//cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator,config.LvlErr, "%s", disk+fs)
	return disk + fs
}

func (cluster *Cluster) GetDockerDiskTemplate(collector opensvc.Collector) string {
	var conf string
	var disk string
	var fs string
	podpool := "00"
	if collector.ProvMicroSrv != "docker" {
		return string("")
	}
	if cluster.Conf.ProvDockerDaemonPrivate {
		conf = conf + "\ndocker_daemon_private = true\n"
	} else {
		conf = conf + "\ndocker_daemon_private = false\n"
	}
	conf = conf + "docker_data_dir = {env.base_dir}/docker\n"
	conf = conf + "docker_daemon_args = "
	if collector.ProvFSPool == "zpool" {
		conf = conf + " --storage-driver=zfs"
	} else {
		conf = conf + " --storage-driver=overlay"
	}
	if collector.ProvFSMode == "loopback" {
		disk = "\n"
		disk = disk + "[disk#00]\n"
		disk = disk + "type = loop\n"
		disk = disk + "file = " + collector.ProvFSPath + "/{namespace}-{svcname}_docker.dsk\n"
		disk = disk + "size = 2g\n"
		disk = disk + "\n"

		if collector.ProvFSPool == "zpool" {
			disk = disk + "\n"
			disk = disk + "[disk#0000]\n"
			disk = disk + "name = zp{namespace}-{svcname}_00\n"
			disk = disk + "type = zpool\n"
			disk = disk + "vdev  = {disk#00.file}\n"
			disk = disk + "standby = true\n"
			disk = disk + "\n"
		}
	}

	if collector.ProvFSPool == "lvm" || collector.ProvFSPool == "zpool" {
		podpool = "0000"
	}
	fs = "\n\n"
	fs = fs + "[fs#00]\n"
	fs = fs + "type = " + collector.ProvFSType + "\n"
	if collector.ProvFSMode == "loopback" {
		fs = fs + "dev = {disk#" + podpool + ".name}/docker\n"
	} else if collector.ProvFSMode == "pool" {
		fs = fs + "dev = " + cluster.Conf.ProvDiskDevice + "/{namespace}-{svcname}_docker\n"
	} else if collector.ProvFSPool == "none" {
		fs = fs + "dev = {disk" + podpool + ".file}\n"
	}
	if collector.ProvFSPool == "zpool" {
		fs = fs + "mkfs_opt = -o compression=" + cluster.Conf.ProvDiskFSCompress + " -o mountpoint=legacy\n"
	}
	fs = fs + "mnt = {env.base_dir}/docker\n"
	fs = fs + "size = 2g\n"
	fs = fs + "\n"

	return conf + disk + fs
}

func (cluster *Cluster) GetPodPackageTemplate(collector opensvc.Collector, pod string) string {
	var vm string

	if collector.ProvMicroSrv == "package" {
		vm = vm + `
[app#01]
script = {env.base_dir}/init/launcher
start = 50
stop = 50
check = 50
info = 50
`
	}
	return vm
}

func (cluster *Cluster) OpenSVCUnprovisionSecret() {
	svc := cluster.OpenSVCConnect()
	if cluster.Conf.ProvOpensvcUseCollectorAPI {
		return
	}
	// through the API of the agent's version: on om3 the v2 call left them (#1995)
	if err := cluster.openSVCBackendWith(svc).PurgeObjects(cluster.Name, "", cluster.Name+"/sec/env", cluster.Name+"/cfg/env"); err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can not unprovision the cluster's secret and config:  %s ", err)
	}
}

// templateLogBase64 matches a base64 payload embedded in a service template (the
// xtrabackup bundle script of prov_xtrabackup_bundle.go is one): 256 characters of the
// base64 alphabet in a row are never a word, a host or a path of the template. The
// cutoff deliberately leaves short payloads visible for diagnostics.
// It intentionally matches only single-line standard base64: MIME-wrapped and base64url
// payloads must be handled explicitly if added to templates.
var templateLogBase64 = regexp.MustCompile(`[A-Za-z0-9+/]{256,}={0,2}`)

func (cluster *Cluster) ReloadOpenSVCDaemonNodeStats() error {
	if cluster.GetOrchestrator() == config.ConstOrchestratorOpenSVC {
		svc := cluster.OpenSVCConnect()
		stats, err := svc.GetDaemonNodeStats()
		if err != nil {
			return err
		}

		cluster.OpenSVCStats.Swap(stats)
	}
	return nil
}
