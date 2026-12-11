package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/share"
	"github.com/signal18/replication-manager/utils/backupmgr"
	"github.com/signal18/replication-manager/utils/dbhelper"
	"github.com/signal18/replication-manager/utils/gtid"
	"github.com/signal18/replication-manager/utils/misc"
)

func (cluster *Cluster) ReloadStagingScript() error {
	var script string
	var err error
	var content []byte

	filename := "staging_refresh.sh"
	template := "scripts/" + filename

	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModExternalScript, config.LvlInfo, "Reload staging script")

	script = cluster.Conf.WorkingDir + "/" + cluster.Name + "/" + filename

	if cluster.Conf.WithEmbed == "ON" {
		content, err = share.EmbededDbModuleFS.ReadFile(template)
	} else {
		content, err = os.ReadFile(cluster.Conf.ShareDir + "/" + template)
	}

	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModExternalScript, config.LvlErr, "Error reading default staging script. %s", err)
		return err
	}

	os.Remove(script)

	err = os.WriteFile(script, content, 0755)
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModExternalScript, config.LvlErr, "Error writing default staging script. %s", err)
		return err
	}

	return nil
}

func (cluster *Cluster) RefreshStaging(source *Cluster, masterGTIDList string) error {
	var err error

	if !cluster.Conf.TopologyStaging {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModExternalScript, config.LvlInfo, "Refresh staging not enabled")
		return nil
	}

	if cluster.IsRefreshStaging {
		return nil
	}

	if cluster.StagingServer == nil || cluster.StagingServer.State != stateUnconn {
		for _, srv := range cluster.Servers {
			if srv.State == stateUnconn {
				cluster.SetStagingServer(srv)
				break
			}
		}
	}

	bcksrv := source.GetBackupServer()
	if cluster == source {
		if bcksrv != nil && !bcksrv.HasBackupLogicalCookie() {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "[STAGING] Current master has no backup. Create logical backup for refresh staging on %s", bcksrv.URL)

			err = bcksrv.JobBackupLogical(context.Background())
			if err != nil {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "ERROR", "Create logical backup for refresh staging on %s failed: %s", bcksrv.URL, err)
				return err
			}
		}
	}

	cluster.IsNeedStagingChange = true
	cluster.IsRefreshStaging = true
	defer func() {
		cluster.IsRefreshStaging = false
	}()

	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModExternalScript, config.LvlInfo, "Refresh staging initiated")

	if cluster.Conf.TopologyStagingRefreshScript != "" {
		return cluster.RefreshStagingScript()
	}

	NB_SLAVES := len(cluster.GetSlaves())

	if NB_SLAVES == 2 {
		STG := cluster.GetSlaveByIndex(0)

		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "[STAGING] Refresh staging initiated")

		if err := cluster.waitStagingReplicaInSync(STG.URL); err != nil {
			return err
		}
		if STG, err = cluster.stagingServerByURL(STG.URL); err != nil {
			return err
		}
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "[STAGING] Stopping slave %s replication", STG.Name)
		STG.ReplicationLink().Stop(LinkByStaging)

		// Wait until the slave is stopped
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "[STAGING] Waiting for slave %s to stop replication", STG.URL)
		waitstart := time.Now()
		for STG.State == stateSlave {
			if waitstart.Add(60 * time.Second).Before(time.Now()) {
				err = fmt.Errorf("timeout waiting for slave %s to stop replication", STG.URL)
				return err
			}

			time.Sleep(1 * time.Second)
		}

		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "[STAGING] Slave %s replication stopped", STG.URL)

		fileio, err := os.OpenFile(STG.Datadir+"/replications.json", os.O_RDWR|os.O_CREATE, 0644)
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Error opening replication info file: %s", err)
		} else {
			defer fileio.Close()
			encoder := json.NewEncoder(fileio)
			encoder.SetIndent("", "\t")
			err = encoder.Encode(STG.NativeReplications().Rows())
			if err != nil {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Error encoding replication info: %s", err)
			} else {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Replication info saved to %s", fileio.Name())
			}
		}

		_, err = STG.ReplicationLink().Remove(LinkByStaging)
		if err != nil {
			return err
		}

		waitstart = time.Now()
		for STG.State != stateUnconn {
			if waitstart.Add(60 * time.Second).Before(time.Now()) {
				err = fmt.Errorf("timeout waiting for slave %s to be reset", STG.URL)
				return err
			}

			time.Sleep(1 * time.Second)
		}

		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "[STAGING] Slave %s is now STANDALONE", STG.URL)
	} else if NB_SLAVES == 1 {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "[STAGING] Picking a slave and standalone")

		STG := cluster.StagingServer
		if STG == nil {
			STG, err = cluster.GetStandaloneServerByIndex(0)
			if err != nil {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Error getting standalone server: %s", err)
				return err
			}
		}

		if STG == nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "No standalone server found")
			return fmt.Errorf("no standalone server found")
		}

		SL := cluster.GetSlaveByIndex(0)
		if SL == nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "No slave server found")
			return fmt.Errorf("no slave server found")
		}

		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "[STAGING] Switching staging from STANDALONE %s to SLAVE %s", STG.URL, SL.URL)
		if err := cluster.waitStagingReplicaInSync(SL.URL); err != nil {
			return err
		}
		if SL, err = cluster.stagingServerByURL(SL.URL); err != nil {
			return err
		}
		if STG, err = cluster.stagingServerByURL(STG.URL); err != nil {
			return err
		}
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "[STAGING] Stopping slave %s replication", SL.URL)

		SL.ReplicationLink().Stop(LinkByStaging)

		// Wait until the slave is stopped
		waitstart := time.Now()
		for SL.State == stateSlave {
			if waitstart.Add(60 * time.Second).Before(time.Now()) {
				err = fmt.Errorf("timeout waiting for slave %s to stop replication", SL.URL)
				return err
			}

			time.Sleep(1 * time.Second)
		}
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "[STAGING] Slave %s replication stopped", SL.URL)

		fileio, err := os.OpenFile(SL.Datadir+"/replications.json", os.O_RDWR|os.O_CREATE, 0644)
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Error opening replication info file: %s", err)
		} else {
			defer fileio.Close()
			encoder := json.NewEncoder(fileio)
			encoder.SetIndent("", "\t")
			err = encoder.Encode(SL.NativeReplications().Rows())
			if err != nil {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Error encoding replication info: %s", err)
			} else {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Replication info saved to %s", fileio.Name())
			}
		}

		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "[STAGING] Resetting master position on slave %s", SL.URL)
		SL.ReplicationLink().Stop(LinkByStaging)
		_, err = SL.ReplicationLink().Remove(LinkByStaging)
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Error resetting slave: %s", err)
			return err
		}

		waitstart = time.Now()
		for SL.State != stateUnconn {
			if waitstart.Add(60 * time.Second).Before(time.Now()) {
				err = fmt.Errorf("timeout waiting for slave %s to be reset", SL.URL)
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Error resetting slave: %s", err)
				return err
			}

			time.Sleep(1 * time.Second)
		}
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "[STAGING] Slave %s is now STANDALONE", SL.URL)

		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "[STAGING] Restoring STANDALONE %s as SLAVE", STG.URL)

		// Set as read only
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "[STAGING] Setting STANDALONE %s to read only", STG.URL)
		STG.SetReadOnly()

		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "[STAGING] Resetting master position on standalone %s", STG.URL)
		_, err = STG.ResetMaster()
		if err != nil {
			return err
		}

		// The standalone is reloaded from the staging master's own backup, never the parent's
		// (#2124): the parent's backup holds the master's position before its reload, the
		// standalone then asked the master for the whole restore again (preprod
		// belair-staging-test: db2 loaded belair's backup, then replayed db1's restore,
		// 2895224983-11130737-390..777). After a reseed from the parent, a fresh backup of the
		// master is taken first: it holds the reloaded data and the master's position in every
		// domain. The reseed is prepared and the monitor runs it (the tick's logical reseed
		// dispatch); the refresh waits for its end with no timer, a load can take days. The
		// wait below is only for the replication to start.
		ctx := context.Background()
		if cluster != source {
			cmaster := cluster.GetMaster()
			if cmaster == nil {
				return fmt.Errorf("no master on %s to back up before reloading %s", cluster.Name, STG.URL)
			}
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "[STAGING] Logical backup of %s, reloaded from %s, before reloading %s", cmaster.URL, source.Name, STG.URL)
			if err = cmaster.JobBackupLogical(ctx); err != nil {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "ERROR", "Logical backup of %s for refresh staging failed: %s", cmaster.URL, err)
				return err
			}
		}
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "[STAGING] Reseed standalone %s from %s's backup", STG.URL, cluster.Name)
		started := time.Now().UnixNano()
		err = STG.JobReseedLogicalBackup(ctx, "default")
		if err == nil {
			err = cluster.waitReseedEnd(STG.URL, started)
		}
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "ERROR", "Reseed logical for refresh staging on %s failed: %s", STG.URL, err)
			return err
		}
		if STG, err = cluster.stagingServerByURL(STG.URL); err != nil {
			return err
		}

		waitstart = time.Now()
		for STG.State != stateSlave && STG.State != stateSlaveLate {
			if waitstart.Add(60 * time.Second).Before(time.Now()) {
				err = fmt.Errorf("timeout waiting for standalone %s to be reseeded", STG.URL)
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, "ERROR", "Reseed logical for refresh staging on %s failed: %s", STG.URL, err)
				return err
			}

			time.Sleep(1 * time.Second)
		}

		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "[STAGING] Standalone %s is now a slave", STG.URL)

		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "[STAGING] Refresh staging completed")
	}

	return nil
}

