// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package opensvc

import (
	"strconv"
	"strings"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/plugins/orchestrators"
)

// ProxySections is a proxy's service definition (the sections both the v2 and the v3 definitions
// carry), translated from its description. The disk, network and docker sections follow the
// database services' settings s, the proxy's own ones p.
func ProxySections(s Settings, p ProxySettings, d orchestrators.ServiceDescription) Sections {
	px := d.Proxy
	svcsection := Sections{}
	svcsection["DEFAULT"] = proxyDefaultSection(s, p, d)
	svcsection["ip#01"] = NetSection(s)
	if p.DiskType != "volume" {
		svcsection["disk#0000"] = DiskZpoolDockerPrivateSection(s)
		svcsection["disk#00"] = DiskLoopbackDockerPrivateSection(s)
		svcsection["disk#01"] = DiskLoopbackPodSection(s)
		svcsection["disk#0001"] = DiskLoopbackSnapshotPodSection(s)
		svcsection["fs#00"] = FSDockerPrivateSection(s)
		svcsection["fs#01"] = FSPodSection(s)
	} else {
		if s.DockerDaemonPrivate {
			svcsection["volume#00"] = VolumeDockerSection(s)
		}
		svcsection["volume#01"] = map[string]string{"name": "{name}", "pool": d.Volume.Pool, "size": "{env.size}"}
	}
	svcsection["container#01"] = NamespaceContainerSection(s, d.StartTimeout)
	svcsection["container#02"] = InitContainerSection(s, px.Port, px.ConfigDRURL)
	// APU (Compute) sensor sidecar: proxies are stateless and consume Compute, so they report
	// their cgroup usage to the ResourceManager like the DB jobs container does.
	if px.Sensor {
		svcsection["container#sensor"] = SensorContainerSection(s, "proxy", d.Name, d.Namespace, d.StartTimeout)
	}
	svcsection["volume#02"] = ShardProxyVolumeSecret()
	AddProxyKindSections(s, p, svcsection, d)
	// Every proxy family's container#prx: the start timeout, the orchestrator default being 5s
	// (#1924). Here, on the section map, so the v2 and v3 templates both carry it.
	if c, ok := svcsection["container#prx"]; ok {
		c["start_timeout"] = d.StartTimeout
		c["pull_timeout"] = d.StartTimeout // the image pull after a purge, same budget
	}
	svcsection["env"] = proxyEnvSection(p, d)
	return svcsection
}

// ProxyTemplateV2 is a proxy's v2 definition (JSON).
func ProxyTemplateV2(s Settings, p ProxySettings, d orchestrators.ServiceDescription) ([]byte, error) {
	return JSONBytes(ProxySections(s, p, d))
}

// ProxyTemplateV3 is a proxy's v3 definition: the cluster's only proxy placed for failover
// (#2289), its volume moving with it on a failover pool (pools, poolsErr: the pool list and its
// lookup error).
func ProxyTemplateV3(s Settings, p ProxySettings, d orchestrators.ServiceDescription, pools []PoolInfo, poolsErr error, log func(level, format string, args ...interface{})) ([]byte, error) {
	svcsection := ProxySections(s, p, d)
	if d.Proxy.SingleFailover {
		ApplyProxyFailoverPlacement(svcsection, d, pools, poolsErr, log)
	}
	return IniBytes(svcsection)
}

// PoolInfo is an OpenSVC pool as the placement reads it.
type PoolInfo struct {
	Name         string
	Shared       bool
	Capabilities []string
}

// IsFailoverPool: a pool whose volumes move with an instance (drbd), by its capabilities, else by
// its name.
func IsFailoverPool(poolSet map[string]PoolInfo, name string) bool {
	if p, ok := poolSet[name]; ok {
		for _, c := range p.Capabilities {
			if strings.EqualFold(c, "drbd") {
				return true
			}
		}
	}
	return strings.Contains(strings.ToLower(name), "drbd")
}

