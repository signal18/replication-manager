// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"fmt"
	"github.com/signal18/replication-manager/cluster/configurator"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	apiv1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/state"
)

// The engines bundle (prov-db-docker-engines-bundle, ENGINES_BUNDLE.md): the official MariaDB images
// do not ship the S3 engine (ha_s3.so, package mariadb-plugin-s3, which needs libcurl) nor, except
// MariaDB's own DuckDB image, the DuckDB engine (ha_duckdb.so, mariadb-plugin-duckdb, which needs
// libatomic). An init container of the database's own image, so of its exact release, runs
// share/scripts/engines_bundle.sh: it links every plugin of the image into the volume's plugin
// directory, always, then fetches the engine packages the server's db tags ask for (s3, duckdb) once
// per release, with the libraries the image lacks, into the same volume. The database container mounts
// the volume read-only, its plugin_dir (on its command line) and LD_LIBRARY_PATH point there. The
// shape is the xtrabackup bundle's (prov_xtrabackup_bundle.go), whose script and command helpers it
// shares. A failed fetch leaves the server with its standard plugins: the missing engine is a state
// (WARN0369), never a broken server.

// enginesBundleMount is where the database container sees the bundle volume.
const enginesBundleMount = "/usr/lib/mysql/plugin-bundle"

// enginesBundleVolumeDir is the bundle's directory in the service volume (OpenSVC).
const enginesBundleVolumeDir = "engines"

// enginesBundleSizeLimit bounds the Kubernetes emptyDir (the script bounds the fetch itself).
const enginesBundleSizeLimit = "1Gi"

// enginesBundleTagEngines are the db tags that load an engine the official images lack, the
// engine's plugin name as SHOW PLUGINS gives it, and the packages its package needs without
// declaring them (TidesDB 5.0.0 of 11.4.13 does not declare libsnappy1v5).
// The engine is the package's and the library's name (mariadb-plugin-<engine>, ha_<engine>.so),
// the tag the configurator's (the existing myrocks tag loads RocksDB).
var enginesBundleTagEngines = []struct {
	tag, engine, plugin string
	extras              []string
}{
	{"s3", "s3", "S3", nil},
	{"duckdb", "duckdb", "DUCKDB", nil},
	{"tidesdb", "tidesdb", "TIDESDB", []string{"libsnappy1v5"}},
	{"myrocks", "rocksdb", "ROCKSDB", nil},
	// ColumnStore (the configurator's mcs tag): the package of the release, with the tools and
	// libraries the image lacks, and CMAPI, kept whole in the bundle (columnstore/root); its
	// entrypoint (columnstoreEntrypoint) starts the processes before the server. curl and iproute2
	// are the entrypoint's (CMAPI calls, the node's address), not the package's.
	{"mcs", "columnstore", "Columnstore", []string{"curl", "iproute2"}},
	// the shard proxy's engine (shardProxyEnginesBundle), fetched without a tag
	{"spider", "spider", "SPIDER", nil},
}

// The CMAPI package (ColumnStore's cluster manager, which starts the processes and joins a node to
// its cluster): MariaDB's repositories stopped carrying it after 11.8.8, whose CMAPI 23.10.0 our
// ColumnStore image pairs with ColumnStore 25.10 (docker/columnstore/Dockerfile, the same URL and
// SHA256, from MariaDB's index). Pinned: the bundle refuses any other content.
const (
	columnstoreCMAPIURL    = "https://archive.mariadb.org/mariadb-11.8.8/repo/ubuntu/pool/main/m/mariadb-columnstore-cmapi/mariadb-columnstore-cmapi_23.10.0_amd64.deb"
	columnstoreCMAPISHA256 = "a4207e711460275db499fba727a3d876e7b2a64eadd8678d5de3124d098a3d90"
)

// columnstoreEntrypoint is the ColumnStore entrypoint (share/scripts/columnstore_entrypoint.sh)
// as the configurator delivers it in the service's init directory, mounted at
// /docker-entrypoint-initdb.d: without an extension, the official entrypoint never runs it as an
// init script.
const columnstoreEntrypoint = "/docker-entrypoint-initdb.d/columnstore_entrypoint"

// isColumnstoreImage: our ColumnStore image, which ships ColumnStore, CMAPI and the entrypoint.
func isColumnstoreImage(ref string) bool {
	return dockerImageRepository(ref) == "signal18/mariadb-columnstore"
}