func (cluster *Cluster) RefreshStagingScript() error {
	script := cluster.Conf.TopologyStagingRefreshScript

	if _, err := os.Stat(script); os.IsNotExist(err) {
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModExternalScript, config.LvlErr, "Error checking script %s: %s", script, err)
			return err
		}
	}

	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModExternalScript, config.LvlInfo, "Run refresh staging script %s", script)

	cmd := exec.Command(script)
	cmd.Env = cluster.GetExecEnv()
	stdoutIn, err := cmd.StdoutPipe()
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModExternalScript, config.LvlErr, "Failed refresh staging command : %s %s", cmd.Path, err)
		return err
	}
	stderrIn, err := cmd.StderrPipe()
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModExternalScript, config.LvlErr, "Failed refresh staging command : %s %s", cmd.Path, err)
		return err
	}

	if err := cmd.Start(); err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModExternalScript, config.LvlErr, "Failed refresh staging command : %s %s", cmd.Path, err)
		return err
	}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		cluster.CopyLogs(stdoutIn, config.ConstLogModTask, config.LvlInfo, "staging")
		wg.Done()
	}()

	go func() {
		cluster.CopyLogs(stderrIn, config.ConstLogModTask, config.LvlInfo, "staging")
		wg.Done()
	}()

	wg.Wait()

	err = cmd.Wait()
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModExternalScript, config.LvlErr, "%s\n", err)
		return err
	}

	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModExternalScript, config.LvlInfo, "Refresh staging script completed")

	return nil
}

