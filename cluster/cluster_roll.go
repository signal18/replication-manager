// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Authors: Guillaume Lefranc <guillaume@signal18.io>
//          Stephane Varoqui  <svaroqui@gmail.com>
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"errors"
	"fmt"
	"time"

	"github.com/signal18/replication-manager/config"
)

func (cluster *Cluster) RollingReprov() error {

	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Rolling reprovisionning")

	// Reentrancy guard: only one RollingReprov may run at a time on a cluster.
	// Both call sites are unguarded (the API handler fires it per POST, the cron
	// scheduler fires it independently), and the flag piloting below is not safe
	// under interleaving -- two overlapping runs would corrupt the Autoseed
	// save/restore and could leave autoseed permanently flipped or reintroduce
	// the #1771 data-loss. TryLock so a concurrent run is refused, not queued.
	if !cluster.rollingReprovMutex.TryLock() {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Rolling reprovision already in progress, skipping")
		return errors.New("rolling reprovision already in progress")
	}
	defer cluster.rollingReprovMutex.Unlock()

	// A rolling reprovision DESTROYS each replica's data (UnprovisionDatabaseService)
	// before recreating an empty service. The reseed that repopulates it is not done
	// by this function: it is delegated to the autoseed rejoin path
	// (srv.go RejoinMaster -> srv_rejoin.go ReseedMasterSST), which fires only when
	// Conf.Autorejoin AND Conf.Autoseed are on. So a reprov with autoseed off (the
	// default) would leave the replicas empty -- silent data loss (#1771). Guarantee
	// the reseed:
	//   - require autorejoin: srv.go:947 gates the rejoin trigger on it, and forcing
	//     it globally would change failover behaviour for every other server, so we
	//     refuse (before destroying anything) rather than pilot it;
	//   - pilot autoseed on for the duration and restore the operator's value after,
	//     so each reprovisioned replica is reseeded from the master.
	if !cluster.Conf.Autorejoin {
		return errors.New("rolling reprovision refused: autorejoin is disabled -- reprovisioned replicas would be destroyed without a reseed; enable autorejoin first")
	}
	// Pilot the reseed on for the duration and restore the operator's values after.
	// autoseed makes the rejoin path reseed a freshly reprovisioned (empty, standalone)
	// replica -- but ReseedMasterSST additionally needs a reseed METHOD armed, otherwise
	// it logs "No SST reseed method found" and leaves the replica empty. If the operator
	// has armed no method, fall back to a direct mysqldump from the master (always
	// available, needs no pre-existing backup); a method the operator did choose is kept.
	savedAutoseed := cluster.Conf.Autoseed
	savedMysqldump := cluster.Conf.AutorejoinMysqldump
	cluster.Conf.Autoseed = true
	if !cluster.Conf.AutorejoinMysqldump && cluster.Conf.BackupLoadScript == "" &&
		!cluster.Conf.AutorejoinLogicalBackup && !cluster.Conf.AutorejoinPhysicalBackup {
		cluster.Conf.AutorejoinMysqldump = true
	}
	defer func() {
		cluster.Conf.Autoseed = savedAutoseed
		cluster.Conf.AutorejoinMysqldump = savedMysqldump
	}()

	if cluster.GetMaster() == nil {
		return errors.New("No master found for rolling reprovisionning")
	}
	// The workflow (cluster_action.go): each live replica checked (the orchestrator answers, the
	// definition renders) before it is destroyed, unprovisioned, provisioned, started, its
	// reseed awaited, synced; a switchover; the old master the same way; the switchover back.
	return cluster.runActionWith(cluster.rollingWorkflow(DeployAction{Kind: ActionReprovision}), DeployAction{Kind: ActionReprovision}, cluster.serverActionMembers())
}