// ShardProxyVolumeSecret is the shm secret volume of a proxy service: the sharding proxy's root
// password, read as a file.
func ShardProxyVolumeSecret() map[string]string {
	return map[string]string{
		"name":    "{name}-sec",
		"type":    "shm",
		"size":    "1m",
		"secrets": "env/SHARDPROXY_ROOT_PASSWORD:/",
		"user":    "99",
		"perm":    "600",
		"dirperm": "700",
	}
}

// ApplyProxyFailoverPlacement places a rendered single-proxy service for failover. Fewer than two
// nodes, or a pool list repman could not read, keeps the proxy pinned to its agent as before.
func ApplyProxyFailoverPlacement(svcsection Sections, d orchestrators.ServiceDescription, pools []PoolInfo, poolsErr error, log func(level, format string, args ...interface{})) {
	nodes := d.Placement.Nodes
	if len(nodes) < 2 {
		log(config.LvlInfo, "Proxy service %s stays pinned on %s: a single proxy needs a second agent to fail over", d.Name, d.Placement.Agent)
		return
	}
	movingVolume := false
	if vol, ok := svcsection["volume#01"]; ok {
		if poolsErr != nil {
			log(config.LvlWarn, "Proxy service %s stays pinned on %s: OpenSVC pools unknown (%s)", d.Name, d.Placement.Agent, poolsErr)
			return
		}
		poolSet := make(map[string]PoolInfo, len(pools))
		for _, p := range pools {
			poolSet[p.Name] = p
		}
		movingVolume = IsFailoverPool(poolSet, vol["pool"])
	}
	delete(svcsection["DEFAULT"], "flex_primary")
	PlaceServiceForFailover(svcsection, nodes, movingVolume)
	log(config.LvlInfo, "Proxy service %s placed for failover on %s (volume moving with it: %t)", d.Name, svcsection["DEFAULT"]["nodes"], movingVolume)
}

func proxyDefaultSection(s Settings, p ProxySettings, d orchestrators.ServiceDescription) map[string]string {
	return ProxyDefaultSection(s, p, d.Placement.Agent, d.Proxy.LegacyFailover)
}

// ProxyDefaultSection is the DEFAULT section of a proxy pinned to agent, or placed on agent and
// legacyFailover (the zpool placement on prov-proxy-agents-failover).
func ProxyDefaultSection(s Settings, p ProxySettings, agent string, legacyFailover string) map[string]string {
	svcdefault := make(map[string]string)
	svcdefault["nodes"] = agent
	if legacyFailover != "" {
		svcdefault["nodes"] = agent + " " + legacyFailover
		svcdefault["cluster_type"] = "failover"
		svcdefault["rollback"] = "true"
		svcdefault["orchestrate"] = "start"
	} else {
		svcdefault["flex_primary"] = agent
		svcdefault["rollback"] = "false"
		svcdefault["orchestrate"] = "ha"
	}
	svcdefault["app"] = s.CodeApp
	svcdefault["priority"] = PriorityProxy
	if p.ProvType == "docker" {
		if s.DockerDaemonPrivate {
			svcdefault["docker_daemon_private"] = "true"
			if p.DiskType != "volume" {
				svcdefault["docker_data_dir"] = "{env.base_dir}/docker"
			} else {
				svcdefault["docker_data_dir"] = "{name}-docker/docker"
			}
			if p.DiskPool == "zpool" {
				svcdefault["docker_daemon_args"] = " --storage-driver=zfs"
			} else {
				svcdefault["docker_daemon_args"] = " --storage-driver=overlay"
			}
		} else {
			svcdefault["docker_daemon_private"] = "false"
		}
	}
	return svcdefault
}