func (cluster *Cluster) PostDetachStaging(host, port, newstate, oldstate string) error {
	if cluster.Conf.TopologyStaging && cluster.Conf.TopologyStagingPostDetachScript != "" {
		script := cluster.Conf.TopologyStagingPostDetachScript

		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModExternalScript, config.LvlInfo, "Run post detach staging script %s", script)

		cmd := exec.Command(script, cluster.Name, host, port, newstate, oldstate, cluster.GetDbUser(), cluster.GetDbPass())
		cmd.Env = cluster.GetExecEnv()
		stdoutIn, _ := cmd.StdoutPipe()
		stderrIn, _ := cmd.StderrPipe()

		if err := cmd.Start(); err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModExternalScript, config.LvlErr, "Failed post detach command : %s %s", cmd.Path, err)
			return err
		}

		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			cluster.CopyLogs(stdoutIn, config.ConstLogModTask, config.LvlInfo, "staging")
			wg.Done()
		}()

		go func() {
			cluster.CopyLogs(stderrIn, config.ConstLogModTask, config.LvlInfo, "staging")
			wg.Done()
		}()

		wg.Wait()

		err := cmd.Wait()
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModExternalScript, config.LvlErr, "%s\n", err)
			return err
		}
	}
	return nil
}

func (cluster *Cluster) AddProxyToStagingHosts(prx DatabaseProxy) {
	if prx == nil {
		return
	}

	prx.SetStaging(true)

	if cluster.Conf.StagingProxyHosts == "" {
		cluster.Conf.StagingProxyHosts = prx.GetName()
	} else {
		cluster.Conf.StagingProxyHosts = cluster.Conf.StagingProxyHosts + "," + prx.GetName()
	}
}

func (cluster *Cluster) DelProxyFromStagingHosts(prx DatabaseProxy) {
	prx.SetStaging(false)

	// Remove from staging hosts
	cluster.Conf.StagingProxyHosts = misc.RemoveFromList(cluster.Conf.StagingProxyHosts, prx.GetName())
}

func (cluster *Cluster) GetStagingProxyHosts() []string {
	if cluster.Conf.StagingProxyHosts == "" {
		return []string{}
	}
	return strings.Split(cluster.Conf.StagingProxyHosts, ",")
}

// mariadbDumpWritesAccounts reports whether MariaDB dump options write the accounts as
// statements (--system=all or a list holding users), and leave their tables out of the dump.
// Another --system value (timezones, plugins, ...) dumps the account tables as data.
func mariadbDumpWritesAccounts(dumpOptions string) bool {
	for _, opt := range strings.Fields(dumpOptions) {
		if !strings.HasPrefix(opt, "--system=") {
			continue
		}
		for _, v := range strings.Split(strings.TrimPrefix(opt, "--system="), ",") {
			if v == "all" || v == "users" {
				return true
			}
		}
	}
	return false
}

// reseedGTIDSlavePos is the gtid_slave_pos of a MariaDB server seeded from a backup at pos:
// the backup's GTID for the domains the backup carries, current's for the other domains.
func reseedGTIDSlavePos(pos string, current *gtid.List) string {
	slavePos := *gtid.NewList(pos)
	backupDomains := make(map[uint64]bool)
	for _, g := range slavePos {
		backupDomains[g.DomainID] = true
	}
	if current != nil {
		for _, g := range *current {
			if !backupDomains[g.DomainID] {
				slavePos = append(slavePos, g)
			}
		}
	}
	return slavePos.Sprint()
}

// setSeedGTIDSlavePos positions a MariaDB server seeded from a backup at pos and returns the
// gtid_slave_pos it set: the backup's domains from the backup, every other domain from the
// server's live gtid_current_pos, as the parent seed always merged them (CurrentGtid.Merge).
// gtid_current_pos, not gtid_slave_pos: it holds the server's own binlog domain, which a child
// cluster's master has (its provisioning and its restore are written there) and without which
// gtid_strict_mode refuses the set (error 1948, MDEV-24234); the source accepts a position
// with domains it does not have, as a multi-source replica's (#2124).
func (server *ServerMonitor) setSeedGTIDSlavePos(pos string) (string, string, error) {
	current, logs, err := dbhelper.GetVariableByName(server.Conn, "GTID_CURRENT_POS", server.DBVersion)
	if err != nil {
		return "", logs, err
	}
	value := reseedGTIDSlavePos(pos, gtid.NewList(current))
	logs, err = server.ReplicationLink().SetPosition(Position{GTID: value}, LinkByReseed)
	return value, logs, err
}

// parentReseedRefused is ReseedFromParentCluster refusing before it touches the target: no
// backup, a dump it cannot position, no parent master, a reseed already running. The caller
// that stopped the parent channel to compare positions (freshenParentBackup) starts it again.
type parentReseedRefused struct{ error }