// isOfficialMariaDBImage: the official mariadb image, or an image built FROM the official one of
// the same release, so with its MariaDB repository and its mariadb-server package: MariaDB's own
// DuckDB image (ghcr.io/mariadb/duckdb, built by MariaDB's mariadb-docker CI) and our ColumnStore
// image (signal18/mariadb-columnstore, docker/columnstore/Dockerfile: mariadb:<release> plus
// mariadb-plugin-columnstore and CMAPI), so that one server carries ColumnStore, S3 and DuckDB.
func isOfficialMariaDBImage(ref string) bool {
	switch dockerImageRepository(ref) {
	case "mariadb", "library/mariadb", "ghcr.io/mariadb/mariadb", "ghcr.io/mariadb/duckdb",
		"signal18/mariadb-columnstore":
		return true
	}
	return false
}

// enginesBundleEngines are the engines the bundle fetches for this cluster: the db tags of
// enginesBundleTagEngines it has, nil when the bundle is off (the switch, an image that is not an
// official MariaDB one, or no such tag): then nothing is rendered.
func (cluster *Cluster) enginesBundleEngines() []string {
	if !cluster.Conf.ProvDbDockerEnginesBundle || !isOfficialMariaDBImage(cluster.Conf.ProvDbImg) {
		return nil
	}
	var out []string
	for _, e := range enginesBundleTagEngines {
		// our ColumnStore image ships ColumnStore: nothing to fetch, nothing to start
		if e.engine == "columnstore" && isColumnstoreImage(cluster.Conf.ProvDbImg) {
			continue
		}
		if cluster.Configurator.HaveTag(configurator.TypeDB, e.tag) {
			out = append(out, e.engine)
		}
	}
	return out
}

// enginesBundleHasColumnstore: the bundle brings ColumnStore, so the database container runs the
// ColumnStore entrypoint.
func enginesBundleHasColumnstore(engines []string) bool {
	for _, e := range engines {
		if e == "columnstore" {
			return true
		}
	}
	return false
}

// HasColumnstore reports whether the cluster's servers run ColumnStore in their container: the
// columnstore topology (our image, or the official one with the bundle), or the mcs tag with the
// engines bundle on the official image. Such a server gets ColumnStore's volume directories, its
// /dev/shm and the stop timeout of its BRM save.
func (cluster *Cluster) HasColumnstore() bool {
	return cluster.HasConfigTopoColumnstore() || enginesBundleHasColumnstore(cluster.enginesBundleEngines())
}

// EnginesBundleLoads reports whether a db tag on a cluster of this configuration, with the image
// image, makes the bundle load an engine (the tag of enginesBundleTagEngines, the bundle switch on,
// an official MariaDB image), and the tag's name for the engine ("" when no tag loads it). A child
// cluster's engines are its own tags' (server_child_cluster.go), not its parent's.
func EnginesBundleLoads(conf *config.Config, image, engine string) (tag string, ok bool) {
	for _, e := range enginesBundleTagEngines {
		if e.engine == strings.ToLower(engine) {
			return e.tag, conf.ProvDbDockerEnginesBundle && isOfficialMariaDBImage(image) && !(e.engine == "columnstore" && isColumnstoreImage(image))
		}
	}
	return "", false
}

// shardProxyEnginesBundle is what the bundle fetches for the Spider shard proxy: Spider, always (a
// shard proxy is nothing without it, no tag needed), on an official MariaDB image
// (prov-proxy-docker-shardproxy-img) with its data on a volume (the bundle is a directory of that
// volume); nil otherwise or with the switch off.
func (cluster *Cluster) shardProxyEnginesBundle() []string {
	if !cluster.Conf.ProvDbDockerEnginesBundle || !isOfficialMariaDBImage(cluster.Conf.ProvProxShardingImg) || cluster.Conf.ProvProxDiskType != "volume" {
		return nil
	}
	return []string{"spider"}
}