func proxyEnvSection(p ProxySettings, d orchestrators.ServiceDescription) map[string]string {
	px := d.Proxy
	ips := strings.Split(p.Gateway, ".")
	masks := strings.Split(p.Netmask, ".")
	for i, mask := range masks {
		if mask == "0" {
			ips[i] = "0"
		}
	}
	network := strings.Join(ips, ".")
	svcenv := make(map[string]string)
	svcenv["nodes"] = d.Placement.Agent
	svcenv["base_dir"] = "/srv/{namespace}-{svcname}"
	svcenv["size"] = strconv.Itoa(d.Volume.SizeGB) + "g"
	svcenv["ip_pod01"] = d.Host
	svcenv["port_pod01"] = px.Port
	svcenv["network"] = network
	svcenv["gateway"] = p.Gateway
	svcenv["netmask"] = p.Netmask
	svcenv["sphinx_img"] = p.SphinxImg
	svcenv["sphinx_mem"] = p.SphinxMem
	svcenv["sphinx_max_children"] = p.SphinxMaxChildren
	svcenv["haproxy_img"] = p.HaproxyImg
	svcenv["proxysql_img"] = p.ProxysqlImg
	svcenv["maxscale_img"] = p.MaxscaleImg
	svcenv["shardproxy_img"] = p.ShardproxyImg
	svcenv["maxscale_maxinfo_port"] = strconv.Itoa(p.MaxinfoPort)
	svcenv["vip_addr"] = p.VIPAddr
	svcenv["vip_port"] = p.VIPPort
	svcenv["vip_netmask"] = p.VIPNetmask
	svcenv["port_rw"] = strconv.Itoa(px.WritePort)
	svcenv["port_rw_split"] = strconv.Itoa(px.ReadWritePort)
	svcenv["port_r_lb"] = strconv.Itoa(px.ReadPort)
	svcenv["port_http"] = "80"
	svcenv["backend_ips"] = px.Backends
	svcenv["port_binlog"] = strconv.Itoa(p.BinlogPort)
	svcenv["port_telnet"] = px.Port
	svcenv["port_admin"] = px.Port
	svcenv["user_admin"] = px.User
	svcenv["mrm_api_addr"] = p.APIAddr
	svcenv["mrm_cluster_name"] = p.ClusterName
	// APU compute sensor identity (kind=proxy). NON-secret only: the derived `system` API key
	// goes via the OpenSVC secret channel (secrets_environment).
	svcenv["sensor_kind"] = "proxy"
	svcenv["sensor_name"] = d.Name
	return svcenv
}

// AddProxyKindSections adds what the proxy describes of itself: its container, the engines
// bundle it needs, its scheduled task. The rendering is the same for every proxy.
func AddProxyKindSections(s Settings, p ProxySettings, svcsection Sections, d orchestrators.ServiceDescription) {
	px := d.Proxy
	if px.Container != nil {
		svcsection["container#prx"] = ProxyContainerSection(s, p, *px.Container)
	}
	if px.EnginesImage != "" {
		if section := EnginesBundleContainerSection(s, px.Engines, px.EnginesCommand, "{env."+px.EnginesImage+"}", d.Delivery.ForcePull); len(section) > 0 {
			svcsection["container#04"] = section
			if vol := svcsection["volume#01"]; vol != nil {
				vol["directories"] = strings.TrimSpace(vol["directories"] + " " + orchestrators.EnginesBundleVolumeDir)
			}
		}
		AddEnginesBundleToDBContainer(svcsection["container#prx"], px.Engines)
	}
	if px.Task != nil {
		svcsection["task#01"] = ProxyTaskSection(*px.Task)
	}
}

