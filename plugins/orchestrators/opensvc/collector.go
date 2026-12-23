// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package opensvc

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/signal18/replication-manager/opensvc"
)

// The templates of the collector API (opensvc-use-collector-api): a service template as text,
// built from the connection's provisioning values (the collector's Prov* fields) and the
// cluster's settings. A proxy's own template (plugins/proxies/<kind>/template.go) is made of the
// same parts, which the cluster hands it.

// CollectorSnapshotTemplate is the zfs snapshot and snapback task of a preferred database server
// with prov-disk-snapshot (snapshot), on a zpool (diskPool), keeping keep snapshots.
func CollectorSnapshotTemplate(snapshot bool, diskPool string, keep int) string {
	if !snapshot {
		return ""
	}
	conf := ""
	if diskPool == "zpool" {
		conf = `
[sync#2]
type = zfssnap
dataset = {disk#1001.name}
recursive = true
name = daily
schedule = 00:01-02:00@120
keep =  ` + strconv.Itoa(keep) + `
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

// CollectorPodNetTemplate is the ip resource of pod i.
func CollectorPodNetTemplate(s Settings, collector opensvc.Collector, i int) string {
	var net string

	net = net + `
[ip#01]
`
	if collector.ProvNetCNI {
		net = net + `type = cni
netns = container#01
network =  ` + s.NetCNICluster + `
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

// CollectorPodDiskTemplate is the disk and fs resources of pod.
func CollectorPodDiskTemplate(s Settings, collector opensvc.Collector, pod string) string {
	var disk string
	var fs string
	fs = ""
	disk = ""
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
				fs = fs + "dev =" + s.DiskDevice + "/{namespace}-{svcname\n"
			}
			fs = fs + "size = {env.size}\n"
			fs = fs + "mkfs_opt = -o recordsize=16K -o primarycache=metadata -o atime=off -o compression=" + s.DiskFSCompress + " -o mountpoint=legacy\n"
		} else { //no pool
			fs = fs + "dev = {disk#" + podpool + ".file}\n"
			fs = fs + "size = {env.size}\n"
		}
		fs = fs + "mnt = {env.base_dir}\n"
		fs = fs + "standby = true\n"
	} // not a directory
	return disk + fs
}

// CollectorDockerDiskTemplate is the private docker daemon of a docker service and its disk.
func CollectorDockerDiskTemplate(s Settings, collector opensvc.Collector) string {
	var conf string
	var disk string
	var fs string
	podpool := "00"
	if collector.ProvMicroSrv != "docker" {
		return string("")
	}
	if s.DockerDaemonPrivate {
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
		fs = fs + "dev = " + s.DiskDevice + "/{namespace}-{svcname}_docker\n"
	} else if collector.ProvFSPool == "none" {
		fs = fs + "dev = {disk" + podpool + ".file}\n"
	}
	if collector.ProvFSPool == "zpool" {
		fs = fs + "mkfs_opt = -o compression=" + s.DiskFSCompress + " -o mountpoint=legacy\n"
	}
	fs = fs + "mnt = {env.base_dir}/docker\n"
	fs = fs + "size = 2g\n"
	fs = fs + "\n"

	return conf + disk + fs
}