func (e parentReseedRefused) Unwrap() error { return e.error }

func (cluster *Cluster) ReseedFromParentCluster(parent *Cluster, target *ServerMonitor, masterGTIDList string) (string, error) {
	var err error
	var logs, masterCurrentGTID string

	if parent == nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Parent cluster cannot be nil")
		return "", parentReseedRefused{fmt.Errorf("parent cluster cannot be nil")}
	}

	backtype := parent.Conf.BackupLogicalType

	if target == nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "No target server found")
		return "", parentReseedRefused{fmt.Errorf("no target server found")}
	}

	// The parent's logical backup is the only source (#1989): checked before anything
	// is touched, with an error naming what is missing.
	backupfile, bcksrv, err := parent.ParentLogicalBackup()
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Reseed of %s from parent cluster %s refused: %s", cluster.Name, parent.Name, err)
		return "", parentReseedRefused{err}
	}
	// the cheap refusals first: a refused seed never pays the decrypt of a large encrypted dump
	pmaster := parent.GetMaster()
	if pmaster == nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "No master server found")
		return "", parentReseedRefused{fmt.Errorf("no master server found")}
	}

	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModExternalScript, config.LvlInfo, "Refresh data from parent cluster initiated")

	if target.HasAnyReseedingState() {
		return "", parentReseedRefused{fmt.Errorf("Server is in reseeding state by %s", target.IsReseeding)}
	}

	// an encrypted backup (backup-encryption) is decrypted into an owner-only temporary copy for the
	// seed, the way a reseed opens it (resolveRestoreArtifactPath), removed when the seed ends
	resolved, cleanupArtifact, err := bcksrv.resolveRestoreArtifactPath(backupfile)
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Reseed of %s from parent cluster %s refused: the encrypted backup %s cannot be opened: %s", cluster.Name, parent.Name, backupfile, err)
		return "", parentReseedRefused{fmt.Errorf("parent backup %s cannot be opened: %w", backupfile, err)}
	}
	defer cleanupArtifact()
	backupfile = resolved
	// a dump that stops and starts replication with its position as a comment would start
	// the channel from the old position: refused before the channel is stopped or repointed
	if backtype == config.ConstBackupLogicalTypeMysqldump {
		if unpositioned, derr := dumpStartsReplicationUnpositioned(backupfile); derr == nil && unpositioned {
			return "", parentReseedRefused{errDumpStartsUnpositioned(backupfile)}
		}
	}

	task := "reseed" + parent.Conf.BackupLogicalType
	target.SetInReseedBackup(task)
	defer func() {
		if target.HasReseedingState(task) {
			target.SetInReseedBackup("")
		}
	}()

	// Stamp the real start time now, before the potentially slow work below
	// (StopSlaveChannel, ChangeMaster) -- but only for a type the dispatch
	// below actually executes. Stamping unconditionally here would risk
	// leaving an unsupported type stuck at "processing" forever, since the
	// dispatch below has no case for it; only stamp when we know a terminal
	// call is guaranteed to follow, without changing what counts as a
	// supported type. No JobInsertTask call anywhere in this function, so
	// there is no DB row either way.
	if backtype == config.ConstBackupLogicalTypeMysqldump || backtype == config.ConstBackupLogicalTypeMydumper {
		target.JobsUpdateStateRuntimeOnly(task, "processing", 1, 0)
	}

	//Delete wait logical backup cookie
	target.DelWaitLogicalBackupCookie()

	// The channel from the parent's master carries the PARENT's replication-source-name,
	// the same name on both sides: the parent adopts the child master through it
	// (AddChildServers). The child's own replication-source-name names its internal
	// channel (child master to child replicas) and must differ.
	channel := parent.Conf.MasterConn
	if target.IsMaster() {
		// Set replication master to current master if not PITR
		logs, err = target.ReplicationChannelLink(channel).Stop(LinkByReseed)
		if err != nil {
			cluster.LogSQL(logs, err, target.URL, "Rejoin", config.LvlErr, "Failed stop slave on server: %s %s", target.URL, err)
		}

		changeOpt := parent.GetChangeMasterBaseOptForSlave(target, pmaster, false)
		changeOpt.Channel = channel
		changeOpt.Mode = "SLAVE_POS"

		if target.DBVersion.IsMySQLOrPercona() {
			if target.HasMySQLGTID() {
				changeOpt.Mode = "MASTER_AUTO_POSITION"
			} else {
				changeOpt.Mode = "POSITIONAL"
			}
		}

		target.ReplicationLink().ChangeSource(SourceOf(changeOpt), changeOpt, LinkByReseed) // Ignore error
	}

	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "Receive reseed logical backup %s request for server: %s", backtype, target.URL)

	if backtype == config.ConstBackupLogicalTypeMysqldump {
		// a splitdump (#2011): the Go splitdump loader, schema then data, the GTID from
		// its metadata, as a logical reseed does; ColumnStore conversion included (#2010)
		meta := bcksrv.LastBackupMeta.Logical
		split, _ := isSplitDumpDir(backupfile)
		if split {
			// a ColumnStore child (#2015): the restore feeds replplugin-columnstore its
			// ColumnStore tables' rows, the plugin streams the binlog after it
			feed := cluster.HasConfigTopoColumnstore() && target.IsMaster()
			if feed {
				if err := cluster.startColumnstoreChild(parent, target, channel, backupfile); err != nil {
					cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "ColumnStore child %s: %s", cluster.Name, err)
					return "", fmt.Errorf("ColumnStore child preparation: %w", err)
				}
			}
			// cancellable through job-cancel/<task>, as a replica's logical reseed
			restoreCtx, cancelRestore := context.WithCancel(context.Background())
			target.registerJobCancel(task, cancelRestore)
			err = target.reseedMysqldumpWithMetadata(restoreCtx, backupfile, false, meta)
			target.clearJobCancel(task)
			cancelRestore()
			if feed {
				if ferr := cluster.finishColumnstoreChild(target, channel, backupfile, err == nil); ferr != nil && err == nil {
					err = fmt.Errorf("ColumnStore child: %w", ferr)
				}
			}
		} else {
			// Without a split user, the parent's accounts are in the dump: as mysql table data on
			// MySQL/Percona, or on MariaDB without --system=all or users, which the restore would
			// load over the child's own. A MariaDB dump with --system=all or users writes them as
			// statements, left out of a restore without restore-user
			// (reseedMysqldumpSystemReplaySource). The backup metadata does not record the dump
			// options: the parent's are read.
			if meta != nil && !meta.SplitUser && !(target.IsMariaDB() && mariadbDumpWritesAccounts(parent.getDumpParameter())) {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "Reseed mysqldump with no split user is not supported")
				target.JobsUpdateStateRuntimeOnly(task, "Reseed mysqldump with no split user is not supported", 5, 1)
				return "", fmt.Errorf("Reseed mysqldump with no split user is not supported")
			}
			// cancellable through job-cancel/<task>, as a replica's logical reseed
			restoreCtx, cancelRestore := context.WithCancel(context.Background())
			target.registerJobCancel(task, cancelRestore)
			err = target.JobReseedMysqldump(restoreCtx, backupfile, false)
			target.clearJobCancel(task)
			cancelRestore()
			// MariaDB: the dump writes the parent's position as a comment only, so the target keeps
			// its old gtid_slave_pos and its channel would resume from it. It takes the backup's GTID
			// for the domains the backup has, and keeps the other domains it replicates.
			if err == nil && target.IsMariaDB() {
				// an older backup that starts replication itself from the position it sets
				// (--apply-slave-statements with an active position) set gtid_slave_pos and started
				// the channel: the server refuses another set while it runs (error 1198)
				dumpStarted, derr := dumpStartsReplication(backupfile)
				if derr != nil {
					cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlWarn, "Can not read the replication statements of %s: %s", backupfile, derr)
				}
				if dumpStarted {
					cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "Reseed from parent cluster: gtid_slave_pos of %s set by the restored dump %s, which started replication", target.URL, backupfile)
				} else if pos, _, _ := logicalReseedPosition(target.logicalRestorePosition.Load(), meta); pos != "" {
					// the restore replaced only the data of the backup's domains: the others are
					// the server's (setSeedGTIDSlavePos). Only the managed channel was stopped
					// before the load (JobReseedMysqldump): another channel running on the target
					// refuses the set (error 1198). err, not a local: a seed whose position is not
					// set fails, its channel would resume from the old position
					if masterGTIDList, logs, err = target.setSeedGTIDSlavePos(pos); err != nil {
						cluster.LogSQL(logs, err, target.URL, "Reseed", config.LvlErr, "Failed to set gtid_slave_pos on %s: %s", target.URL, err)
					} else {
						cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "Reseed from parent cluster: gtid_slave_pos of %s set to %s (backup %s)", target.URL, masterGTIDList, pos)
					}
				}
			}
		}
	} else if backtype == config.ConstBackupLogicalTypeMydumper {
		// the data only: the staging cluster keeps its own accounts and system tables
		err = target.JobReseedMyLoaderFromParent(backupfile)
		meta, err2 := cluster.JobMyLoaderParseMeta(backupfile)
		if err2 != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "MyLoader metadata parsing: %s", err2)
			err = err2
		} else {
			// Set GTID position for MariaDB
			if target.IsMariaDB() && (target.HaveMariaDBGTID || (target.IsMaster() && target.SlaveGtid != nil && target.SlaveGtid.Sprint() != "")) {
				if target.IsMaster() {
					metaGTID := gtid.NewList(meta.BinLogUuid)
					newGTID := target.SlaveGtid.Merge(*metaGTID)
					newCurrentGTID := target.CurrentGtid.Merge(*metaGTID)
					masterGTIDList = newGTID.Sprint()
					masterCurrentGTID = newCurrentGTID.Sprint()
				}
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "Starting slave with mydumper metadata with GTID %s, meta %s", masterGTIDList, meta.BinLogUuid)
				target.ExecQueryNoBinLog("SET GLOBAL gtid_slave_pos='"+masterGTIDList+"'", time.Second)
			}
		}
	} else {
		return "", fmt.Errorf("Unknown backup type %s", backtype)
	}

	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "Error reseed %s on %s: %s", backtype, target.URL, err.Error())
		target.MarkReseedFailed(err)
		target.JobsUpdateStateRuntimeOnly(task, err.Error(), 5, 1)
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlErr, "Reseed logical backup %s from parent cluster failed on %s", backtype, target.URL)
		if target.IsMaster() {
			// the load is incomplete: the parent's changes must not land on part of the data,
			// the channel stays stopped and says so (WARN0252) until a reseed ends
			target.markReseedStoppedLinks([]string{channel}, fmt.Sprintf("reseed from parent cluster %s failed, the data is incomplete: reseed again", parent.Name))
		}
		return "", err
	}

	// an analytic child (CDC_CORE.md): its chosen tables made by its destination plugin and
	// handed to it before the channel starts, which then ignores them
	if target.IsMaster() && cluster.HasAnalyticChild() {
		if err := cluster.prepareAnalyticChild(parent, target, channel); err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Analytic child %s: %s", cluster.Name, err)
			target.MarkReseedFailed(err)
			target.JobsUpdateStateRuntimeOnly(task, err.Error(), 5, 1)
			target.markReseedStoppedLinks([]string{channel}, fmt.Sprintf("analytic child %s not prepared, its tables would replicate natively: %s", cluster.Name, err))
			return "", fmt.Errorf("analytic child preparation: %w", err)
		}
	}

	target.JobsUpdateStateRuntimeOnly(task, "Reseed completed", 3, 1)

	if target.IsMaster() {
		_, err2 := target.ReplicationChannelLink(channel).Start(LinkByReseed)
		if err2 != nil {
			cluster.LogSQL(logs, err, target.URL, "Rejoin", config.LvlErr, "Failed start slave on server: %s %s", target.URL, err)
		} else {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "Start slave on %s", target.URL)
		}
	}

	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "Reseed logical backup %s from parent cluster completed on %s", backtype, target.URL)

	return masterCurrentGTID, nil
}

