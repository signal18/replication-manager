// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package opensvc

import "strings"

// Settings are the cluster's settings the OpenSVC backend reads, copied at each call: the
// container runtime, the disk and network layouts of the services, the docker arguments. Never
// the whole configuration.
type Settings struct {
	// ProvType is the database services' container runtime (prov-db-service-type: docker,
	// podman, package...).
	ProvType string
	// DiskType, DiskPool, DiskFS, DiskDevice, DiskFSCompress, DiskDockerSize: the database
	// services' disk layout (prov-db-disk-*).
	DiskType       string
	DiskPool       string
	DiskFS         string
	DiskDevice     string
	DiskFSCompress string
	DiskDockerSize string
	// VolumeDocker is the pool of the private docker volume (prov-db-volume-docker).
	VolumeDocker string
	// DockerDaemonPrivate: each service runs its own docker daemon (prov-docker-daemon-private).
	DockerDaemonPrivate bool
	// NetCNI, NetCNICluster, NetIface, NetDockerRunArgs: the network (prov-net-*).
	NetCNI           bool
	NetCNICluster    string
	NetIface         string
	NetDockerRunArgs string
	// CodeApp is the app code of the services (prov-db-app).
	CodeApp string
	// DBDockerRunArgs, DBJobsDockerRunArgs, DBTmpfsSize: the database and jobs containers'
	// docker arguments (prov-db-docker-run-args, prov-db-jobs-docker-run-args,
	// prov-db-docker-tmpfs-size).
	DBDockerRunArgs     string
	DBJobsDockerRunArgs string
	DBTmpfsSize         string
}

// isContainer: the services are containers of a docker-compatible runtime.
func (s Settings) isContainer() bool { return s.ProvType == "docker" || s.ProvType == "podman" }

// StartTimeoutOrDefault is the configured container start timeout, 2m when unset.
func StartTimeoutOrDefault(v string) string {
	if v = strings.TrimSpace(v); v != "" {
		return v
	}
	return "2m"
}

// ProxySettings are the proxy services' settings (prov-proxy-*), and the cluster-wide values their
// env section carries.
type ProxySettings struct {
	ProvType      string
	DiskType      string
	DiskPool      string
	VolumeData    string
	DockerRunArgs string
	Gateway       string
	Netmask       string
	// the env section: the images of every proxy type, the VIP, the MaxScale ports, the API
	SphinxImg         string
	SphinxMem         string
	SphinxMaxChildren string
	HaproxyImg        string
	ProxysqlImg       string
	MaxscaleImg       string
	ShardproxyImg     string
	MaxinfoPort       int
	BinlogPort        int
	VIPAddr           string
	VIPPort           string
	VIPNetmask        string
	APIAddr           string
	ClusterName       string
	StartTimeout      string
}