// enginesBundleCommand is the shell pipeline that runs the bundle script in the database image
// (bundleShellCommand, the xtrabackup bundle's).
func (cluster *Cluster) enginesBundleCommand(engines []string) (string, error) {
	script, err := cluster.bundleScript("scripts/engines_bundle.sh")
	if err != nil {
		return "", fmt.Errorf("cannot read the engines bundle script: %w", err)
	}
	script = []byte(strings.ReplaceAll(string(script), "@MOUNT@", enginesBundleMount))
	env := "ENGINES='" + enginesBundleSpec(engines) + "'"
	if enginesBundleHasColumnstore(engines) {
		env += " CMAPI_PACKAGE_URL='" + columnstoreCMAPIURL + "' CMAPI_PACKAGE_SHA256='" + columnstoreCMAPISHA256 + "'"
	}
	return bundleShellCommand(script, env), nil
}

// enginesBundleSpec is the script's ENGINES: each engine, with its extra packages after a colon.
func enginesBundleSpec(engines []string) string {
	var out []string
	for _, engine := range engines {
		spec := engine
		for _, e := range enginesBundleTagEngines {
			if e.engine == engine && len(e.extras) > 0 {
				spec += ":" + strings.Join(e.extras, ",")
			}
		}
		out = append(out, spec)
	}
	return strings.Join(out, " ")
}

// enginesBundleServerArgs is what the database server takes on its command line with the bundle:
// its plugin directory, the bundle's.
func enginesBundleServerArgs() string {
	return "--plugin-dir=" + enginesBundleMount + "/plugin"
}

// enginesBundleLibraryPath is the database container's LD_LIBRARY_PATH with the bundle.
func enginesBundleLibraryPath() string {
	return enginesBundleMount + "/lib"
}

// openSVCGetEnginesBundleContainerSection is the blocking, optional init container of the bundle
// (container#04, before container#db or container#prx), running image (the service's own database
// image, "{env.docker_image}" or "{env.shardproxy_img}"): empty when the bundle is off.
func (cluster *Cluster) openSVCGetEnginesBundleContainerSection(engines []string, image string) map[string]string {
	svccontainer := make(map[string]string)
	if len(engines) == 0 {
		return svccontainer
	}
	command, err := cluster.enginesBundleCommand(engines)
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "%s; the engines bundle is not rendered", err)
		return svccontainer
	}
	svccontainer["detach"] = "false"
	svccontainer["type"] = cluster.Conf.ProvType
	// the service's network (the pause container's, as the database's): apt reaches the
	// repositories through it. Without it the container has none, apt-get update fetched
	// nothing and every engine was "cannot download" (dev4-dwh 30/11)
	svccontainer["netns"] = "container#01"
	svccontainer["image"] = image // the server's own image: its exact release
	svccontainer["rm"] = "true"
	svccontainer["start_timeout"] = "300s"
	if enginesBundleHasColumnstore(engines) {
		// ColumnStore and CMAPI: about 120 MB to download, 450 MB to unpack, once per release
		svccontainer["start_timeout"] = "900s"
	}
	svccontainer["optional"] = "true"
	svccontainer["run_args"] = "--user 0:0"
	svccontainer["entrypoint"] = "/bin/sh"
	svccontainer["command"] = `-c "` + command + `"`
	svccontainer["volume_mounts"] = "/etc/localtime:/etc/localtime:ro {name}/" + enginesBundleVolumeDir + ":/bundle"
	if cluster.Conf.ProvOpensvcImageForcePull {
		svccontainer["image_pull_policy"] = "always"
	}
	return svccontainer
}

// openSVCAddEnginesBundleToDBContainer mounts the bundle read-only in the database container (or
// the shard proxy's) and points its plugin directory and library path there. With ColumnStore the
// container runs the ColumnStore entrypoint, which starts its processes (CMAPI) before the server
// and runs the official entrypoint with the same arguments.
func openSVCAddEnginesBundleToDBContainer(svccontainer map[string]string, engines []string) {
	if len(engines) == 0 || len(svccontainer) == 0 {
		return
	}
	svccontainer["volume_mounts"] += " {name}/" + enginesBundleVolumeDir + ":" + enginesBundleMount + ":ro"
	svccontainer["environment"] += " LD_LIBRARY_PATH=" + enginesBundleLibraryPath()
	if svccontainer["command"] != "" {
		svccontainer["command"] += " " + enginesBundleServerArgs()
	} else {
		svccontainer["command"] = enginesBundleServerArgs()
	}
	if enginesBundleHasColumnstore(engines) {
		svccontainer["entrypoint"] = "/bin/bash"
		svccontainer["command"] = columnstoreEntrypoint + " " + svccontainer["command"]
	}
}