func (cluster *Cluster) RollingRestart() error {
	cluster.SetInRollingRestart(true)
	defer cluster.SetInRollingRestart(false)

	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Rolling restart")
	master := cluster.GetMaster()
	if master == nil {
		return errors.New("No master found for rolling restart")
	}
	saveFailoverMode := cluster.Conf.FailSync
	cluster.SetFailSync(false)
	defer cluster.SetFailSync(saveFailoverMode)
	a := DeployAction{Kind: ActionRestart}
	if len(cluster.slaves) == 0 {
		// no replica to switch to (active-passive, a single server): the master restarts in
		// place, the orchestrator brings it back where its placement says
		m := cluster.ServerActionMember(master).(*serverActionMember)
		m.inPlace = true
		return cluster.runActionWith(memberByMemberWorkflow{}, a, []ActionMember{m})
	}
	// The workflow (cluster_action.go), the same on every orchestrator: each replica frozen,
	// stopped, waited Failed, its definition refreshed, started and waited rejoined, synced;
	// a switchover; the old master the same way; the switchover back.
	return cluster.runActionWith(cluster.rollingWorkflow(a), a, cluster.serverActionMembers())
}

func (cluster *Cluster) RollingOptimize() {
	// PostgreSQL: the optimize is a VACUUM (ANALYZE) run by the jobs sidecar of the PRIMARY.
	// It blocks neither reads nor writes, and a standby cannot be vacuumed: it replays the
	// primary's. The MariaDB rule below (replicas only, one after the other) does not apply.
	if m := cluster.GetMaster(); m != nil && m.DBVersion != nil && m.DBVersion.IsPostgreSQL() {
		if m.IsDown() || m.IsIgnored() {
			return
		}
		jobid, err := m.JobOptimize()
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Optimize request failed on %s: %s", m.URL, err)
			return
		}
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Optimize job id %d on %s ", jobid, m.URL)
		return
	}
	for _, s := range cluster.slaves {
		if s == nil || s.IsIgnored() || s.IsDown() {
			continue
		}
		if cluster.Conf.OptimizeUseSQL {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Starting SQL optimize on %s", s.URL)
			if err := s.OptimizeSQL(); err != nil {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "SQL optimize failed on %s: %s", s.URL, err)
			}
		} else {
			jobid, _ := s.JobOptimize()
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Optimize job id %d on %s ", jobid, s.URL)
		}
	}
}

// rollingUpgradeStopUpdateStart runs one pass of the upgrade on one server: "pull" (the image
// with PullAlways / image_pull_policy=always, a clean stop: innodb_fast_shutdown=0) or
// "clean" (the steady-state pull policy, a plain stop). The server's primitives
// (cluster_action_members.go) carry the rules: OpenSVC's push goes before the stop (its
// config is inert until the next start), Kubernetes' after it (a live Deployment patch would
// race the controller, K8SUpdateDatabaseServiceConfig); on Kubernetes a failed "pull" patch
// is fatal (the start would bring back the old image while the upgrade reports success) and
// a failed "clean" patch a warning; OpenSVC stays best effort in both passes.
func (cluster *Cluster) rollingUpgradeStopUpdateStart(server *ServerMonitor, phase string) error {
	a := DeployAction{Kind: ActionUpgrade, Pass: phase}
	return cluster.runActionWith(memberByMemberWorkflow{}, a, []ActionMember{cluster.ServerActionMember(server)})
}