// stagingServerByURL reads the server at url again after a long wait of the refresh: a
// configuration reload rebuilds the ServerMonitor, the one held before the wait no longer
// follows the server.
func (cluster *Cluster) stagingServerByURL(url string) (*ServerMonitor, error) {
	if sv := cluster.GetServerFromURL(url); sv != nil {
		return sv, nil
	}
	return nil, fmt.Errorf("server %s is no longer in %s", url, cluster.Name)
}

// waitReseedEnd waits, with no timer, for the logical reseed of the server at url, prepared at
// started (unix-nanos), to end: the monitor runs it, running it here too made two restores
// write the same tables of db3.belair-staging-test at once. Its error when it failed.
func (cluster *Cluster) waitReseedEnd(url string, started int64) error {
	for {
		sv := cluster.GetServerFromURL(url)
		if sv == nil {
			return fmt.Errorf("server %s is no longer in %s", url, cluster.Name)
		}
		if !sv.HasAnyReseedingState() {
			if failed := sv.ReseedFailedSince(started); failed != "" {
				return fmt.Errorf("reseed of %s failed: %s", url, failed)
			}
			return nil
		}
		time.Sleep(time.Second)
	}
}

// waitStagingReplicaInSync waits for the replica at url to reach its master's position, read
// once when the wait starts, before the staging refresh detaches it (waitReplicaReachTarget,
// WaitSyncToTarget turns: a fixed target and a result). The state Slave was not enough: a
// replica at Slave, 2 s behind, was detached 660 MB short. It replays the restore through the
// master's binlog for as long as that takes, no timer (a restore can take days; 2 minutes
// stopped the creation of a staging cluster seeded from an 858 MB backup). Its progress is the
// creation's step; it stops when the replica's state is not Slave or SlaveLate any more, when
// its replication threads are stopped or in error (replicaWaitStopped), when the replica is
// gone, or on an SQL error of the wait. Never on a position that does not move: one long
// transaction, a delayed replica or parallel retries keep it still for good reasons.
func (cluster *Cluster) waitStagingReplicaInSync(url string) error {
	master := cluster.GetMaster()
	if master == nil {
		return fmt.Errorf("no master on %s: replica %s cannot be checked before it is detached", cluster.Name, url)
	}
	target, err := master.ReadReplicationTarget()
	if err != nil {
		return fmt.Errorf("position of %s before replica %s is detached: %w", master.URL, url, err)
	}
	logged := false
	broken := ""
	reached, err := cluster.waitReplicaReachTarget(url, target, func(slave *ServerMonitor) bool {
		if slave.State != stateSlave && slave.State != stateSlaveLate {
			broken = slave.State
			return false
		}
		step := fmt.Sprintf("replica %s catching up before it is detached", url)
		if sc := cluster.GetStagingCreation(); sc != nil && !sc.Done && sc.Error == "" && sc.Step != step {
			cluster.SetStagingCreation(StagingCreation{Kind: sc.Kind, Parent: sc.Parent, Step: step})
		}
		if !logged {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Staging seed of %s: waiting for replica %s to reach %s before it is detached", cluster.Name, url, target)
			logged = true
		}
		return true
	})
	switch {
	case err != nil:
		return fmt.Errorf("replica %s cannot be checked before it is detached: %w", url, err)
	case reached:
		return nil
	case broken != "":
		return fmt.Errorf("replica %s is %s, its replication broken: it cannot be detached as the staging server", url, broken)
	default:
		return fmt.Errorf("replica %s is no longer in %s", url, cluster.Name)
	}
}

