// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package opensvc

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/plugins/orchestrators"
)

// The OpenSVC priorities of the services: the databases start before the proxies.
const (
	PriorityDatabase = "10"
	PriorityProxy    = "20"
)

// BootstrapInitCommand fetches the bootstrap script from the main URL, then from the DR one, and
// runs it: the command of the init container of every database and proxy service.
const BootstrapInitCommand = `-c 'tried=; for u in $REPLICATION_MANAGER_URL $REPLICATION_MANAGER_URL_DR; do case " $tried " in *" $u "*) continue;; esac; tried="$tried $u"; rm -f /tmp/bootstrap; wget --no-check-certificate -q -T 10 -O /tmp/bootstrap $u/static/configurator/opensvc/bootstrap && REPLICATION_MANAGER_URL=$u exec sh /tmp/bootstrap; echo "bootstrap: $u did not answer" >&2; done; exit 1'`

// DatabaseSections is a database server's service definition (the sections both the v2 and the
// v3 definitions carry), translated from its description.
func DatabaseSections(s Settings, d orchestrators.ServiceDescription) Sections {
	db := d.Database
	svcsection := Sections{}
	svcsection["DEFAULT"] = DatabaseDefaultSection(s, d)
	svcsection["ip#01"] = NetSection(s)
	if s.DiskType != "volume" {
		if s.DiskType != "pool" {
			svcsection["disk#0000"] = DiskZpoolDockerPrivateSection(s)
			svcsection["disk#00"] = DiskLoopbackDockerPrivateSection(s)
			svcsection["disk#01"] = DiskLoopbackPodSection(s)
			svcsection["disk#0001"] = DiskLoopbackSnapshotPodSection(s)
		}
		if s.DockerDaemonPrivate {
			svcsection["fs#00"] = FSDockerPrivateSection(s)
		}
		svcsection["fs#01"] = FSPodSection(s)
		svcsection["fs#03"] = FSTmpSection()
		if db.Snapshot {
			// empty on a server that is not a preferred master, as before
			svcsection["sync#01"] = zfsSnapshotSection(s, db)
			svcsection["task#02"] = taskZFSSnapshotSection(db)
		}
	} else {
		if s.DockerDaemonPrivate {
			svcsection["volume#00"] = VolumeDockerSection(s)
		}
		svcsection["volume#01"] = DatabaseVolumeDataSection(d)
	}
	svcsection["container#01"] = NamespaceContainerSection(s, d.StartTimeout)
	svcsection["container#02"] = DatabaseInitContainerSection(s, d)
	// only a complete section: an empty one would leave a resource without a type in the service
	if section := XtrabackupBundleContainerSection(s, d); len(section) > 0 {
		svcsection["container#03"] = section
	}
	if section := EnginesBundleContainerSection(s, db.Engines, db.EnginesCommand, "{env.docker_image}", d.Delivery.ForcePull); len(section) > 0 {
		svcsection["container#04"] = section
	}
	svcsection["container#db"] = DatabaseContainerSection(s, d)
	AddEnginesBundleToDBContainer(svcsection["container#db"], db.Engines)
	svcsection["volume#02"] = JobsVolumeSecret(db)
	if db.Columnstore {
		svcsection["volume#03"] = ColumnstoreShmSection(d)
	}
	svcsection["container#jobs"] = JobsContainerSection(s, d)
	AddEnginesBundleToJobsContainer(svcsection["container#jobs"], db.Engines)
	svcsection["env"] = databaseEnvSection(d)
	return svcsection
}

// DatabaseTemplateV2 is a database server's v2 definition (JSON).
func DatabaseTemplateV2(s Settings, d orchestrators.ServiceDescription) ([]byte, error) {
	return JSONBytes(DatabaseSections(s, d))
}

// DatabaseTemplateV3 is a database server's v3 definition: placed for failover when its
// description says so (#2004), and its cap on the om3 pg slice when the container carries none.
func DatabaseTemplateV3(s Settings, d orchestrators.ServiceDescription, log func(level, format string, args ...interface{})) ([]byte, error) {
	svcsection := DatabaseSections(s, d)
	if d.Placement.Failover {
		if err := ApplyDatabaseFailoverPlacement(svcsection, d, log); err != nil {
			return nil, err
		}
	}
	if !d.Resources.OnContainer {
		// The container cap lives on the om3 PG SLICE, not the docker scope (see WARN0214): same
		// memory ceiling the docker run-args carried (tier + 1 DBU headroom) plus the cpu quota,
		// so a live pg update can move BOTH axes. om3 syntax only (v3 template).
		svcsection["DEFAULT"]["pg_mem_limit"] = strconv.FormatInt(int64(d.Resources.MemoryMB)*1024*1024, 10)
		if q := CPUQuotaKeyword(d.Resources.CPUQuotaCores); q != "" {
			svcsection["DEFAULT"]["pg_cpu_quota"] = q
		}
	}
	return IniBytes(svcsection)
}