func (cluster *Cluster) RollingUpgrade() error {
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Rolling upgrade")

	// On-premise upgrades use a dedicated upgrade script (installs new packages +
	// runs mariadb-upgrade) instead of the OpenSVC/Kubernetes image-pull two-phase approach.
	if cluster.GetOrchestrator() == config.ConstOrchestratorOnPremise {
		return cluster.rollingUpgradeOnPremise()
	}

	if cluster.GetMaster() == nil {
		return errors.New("No master found for rolling upgrade")
	}
	// The release the definitions are pinned on was decided by PrepareRollingUpgrade
	// (the plan: list method, running release kept when the list is older). Here only a
	// missing record is filled from the list, an existing one is never overridden
	// (#1862: dev3 2026-10-02, a forced re-resolution took the stale list's 11.8.8 over
	// the prepared 11.8.9).
	if err := cluster.ResolveDatabaseImage(false); err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn, "Rolling upgrade: prov-db-image %s not resolved from the image list: %s", cluster.Conf.ProvDbImg, err)
	}

	// The workflow (cluster_action.go): the "pull" pass (PullAlways / image_pull_policy=always,
	// a clean stop) over every replica, then the "clean" pass (the steady-state pull policy)
	// over every replica, each in maintenance for its own cycle only and synced after it; a
	// switchover; both passes on the old master, held in maintenance across them; the
	// switchover back.
	a := DeployAction{Kind: ActionUpgrade}
	if err := cluster.runActionWith(cluster.rollingWorkflow(a), a, cluster.serverActionMembers()); err != nil {
		return err
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Rolling upgrade completed")
	return nil
}

// rollingUpgradeOnPremise performs a rolling version upgrade for on-premise (SSH) deployments,
// the proxmox backend's included (its services are the on-premise ones).
// Each node is: maintenance on → stop → [host step: guest upgrade hook, VM reboot, wait] →
// run upgrade script (package upgrade + mariadb-upgrade + start) → wait sync → maintenance off.
// The host step runs only with prov-db-rolling-upgrade-host on a backend that drives the hosts
// (cluster_roll_host.go).
func (cluster *Cluster) rollingUpgradeOnPremise() error {
	cluster.SetInRollingRestart(true)
	defer cluster.SetInRollingRestart(false)

	if cluster.GetMaster() == nil {
		return errors.New("No master found for on-premise rolling upgrade")
	}
	saveFailoverMode := cluster.Conf.FailSync
	cluster.SetFailSync(false)
	defer cluster.SetFailSync(saveFailoverMode)
	// The workflow (cluster_action.go): each live replica in maintenance, its binlog backup
	// awaited, clean-stopped, waited Failed, the host step, the upgrade script (which starts it),
	// waited up, synced; a switchover; the old master the same way; the switchover back.
	a := DeployAction{Kind: ActionUpgrade}
	if err := cluster.runActionWith(cluster.rollingWorkflow(a), a, cluster.serverActionMembers()); err != nil {
		return err
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo,
		"On-premise rolling upgrade completed")
	return nil
}

func (cluster *Cluster) RollingJobsUpgrade() error {
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Rolling jobs upgrade")
	var ts time.Time

	for _, s := range cluster.slaves {
		if s == nil || s.IsIgnored() {
			continue
		}

		ts = time.Now()
		s.SetWaitJobsUpgradeCookie()
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Set jobs upgrade cookie on %s ", s.URL)

		// Wait for the server to clear the cookie
		for s.HasRollingJobsUpgradeCookie() {
			if time.Since(ts) > 5*time.Minute {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Timeout waiting for jobs upgrade on %s ", s.URL)
				return errors.New("Timeout waiting for jobs upgrade")
			}

			time.Sleep(2 * time.Second)
		}

		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Jobs upgrade completed on %s ", s.URL)
	}

	for _, s := range cluster.GetStandaloneServers() {
		if s == nil || s.IsIgnored() {
			continue
		}

		ts = time.Now()
		s.SetWaitJobsUpgradeCookie()
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Set jobs upgrade cookie on standalone %s ", s.URL)

		// Wait for the server to clear the cookie
		for s.HasRollingJobsUpgradeCookie() {
			if time.Since(ts) > 5*time.Minute {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Timeout waiting for jobs upgrade on standalone %s ", s.URL)
				return errors.New("Timeout waiting for jobs upgrade on standalone")
			}

			time.Sleep(2 * time.Second)
		}

		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Jobs upgrade completed on standalone %s ", s.URL)
	}

	master := cluster.GetMaster()
	if master == nil || master.IsIgnored() {
		return nil
	}

	ts = time.Now()
	master.SetWaitJobsUpgradeCookie()
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Set jobs upgrade cookie on master %s ", master.URL)

	// Wait for the server to clear the cookie
	for master.HasRollingJobsUpgradeCookie() {
		if time.Since(ts) > 5*time.Minute {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Timeout waiting for jobs upgrade on master %s ", master.URL)
			return errors.New("Timeout waiting for jobs upgrade on master")
		}

		time.Sleep(2 * time.Second)
	}

	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Jobs upgrade completed on master %s ", master.URL)

	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Rolling jobs upgrade completed")

	return nil
}