// freshenParentBackup makes sure a reseed never takes the parent's domain back (#2124). A child
// or staging master that already replicated its parent holds in its binlog later GTIDs of the
// parent's domain than an older parent backup: reloaded, the channel resumes before them and
// gtid_strict_mode refuses to binlog them (1950, preprod belair-staging-test: backup at
// 4-53070043-3245370, db1 at 4-53070043-3441701); RESET MASTER would break its replicas. So the
// parent channel is stopped first (the child's position freezes), the child's gtid_binlog_pos is
// compared per domain with the backup's position, and when the backup is behind, a fresh logical
// backup of the parent is taken: its position is past the frozen one, the domain only moves
// forward. A new child (creation) has none of the parent's domain: nothing to do. MariaDB only
// (domain-based GTID); the parent channel is started again when it stops on an error. stopped:
// the parent channel was stopped and left so, for the reseed to start again.
func (cluster *Cluster) freshenParentBackup(parent *Cluster, cmaster *ServerMonitor) (stopped bool, err error) {
	if parent == nil || !cmaster.IsMariaDB() || cmaster.Conn == nil {
		return false, nil
	}
	_, bcksrv, err := parent.ParentLogicalBackup()
	if err != nil || bcksrv == nil || bcksrv.LastBackupMeta.Logical == nil {
		return false, nil // ReseedFromParentCluster refuses with its own reason
	}
	channel := parent.Conf.MasterConn
	if logs, err := cmaster.ReplicationChannelLink(channel).Stop(LinkByStaging); err != nil {
		cluster.LogSQL(logs, err, cmaster.URL, "Reseed", config.LvlErr, "Failed stop slave %s on %s: %s", channel, cmaster.URL, err)
	}
	stopped = true
	restart := func() {
		if logs, err := cmaster.ReplicationChannelLink(channel).Start(LinkByStaging); err != nil {
			cluster.LogSQL(logs, err, cmaster.URL, "Reseed", config.LvlErr, "Failed start slave %s on %s: %s", channel, cmaster.URL, err)
		}
	}
	held, _, err := dbhelper.GetVariableByName(cmaster.Conn, "GTID_BINLOG_POS", cmaster.DBVersion)
	if err != nil {
		restart()
		return false, fmt.Errorf("gtid_binlog_pos of %s: %w", cmaster.URL, err)
	}
	backupPos := bcksrv.LastBackupMeta.Logical.BinLogGtid
	behind := parentBackupBehind(backupPos, held)
	if behind == "" {
		return true, nil
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo,
		"Reseed of %s from %s: the parent backup is behind (%s), taking a fresh logical backup of %s on %s", cmaster.URL, parent.Name, behind, parent.Name, bcksrv.URL)
	if err := bcksrv.JobBackupLogical(context.Background()); err != nil {
		restart()
		return false, fmt.Errorf("fresh logical backup of %s on %s: %w", parent.Name, bcksrv.URL, err)
	}
	if meta := bcksrv.LastBackupMeta.Logical; meta == nil || parentBackupBehind(meta.BinLogGtid, held) != "" {
		restart()
		return false, fmt.Errorf("the fresh backup of %s is still behind %s's position %s in the parent's domain", parent.Name, cmaster.URL, held)
	}
	return true, nil
}

