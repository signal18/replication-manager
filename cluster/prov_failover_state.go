// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"fmt"
	"sync"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/state"
)

// ErrProvisionStopped: the last full provisioning of the cluster stopped before its end (HA
// domain, cluster level, #2642). A WARNING, not an ERROR: an ERROR of the HA state machine keeps
// the cluster from being marked discovered (CanMonitor), which gates the backups and the
// read-only handling, and what an operator acts on (a database that does not answer, a replica
// without its master) has its own state; this one says why, and what did not run.
const ErrProvisionStopped = "WARN0391"

// holdFailoverState sets the failover state of the cluster for a provisioning and returns its
// release, which removes it once (#2642). The failover state stops the topology discovery, the
// refresh of the servers and the failover check of the cluster (ERR00001): left behind, the
// monitor stops monitoring the cluster until another provisioning or a restart (F2). The
// provisioning releases it where it is done with the servers, and defers the release for every
// other way out, an error or a panic. A release already done is not repeated: a failover state
// set after it by another operation (a failover, a switchover) is not removed by the deferred one.
func (cluster *Cluster) holdFailoverState() (release func()) {
	cluster.StateMachine.SetFailoverState()
	var once sync.Once
	return func() { once.Do(cluster.StateMachine.RemoveFailoverState) }
}

// setProvisionStopped keeps why the last full provisioning of the cluster stopped before its end,
// "" when it reached its end or the cluster was unprovisioned since: ErrProvisionStopped while it
// is kept, opened at once and logged.
func (cluster *Cluster) setProvisionStopped(reason string) {
	if reason == "" {
		cluster.provisionStopped.Store(nil)
		return
	}
	cluster.provisionStopped.Store(&reason)
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn,
		"Provisioning of cluster %s stopped before its end (%s): %s", cluster.Name, ErrProvisionStopped, reason)
	cluster.checkProvisionStopped()
}

// checkProvisionStopped sets ErrProvisionStopped, every tick, while the last full provisioning of
// the cluster stopped before its end: the steps after the point it stopped at did not run (the
// replication user, the proxies, the replication bootstrap). The state goes when a provisioning
// of the cluster reaches its end, or when the cluster is unprovisioned.
func (cluster *Cluster) checkProvisionStopped() {
	reason := cluster.provisionStopped.Load()
	if reason == nil {
		return
	}
	cluster.SetState(ErrProvisionStopped, state.State{ErrType: config.LvlWarn,
		ErrDesc: fmt.Sprintf(clusterError[ErrProvisionStopped], cluster.Name, *reason), ErrFrom: "PROV"})
}