// ApplyDatabaseFailoverPlacement turns a rendered database service into a failover one: placed
// on its nodes, the data volume on the failover pool, the volume and the containers shared.
// Fewer than two nodes is refused: a failover server on one node only does not fail over.
func ApplyDatabaseFailoverPlacement(svcsection Sections, d orchestrators.ServiceDescription, log func(level, format string, args ...interface{})) error {
	nodes := d.Placement.Nodes
	if len(nodes) < 2 {
		return fmt.Errorf("failover database service %s needs at least two agents (prov-db-agents), found %q", d.URL, strings.Join(nodes, ","))
	}
	if vol, ok := svcsection["volume#01"]; ok {
		vol["pool"] = d.Placement.FailoverPool
	}
	PlaceServiceForFailover(svcsection, nodes, true)
	log(config.LvlInfo, "Database service %s placed for failover on %s, data on pool %s", d.URL, svcsection["DEFAULT"]["nodes"], d.Placement.FailoverPool)
	return nil
}

// PlaceServiceForFailover places a rendered service on nodes, one instance at a time: OpenSVC
// starts it on the next node when its node is lost (orchestrate ha). A volume that moves with the
// instance (movingVolume: a failover pool such as DRBD) is shared, and so are the containers
// using it. container#01 is the pause holding the network namespace: not shared, the standby
// provisions ip#01 (not shared) into it.
func PlaceServiceForFailover(svcsection Sections, nodes []string, movingVolume bool) {
	def := svcsection["DEFAULT"]
	def["nodes"] = strings.Join(nodes, " ")
	delete(def, "cluster_type")
	def["rollback"] = "false"
	def["orchestrate"] = "ha"
	if env, ok := svcsection["env"]; ok {
		env["nodes"] = def["nodes"] // informational, the placement is DEFAULT.nodes
	}
	if !movingVolume {
		return
	}
	if vol, ok := svcsection["volume#01"]; ok {
		vol["shared"] = "true"
	}
	for name, section := range svcsection {
		if strings.HasPrefix(name, "container#") && name != "container#01" {
			section["shared"] = "true"
		}
	}
}