// parentBackupBehind names the first domain where held (a child's gtid_binlog_pos) is past the
// parent backup's position, "" when the backup is at or past it in every domain it has.
func parentBackupBehind(backupPos, held string) string {
	if backupPos == "" {
		return ""
	}
	have := gtid.NewList(held)
	for _, b := range *gtid.NewList(backupPos) {
		for _, h := range *have {
			if h.DomainID == b.DomainID && h.SeqNo > b.SeqNo {
				return fmt.Sprintf("domain %d: backup at %d, server at %d", b.DomainID, b.SeqNo, h.SeqNo)
			}
		}
	}
	return ""
}

// unfinishedParentBackup says why the last logical backup cannot seed a child, "" when it can:
// a run that failed, or still runs, has left its partial output in the backup's place (a split
// dump directory or a single file rewritten in place, its GTID written at the end of the dump
// by MariaDB), and the type's cookie of an earlier backup still says a backup exists. A
// restore of it loads part of the parent's data and sets no position. No metadata yet (a
// fresh monitor) is not a refusal: the files and the cookie decide, as before.
func unfinishedParentBackup(meta *backupmgr.BackupMetadata) string {
	if meta == nil || meta.Id == 0 || meta.Completed {
		return ""
	}
	if meta.EndTime.IsZero() {
		return fmt.Sprintf("started at %s has not ended", meta.StartTime.Format(time.RFC3339))
	}
	return fmt.Sprintf("started at %s did not complete", meta.StartTime.Format(time.RFC3339))
}

