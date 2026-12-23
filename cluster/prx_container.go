// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import "github.com/signal18/replication-manager/plugins/orchestrators"

// ProxyContainer is how a proxy runs as a container, in the words any container orchestrator
// reads: its image, the files of its service mounted in it, its arguments, its entrypoint and
// command (#2691). The proxy describes it (ContainerProxy); the orchestrator renders it the same
// way for every proxy (OpenSVC: plugins/orchestrators/opensvc ProxyContainerSection, from its orchestrators.ProxyContainer). A field a proxy leaves empty is
// not rendered.
type ProxyContainer struct {
	// Image is the service's variable holding the image (haproxy_img): the env section of the
	// service gives its value.
	Image string
	// ImageLeadingSpace: the sharding proxy's definition always wrote its image with a leading
	// space; kept so its definition, and its template checksum, stay the same.
	ImageLeadingSpace bool
	// KeepStopped: the container is not removed when it stops (Sphinx: its indexes).
	KeepStopped bool
	// VolumeBinds are the mounts when the service's files live on its data volume
	// (prov-proxy-disk-type = volume), PodBinds when they live in the service's pod directory.
	VolumeBinds []ProxyBind
	PodBinds    []ProxyBind
	// VolumeRunArgs come before prov-proxy-docker-run-args with the volume layout.
	VolumeRunArgs string
	// PodRunArgsPrefix comes before the pod mounts; PodRunArgsOwn: the pod run arguments are the
	// proxy's alone, ended by a new line, without prov-proxy-docker-run-args (the sharding proxy).
	PodRunArgsPrefix string
	PodRunArgsOwn    bool
	// Entrypoint and Command replace the image's; RunCommand is the image's command replaced.
	Entrypoint string
	Command    string
	RunCommand string
	// VolumeEnvironment and VolumeSecretsEnvironment are set with the volume layout: plain
	// variables, and variables read from the cluster's secret (NAME=env/KEY).
	VolumeEnvironment        string
	VolumeSecretsEnvironment string
}

// ProxyBindRoot is where the source of a mount is.
type ProxyBindRoot int

const (
	// BindHost: an absolute path of the host (/etc/localtime).
	BindHost ProxyBindRoot = iota
	// BindService: the service's own files, on its data volume or in its pod directory.
	BindService
	// BindPod: the service's pod directory, whatever the layout.
	BindPod
	// BindName: the service's data volume, whatever the layout.
	BindName
)

// ProxyBind is one mount: Path under Root, mounted at Target with Mode (rw, ro).
type ProxyBind struct {
	Root   ProxyBindRoot
	Path   string
	Target string
	Mode   string
}

// ProxyTask is a task the proxy's service runs on a schedule: Path, under the service's pod
// directory, run as User on Schedule (a cron expression).
type ProxyTask struct {
	Schedule string
	Path     string
	User     string
}

// orchestratorProxyContainer is the container as the backends read it (orchestrators.ProxyContainer).
func orchestratorProxyContainer(c ProxyContainer) orchestrators.ProxyContainer {
	binds := func(in []ProxyBind) []orchestrators.ProxyBind {
		if in == nil {
			return nil
		}
		out := make([]orchestrators.ProxyBind, len(in))
		for i, b := range in {
			out[i] = orchestrators.ProxyBind{Root: orchestrators.ProxyBindRoot(b.Root), Path: b.Path, Target: b.Target, Mode: b.Mode}
		}
		return out
	}
	return orchestrators.ProxyContainer{
		Image:                    c.Image,
		ImageLeadingSpace:        c.ImageLeadingSpace,
		KeepStopped:              c.KeepStopped,
		VolumeBinds:              binds(c.VolumeBinds),
		PodBinds:                 binds(c.PodBinds),
		VolumeRunArgs:            c.VolumeRunArgs,
		PodRunArgsPrefix:         c.PodRunArgsPrefix,
		PodRunArgsOwn:            c.PodRunArgsOwn,
		Entrypoint:               c.Entrypoint,
		Command:                  c.Command,
		RunCommand:               c.RunCommand,
		VolumeEnvironment:        c.VolumeEnvironment,
		VolumeSecretsEnvironment: c.VolumeSecretsEnvironment,
	}
}

// orchestratorProxyTask is the task as the backends read it (orchestrators.ProxyTask).
func orchestratorProxyTask(t ProxyTask) orchestrators.ProxyTask {
	return orchestrators.ProxyTask{Schedule: t.Schedule, Path: t.Path, User: t.User}
}