// waitRollingReseed waits for the async reseed a rolling reprov armed on a node, and
// answers its outcome: nil once the reseed completed without a reported failure, an
// error when the reseed job reported one (#1866) or when nothing completed within
// rollingReseedWait. A node that armed no reseed returns at once.
const rollingReseedWait = 4 * time.Hour

// rollingReseedArmWait is how long the loop gives the rejoin to arm a reseed on a node
// that is not yet a healthy replica, before taking "nothing armed" as "nothing to do".
const rollingReseedArmWait = 3 * time.Minute

func (cluster *Cluster) waitRollingReseed(server *ServerMonitor, since int64) error {
	deadline := time.Now().Add(rollingReseedWait)
	armDeadline := time.Now().Add(rollingReseedArmWait)
	logged := false
	healthy := func() bool {
		if !server.IsSlave || server.IsFailed() || cluster.master == nil {
			return false
		}
		m, _ := cluster.GetMasterFromReplication(server)
		return m != nil && m.URL == cluster.master.URL
	}
	for {
		if failure := server.ReseedFailedSince(since); failure != "" {
			return fmt.Errorf("reseed of %s failed: %s", server.URL, failure)
		}
		armed := server.reseedFromRejoin.Load() || server.IsReseeding != ""
		if !armed {
			// Nothing in flight: done when the node replicates from the master, or when
			// the rejoin had a grace period to arm a reseed and armed none (a node that
			// needed no reseed); never on the empty node the rejoin has not looked at yet.
			if healthy() || time.Now().After(armDeadline) {
				return nil
			}
		} else if !logged {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Rolling reprov: waiting for the reseed of %s to complete", server.URL)
			logged = true
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("reseed of %s not completed after %s", server.URL, rollingReseedWait)
		}
		time.Sleep(5 * time.Second)
	}
}

// rollingWorkflow is the rolling workflow of a rolling action, whatever the replica count:
// with no replica it does no member and its switchover leaves the master as it is, as the
// rolling reprovision and upgrade always did (the restart takes the in-place path first).
func (cluster *Cluster) rollingWorkflow(a DeployAction) actionWorkflow {
	return rollingSwitchoverWorkflow{host: clusterRollingHost{cluster}, policy: rollingPolicyFor(cluster, a)}
}

// serverActionMembers are the cluster's servers as action members (nil ones left out; the
// rolling host drops the ignored replicas). A server another cluster owns (a child's server
// the parent monitors, AddChildServers) is not a member: that cluster's own actions act on
// it. It is left out silently, one debug line: it is how the topology is wired, not an
// anomaly, and an ERR00144 for it never cleared (it never acts, so never succeeds).
func (cluster *Cluster) serverActionMembers() []ActionMember {
	var out []ActionMember
	for _, s := range cluster.Servers {
		if s == nil {
			continue
		}
		if s.SourceClusterName != "" && s.SourceClusterName != cluster.Name {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModMaintenance, config.LvlDbg, "Actions of %s leave out %s: it belongs to cluster %s", cluster.Name, s.URL, s.SourceClusterName)
			continue
		}
		out = append(out, cluster.ServerActionMember(s))
	}
	return out
}