// CollectorPodPackageTemplate is the launcher of a package service.
func CollectorPodPackageTemplate(collector opensvc.Collector) string {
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

// CollectorInitContainerTemplate is the init container of a docker database service, which
// fetches the server's configuration from the monitor.
func CollectorInitContainerTemplate(collector opensvc.Collector) string {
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

// CollectorPodDockerDBTemplate is the pause and database containers of pod; galeraBootstrap: the
// node bootstraps its Galera cluster (run_command, bootstrapCommand).
func CollectorPodDockerDBTemplate(collector opensvc.Collector, pod string, galeraBootstrap bool, bootstrapCommand string) string {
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
		if galeraBootstrap {
			//Proceed with galera specific
			vm = vm + "run_command = " + bootstrapCommand + "\n"
		}
	}
	return vm
}

// CollectorDB are the values of a database server's collector-API template.
type CollectorDB struct {
	// ZFSFlashback: a preferred server with autorejoin-zfs-flashback on a zpool (a failover
	// service that rolls back).
	ZFSFlashback bool
	// Snapshot, SnapshotPool, SnapshotKeep: CollectorSnapshotTemplate.
	Snapshot     bool
	SnapshotPool string
	SnapshotKeep int
	// GaleraBootstrap and BootstrapCommand: CollectorPodDockerDBTemplate.
	GaleraBootstrap  bool
	BootstrapCommand string
	// the env section
	DiskSize    string
	DBPassword  string
	DBUser      string
	GComm       string
	APIAddr     string
	ClusterName string
	SSLCaUUID   string
	SSLCertUUID string
	SSLKeyUUID  string
	ServerID    string
}

// CollectorDBTemplate is a database server's collector-API template: its pods on servers/ports,
// placed on agent.
func CollectorDBTemplate(s Settings, collector opensvc.Collector, d CollectorDB, servers []string, ports []string, agent string) string {
	ipPods := ""
	portPods := ""

	conf := ""
	//if zfs snap
	if collector.ProvFSPool == "zpool" && d.ZFSFlashback {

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
	conf += "app = " + s.CodeApp
	conf = conf + CollectorDockerDiskTemplate(s, collector)
	//main loop over db instances
	for i, host := range servers {
		pod := fmt.Sprintf("%02d", i+1)
		conf = conf + CollectorPodDiskTemplate(s, collector, pod)
		conf = conf + CollectorInitContainerTemplate(collector)
		conf = conf + CollectorSnapshotTemplate(d.Snapshot, d.SnapshotPool, d.SnapshotKeep)
		conf = conf + CollectorPodNetTemplate(s, collector, i)
		conf = conf + CollectorPodDockerDBTemplate(collector, pod, d.GaleraBootstrap, d.BootstrapCommand)
		conf = conf + CollectorPodPackageTemplate(collector)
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
size = ` + d.DiskSize + `
docker_imgage = ` + collector.ProvDockerImg + `
` + ipPods + `
` + portPods + `
mysql_root_password = ` + d.DBPassword + `
mysql_root_user = ` + d.DBUser + `
network = ` + network + `
gateway =  ` + collector.ProvNetGateway + `
netmask =  ` + collector.ProvNetMask + `
base_dir = /srv/{namespace}-{svcname}
max_iops = ` + collector.ProvIops + `
max_mem = ` + collector.ProvMem + `
max_cores = ` + collector.ProvCores + `
micro_srv = ` + collector.ProvMicroSrv + `
gcomm	 = ` + d.GComm + `
mrm_api_addr = ` + d.APIAddr + `
mrm_cluster_name = ` + d.ClusterName + `
safe_ssl_ca_uuid = ` + d.SSLCaUUID + `
safe_ssl_cert_uuid = ` + d.SSLCertUUID + `
safe_ssl_key_uuid = ` + d.SSLKeyUUID + `
server_id = ` + d.ServerID + `

`
	return conf
}

// CollectorProxyEnv are the values of a proxy's env section in its collector-API template.
type CollectorProxyEnv struct {
	Host              string
	Port              string
	SphinxImg         string
	SphinxMem         string
	SphinxMaxChildren string
	MaxinfoPort       int
	VIPAddr           string
	VIPPort           string
	VIPNetmask        string
	WritePort         int
	ReadWritePort     int
	ReadPort          int
	BinlogPort        int
	User              string
	Password          string
	APIAddr           string
	ClusterName       string
}

// CollectorProxyEnvTemplate is the env section of a proxy's collector-API template, its backends
// servers, placed on agent.
func CollectorProxyEnvTemplate(collector opensvc.Collector, p CollectorProxyEnv, servers string, agent string) string {
	i := 0
	ipPods := ""
	ipPods = ipPods + `ip_pod` + fmt.Sprintf("%02d", i+1) + ` = ` + p.Host + `
	`
	portPods := `port_pod` + fmt.Sprintf("%02d", i+1) + ` = ` + p.Port + `
`
	conf := `
[env]
nodes = ` + agent + `
size = ` + collector.ProvProxDisk + `
` + ipPods + `
` + portPods + `
sphinx_img = ` + p.SphinxImg + `
sphinx_mem = ` + p.SphinxMem + `
sphinx_max_children = ` + p.SphinxMaxChildren + `
haproxy_img = ` + collector.ProvProxDockerHaproxyImg + `
proxysql_img = ` + collector.ProvProxDockerProxysqlImg + `
maxscale_img = ` + collector.ProvProxDockerMaxscaleImg + `
maxscale_maxinfo_port =` + strconv.Itoa(p.MaxinfoPort) + `
vip_addr = ` + p.VIPAddr + `
vip_port  = ` + p.VIPPort + `
vip_netmask =  ` + p.VIPNetmask + `
port_rw = ` + strconv.Itoa(p.WritePort) + `
port_rw_split =  ` + strconv.Itoa(p.ReadWritePort) + `
port_r_lb =  ` + strconv.Itoa(p.ReadPort) + `
port_http = 80
base_dir = /srv/{namespace}-{svcname}
backend_ips = ` + servers + `
port_binlog = ` + strconv.Itoa(p.BinlogPort) + `
port_telnet = ` + p.Port + `
port_admin = ` + p.Port + `
user_admin = ` + p.User + `
password_admin = ` + p.Password + `
mrm_api_addr = ` + p.APIAddr + `
mrm_cluster_name = ` + p.ClusterName + `
`

	return conf
}