// ProxyContainerSection renders a proxy's container as its container#prx: nothing when the
// proxies are not containers (prov-proxy-type other than docker, podman, oci).
func ProxyContainerSection(s Settings, p ProxySettings, c orchestrators.ProxyContainer) map[string]string {
	svccontainer := make(map[string]string)
	if p.ProvType != "docker" && p.ProvType != "podman" && p.ProvType != "oci" {
		return svccontainer
	}
	svccontainer["tags"] = ""
	svccontainer["netns"] = "container#01"
	image := "{env." + c.Image + "}"
	if c.ImageLeadingSpace {
		image = " " + image
	}
	svccontainer["image"] = image
	if !c.KeepStopped {
		svccontainer["rm"] = "true"
	}
	svccontainer["type"] = s.ProvType
	if p.DiskType != "volume" {
		var args []string
		for _, b := range c.PodBinds {
			args = append(args, "-v "+proxyBind(b, false))
		}
		runArgs := c.PodRunArgsPrefix + strings.Join(args, " ")
		if c.PodRunArgsOwn {
			runArgs += "\n"
		} else {
			runArgs += " " + p.DockerRunArgs
		}
		svccontainer["run_args"] = runArgs
	} else {
		var mounts []string
		for _, b := range c.VolumeBinds {
			mounts = append(mounts, proxyBind(b, true))
		}
		svccontainer["volume_mounts"] = strings.Join(mounts, " ")
		svccontainer["run_args"] = c.VolumeRunArgs + p.DockerRunArgs
		if c.VolumeSecretsEnvironment != "" {
			svccontainer["secrets_environment"] = c.VolumeSecretsEnvironment
		}
		if c.VolumeEnvironment != "" {
			svccontainer["environment"] = c.VolumeEnvironment
		}
	}
	if c.Entrypoint != "" {
		svccontainer["entrypoint"] = c.Entrypoint
		svccontainer["command"] = c.Command
	}
	if c.RunCommand != "" {
		svccontainer["run_command"] = c.RunCommand
	}
	return svccontainer
}

// proxyBind renders one mount: the service's files are {name}/ on its data volume,
// {env.base_dir}/pod01/ in its pod directory.
func proxyBind(b orchestrators.ProxyBind, volume bool) string {
	var src string
	switch b.Root {
	case orchestrators.BindHost:
		src = b.Path
	case orchestrators.BindService:
		if volume {
			src = "{name}/" + b.Path
		} else {
			src = "{env.base_dir}/pod01/" + b.Path
		}
	case orchestrators.BindPod:
		src = "{env.base_dir}/pod01/" + b.Path
	case orchestrators.BindName:
		src = "{name}/" + b.Path
	}
	return src + ":" + b.Target + ":" + b.Mode
}

// ProxyTaskSection renders a proxy's scheduled task as its task#01, once its filesystem runs.
func ProxyTaskSection(t orchestrators.ProxyTask) map[string]string {
	return map[string]string{
		"schedule":     t.Schedule,
		"command":      "{env.base_dir}/{namespace}-{svcname}/pod01/" + t.Path,
		"user":         t.User,
		"run_requires": "fs#01(up,stdby up)",
	}
}

// SensorContainerSection is the APU (Compute) sensor sidecar of a proxy or app service: a
// long-running busybox sharing the service's netns, with only its own cgroup slice bound
// read-only. It runs init/app_job, staged by the init container.
func SensorContainerSection(s Settings, kind, name, namespace, startTimeout string) map[string]string {
	svccontainer := make(map[string]string)
	if !s.isContainer() {
		return svccontainer
	}
	svccontainer["type"] = "docker"
	svccontainer["image"] = "busybox"
	svccontainer["start_timeout"] = startTimeout
	svccontainer["pull_timeout"] = startTimeout
	svccontainer["netns"] = "container#01"
	svccontainer["detach"] = "true"
	svccontainer["rm"] = "true"
	svccontainer["entrypoint"] = "/bin/sh"
	if s.DiskType != "volume" {
		svccontainer["volume_mounts"] = "/etc/localtime:/etc/localtime:ro {env.base_dir}:/bootstrap"
	} else {
		svccontainer["volume_mounts"] = "/etc/localtime:/etc/localtime:ro {name}:/bootstrap"
	}
	svccontainer["volume_mounts"] += " " + ServiceCgroupMount(namespace, name)
	svccontainer["secrets_environment"] = "env/SENSOR_API_KEY"
	svccontainer["configs_environment"] = "env/REPLICATION_MANAGER_URL"
	svccontainer["environment"] = "MRM_CLUSTER={namespace} SENSOR_KIND=" + kind + " SENSOR_NAME=" + name + " SENSOR_INTERVAL=60"
	svccontainer["command"] = "-c 'while [ ! -f /bootstrap/init/app_job ]; do sleep 2; done; exec sh /bootstrap/init/app_job'"
	return svccontainer
}