// ParentLogicalBackup returns the logical backup a child cluster (staging) is seeded
// from: the file or directory of this cluster's backup-logical-type on its backup
// server. An error names what is missing (#1989): no backup server, no logical backup
// taken, a type the reseed cannot load, or the file gone from disk.
func (cluster *Cluster) ParentLogicalBackup() (string, *ServerMonitor, error) {
	bcksrv := cluster.GetBackupServer()
	if bcksrv == nil {
		return "", nil, fmt.Errorf("parent cluster %s has no backup server", cluster.Name)
	}
	if !bcksrv.HasBackupLogicalCookie() {
		return "", bcksrv, fmt.Errorf("parent cluster %s has no logical backup on %s: run a logical backup first", cluster.Name, bcksrv.URL)
	}
	// the type's cookie outlives a failed run: the files in place are that run's partial output
	bcksrv.backupMetaMutex.Lock()
	unfinished := unfinishedParentBackup(bcksrv.LastBackupMeta.Logical)
	bcksrv.backupMetaMutex.Unlock()
	if unfinished != "" {
		return "", bcksrv, fmt.Errorf("parent cluster %s: the last logical backup on %s %s: run a logical backup that completes first", cluster.Name, bcksrv.URL, unfinished)
	}
	var dest string
	switch cluster.Conf.BackupLogicalType {
	case config.ConstBackupLogicalTypeMysqldump, "script":
		dest = "mysqldump.sql.gz"
		// a splitdump parent backs up into a directory (#2011, preprod belair); the
		// single file is the fallback when the directory is not there
		if cluster.Conf.BackupMysqldumpSplitDump {
			if st, err := os.Stat(bcksrv.GetMyBackupDirectory() + "splitdump"); (err == nil && st.IsDir()) || fileExists(bcksrv.GetMyBackupDirectory()+"splitdump.tar.enc") {
				dest = "splitdump"
			}
		}
	case config.ConstBackupLogicalTypeMydumper:
		dest = "mydumper"
	default:
		return "", bcksrv, fmt.Errorf("parent cluster %s backup-logical-type %q cannot seed a child cluster (mysqldump or mydumper)", cluster.Name, cluster.Conf.BackupLogicalType)
	}
	// the backup in clear or encrypted (backup-encryption: .enc, a directory .tar.enc): the seed
	// opens it through resolveRestoreArtifactPath, as a reseed does
	backupfile := bcksrv.GetMyBackupDirectory() + dest
	if !restoreArtifactExists(backupfile) {
		return "", bcksrv, fmt.Errorf("parent cluster %s logical backup %s not found (in clear or encrypted)", cluster.Name, backupfile)
	}
	return backupfile, bcksrv, nil
}

// SeedFromParent copies the parent's data into this staging cluster (the "Bootstrap
// Staging From Parent" action, and the last step of create-staging, #1988): the
// master is reseeded from the parent's logical backup and keeps replicating from the
// parent, the first replica waits to be in sync, then the staging refresh detaches it
// and a logical backup of the staging master is started. Every stop returns its
// reason.
func (cluster *Cluster) SeedFromParent(parent *Cluster) error {
	return cluster.seedFromParent(parent, true)
}

// SeedChildFromParent copies the parent's data into a child cluster (create-child,
// #1997): the same reseed of the master, which keeps replicating from the parent and
// passes the data on to its replicas, every replica in sync, no detach.
func (cluster *Cluster) SeedChildFromParent(parent *Cluster) error {
	return cluster.seedFromParent(parent, false)
}

func (cluster *Cluster) seedFromParent(parent *Cluster, staging bool) error {
	cmaster := cluster.GetMaster()
	if cmaster == nil {
		return fmt.Errorf("no master on %s", cluster.Name)
	}
	// an analytic child of index mode holds its indexes only: no backup of the parent restored,
	// no channel from it, each index filled by its own init (seedAnalyticIndexChild)
	if !staging && cluster.analyticIndexMode() {
		if err := cluster.seedAnalyticIndexChild(parent, cmaster); err != nil {
			return fmt.Errorf("index-mode seed of %s from %s: %w", cmaster.URL, parent.Name, err)
		}
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Seed of index-mode child %s from %s: no backup restored, no channel, its %d indexes fill themselves", cluster.Name, parent.Name, len(cluster.Conf.ReplicationPluginIndexList()))
		return nil
	}
	parentStopped, err := cluster.freshenParentBackup(parent, cmaster)
	if err != nil {
		return fmt.Errorf("reseed of %s from %s: %w", cmaster.URL, parent.Name, err)
	}
	masterGTIDList, err := cluster.ReseedFromParentCluster(parent, cmaster, "") // the master combines its GTID list with the parent's
	if refused := (parentReseedRefused{}); parentStopped && errors.As(err, &refused) {
		// nothing was loaded: the parent channel freshenParentBackup stopped runs again
		if logs, serr := cmaster.ReplicationChannelLink(parent.Conf.MasterConn).Start(LinkByReseed); serr != nil {
			cluster.LogSQL(logs, serr, cmaster.URL, "Reseed", config.LvlErr, "Failed start slave %s on %s: %s", parent.Conf.MasterConn, cmaster.URL, serr)
		}
	}
	if err != nil {
		return fmt.Errorf("reseed of %s from %s: %w", cmaster.URL, parent.Name, err)
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Reseed from parent cluster %s done", parent.Name)

	// A child detaches nothing: its replicas catch up through its master's binlog, their
	// normal state. A staging cluster detaches its first replica as the staging server,
	// which must hold all the data first.
	if staging {
		slave := cluster.GetSlaveByIndex(0)
		if slave == nil {
			return fmt.Errorf("no replica on %s to detach as the staging server", cluster.Name)
		}
		if err := cluster.waitStagingReplicaInSync(slave.URL); err != nil {
			return err
		}
		if err := cluster.RefreshStaging(parent, masterGTIDList); err != nil {
			return fmt.Errorf("refresh staging: %w", err)
		}
	}
	if staging {
		// the staging refresh took the master's backup to reload the standalone
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Seed of %s from parent cluster %s done", cluster.Name, parent.Name)
		return nil
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Seed of %s from parent cluster %s done, starting a logical backup", cluster.Name, parent.Name)
	go cmaster.JobBackupLogical(context.Background())
	return nil
}
