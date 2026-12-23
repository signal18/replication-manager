// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"fmt"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/plugins/orchestrators"
)

// What the descriptions of the services read whatever their orchestrator: the ColumnStore
// primary and volumes, the image a deployment renders, the start timeouts of the containers,
// the Galera bootstrap command, the validation of an app's volume sizes.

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

// validateAppVolumeSizes checks that every non-blank volume Size in the app's
// deployment is a valid size string.  It validates without mutating or logging
// so it is safe to call from any provision entrypoint.  Returns the first
// invalid entry as an error that names the app, volume, and raw size.
func validateAppVolumeSizes(app *App) error {
	if app.AppConfig == nil || app.AppConfig.Deployment == nil {
		return nil
	}
	appcnf := app.AppConfig
	for _, vol := range appcnf.Deployment.Storages.Volumes {
		if vol.Size == "" {
			continue
		}
		if _, err := config.NormalizeVolumeSize(vol.Size); err != nil {
			return fmt.Errorf("app %q volume %q has invalid persisted size %q: fix the TOML and reload before provisioning", appcnf.AppHost, vol.Name, vol.Size)
		}
	}
	return nil
}