// openSVCAddEnginesBundleToJobsContainer mounts the bundle read-only in the jobs container too: its
// config check runs mariadbd --help --verbose on the server's configuration, and without the
// bundle's plugin directory every variable of an engine the bundle loads (rocksdb_*, spider_*,
// s3_*, duckdb_*) was reported unknown on a server where the engine was active. The script
// (dbjobs_new.sh server_plugin_args) points that check at the bundle; LD_LIBRARY_PATH is set for
// that one command, never for the container's other tools.
func openSVCAddEnginesBundleToJobsContainer(svccontainer map[string]string, engines []string) {
	if len(engines) == 0 || len(svccontainer) == 0 {
		return
	}
	svccontainer["volume_mounts"] += " {name}/" + enginesBundleVolumeDir + ":" + enginesBundleMount + ":ro"
}

// k8sAddEnginesBundle adds the bundle's emptyDir, its init container and, on the database
// container, the read-only mount, the plugin directory and the library path. An emptyDir lives with
// the pod: a new pod fetches the engines again.
func (cluster *Cluster) k8sAddEnginesBundle(dep *appsv1.Deployment, s *ServerMonitor) {
	// ColumnStore needs its processes started before the server, its volumes and its /dev/shm:
	// OpenSVC only so far, a Kubernetes server is not given an engine it could not start
	var engines []string
	for _, e := range cluster.enginesBundleEngines() {
		if e != "columnstore" {
			engines = append(engines, e)
		}
	}
	if len(engines) == 0 {
		return
	}
	command, err := cluster.enginesBundleCommand(engines)
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "%s; the engines bundle is not rendered", err)
		return
	}
	volume := s.Name + "-engines"
	limit := resource.MustParse(enginesBundleSizeLimit)
	root := int64(0)
	spec := &dep.Spec.Template.Spec
	spec.Volumes = append(spec.Volumes, apiv1.Volume{
		Name:         volume,
		VolumeSource: apiv1.VolumeSource{EmptyDir: &apiv1.EmptyDirVolumeSource{SizeLimit: &limit}},
	})
	spec.InitContainers = append(spec.InitContainers, apiv1.Container{
		Name:            s.Name + "-engines",
		Image:           cluster.deployImage(),
		ImagePullPolicy: k8sImagePullPolicy(cluster),
		Command:         []string{"/bin/sh", "-c", command},
		SecurityContext: &apiv1.SecurityContext{RunAsUser: &root, RunAsGroup: &root},
		VolumeMounts:    []apiv1.VolumeMount{{Name: volume, MountPath: "/bundle"}},
	})
	for i := range spec.Containers {
		if spec.Containers[i].Name == s.Name {
			c := &spec.Containers[i]
			c.VolumeMounts = append(c.VolumeMounts, apiv1.VolumeMount{Name: volume, MountPath: enginesBundleMount, ReadOnly: true})
			c.Env = append(c.Env, apiv1.EnvVar{Name: "LD_LIBRARY_PATH", Value: enginesBundleLibraryPath()})
			c.Args = append(c.Args, enginesBundleServerArgs())
		}
		if spec.Containers[i].Name == s.Name+"-dbjobs" {
			// the config check of the jobs (openSVCAddEnginesBundleToJobsContainer)
			c := &spec.Containers[i]
			c.VolumeMounts = append(c.VolumeMounts, apiv1.VolumeMount{Name: volume, MountPath: enginesBundleMount, ReadOnly: true})
		}
	}
}

// checkEnginesBundle opens WARN0369 (configuration domain, server level) for each engine the
// server's tags ask the bundle for that the server has not loaded (SHOW PLUGINS, read with the
// plugins): the fetch failed (the bundle's status file says why) or the server refused the library.
func (server *ServerMonitor) checkEnginesBundle() {
	cluster := server.ClusterGroup
	for _, engine := range cluster.enginesBundleEngines() {
		for _, e := range enginesBundleTagEngines {
			if e.engine != engine || server.HasInstallPlugin(e.plugin) {
				continue
			}
			cluster.ConfigStateMachine.AddState("WARN0369", state.State{ErrType: config.LvlWarn, ErrKey: "WARN0369",
				ErrDesc: fmt.Sprintf(clusterError["WARN0369"], server.URL, e.plugin, e.tag, enginesBundleVolumeDir+"/status"), ErrFrom: "CONF", ServerUrl: server.URL})
		}
	}
}