func DatabaseDefaultSection(s Settings, d orchestrators.ServiceDescription) map[string]string {
	svcdefault := make(map[string]string)
	svcdefault["nodes"] = d.Placement.Agent
	if d.Database.ZFSFlashback {
		svcdefault["cluster_type"] = "failover"
		svcdefault["rollback"] = "true"
		svcdefault["orchestrate"] = "start"
	} else {
		svcdefault["rollback"] = "false"
		svcdefault["orchestrate"] = "ha"
	}
	svcdefault["app"] = s.CodeApp
	svcdefault["priority"] = PriorityDatabase
	if s.ProvType == "docker" {
		if s.DockerDaemonPrivate {
			svcdefault["docker_daemon_private"] = "true"
			if s.DiskType != "volume" {
				svcdefault["docker_data_dir"] = "{env.base_dir}/docker"
			} else {
				svcdefault["docker_data_dir"] = "{name}-docker/docker"
			}
			if s.DiskPool == "zpool" {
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

// DatabaseContainerEnvironment is the container#db environment line.
func DatabaseContainerEnvironment(db *orchestrators.DatabaseService) string {
	env := "MYSQL_INITDB_SKIP_TZINFO=yes"
	if db.AutoUpgrade {
		env += " MARIADB_AUTO_UPGRADE=1"
	}
	if db.AllocatorPreload != "" {
		env += " LD_PRELOAD=" + db.AllocatorPreload + " MALLOC_ARENA_MAX=" + db.AllocatorArenaMax
	}
	// a new ColumnStore server joins the primary's cluster at its first start (#2021)
	if db.ColumnstorePrimary != "" {
		env += " COLUMNSTORE_PRIMARY=" + db.ColumnstorePrimary
	}
	// the declared HTTP proxy of an IPv6-only infrastructure (prov-db-http-proxy)
	env += db.HTTPProxyEnvironment
	return env
}

// DockerRunArgsHaveUser reports whether docker run arguments already set the container user
// (--user, --user=, -u).
func DockerRunArgsHaveUser(args string) bool {
	for _, f := range strings.Fields(args) {
		if f == "--user" || strings.HasPrefix(f, "--user=") || (strings.HasPrefix(f, "-u") && !strings.HasPrefix(f, "--")) {
			return true
		}
	}
	return false
}

func DatabaseContainerSection(s Settings, d orchestrators.ServiceDescription) map[string]string {
	db := d.Database
	svccontainer := make(map[string]string)
	if !s.isContainer() {
		return svccontainer
	}
	svccontainer["tags"] = ""
	svccontainer["netns"] = "container#01"
	svccontainer["rm"] = "true"
	svccontainer["image"] = "{env.docker_image}"
	svccontainer["type"] = s.ProvType
	svccontainer["pull_timeout"] = d.StartTimeout  // the image pull after a purge, same budget
	svccontainer["start_timeout"] = d.StartTimeout // the orchestrator default is 5s (#1924)
	svccontainer["secrets_environment"] = "env/MYSQL_ROOT_PASSWORD"
	if s.DBTmpfsSize != "0" {
		svccontainer["run_args"] = fmt.Sprintf("--tmpfs=/tmp:size=%sm %s", s.DBTmpfsSize, s.DBDockerRunArgs)
	} else {
		svccontainer["run_args"] = s.DBDockerRunArgs
	}
	if db.RunAsSet {
		// An operator --user in prov-db-docker-run-args keeps winning (docker takes the last
		// --user, so appending ours would silently override it).
		if !DockerRunArgsHaveUser(svccontainer["run_args"]) {
			svccontainer["run_args"] += fmt.Sprintf(" --user %d:%d", db.RunAsUID, db.RunAsGID)
		}
	} else if db.MySQLImage {
		svccontainer["run_args"] = svccontainer["run_args"] + " --user mysql"
	}
	if d.Resources.OnContainer {
		// Container memory CAP = DBU tier + 1 overcommit DBU, deliberately ABOVE prov-db-memory
		// (which sizes my.cnf) so mariadbd has headroom and is not OOM-killed.
		memStr := strconv.Itoa(d.Resources.MemoryMB) + "m"
		svccontainer["run_args"] = svccontainer["run_args"] + " --memory=" + memStr + " --memory-swap=" + memStr + " --cpus=" + d.Resources.DockerCPUs
	}
	svccontainer["#run_args"] = "--user mysql --cap-add SYS_PTRACE --ulimit nofile=262144:262144"
	svccontainer["#command"] = "gdb -ex r -ex thread apply all bt -frame-arguments all full --args mariadbd"
	svccontainer["##docker_image"] = "quay.io/mariadb-foundation/mariadb-debug:10.11-mdev-33798-knielsen-pkgtest"
	svccontainer["volume_mounts"] = `/etc/localtime:/etc/localtime:ro {name}/data:/var/lib/mysql:rw {name}/mysql-files:/var/lib/mysql-files:rw {name}/etc/mysql:/etc/mysql:rw {name}/init:/docker-entrypoint-initdb.d:rw {name}/run/mysqld:/run/mysqld:rw`
	if db.Columnstore {
		svccontainer["volume_mounts"] += " {name}/" + orchestrators.ColumnstoreVolumeDir + ":/var/lib/columnstore:rw {name}/" + orchestrators.ColumnstoreEtcVolumeDir + ":/etc/columnstore:rw {name}-shm/:/dev/shm:rw"
		// the image's stop runs the server's shutdown, then ColumnStore's processes and the BRM
		// save: the 10s default would kill it before the save
		svccontainer["stop_timeout"] = "5m"
	}
	svccontainer["environment"] = DatabaseContainerEnvironment(db)
	if d.Delivery.ForcePull {
		svccontainer["image_pull_policy"] = "always"
	}
	if db.GaleraNameWait != "" {
		svccontainer["blocking_pre_start"] = db.GaleraNameWait
	}
	// the option alone: the image entrypoint prepends its own server binary when the first
	// argument is an option (mariadbd on MariaDB 10.5+)
	if db.GaleraBootstrap {
		svccontainer["command"] = orchestrators.GaleraBootstrapCommand
	}
	return svccontainer
}

func JobsContainerSection(s Settings, d orchestrators.ServiceDescription) map[string]string {
	db := d.Database
	svccontainer := make(map[string]string)
	if !s.isContainer() {
		return svccontainer
	}
	svccontainer["tags"] = ""
	svccontainer["netns"] = "container#01"
	svccontainer["rm"] = "true"
	svccontainer["image"] = "{env.docker_image}"
	svccontainer["type"] = s.ProvType
	svccontainer["pull_timeout"] = d.StartTimeout  // the image pull after a purge, same budget
	svccontainer["start_timeout"] = d.StartTimeout // the orchestrator default is 5s (#1924)
	svccontainer["secrets_environment"] = "env/MYSQL_ROOT_PASSWORD"
	svccontainer["run_args"] = s.DBJobsDockerRunArgs
	if db.IdentityManaged {
		// The jobs container runs as root whatever the image's own USER is: it must read and
		// chown a datadir owned by prov-db-volume-uid. First, so a --user in
		// prov-db-jobs-docker-run-args still wins.
		svccontainer["run_args"] = strings.TrimSpace("--user 0:0 " + svccontainer["run_args"])
	}
	svccontainer["volume_mounts"] = `/etc/localtime:/etc/localtime:ro {name}/jobs:/var/lib/replication-manager-jobs:rw {name}/data:/var/lib/mysql:rw {name}/etc/mysql:/etc/mysql:rw {name}/init:/docker-entrypoint-initdb.d:rw {name}/run/mysqld:/run/mysqld:rw {name}-sec/:/credentials`
	if db.XtrabackupImage != "" {
		// read-only: only the helper init container writes the bundle
		svccontainer["volume_mounts"] += " {name}/xtrabackup:" + orchestrators.XtrabackupBundleMount + ":ro"
	}
	if db.Columnstore {
		// the cpimport task runs here: ColumnStore's storage and bulk directories, its
		// configuration (read-only) and the server's /dev/shm
		svccontainer["volume_mounts"] += " {name}/" + orchestrators.ColumnstoreVolumeDir + ":/var/lib/columnstore:rw {name}/" + orchestrators.ColumnstoreEtcVolumeDir + ":/etc/columnstore:ro {name}-shm/:/dev/shm:rw"
	}
	if db.SensorCgroup {
		// ONLY this service's pg cgroup slice, read-only, at /svc-cgroup (least privilege)
		svccontainer["volume_mounts"] += " " + ServiceCgroupMount(d.Namespace, d.Name)
	}
	svccontainer["environment"] = `MYSQL_INITDB_SKIP_TZINFO=yes`
	if db.XtrabackupPath != "" {
		// the tools of the injection on the PATH of the container itself
		svccontainer["environment"] += " PATH=" + db.XtrabackupPath
	}
	svccontainer["command"] = "/docker-entrypoint-initdb.d/dbjobs_launcher_with_sigterm"
	svccontainer["entrypoint"] = "/bin/bash"
	if d.Delivery.ForcePull {
		svccontainer["image_pull_policy"] = "always"
	}
	return svccontainer
}

func databaseEnvSection(d orchestrators.ServiceDescription) map[string]string {
	svcenv := make(map[string]string)
	if d.Database.EnvNodeErr != nil {
		return svcenv
	}
	svcenv["nodes"] = d.Database.EnvNode
	svcenv["size"] = strconv.Itoa(d.Volume.SizeGB) + "g"
	svcenv["docker_image"] = d.Delivery.Image
	return svcenv
}

// NamespaceContainerSection is the pause container that holds the pod's network namespace;
// startTimeout is the kind's container start timeout (om3 defaults it to 5 s).
func NamespaceContainerSection(s Settings, startTimeout string) map[string]string {
	svccontainer := make(map[string]string)
	if s.isContainer() {
		svccontainer["type"] = "docker"
		svccontainer["image"] = "ghcr.io/opensvc/pause"
		svccontainer["start_timeout"] = StartTimeoutOrDefault(startTimeout)
		svccontainer["pull_timeout"] = StartTimeoutOrDefault(startTimeout)
		svccontainer["hostname"] = "{svcname}.{namespace}.svc.{clustername}"
		svccontainer["rm"] = "true"
		svccontainer["run_args"] = s.NetDockerRunArgs
	}
	return svccontainer
}

// InitContainerSection is the init container shared by database and proxy services: it runs the
// bootstrap, which fetches the service's configuration. drURL: the namespace holds the DR URL key.
func InitContainerSection(s Settings, port string, drURL bool) map[string]string {
	svccontainer := make(map[string]string)
	if s.isContainer() {
		svccontainer["detach"] = "false"
		svccontainer["type"] = "docker"
		svccontainer["image"] = "alpine"
		svccontainer["netns"] = "container#01"
		svccontainer["rm"] = "true"
		svccontainer["start_timeout"] = "30s"
		svccontainer["optional"] = "true"
		if s.DiskType != "volume" {
			svccontainer["volume_mounts"] = "/etc/localtime:/etc/localtime:ro {env.base_dir}:/bootstrap"
		} else {
			svccontainer["volume_mounts"] = "/etc/localtime:/etc/localtime:ro {name}:/bootstrap"
		}
		svccontainer["command"] = BootstrapInitCommand // main URL, then the DR one
	}
	svccontainer["entrypoint"] = "/bin/sh"
	svccontainer["secrets_environment"] = "env/REPLICATION_MANAGER_PASSWORD"
	svccontainer["configs_environment"] = "env/REPLICATION_MANAGER_USER env/REPLICATION_MANAGER_URL"
	if drURL {
		svccontainer["configs_environment"] += " env/" + orchestrators.BootstrapDRURLKey
	}
	svccontainer["environment"] = "REPLICATION_MANAGER_CLUSTER_NAME={namespace} REPLICATION_MANAGER_HOST_NAME={fqdn} REPLICATION_MANAGER_HOST_PORT=" + port
	return svccontainer
}

// DatabaseInitContainerSection is the database service's init container: the shared one plus,
// when the owner is managed, the UID/GID the bootstrap applies to the data volume; with the jobs
// key it logs in with the key alone, mounted read-only from the jobs secret volume.
func DatabaseInitContainerSection(s Settings, d orchestrators.ServiceDescription) map[string]string {
	db := d.Database
	svccontainer := InitContainerSection(s, db.Port, db.ConfigDRURL)
	if db.VolumeOwnerManaged {
		svccontainer["environment"] += fmt.Sprintf(" REPLICATION_MANAGER_DB_VOLUME_UID=%d REPLICATION_MANAGER_DB_VOLUME_GID=%d", d.Volume.User, d.Volume.Group)
	}
	if len(svccontainer) > 0 && db.JobsKey {
		delete(svccontainer, "secrets_environment")
		svccontainer["configs_environment"] = strings.TrimSpace(strings.Replace(svccontainer["configs_environment"], "env/REPLICATION_MANAGER_USER", "", 1))
		svccontainer["volume_mounts"] += " {name}-sec/JOBS_API_KEY:/credentials/JOBS_API_KEY:ro"
	}
	return svccontainer
}

func taskZFSSnapshotSection(db *orchestrators.DatabaseService) map[string]string {
	if !db.SnapshotPreferred {
		return map[string]string{}
	}
	return map[string]string{"schedule": "@1", "command": "{env.base_dir}/pod01/init/snapback", "user": "root"}
}

// NetSection is the service's IP resource.
func NetSection(s Settings) map[string]string {
	svcnet := make(map[string]string)
	if s.NetCNI {
		svcnet["type"] = "cni"
		svcnet["netns"] = "container#01"
		svcnet["network"] = s.NetCNICluster
		// Every CNI service waits for its cluster DNS records before its next resources start
		// (#2149).
		svcnet["wait_dns"] = "15s"
		return svcnet
	} else if s.ProvType == "docker" {
		svcnet["type"] = "docker"
		svcnet["netns"] = "container#01"
	} else if s.ProvType == "podman" {
		svcnet["type"] = "podman"
		svcnet["netns"] = "container#01"
	}
	svcnet["ipdev"] = s.NetIface
	svcnet["ipname"] = "{env.ip_pod01}"
	svcnet["netmask"] = "{env.netmask}"
	svcnet["network"] = "{env.network}"
	svcnet["gateway"] = "{env.gateway}"
	return svcnet
}

func FSDockerPrivateSection(s Settings) map[string]string {
	svcfs := make(map[string]string)
	podpool := "00"
	if s.isContainer() {
		if s.DiskPool == "lvm" || s.DiskPool == "zpool" {
			podpool = "0000"
		}
		svcfs["type"] = s.ProvType
		if s.DiskType == "loopback" {
			svcfs["dev"] = "{disk#" + podpool + ".name}/docker"
		} else if s.DiskType == "pool" {
			svcfs["dev"] = s.DiskDevice + "/{namespace}-{svcname}_docker"
		} else if s.DiskPool == "none" {
			svcfs["dev"] = "{disk" + podpool + ".file}"
		}
		if s.DiskPool == "zpool" {
			svcfs["mkfs_opt"] = "-o compression=" + s.DiskFSCompress + " -o mountpoint=legacy"
		}
		svcfs["mnt"] = "{env.base_dir}/docker"
		svcfs["size"] = s.DiskDockerSize + "g"
	}
	return svcfs
}

func DiskLoopbackDockerPrivateSection(s Settings) map[string]string {
	svcdsk := make(map[string]string)
	if s.isContainer() && s.DiskType == "loopback" {
		svcdsk["type"] = "loop"
		svcdsk["file"] = s.DiskDevice + "/{namespace}-{svcname}_docker.dsk"
		svcdsk["size"] = s.DiskDockerSize + "g"
	}
	return svcdsk
}

func DiskZpoolDockerPrivateSection(s Settings) map[string]string {
	svcdsk := make(map[string]string)
	if s.isContainer() && s.DiskType == "loopback" && s.DiskPool == "zpool" {
		svcdsk["type"] = "zpool"
		svcdsk["name"] = "zp{namespace}-{svcname}_00"
		svcdsk["vdev"] = "{disk#00.file}"
		svcdsk["standby"] = "true"
	}
	return svcdsk
}

func DiskLoopbackPodSection(s Settings) map[string]string {
	svcdsk := make(map[string]string)
	if s.DiskType == "loopback" {
		svcdsk["type"] = "loop"
		svcdsk["file"] = s.DiskDevice + "/{namespace}-{svcname}_pod01.dsk"
		svcdsk["size"] = "{env.size}g"
		svcdsk["standby"] = "true"
	}
	return svcdsk
}

func DiskLoopbackSnapshotPodSection(s Settings) map[string]string {
	svcdsk := make(map[string]string)
	if s.DiskType == "loopback" {
		if s.DiskPool == "lvm" {
			svcdsk["type"] = "lvm"
			svcdsk["name"] = "name = {namespace}-{svcname}_01"
			svcdsk["pvs"] = "{disk#01.file}"
		}
		if s.DiskPool == "zpool" {
			svcdsk["type"] = "zpool"
			svcdsk["name"] = "zp{namespace}-{svcname}_pod01"
			svcdsk["vdev"] = "{disk#01.file}"
		}
		svcdsk["standby"] = "true"
	}
	return svcdsk
}

func FSTmpSection() map[string]string {
	return map[string]string{"type": "tmpfs", "mnt": "{env.base_dir}/tmp", "dev": "none"}
}

func FSPodSection(s Settings) map[string]string {
	svcfs := make(map[string]string)
	if s.DiskFS == "directory" {
		svcfs["type"] = "directory"
		svcfs["path"] = " {env.base_dir}"
		if s.ProvType == "docker" {
			svcfs["pre_provision"] = "docker network create {env.subnet_name} --subnet {env.subnet_cidr}"
		}
		return svcfs
	}
	podpool := "01"
	if s.DiskPool == "lvm" || s.DiskPool == "zpool" {
		podpool = "0001"
	}
	svcfs["type"] = s.DiskFS
	if s.DiskPool == "lvm" {
		svcfs["dev"] = " /dev/{namespace}-{svcname}_01"
		svcfs["vg"] = "{namespace}-{svcname}_01"
		svcfs["size"] = "100%FREE"
	} else if s.DiskPool == "zpool" {
		if s.DiskType == "loopback" || s.DiskType == "physical" {
			svcfs["dev"] = "{disk#" + podpool + ".name}"
		} else if s.DiskType == "pool" {
			svcfs["dev"] = s.DiskDevice + "/{namespace}-{svcname}"
		}
		svcfs["size"] = "{env.size}"
		svcfs["mkfs_opt"] = "-o recordsize=16K -o primarycache=metadata -o atime=off -o compression=" + s.DiskFSCompress + " -o mountpoint=legacy"
	} else { //no pool
		if s.DiskType == "loopback" {
			svcfs["dev"] = "{disk#" + podpool + ".name}"
		} else {
			svcfs["dev"] = "{disk#" + podpool + ".file}"
		}
		svcfs["size"] = "{env.size}"
	}
	svcfs["mnt"] = "{env.base_dir}"
	svcfs["standby"] = "true"
	return svcfs
}

func zfsSnapshotSection(s Settings, db *orchestrators.DatabaseService) map[string]string {
	svcsnap := make(map[string]string)
	if !db.SnapshotPreferred {
		return svcsnap
	}
	if s.DiskPool == "zpool" {
		svcsnap["type"] = "zfssnap"
		svcsnap["dataset"] = "{disk#0001.name}/pod01"
		svcsnap["recursive"] = "true"
		svcsnap["name"] = "daily"
		svcsnap["schedule"] = "00:01-02:00@120"
		svcsnap["keep"] = strconv.Itoa(db.SnapshotKeep)
		svcsnap["sync_max_delay"] = "1440"
	}
	return svcsnap
}

// DatabaseVolumeDataSection is the data volume of a database service: its pool, its size, its
// directories (the bundles', ColumnStore's) and its owner.
func DatabaseVolumeDataSection(d orchestrators.ServiceDescription) map[string]string {
	db := d.Database
	svcvol := make(map[string]string)
	svcvol["name"] = "{name}"
	svcvol["pool"] = d.Volume.Pool
	svcvol["size"] = "{env.size}"
	svcvol["directories"] = "run/mysqld"
	if db.XtrabackupImage != "" {
		svcvol["directories"] += " xtrabackup"
	}
	if len(db.Engines) > 0 {
		svcvol["directories"] += " " + orchestrators.EnginesBundleVolumeDir
	}
	if db.Columnstore {
		svcvol["directories"] += " " + orchestrators.ColumnstoreVolumeDir + " " + orchestrators.ColumnstoreEtcVolumeDir
	}
	svcvol["user"] = strconv.Itoa(d.Volume.User)
	svcvol["group"] = strconv.Itoa(d.Volume.Group)
	return svcvol
}

// ColumnstoreShmSection is the /dev/shm of a ColumnStore node: a volume of the shm pool, local to
// each node. dirperm 777, not 1777: a remounted tmpfs comes back without the sticky bit.
func ColumnstoreShmSection(d orchestrators.ServiceDescription) map[string]string {
	return map[string]string{
		"name":    "{name}-shm",
		"type":    "shm",
		"size":    orchestrators.ColumnstoreShmSize,
		"user":    strconv.Itoa(d.Volume.User),
		"group":   strconv.Itoa(d.Volume.Group),
		"dirperm": "777",
	}
}

// JobsVolumeSecret is the jobs container's shm secret volume, mounted at /credentials: the
// database password, and the jobs key when replication-manager has a persistent key.
func JobsVolumeSecret(db *orchestrators.DatabaseService) map[string]string {
	svcvol := make(map[string]string)
	svcvol["name"] = "{name}-sec"
	svcvol["type"] = "shm"
	svcvol["size"] = "1m"
	svcvol["secrets"] = "env/MYSQL_ROOT_PASSWORD:/"
	if db.JobsKey {
		svcvol["secrets"] += " env/JOBS_API_KEY:/"
	}
	svcvol["user"] = "99"
	svcvol["perm"] = "600"
	svcvol["dirperm"] = "700"
	return svcvol
}

func VolumeDockerSection(s Settings) map[string]string {
	return map[string]string{"name": "{name}-docker", "pool": s.VolumeDocker, "size": s.DiskDockerSize + "g"}
}

// XtrabackupBundleContainerSection is the blocking init container of the xtrabackup bundle
// (container#03): optional, a failure never prevents the database from starting.
func XtrabackupBundleContainerSection(s Settings, d orchestrators.ServiceDescription) map[string]string {
	db := d.Database
	svccontainer := make(map[string]string)
	if db.XtrabackupImage == "" || db.XtrabackupCommand == "" {
		return svccontainer
	}
	svccontainer["detach"] = "false"
	svccontainer["type"] = s.ProvType
	svccontainer["image"] = db.XtrabackupImage
	svccontainer["rm"] = "true"
	svccontainer["start_timeout"] = "120s"
	svccontainer["optional"] = "true"
	// the helper images run as a non-root user by default; the volume directory is root's to fill
	svccontainer["run_args"] = "--user 0:0"
	svccontainer["entrypoint"] = "/bin/sh"
	svccontainer["command"] = `-c "` + db.XtrabackupCommand + `"`
	svccontainer["volume_mounts"] = "/etc/localtime:/etc/localtime:ro {name}/xtrabackup:/bundle"
	if d.Delivery.ForcePull {
		svccontainer["image_pull_policy"] = "always"
	}
	return svccontainer
}

// EnginesBundleContainerSection is the blocking, optional init container of the engines bundle
// (container#04, before container#db or container#prx), running image (the service's own database
// image): empty when the bundle is off or its command could not be built.
func EnginesBundleContainerSection(s Settings, engines []string, command string, image string, forcePull bool) map[string]string {
	svccontainer := make(map[string]string)
	if len(engines) == 0 || command == "" {
		return svccontainer
	}
	svccontainer["detach"] = "false"
	svccontainer["type"] = s.ProvType
	// the service's network: apt reaches the repositories through it
	svccontainer["netns"] = "container#01"
	svccontainer["image"] = image // the server's own image: its exact release
	svccontainer["rm"] = "true"
	svccontainer["start_timeout"] = "300s"
	if hasColumnstore(engines) {
		// ColumnStore and CMAPI: about 120 MB to download, 450 MB to unpack, once per release
		svccontainer["start_timeout"] = "900s"
	}
	svccontainer["optional"] = "true"
	svccontainer["run_args"] = "--user 0:0"
	svccontainer["entrypoint"] = "/bin/sh"
	svccontainer["command"] = `-c "` + command + `"`
	svccontainer["volume_mounts"] = "/etc/localtime:/etc/localtime:ro {name}/" + orchestrators.EnginesBundleVolumeDir + ":/bundle"
	if forcePull {
		svccontainer["image_pull_policy"] = "always"
	}
	return svccontainer
}

func hasColumnstore(engines []string) bool {
	for _, e := range engines {
		if e == "columnstore" {
			return true
		}
	}
	return false
}

// AddEnginesBundleToDBContainer mounts the bundle read-only in the database container (or the
// shard proxy's) and points its plugin directory and library path there. With ColumnStore the
// container runs the ColumnStore entrypoint.
func AddEnginesBundleToDBContainer(svccontainer map[string]string, engines []string) {
	if len(engines) == 0 || len(svccontainer) == 0 {
		return
	}
	svccontainer["volume_mounts"] += " {name}/" + orchestrators.EnginesBundleVolumeDir + ":" + orchestrators.EnginesBundleMount + ":ro"
	svccontainer["environment"] += " LD_LIBRARY_PATH=" + orchestrators.EnginesBundleLibraryPath()
	if svccontainer["command"] != "" {
		svccontainer["command"] += " " + orchestrators.EnginesBundleServerArgs()
	} else {
		svccontainer["command"] = orchestrators.EnginesBundleServerArgs()
	}
	if hasColumnstore(engines) {
		svccontainer["entrypoint"] = "/bin/bash"
		svccontainer["command"] = orchestrators.ColumnstoreEntrypoint + " " + svccontainer["command"]
	}
}

// AddEnginesBundleToJobsContainer mounts the bundle read-only in the jobs container too: its
// config check runs mariadbd --help --verbose on the server's configuration.
func AddEnginesBundleToJobsContainer(svccontainer map[string]string, engines []string) {
	if len(engines) == 0 || len(svccontainer) == 0 {
		return
	}
	svccontainer["volume_mounts"] += " {name}/" + orchestrators.EnginesBundleVolumeDir + ":" + orchestrators.EnginesBundleMount + ":ro"
}

// ServiceCgroupMount is the bind of a service's own pg cgroup slice, read-only: the exact slice
// at /svc-cgroup when its names need no escaping, else the OpenSVC cgroup tree at /svc-cgroup-root.
func ServiceCgroupMount(namespace, svcname string) string {
	if SystemdEscape(namespace) == namespace && SystemdEscape(svcname) == svcname {
		return fmt.Sprintf("/sys/fs/cgroup/opensvc.slice/opensvc-ns.%s.slice/opensvc-ns.%s-svc.%s.slice:/svc-cgroup:ro", namespace, namespace, svcname)
	}
	return "/sys/fs/cgroup/opensvc.slice:/svc-cgroup-root:ro"
}

// SystemdEscape spells a string the way systemd does in a unit name.
func SystemdEscape(s string) string {
	out := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == ':', c == '_', c == '.':
			out = append(out, c)
		default:
			out = append(out, []byte(fmt.Sprintf(`\x%02x`, c))...)
		}
	}
	return string(out)
}
