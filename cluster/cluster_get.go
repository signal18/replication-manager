// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Authors: Guillaume Lefranc <guillaume@signal18.io>
//          Stephane Varoqui  <svaroqui@gmail.com>
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc64"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	vault "github.com/hashicorp/vault/api"
	"github.com/siddontang/go/log"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/config/credstore"
	"github.com/signal18/replication-manager/opensvc"
	"github.com/signal18/replication-manager/peer"
	"github.com/signal18/replication-manager/utils/backupmgr"
	"github.com/signal18/replication-manager/utils/cron"
	"github.com/signal18/replication-manager/utils/dbhelper"
	"github.com/signal18/replication-manager/utils/misc"
	"github.com/signal18/replication-manager/utils/state"
	"github.com/signal18/replication-manager/utils/tty"
	"github.com/signal18/replication-manager/utils/version"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

func (cluster *Cluster) GetCrcTable() *crc64.Table {
	return cluster.crcTable
}

func (cluster *Cluster) getDumpParameter() string {
	dump_param := cluster.Conf.BackupMysqldumpOptions
	if m := cluster.master; m != nil { // read once: the backups run next to master changes
		if !m.IsMariaDB() {
			re, err := regexp.Compile("--system=all")
			if err != nil {
				return dump_param
			}
			dump_param = re.ReplaceAllString(dump_param, "")
			if m.HasMySQLGTID() {
				dump_param = strings.ReplaceAll(dump_param, "--master-data=1", "")
				dump_param = strings.ReplaceAll(dump_param, "--source-data=1", "")
			}

		}
	}
	return dump_param
}

func (cluster *Cluster) GetShareDir() string {
	return cluster.Conf.ShareDir
}

// This will use installed mysqldump first
func (cluster *Cluster) GetMysqlDumpOptions(server *ServerMonitor, usegtid string) []string {
	return cluster.getMysqlDumpOptions(server, usegtid, false, cluster.VersionsMap.Get("client-dump"))
}

// GetMysqlBackupDumpOptions are the dump options of a logical backup: the replication
// position is only written as a comment (--master-data=2, --dump-slave=2, no
// --apply-slave-statements) and recorded in the backup metadata. An active CHANGE MASTER
// can not name a channel: MySQL refuses it on a replica with several channels, MariaDB applies
// it to default_master_connection, and its STOP/START SLAVE act on every channel. The reseed
// points the managed channel itself after the restore (ProcessReseedLogical), as the MySQL
// and MariaDB replica setup procedures do.
func (cluster *Cluster) GetMysqlBackupDumpOptions(server *ServerMonitor, usegtid string) []string {
	return cluster.getMysqlDumpOptions(server, usegtid, true, cluster.VersionsMap.Get("client-dump"))
}

// getMysqlDumpOptions builds the options for the dump client of version dumpver: the options
// that depend on the client (and the server) follow the client that runs the dump.
func (cluster *Cluster) getMysqlDumpOptions(server *ServerMonitor, usegtid string, positionComment bool, dumpver *version.Version) []string {
	events := ""
	dumpslave := ""

	position := "1"
	if positionComment {
		position = "2"
	}
	// A MySQL/Percona client from 8.0.26 names them --source-data, --dump-replica and
	// --apply-replica-statements; --master-data, --dump-slave and --apply-slave-statements are
	// deprecated aliases there. MariaDB's client keeps --master-data and --dump-slave.
	sourceData, dumpReplica, applyReplica := "--master-data=", "--dump-slave=", "--apply-slave-statements"
	if dumpver != nil && dumpver.IsMySQLOrPercona() && dumpver.GreaterEqual("8.0.26") {
		sourceData, dumpReplica, applyReplica = "--source-data=", "--dump-replica=", "--apply-replica-statements"
	}
	if server.IsMaster() {
		dumpslave = sourceData + position
	} else {
		dumpslave = dumpReplica + position
	}

	if server.HasEventScheduler() {
		events = "--events=true"
	} else {
		events = "--events=false"
	}

	dumpargs := strings.Split(strings.ReplaceAll(cluster.getDumpParameter()+" "+dumpslave+" "+usegtid+" "+events, "  ", " "), " ")

	if mariadbSkipLogQueriesCompatible(dumpver, server.DBVersion) {
		dumpargs = append(dumpargs, "--skip-log-queries")
	}

	if server.DBVersion.IsMySQLOrPercona() && server.DBVersion.GreaterEqual("8.0.30") && dumpver != nil && dumpver.IsMySQLOrPercona() && dumpver.GreaterEqual("8.0.30") {
		dumpargs = append(dumpargs, "--mysqld-long-query-time=10") // Prevent mysqldump from logging to slow_log
	}

	dumpargs = append(dumpargs, cluster.GetDumpCredentials(server)...)
	if !positionComment {
		dumpargs = append(dumpargs, applyReplica)
	}
	dumpargs = append(dumpargs, "--ignore-table=replication_manager_schema.jobs")
	if server.DBVersion.IsMySQLOrPercona() {
		// The replica's own parallel applier state, which mysqldump does not leave out like the
		// other replication metadata tables: restored from another server it breaks the next
		// CHANGE REPLICATION SOURCE (error 1201, "Error reading replica worker configuration").
		dumpargs = append(dumpargs, "--ignore-table=mysql.slave_worker_info")
	}
	if cluster.Conf.BackupSplitMysqlUser && !slices.Contains(dumpargs, "--ignore-table=mysql.user") {
		// Ignore mysql.user table to avoid dump of password this is needed for staging
		dumpargs = append(dumpargs, "--ignore-table=mysql.user")
	}
	dumpargs = append(dumpargs, server.GetSSLClientParam("client-dump")...)
	return server.dumpSelectableDatabases(misc.RemoveEmptyString(dumpargs))
}

// dumpSelectableDatabases: --all-databases aborts the whole dump on the first database the
// server lists under the #mysql50# prefix (error 1102), a folder of the datadir that
// ignore_db_dirs does not hide, such as the .system of the database jobs (#2202). When the
// server lists one, the dump names the databases --all-databases would select instead; the
// options are otherwise left as they are.
func (server *ServerMonitor) dumpSelectableDatabases(dumpargs []string) []string {
	all := slices.IndexFunc(dumpargs, func(a string) bool { return a == "--all-databases" || a == "-A" })
	if all < 0 || server.Conn == nil {
		return dumpargs
	}
	cluster := server.ClusterGroup
	schemas, invalid, query, err := dbhelper.GetAllDatabasesDumpSchemas(server.Conn, server.DBVersion)
	if err != nil {
		cluster.LogSQL(query, err, server.URL, "dumpSelectableDatabases", config.LvlWarn, "Could not list the databases of %s, the dump keeps --all-databases: %s", server.URL, err)
		return dumpargs
	}
	if len(invalid) == 0 || len(schemas) == 0 {
		return dumpargs
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModBackupStream, config.LvlWarn, "Dump of %s names its databases instead of --all-databases, which fails on %s: a folder of the datadir the server does not ignore (ignore_db_dirs)", server.URL, strings.Join(invalid, ", "))
	args := slices.Delete(slices.Clone(dumpargs), all, all+1)
	return append(append(args, "--databases"), schemas...)
}

// mariadbSkipLogQueriesCompatible tells whether a MariaDB dump can take --skip-log-queries:
// the dump then turns off the slow log of its own restore, under the variable name of the
// client (slow_query_log before 10.11, log_slow_query from 10.11) behind a 10.1.1 guard, so a
// server of the other side of 10.11 rejects it (ERROR 1193). An unknown client never gets it.
func mariadbSkipLogQueriesCompatible(client, server *version.Version) bool {
	if client == nil || server == nil || !client.IsMariaDB() || !server.IsMariaDB() || !server.GreaterEqual("10.1") {
		return false
	}
	return client.GreaterEqual("10.11") == server.GreaterEqual("10.11")
}

// This will use installed mysqldump first
func (cluster *Cluster) GetDumpCredentials(server *ServerMonitor) []string {
	return []string{"--host=" + misc.Unbracket(server.Host), "--port=" + server.Port, "--user=" + cluster.GetDbUser(), "--password=" + cluster.GetDbPass()}
}

// This will use installed mysqldump first
func (cluster *Cluster) GetBinlogCredentials(server *ServerMonitor) []string {
	return []string{"--host=" + misc.Unbracket(server.Host), "--port=" + server.Port, "--user=" + cluster.GetRplUser(), "--password=" + cluster.GetRplPass()}
}

// GetMySQLClientParams returns the parameters to connect to a MySQL server
//   - server: the server to connect to
//   - roleType: the type of authentication to use
//   - interactive: if true, the password will be prompted and not included in the command line
func (cluster *Cluster) GetMySQLClientParams(server *ServerMonitor, roleType string, interactive bool) []string {
	args := []string{"--host=" + server.Host, "--port=" + server.Port}
	args = append(args, server.GetSSLClientParam("client")...)
	var passwd string
	if slices.Contains([]string{config.RoleSysOps, config.RoleExtSysOps, "system"}, roleType) {
		args = append(args, "--user="+cluster.GetDbUser())
		passwd = "--password=" + cluster.GetDbPass()
	} else if roleType == config.RoleSponsor {
		args = append(args, "--user="+cluster.GetSponsorUser())
		passwd = "--password=" + cluster.GetSponsorPass()
	} else if slices.Contains([]string{config.RoleDBOps, config.RoleExtDBOps, "grant"}, roleType) {
		args = append(args, "--user="+cluster.GetDbaUser())
		passwd = "--password=" + cluster.GetDbaPass()
	}

	if !interactive {
		args = append(args, passwd)
	}

	// Remove empty strings
	args = misc.RemoveEmptyString(args)

	return args
}

// This will use installed mysqldump first
func (cluster *Cluster) GetMysqlDumpPath() string {
	if cluster.Conf.BackupMysqldumpPath == "" {
		// Return installed mysql client on repman host instead of embedded if exists
		if out, err := exec.Command("which", "mariadb-dump").Output(); err == nil {
			path := strings.Trim(string(out), "\r\n")
			return path
		}

		//if mysqldump installed
		if path, err := exec.Command("which", "mysqldump").Output(); err == nil {
			strpath := strings.TrimRight(string(path), "\r\n")
			return strpath
		}
		return cluster.GetShareDir() + "/" + cluster.Conf.GoArch + "/" + cluster.Conf.GoOS + "/mysqldump"
	}
	return cluster.Conf.BackupMysqldumpPath
}

func (cluster *Cluster) GetMyDumperPath() string {
	if cluster.Conf.BackupMyDumperPath == "" {
		//if mydumper installed
		if path, err := exec.Command("which", "mydumper").Output(); err == nil {
			strpath := strings.TrimRight(string(path), "\r\n")
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlDbg, "Using from os package: %s\n", strpath)
			return strpath
		}
		return cluster.GetShareDir() + "/" + cluster.Conf.GoArch + "/" + cluster.Conf.GoOS + "/mydumper"
	}
	return cluster.Conf.BackupMyDumperPath
}

func (cluster *Cluster) GetMyLoaderPath() string {
	if cluster.Conf.BackupMyLoaderPath == "" {
		//if myloader installed
		if path, err := exec.Command("which", "myloader").Output(); err == nil {
			strpath := strings.TrimRight(string(path), "\r\n")
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlDbg, "Using from os package: %s\n", strpath)
			return strpath
		}
		return cluster.GetShareDir() + "/" + cluster.Conf.GoArch + "/" + cluster.Conf.GoOS + "/myloader"
	}
	return cluster.Conf.BackupMyLoaderPath
}

func (cluster *Cluster) GetMysqlBinlogPath() string {
	if cluster.Conf.BackupMysqlbinlogPath == "" {
		// Return installed mysql client on repman host instead of embedded if exists
		if out, err := exec.Command("which", "mariadb-binlog").Output(); err == nil {
			path := strings.Trim(string(out), "\r\n")
			return path
		}

		// Return installed mysqlbinlog on repman host instead of embedded if exists
		if out, err := exec.Command("which", "mysqlbinlog").Output(); err == nil {
			path := strings.Trim(string(out), "\r\n")
			return path
		}
		return cluster.GetShareDir() + "/" + cluster.Conf.GoArch + "/" + cluster.Conf.GoOS + "/mysqlbinlog"
	}
	return cluster.Conf.BackupMysqlbinlogPath
}

func (cluster *Cluster) GetMysqlclientPath() string {
	if cluster.Conf.BackupMysqlclientPath == "" {
		// Return installed mysql client on repman host instead of embedded if exists
		if out, err := exec.Command("which", "mariadb").Output(); err == nil {
			path := strings.Trim(string(out), "\r\n")
			return path
		}

		// Return installed mysql client on repman host instead of embedded if exists
		if out, err := exec.Command("which", "mysql").Output(); err == nil {
			path := strings.Trim(string(out), "\r\n")
			return path
		}
		return cluster.GetShareDir() + "/" + cluster.Conf.GoArch + "/" + cluster.Conf.GoOS + "/mysql"
	}
	return cluster.Conf.BackupMysqlclientPath
}

func (cluster *Cluster) GetMytopPath() string {
	if cluster.Conf.BackupMytopPath == "" {
		// Return installed mysql client on repman host instead of embedded if exists
		if out, err := exec.Command("which", "mytop").Output(); err == nil {
			path := strings.Trim(string(out), "\r\n")
			return path
		}
		return cluster.GetShareDir() + "/" + cluster.Conf.GoArch + "/" + cluster.Conf.GoOS + "/mytop"
	}
	return cluster.Conf.BackupMytopPath
}

func (cluster *Cluster) GetGottyClientPath() string {
	if cluster.Conf.BackupGottyClientPath == "" {
		// Return installed mysql client on repman host instead of embedded if exists
		if out, err := exec.Command("which", "gotty-client").Output(); err == nil {
			path := strings.Trim(string(out), "\r\n")
			return path
		}
		return cluster.GetShareDir() + "/" + cluster.Conf.GoArch + "/" + cluster.Conf.GoOS + "/gotty-client"
	}
	return cluster.Conf.BackupGottyClientPath
}

// GetRepManAbsolutePath returns the absolute path of the replication-manager executable, resolving any symlinks if necessary
func (cluster *Cluster) GetRepManAbsolutePath() (string, error) {
	return config.RepManAbsolutePath()
}

// GetReplicationManagerCliPath returns the path to the replication-manager-cli binary
// (config.Config.GetReplicationManagerCliPath: configured path, beside the executable, PATH).
func (cluster *Cluster) GetReplicationManagerCliPath() string {
	return cluster.Conf.GetReplicationManagerCliPath()
}

func (cluster *Cluster) GetTtyShareClientPath() string {
	if cluster.Conf.TtyShareBinaryPath == "" {
		if out, err := exec.Command("which", "tty-share").Output(); err == nil {
			path := strings.Trim(string(out), "\r\n")
			return path
		}
		return "" // Use embedded tty-share in tty package
	}
	return cluster.Conf.TtyShareBinaryPath
}

func (cluster *Cluster) GetMysqlServerBinaryPath() string {
	if cluster.Conf.BackupMysqlclientPath == "" {
		// Return installed mysql client on repman host instead of embedded if exists
		if out, err := exec.Command("which", "mariadbd").Output(); err == nil {
			path := strings.Trim(string(out), "\r\n")
			return path
		}

		// Return installed mysql client on repman host instead of embedded if exists
		if out, err := exec.Command("which", "mysqld").Output(); err == nil {
			path := strings.Trim(string(out), "\r\n")
			return path
		}
		return cluster.GetShareDir() + "/" + cluster.Conf.GoArch + "/" + cluster.Conf.GoOS + "/mysql"
	}
	return fmt.Sprintf("%sd", cluster.Conf.BackupMysqlclientPath) // Add d to the end of the path (mysql to mysqld, mariadb to mariadbd)
}

// GetDomain returns the DNS suffix appended to a server's short s.Name to
// build its connectable address (server.Domain / server.Host), gated on
// prov-net-cni for both orchestrators. OpenSVC's CNI-published
// ".<namespace>.svc.<domain>" resolves to a real, routable address;
// Kubernetes' equivalent bare Service name resolves to a virtual,
// in-cluster-only ClusterIP, so Kubernetes instead routes through a headless
// Service (k8sHeadlessServiceName) for a real per-pod address. Each branch
// checks its own orchestrator explicitly so the flag can never leak a
// domain for a cluster using the other orchestrator (or a third one
// inheriting the flag from [DEFAULT]). A proxmox or openstack cluster gets one
// only when it creates its VMs (hostNetworkDomain): an existing proxmox cluster
// keeps its servers' names, an openstack one without a DNS zone their addresses.
func (cluster *Cluster) GetDomain() string {
	if cluster.GetOrchestrator() == config.ConstOrchestratorKubernetes {
		if cluster.Conf.ProvNetCNI {
			return "." + k8sHeadlessServiceName + "." + cluster.Name + ".svc." + k8sClusterDomain(cluster)
		}
		return ""
	}
	if cluster.Conf.ProvNetCNI && cluster.GetOrchestrator() == config.ConstOrchestratorOpenSVC {
		return "." + cluster.Name + ".svc." + cluster.Conf.ProvOrchestratorCluster
	}
	// a backend that creates the servers' VMs (proxmox on its SDN, openstack with a Designate
	// zone; prov-db-host-template and prov-net-cni set): .<cluster>.<prov-orchestrator-cluster>
	if d := cluster.hostNetworkDomain(); d != "" && cluster.Orchestrator().Traits().HasHost {
		return d
	}
	return ""
}

// GetOrchestrator is the orchestrator type the services of the cluster are dispatched on: the
// configured prov-orchestrator, except a backend that reuses another's service operations
// (proxmox: the on-premise ones, serviceOrchestratorType). The configured value is
// Conf.ProvOrchestrator; the backend itself is cluster.Orchestrator().
func (cluster *Cluster) GetOrchestrator() string {
	return serviceOrchestratorType(cluster.Conf.ProvOrchestrator)
}

// GetDomainHeadCluster is GetDomain for a child cluster resolving its
// parent (cluster.Conf.ClusterHead).
func (cluster *Cluster) GetDomainHeadCluster() string {
	if cluster.GetOrchestrator() == config.ConstOrchestratorKubernetes {
		if cluster.Conf.ProvNetCNI {
			return "." + k8sHeadlessServiceName + "." + cluster.Conf.ClusterHead + ".svc." + k8sClusterDomain(cluster)
		}
		return ""
	}
	if cluster.Conf.ProvNetCNI && cluster.GetOrchestrator() == config.ConstOrchestratorOpenSVC {
		return "." + cluster.Conf.ClusterHead + ".svc." + cluster.Conf.ProvOrchestratorCluster
	}
	return ""
}

func (cluster *Cluster) GetPersistentState() error {

	file, err := os.ReadFile(cluster.WorkingDir + "/clusterstate.json")
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlInfo, "No file found: %v\n", err)
		return err
	}
	var clsave ClusterState
	err = json.Unmarshal(file, &clsave)
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlErr, "File error: %v\n", err)
		return err
	}
	if len(clsave.Crashes) > 0 {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlInfo, "Restoring %d crashes from file: %s\n", len(clsave.Crashes), cluster.Conf.WorkingDir+"/"+cluster.Name+"/clusterstate.json")
	}
	cluster.Crashes = clsave.Crashes
	// Durable crash HISTORY (failover.*.json) survives restarts, unlike the
	// working set above — load it so the crash viewer has history.
	cluster.LoadFailoverHistory()

	slaFile, err := os.ReadFile(cluster.WorkingDir + "/sla.json")
	if err != nil {
		// sla.json absent — attempt to migrate SLA data from old clusterstate.json format
		// which embedded SLA fields before they were split into a dedicated file.
		type legacyClusterState struct {
			ClusterState
			SLA        state.Sla   `json:"sla"`
			SLAHistory []state.Sla `json:"slaHistory"`
		}
		var legacy legacyClusterState
		if legacyFile, lerr := os.ReadFile(cluster.WorkingDir + "/clusterstate.json"); lerr == nil {
			if jerr := json.Unmarshal(legacyFile, &legacy); jerr == nil && (len(legacy.SLAHistory) > 0 || legacy.SLA.Uptime > 0) {
				cluster.SLAHistory = legacy.SLAHistory
				cluster.StateMachine.SetSla(legacy.SLA)
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlInfo,
					"Migrated SLA history (%d entries) from clusterstate.json to sla.json\n", len(legacy.SLAHistory))
			} else {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlInfo, "No sla.json found, starting fresh\n")
			}
		} else {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlInfo, "No sla.json found, starting fresh\n")
		}
	} else {
		var slasave ClusterSLAState
		if err = json.Unmarshal(slaFile, &slasave); err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlErr, "sla.json parse error: %v\n", err)
		} else {
			cluster.SLAHistory = slasave.SLAHistory
			cluster.StateMachine.SetSla(slasave.SLA)
		}
	}
	cluster.StateMachine.SetMasterUpAndSyncRestart()

	return nil
}

// GetMaster returns the master, the virtual master when no master is set, nil when neither is.
// Each pointer is read once: the discovery, a failover or the minority fail-safe change them while
// other goroutines read them, and a second read could return nil after the first saw a server.
// A caller that uses the master more than once keeps the returned pointer (m := GetMaster()) and
// checks it, never calls GetMaster again and assumes the same answer.
func (cluster *Cluster) GetMaster() *ServerMonitor {
	if m := cluster.master; m != nil {
		return m
	}
	return cluster.vmaster
}

func (cluster *Cluster) GetErrorList() map[string]string {
	return clusterError
}
func (cluster *Cluster) GetTraffic() bool {
	return cluster.Conf.TestInjectTraffic
}

func (cluster *Cluster) GetTrafficStaging() bool {
	return cluster.Conf.TestInjectTrafficStaging
}

func (cluster *Cluster) GetClusterName() string {
	return cluster.Name
}

func (cluster *Cluster) GetServers() serverList {
	return cluster.Servers
}

func (cluster *Cluster) GetServersByState(state string) serverList {
	var srvs serverList
	for _, server := range cluster.Servers {
		if strings.EqualFold(server.State, state) {
			srvs = append(srvs, server)
		}
	}
	return srvs
}

func (cluster *Cluster) GetServerByStateAndIndex(state string, idx int) (*ServerMonitor, error) {
	counter := 0
	for _, server := range cluster.Servers {
		if strings.EqualFold(server.State, state) {
			if counter == idx {
				return server, nil
			}
			counter++
		}
	}

	if idx > counter {
		return nil, errors.New("Invalid index")
	}

	return nil, errors.New("Server Not Found")
}

func (cluster *Cluster) GetStandaloneServers() serverList {
	var standaloneServers serverList
	for _, server := range cluster.Servers {
		if server == nil {
			continue
		}
		if server.IsStandAlone() {
			standaloneServers = append(standaloneServers, server)
		}
	}
	return standaloneServers
}

func (cluster *Cluster) GetStandaloneServerByIndex(idx int) (*ServerMonitor, error) {
	counter := 0
	for _, server := range cluster.Servers {
		if server == nil {
			continue
		}
		if server.IsStandAlone() {
			if counter == idx {
				return server, nil
			}
			counter++
		}
	}

	if idx > counter {
		return nil, errors.New("Invalid index")
	}

	return nil, errors.New("Server Not Found")
}

func (cluster *Cluster) GetSlaves() serverList {
	return cluster.slaves
}

func (cluster *Cluster) GetSlaveByIndex(idx int) *ServerMonitor {
	if len(cluster.slaves) > idx {
		return cluster.slaves[idx]
	}

	return nil
}

func (cluster *Cluster) GetProxies() proxyList {
	return cluster.Proxies
}

func (cluster *Cluster) GetConf() *config.Config {
	return cluster.Conf
}

// GetConfigSnapshotForWire returns an independent copy of cluster.Conf with
// Apps cleared, safe to hand to a generic marshaler (e.g. encoding/json)
// even while CheckPrimaryRoute or other app-refresh work concurrently
// mutates AppConfig.Deployment for entries in the live Conf.Apps.
// cluster.Conf.Apps[i] and the corresponding App's AppConfig are literally
// the same *config.AppConfig pointer (see GetAppConfig), so any caller that
// doesn't need the apps list -- e.g. an API response that strips
// "config.apps" anyway -- should use this instead of reading cluster.Conf
// directly. config.Config has no embedded lock, so the value copy itself is
// safe; it's taken under cluster.Lock() because Conf.Apps is reassigned
// wholesale under that same lock elsewhere (newAppList, cluster_del.go).
func (cluster *Cluster) GetConfigSnapshotForWire() *config.Config {
	cluster.Lock()
	defer cluster.Unlock()
	if cluster.Conf == nil {
		return nil
	}
	confCopy := *cluster.Conf
	confCopy.Apps = nil
	return &confCopy
}

// GetConfigJSONForWire is the cluster's configuration as an API sends it: the wire
// snapshot with every secret masked.
func (cluster *Cluster) GetConfigJSONForWire() ([]byte, error) {
	conf := cluster.GetConfigSnapshotForWire()
	if conf == nil {
		return nil, fmt.Errorf("cluster %s has no configuration", cluster.Name)
	}
	doc, err := json.Marshal(conf)
	if err != nil {
		return nil, err
	}
	return conf.MaskSecretsJSON(doc, "")
}

func (cluster *Cluster) GetWaitTrx() int64 {
	return cluster.Conf.SwitchWaitTrx
}

func (cluster *Cluster) GetStateMachine() *state.StateMachine {
	return cluster.StateMachine
}

func (cluster *Cluster) GetAppStateMachine() *state.StateMachine {
	return cluster.StateMachine
}

func (cluster *Cluster) GetMasterFailCount() int {
	if m := cluster.master; m != nil {
		return m.FailCount
	}
	return 0
}

func (cluster *Cluster) GetFailoverCtr() int {
	return cluster.FailoverCtr
}

func (cluster *Cluster) GetIncludeDir() string {
	return cluster.Conf.Include
}

func (cluster *Cluster) GetFailoverTs() int64 {
	return cluster.FailoverTs
}

func (cluster *Cluster) GetRunStatus() string {
	return cluster.Status
}
func (cluster *Cluster) GetFailSync() bool {
	return cluster.Conf.FailSync
}

func (cluster *Cluster) GetRplChecks() bool {
	return cluster.Conf.RplChecks
}

func (cluster *Cluster) GetMaxFail() int {
	return cluster.Conf.MaxFail
}

func (cluster *Cluster) GetLogLevel() int {
	return cluster.Conf.LogLevel
}

func (cluster *Cluster) GetLogFileLevel() int {
	return cluster.Conf.LogFileLevel
}
func (cluster *Cluster) GetSwitchSync() bool {
	return cluster.Conf.SwitchSync
}

func (cluster *Cluster) GetRejoin() bool {
	return cluster.Conf.Autorejoin
}

func (cluster *Cluster) GetRejoinDump() bool {
	return cluster.Conf.AutorejoinMysqldump
}

func (cluster *Cluster) GetRejoinBackupBinlog() bool {
	return cluster.Conf.AutorejoinBackupBinlog
}

func (cluster *Cluster) GetQps() int64 {
	qps := int64(0)
	for _, server := range cluster.Servers {
		if server != nil {
			qps += server.QPS
		}
	}
	return qps
}

func (cluster *Cluster) GetConnections() int {
	allconns := 0
	for _, server := range cluster.Servers {
		if server != nil {
			if conns, ok := server.Status.CheckAndGet("THREADS_RUNNING"); ok {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlDbg, "Reading connections on server: %s ,%s", server.URL, server.Status.Get("THREADS_RUNNING"))
				numconns, _ := strconv.Atoi(conns)
				allconns += numconns
			}
		}
	}
	return allconns
}

func (cluster *Cluster) GetCpuTime() float64 {
	max_cpu_usage := 0.0

	for _, s := range cluster.Servers {
		if s != nil {
			v, ok := s.WorkLoad.CheckAndGet("current")
			if ok && v.CpuThreadPool > max_cpu_usage {
				max_cpu_usage = s.WorkLoad.Get("current").CpuThreadPool
			}
		}
	}
	return max_cpu_usage
}

func (cluster *Cluster) GetCpuTimeFromStat() float64 {
	max_cpu_usage := 0.0
	for _, s := range cluster.Servers {
		if s != nil {
			if s.WorkLoad.Get("current").CpuUserStats > max_cpu_usage {
				max_cpu_usage = s.WorkLoad.Get("current").CpuUserStats
			}
		}
	}
	return max_cpu_usage
}

func (cluster *Cluster) GetRejoinSemisync() bool {
	return cluster.Conf.AutorejoinSemisync
}

func (cluster *Cluster) GetRejoinFlashback() bool {
	return cluster.Conf.AutorejoinFlashback
}

func (cluster *Cluster) GetName() string {
	return cluster.Name
}

func (cluster *Cluster) GetTestMode() bool {
	return cluster.Conf.Test
}

func (cluster *Cluster) GetDbUser() string {
	user, _ := misc.SplitPair(cluster.Conf.Secrets.Get("db-servers-credential").Value)
	return user
}

func (cluster *Cluster) GetDbPass() string {
	_, pass := misc.SplitPair(cluster.Conf.Secrets.Get("db-servers-credential").Value)
	return pass
}

func (cluster *Cluster) GetDbaUser() string {
	user, _ := misc.SplitPair(cluster.Conf.Secrets.Get("cloud18-dba-user-credentials").Value)
	return user
}

func (cluster *Cluster) GetDbaPass() string {
	_, pass := misc.SplitPair(cluster.Conf.Secrets.Get("cloud18-dba-user-credentials").Value)
	return pass
}

func (cluster *Cluster) GetSponsorEmail() string {
	for user, u := range cluster.GetAPIUsers() {
		if u.Roles[config.RoleSponsor] {
			return user
		}
	}
	return ""
}

func (cluster *Cluster) GetSponsorUser() string {
	user, _ := misc.SplitPair(cluster.Conf.Secrets.Get("cloud18-sponsor-user-credentials").Value)
	return user
}

func (cluster *Cluster) GetSponsorPass() string {
	_, pass := misc.SplitPair(cluster.Conf.Secrets.Get("cloud18-sponsor-user-credentials").Value)
	return pass
}

func (cluster *Cluster) GetRplUser() string {
	user, _ := misc.SplitPair(cluster.Conf.Secrets.Get("replication-credential").Value)
	return user
}

// GetProxysqlUser is the ProxySQL admin login replication-manager uses, read where its password
// is read: the proxysql-user secret, which keeps a user set at runtime (proxysql-servers-credential)
// across a restart or a reload, else the configured user.
//
// Unset, it depends on the orchestrator (#2360): admin with localhost, where ProxySQL runs on
// replication-manager's own host; external otherwise, since ProxySQL 2+ accepts admin only from its
// own host and every config replication-manager generates declares external with the same password
// (the sample configs of the orchestrated setups have always set it).
func (cluster *Cluster) GetProxysqlUser() string {
	if user := cluster.Conf.Secrets.Get("proxysql-user").Value; user != "" {
		return user
	}
	if cluster.Conf.ProxysqlUser != "" {
		return cluster.Conf.ProxysqlUser
	}
	if cluster.GetOrchestrator() == config.ConstOrchestratorLocalhost {
		return "admin"
	}
	return "external"
}

func (cluster *Cluster) GetRplPass() string {
	_, pass := misc.SplitPair(cluster.Conf.Secrets.Get("replication-credential").Value)
	return pass
}

func (cluster *Cluster) GetShardUser() string {
	user, _ := misc.SplitPair(cluster.Conf.Secrets.Get("shardproxy-credential").Value)
	return user
}

func (cluster *Cluster) GetShardPass() string {
	_, pass := misc.SplitPair(cluster.Conf.Secrets.Get("shardproxy-credential").Value)
	return pass
}
func (cluster *Cluster) GetMonitorWriteHearbeatUser() string {
	user, _ := misc.SplitPair(cluster.Conf.Secrets.Get("monitoring-write-heartbeat-credential").Value)
	return user
}

func (cluster *Cluster) GetMonitorWriteHeartbeatPass() string {
	_, pass := misc.SplitPair(cluster.Conf.Secrets.Get("monitoring-write-heartbeat-credential").Value)
	return pass
}

func (cluster *Cluster) GetOnPremiseSSHUser() string {
	user, _ := misc.SplitPair(cluster.Conf.Secrets.Get("onpremise-ssh-credential").Value)
	return user
}

func (cluster *Cluster) GetOnPremiseSSHPass() string {
	_, pass := misc.SplitPair(cluster.Conf.Secrets.Get("onpremise-ssh-credential").Value)
	return pass
}

func (cluster *Cluster) GetStatus() bool {
	return cluster.StateMachine.IsFailable()
}

func (cluster *Cluster) GetPeerHealth() peer.PeerHealth {
	return peer.PeerHealth{
		IsDown:        cluster.IsDown,
		IsMasterDown:  cluster.IsMasterDown,
		IsFailable:    cluster.StateMachine.IsFailable(),
		IsProvisioned: cluster.IsProvision,
	}
}

func (cluster *Cluster) GetGroupReplicationWhiteList() string {
	var gcomms []string
	for _, server := range cluster.Servers {
		gcomms = append(gcomms, server.Host)
	}
	return strings.Join(gcomms, ",")
}

func (cluster *Cluster) GetPreferedMasterList() string {
	var prefmaster []string
	for _, server := range cluster.Servers {
		// Skip node if child cluster
		if server.SourceClusterName != cluster.Name {
			continue
		}

		if server.Prefered {
			prefmaster = append(prefmaster, server.URL)
		}
	}
	return strings.Join(prefmaster, ",")
}

func (cluster *Cluster) GetIgnoredHostList() string {
	var prevIgnored []string
	for _, server := range cluster.Servers {
		if server.Ignored {
			prevIgnored = append(prevIgnored, server.URL)
		}
	}
	return strings.Join(prevIgnored, ",")
}

func (cluster *Cluster) GetIgnoredROList() string {
	var prevIgnoredRO []string
	for _, server := range cluster.Servers {
		if server.IgnoredRO {
			prevIgnoredRO = append(prevIgnoredRO, server.URL)
		}
	}
	return strings.Join(prevIgnoredRO, ",")
}

// GetGComm is the member list server joins (wsrep_cluster_address, group replication seeds).
// On Galera it is empty, which bootstraps a new cluster, only for the bootstrap node
// (isGaleraBootstrapNode, the node --wsrep_new_cluster starts): every other node gets the
// full list and waits for the Primary component. A list emptied whenever every server was
// down bootstrapped each node rendered then, and the cluster came up split (#2191).
// server nil (a proxy) always gets the full list. Group replication has no bootstrap node
// here (isGaleraBootstrapNode is false off Galera): always the full seed list.
func (cluster *Cluster) GetGComm(server *ServerMonitor) string {
	var gcomms []string
	if len(cluster.Servers) == 0 {
		return ""
	}

	for _, member := range cluster.Servers {
		// a server list being rebuilt (newServerList) has slots not filled yet: a render
		// running beside it (a tag push in its own goroutine) read one and stopped
		// replication-manager on a nil dereference (dev3 2026-12-11)
		if member == nil {
			continue
		}
		if cluster.Conf.MultiMasterWsrep {
			gcomms = append(gcomms, member.Host+":"+strconv.Itoa(cluster.Conf.MultiMasterWsrepPort))
		} else {
			gcomms = append(gcomms, member.Host+":"+strconv.Itoa(cluster.Conf.MultiMasterGrouprepPort))
		}

	}
	if cluster.isGaleraBootstrapNode(server) {
		return ""
	}
	if cluster.GetTopology() == config.TopoMultiMasterWsrep {
		return strings.Join(gcomms, ",") + "?pc.wait_prim=yes"
	}
	return strings.Join(gcomms, ",")
}

func (cluster *Cluster) getOnePreferedMaster() *ServerMonitor {
	if cluster.Conf.PrefMaster == "" {
		return nil
	}
	for _, server := range cluster.Servers {
		// Skip if child cluster
		if server.SourceClusterName != cluster.Name {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlDbg, "Skip lookup child node %s for preferred master", server.URL)
			continue
		}

		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlDbg, "Lookup if server: %s is preferred master: %s", server.URL, cluster.Conf.PrefMaster)
		if server.IsPrefered() {
			return server
		}
	}
	return nil
}

// GetRelayServer returns the server the replicas of a binlog server or multi-tier
// topology converge to: the MaxScale binlog server, or with replication-multi-tier-slave
// the intermediate replica (a replica with replicas under it).
func (cluster *Cluster) GetRelayServer() *ServerMonitor {
	if cluster.Conf.Hosts == "" {
		return nil
	}
	for _, server := range cluster.Servers {
		intermediate := cluster.Conf.MultiTierSlave && server.IsSlave && server.HasSlaves(cluster.slaves)
		// if cluster.Conf.LogLevel > 2 {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlDbg, "Check for relay server %s: relay: %t intermediate: %t", server.URL, server.IsRelay, intermediate)
		// }
		if server.IsRelay || intermediate {
			return server
		}
	}
	return nil
}

func (cluster *Cluster) GetIndiceServerFromId(Id string) int {
	i := 0
	for _, server := range cluster.Servers {

		if server.Id == Id {
			return i
		}
		i = i + 1
	}
	return 0
}

func (cluster *Cluster) GetServerFromId(serverid uint64) *ServerMonitor {
	for _, server := range cluster.Servers {
		if server.ServerID == serverid {
			return server
		}
	}
	return nil
}

func (cluster *Cluster) GetServerFromName(name string) *ServerMonitor {
	for _, server := range cluster.Servers {
		if server.Id == name {
			return server
		}
	}
	return nil
}

func (cluster *Cluster) GetServerFromURL(url string) *ServerMonitor {
	if strings.Contains(url, ":") {
		for _, server := range cluster.Servers {
			if server != nil {
				if server.Host+":"+server.Port == url {
					return server
				}
				if server.IP+":"+server.Port == url {
					return server
				}
			}
		}
	} else {
		for _, server := range cluster.Servers {
			if server != nil {
				if server.Host == url {
					return server
				}
				if server.IP == url {
					return server
				}
			}
		}
	}

	return nil
}

func (cluster *Cluster) GetProxyFromURL(url string) DatabaseProxy {
	for _, proxy := range cluster.Proxies {
		if strings.Contains(url, ":") {
			if proxy.GetHost()+":"+proxy.GetPort() == url {
				return proxy
			}
		} else {
			if proxy.GetHost() == url {
				return proxy
			}
		}
	}

	return nil
}

func (cluster *Cluster) GetMasterFromReplication(slave *ServerMonitor) (*ServerMonitor, error) {

	for _, server := range cluster.Servers {
		if server.ServerID == slave.ServerID {
			//Ignoring same ServerID
			continue
		}
		if len(slave.NativeReplications()) > 0 {

			// if cluster.Conf.LogLevel > 2 {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlDbg, "GetMasterFromReplication server  %d  lookup if server %s is the one : %d", slave.GetReplicationServerID(), server.URL, server.ServerID)
			// }
			if slave.IsIOThreadRunning() && slave.IsSQLThreadRunning() {
				if slave.GetReplicationServerID() == server.ServerID {
					return server, nil
				}
			} else {
				// if cluster.Conf.LogLevel > 2 {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlDbg, "GetMasterFromReplication slave host  %s:%s if  equal server  %s:%s", slave.GetReplicationMasterHost(), slave.GetReplicationMasterPort(), server.Host, server.Port)
				// }
				if slave.GetReplicationMasterHost() == server.Host && slave.GetReplicationMasterPort() == server.Port {
					return server, nil
				}
			}
		}

	}

	return nil, nil
}

func (cluster *Cluster) GetFailedServer() *ServerMonitor {
	for _, server := range cluster.Servers {
		if server.State == stateFailed {
			return server
		}
	}
	return nil
}

func (cluster *Cluster) GetBackupServer() *ServerMonitor {
	if !cluster.IsDiscovered() || len(cluster.Servers) < 1 {
		return nil
	}
	//1	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral,LvlInfo, "%d ", len(cluster.Servers))

	for _, server := range cluster.Servers {
		if server == nil {
			return nil
		}
		//	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral,LvlInfo, "%s ", server.State)
		//	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral,LvlInfo, "%t ", server.PreferedBackup)

		if server.State != stateFailed && server.PreferedBackup {
			return server
		}
	}
	// read once: a second read could return nil after the check saw a server (GetMaster)
	return cluster.master
}

func (cluster *Cluster) GetFirstWorkingSlave() *ServerMonitor {
	for _, server := range cluster.slaves {
		if !server.IsDown() && !server.IsReplicationBroken() {
			return server
		}
	}
	return nil
}

func (cluster *Cluster) GetDBServerIdList() []string {
	cluster.Lock()
	ret := make([]string, len(cluster.Servers))
	if cluster.Conf.Hosts == "" {
		cluster.Unlock()
		return ret
	}
	for i, server := range cluster.Servers {
		ret[i] = server.Id
	}
	cluster.Unlock()
	return ret
}

func (cluster *Cluster) GetProxyServerIdList() []string {
	ret := make([]string, len(cluster.Proxies))
	for i, server := range cluster.Proxies {
		ret[i] = server.GetId()
	}
	return ret
}

func (cluster *Cluster) GetAppServerIdList() []string {
	ret := make([]string, len(cluster.Apps))
	for i, server := range cluster.Apps {
		ret[i] = server.GetId()
	}
	return ret
}

// GetTopologyTarget is the topology the cluster is DECLARED with: topology-target when
// set, else derived from the legacy per-topology switches (replication-multi-master-wsrep,
// ...). Unlike GetTopology (what discovery found), it is known before any server ran:
// provisioning decides from it (the Galera bootstrap node, its DNS wait).
func (cluster *Cluster) GetTopologyTarget() string {
	return cluster.GetTopologyFromConf()
}

func (cluster *Cluster) GetTopologyFromConf() string {

	// An explicitly declared topology-target is authoritative: trust it directly
	// rather than re-deriving it from the legacy per-topology booleans below, so
	// that a target set only via config/API (without also setting the matching
	// legacy bool) is not silently overwritten on every InitFromConf() call.
	// An unset or default "master-slave" target is ambiguous (could just be the
	// flag default), so it still falls through to the legacy inference below.
	if cluster.Conf.TopologyTarget != "" && cluster.Conf.TopologyTarget != config.TopoMasterSlave {
		if cluster.Conf.TopologyTarget == config.TopoMasterSlavePgStream || cluster.Conf.TopologyTarget == config.TopoMasterSlavePgLog {
			cluster.IsPostgres = true
		}
		return cluster.Conf.TopologyTarget
	}

	targetTopology := config.TopoMasterSlave
	if cluster.Conf.MultiMaster {
		targetTopology = config.TopoMultiMaster
	} else if cluster.Conf.MultiMasterRing {
		targetTopology = config.TopoMultiMasterRing
	} else if cluster.Conf.MultiMasterWsrep {
		targetTopology = config.TopoMultiMasterWsrep
	} else if cluster.Conf.MultiMasterGrouprep {
		targetTopology = config.TopoMultiMasterGrouprep
	} else if cluster.Conf.MxsBinlogOn {
		targetTopology = config.TopoBinlogServer
	} else if cluster.Conf.MultiTierSlave {
		targetTopology = config.TopoMultiTierSlave
	} else if cluster.Conf.MasterSlavePgStream {
		targetTopology = config.TopoMasterSlavePgStream
		cluster.IsPostgres = true
	} else if cluster.Conf.MasterSlavePgLogical {
		targetTopology = config.TopoMasterSlavePgLog
		cluster.IsPostgres = true
	} else if cluster.Conf.ActivePassive {
		targetTopology = config.TopoActivePassive
	} else {
		relay := cluster.GetRelayServer()
		if relay != nil && !cluster.Conf.ReplicationNoRelay {
			targetTopology = config.TopoMultiTierSlave
		}
	}

	return targetTopology
}

func (cluster *Cluster) GetTopology() string {
	return cluster.Topology
}

/*
	func (cluster *Cluster) GetDatabaseTags() []string {
		return strings.Split(cluster.Conf.ProvTags, ",")
	}

	func (cluster *Cluster) GetProxyTags() []string {
		return strings.Split(cluster.Conf.ProvProxTags, ",")
	}
*/
func (cluster *Cluster) GetCron() []cron.Entry {

	return cluster.scheduler.Entries()

}

func (cluster *Cluster) GetServerIndice(srv *ServerMonitor) int {
	for i, sv := range cluster.Servers {
		//	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral,LvlInfo, "HasServer:%s %s, %s %s", sv.Id, srv.Id, sv.URL, srv.URL)
		// id can not be used for checking equality because  same srv in different clusters
		if sv.URL == srv.URL {
			return i
		}
	}
	return 0
}

// GetClusterFromShardProxy return all clusters sharing same proxy
func (cluster *Cluster) GetClusterListFromShardProxy(shardproxy string) map[string]*Cluster {
	var clusters = make(map[string]*(Cluster))
	for _, c := range cluster.clusterList {
		if c.Conf.MdbsProxyHosts == shardproxy && cluster.Conf.MdbsProxyOn {
			clusters[c.GetName()] = c
		}
	}
	return clusters
}
func (cluster *Cluster) GetClusterListFromName(name string) map[string]*Cluster {
	var clusters = make(map[string]*(Cluster))
	cluster.Lock()
	defer cluster.Unlock()
	for _, c := range cluster.clusterList {
		if cluster.Name == name {
			clusters[c.GetName()] = c
		}
	}
	return clusters
}

func (cluster *Cluster) GetChildClusters() map[string]*Cluster {
	var clusters = make(map[string]*(Cluster))
	cluster.Lock()
	defer cluster.Unlock()
	for _, c := range cluster.clusterList {
		//	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral,config.LvlErr, "GetChildClusters %s %s ", cluster.Name, c.Conf.ClusterHead)
		if cluster.Name == c.Conf.ClusterHead {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlDbg, "Discovering of a child cluster via ClusterHead %s replication source %s", c.Name, c.Conf.ClusterHead)
			clusters[c.Name] = c
		}
		condidateclustermaster := c.GetMaster()
		if condidateclustermaster != nil && c.Name != cluster.Name {
			// one rule for every replication plugin (#2473): a native channel or a CDC feed of the
			// candidate's master that takes this cluster as its source makes it a child
			for _, rep := range condidateclustermaster.Replications {
				if cluster.isSourceOf(rep) {
					cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlDbg, "Discovering of a child cluster via multi source %s replication source %s", c.Name, rep.Row().ConnectionName.String)
					clusters[c.Name] = c
				}
			}
		}
	}
	return clusters
}

// isSourceOf: rep, a replication of another cluster's server, takes this cluster as its source:
// its source name is this cluster's name, or it reads this cluster's master (host and port),
// whatever its plugin (a native channel, a CDC feed).
func (cluster *Cluster) isSourceOf(rep Replication) bool {
	if rep == nil {
		return false
	}
	row := rep.Row()
	if row.ConnectionName.String == cluster.Name {
		return true
	}
	master := cluster.GetMaster()
	return master != nil && master.Host == row.MasterHost.String && master.Port == row.MasterPort.String
}

func (cluster *Cluster) GetParentClusterFromReplicationSource(rep dbhelper.SlaveStatus) *Cluster {
	cluster.Lock()
	defer cluster.Unlock()
	for _, c := range cluster.clusterList {
		if cluster.Name != c.Name {
			for _, srv := range c.Servers {
				if srv.Host == rep.MasterHost.String && srv.Port == rep.MasterPort.String {
					return c
				}
			}
		}
	}
	return nil
}

func (cluster *Cluster) GetRingChildServer(oldMaster *ServerMonitor) *ServerMonitor {
	//Prevent crash if oldmaster not found
	if oldMaster != nil {
		for _, s := range cluster.Servers {
			if s.ServerID != cluster.oldMaster.ServerID {
				//cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral,LvlDbg, "test %s failed %s", s.URL, cluster.oldMaster.URL)
				master, err := cluster.GetMasterFromReplication(s)
				if err == nil && master != nil && master.ServerID == oldMaster.ServerID {
					return s
				}
			}
		}
	}
	return nil
}

func (cluster *Cluster) GetRingParentServer(oldMaster *ServerMonitor) *ServerMonitor {
	ss, err := cluster.oldMaster.GetSlaveStatusLastSeen(cluster.oldMaster.ReplicationSourceName)
	if err != nil {
		return nil
	}
	return cluster.GetServerFromURL(ss.MasterHost.String + ":" + ss.MasterPort.String)
}

func (cluster *Cluster) GetClusterFromName(name string) (*Cluster, error) {

	for _, c := range cluster.clusterList {

		if c.Name == name {
			return c, nil
		}
	}
	return nil, errors.New("No cluster found")
}

func (cluster *Cluster) GetTableDLL(schema string, table string, srv *ServerMonitor) (string, error) {
	query := "SHOW CREATE TABLE `" + schema + "`.`" + table + "`"
	var tbl, ddl string
	err := srv.Conn.QueryRowx(query).Scan(&tbl, &ddl)
	if err != nil {
		return "", err
	}
	pos := strings.Index(ddl, "ENGINE=")
	ddl = ddl[12:pos]
	return ddl, err
}

func (cluster *Cluster) GetTableDLLNoFK(schema string, table string, srv *ServerMonitor) (string, error) {

	ddl, err := cluster.GetTableDLL(schema, table, cluster.master)
	if err != nil {
		return "", err
	}
	ddl = strings.TrimPrefix(ddl, " `"+table+"`")

	cluster.RunQueryWithLog(srv, "CREATE OR REPLACE TABLE replication_manager_schema.`"+table+"`"+ddl+" engine=MEMORY")
	//Loop over foreign keys
	query := "SELECT CONSTRAINT_NAME from information_schema.TABLE_CONSTRAINTS WHERE TABLE_SCHEMA='" + schema + "' AND TABLE_NAME='" + table + "' AND CONSTRAINT_TYPE='FOREIGN KEY'"
	rows, err := srv.Conn.Query(query)
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Contraint fetch failed %s %s", query, err)
		return "", err
	}
	defer rows.Close()
	var fk string
	for rows.Next() {

		err = rows.Scan(&fk)
		if err != nil {
			return "", err
		}
		cluster.RunQueryWithLog(srv, "ALTER TABLE replication_manager_schema.`"+table+"` DROP FOREIGN KEY "+fk)
	}

	query = "SHOW CREATE TABLE replication_manager_schema.`" + table + "`"
	var tbl string
	err = srv.Conn.QueryRowx(query).Scan(&tbl, &ddl)
	if err != nil {
		return "", err
	}
	pos := strings.Index(ddl, "ENGINE=")
	ddl = ddl[12:pos]
	cluster.RunQueryWithLog(srv, "DROP TABLE IF EXISTS replication_manager_schema.`"+table+"`")
	return ddl, err
}

func (cluster *Cluster) GetBackups() map[int64]*backupmgr.BackupMetadata {
	return cluster.BackupMetaMap.ToNewMap()
}

func (cluster *Cluster) GetBackupStat() *backupmgr.BackupStat {
	backupStat := &backupmgr.BackupStat{}

	backups := cluster.GetBackups()
	for _, backup := range backups {
		backupStat.TotalFileCount += backup.FileCount
		backupStat.TotalSize += backup.Size
	}

	return backupStat
}

func (cluster *Cluster) GetSnapshots() []backupmgr.BackupSnapshot {
	if cluster.ResticManager == nil {
		return make([]backupmgr.BackupSnapshot, 0)
	}

	return cluster.ResticManager.Backups
}

func (cluster *Cluster) GetSnapshotStats() backupmgr.BackupStat {
	if cluster.ResticManager == nil {
		return backupmgr.BackupStat{}
	}

	return cluster.ResticManager.BackupStat
}

func (cluster *Cluster) GetQueryRules() []config.QueryRule {
	r := make([]config.QueryRule, 0, len(cluster.QueryRules))
	for _, value := range cluster.QueryRules {
		r = append(r, value)
	}
	misc.SortByKey(r, func(q config.QueryRule) uint32 { return q.Id })
	return r
}

func (cluster *Cluster) GetTopMetrics(srvid string) []config.ServerTop {
	clustertop := make([]config.ServerTop, 0)
	for _, srv := range cluster.Servers {
		top := make([]dbhelper.Processlist, 0)
		if (srvid != "" && srv.Id != srvid) || srv.IsFailed() {
			continue
		}
		topheader := srv.TopHeader()

		sv := config.ServerTop{Id: srv.Id, Url: srv.URL, Header: topheader}
		srvps := srv.FullProcessList
		if cluster.Conf.MonitorProcessListTransactions {
			// Sort by TrxTime desc, tie-broken by Time desc.
			slices.SortStableFunc(srvps, func(a, b dbhelper.Processlist) int {
				if a.TrxTime != b.TrxTime {
					return cmp.Compare(b.TrxTime, a.TrxTime)
				}
				return cmp.Compare(b.Time.Float64, a.Time.Float64)
			})
		} else {
			misc.SortByKeyDesc(srvps, func(p dbhelper.Processlist) float64 { return p.Time.Float64 })
		}
		ct := 0
		for _, value := range srvps {

			if value.Command != "Sleep" || cluster.Conf.MonitorProcessListInactive || cluster.Conf.MonitorProcessListTransactions {
				ct++
				value.Url = srv.URL
				top = append(top, value)
			}
			if ct > 60 {
				break
			}
		}
		sv.Processlist = top
		clustertop = append(clustertop, sv)
	}

	return clustertop
}

func (cluster *Cluster) GetServicePlans() []config.ServicePlan {

	type Message struct {
		Rows []config.ServicePlan `json:"rows"`
	}
	var m Message

	file, err := os.ReadFile(cluster.Conf.WorkingDir + "/serviceplan.json")
	if err != nil {
		log.Errorf("failed opening file because: %s", err.Error())
		return nil
	}

	err = json.Unmarshal([]byte(file), &m.Rows)
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "GetServicePlans  %s", err)
		return nil
	}

	return m.Rows
}

func (cluster *Cluster) GetClientCertificates() (map[string]string, error) {
	certs := make(map[string]string)
	if cluster.HaveDBTLSCert {
		cliCertPath := cluster.WorkingDir + "/client-cert.pem"
		clientCert, err := misc.ReadFile(cliCertPath)
		if err != nil {
			cluster.SetState("WARN0137", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["WARN0137"], cliCertPath, err), ErrFrom: "TOPO"})
			return certs, fmt.Errorf("Can't load certificate: %w", err)
		}
		cliKeyPath := cluster.WorkingDir + "/client-key.pem"
		clientkey, err := misc.ReadFile(cluster.WorkingDir + "/client-key.pem")
		if err != nil {
			cluster.SetState("WARN0137", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["WARN0137"], cliKeyPath, err), ErrFrom: "TOPO"})
			return certs, fmt.Errorf("Can't load certificate: %w", err)
		}
		caCertPath := cluster.WorkingDir + "/ca-cert.pem"
		caCert, err := misc.ReadFile(caCertPath)
		if err != nil {
			cluster.SetState("WARN0137", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["WARN0137"], caCertPath, err), ErrFrom: "TOPO"})
			return certs, fmt.Errorf("Can't load certificate: %w", err)
		}

		certs["clientCert"] = clientCert
		certs["clientKey"] = clientkey
		certs["caCert"] = caCert
	}

	cluster.GetStateMachine().DeleteState("WARN0137")
	return certs, nil
}

// primaryVault is the cluster's primary Vault (#2227): the Vault* fields, the projection of
// its primary secret_kv-vault entry.
func (cluster *Cluster) primaryVault() *credstore.VaultKV {
	return credstore.NewPrimaryVault(cluster.Conf)
}

// vaultPair reads key at path in the primary Vault: user and password.
func (cluster *Cluster) vaultPair(client *vault.Client, path, key string) (string, string, error) {
	v, err := cluster.primaryVault().Read(context.Background(), client, path, key)
	if err != nil {
		return "", "", err
	}
	user, pass := misc.SplitPair(v)
	return user, pass, nil
}

func (cluster *Cluster) GetVaultMonitorCredentials(client *vault.Client) (string, string, error) {
	return cluster.vaultPair(client, cluster.GetConf().User, "db-servers-credential")
}

func (cluster *Cluster) GetVaultShardProxyCredentials(client *vault.Client) (string, string, error) {
	if cluster.Conf.VaultMode == VaultConfigStoreV2 && !cluster.Conf.IsPath(cluster.Conf.MdbsProxyCredential) {
		user, pass := misc.SplitPair(cluster.Conf.Secrets.Get("shardproxy-credential").Value)
		return user, pass, nil
	}
	return cluster.vaultPair(client, cluster.Conf.MdbsProxyCredential, "shardproxy-credential")
}

func (cluster *Cluster) GetVaultProxySQLCredentials(client *vault.Client) (string, string, error) {
	if cluster.Conf.VaultMode != VaultConfigStoreV2 {
		return cluster.vaultPair(client, cluster.GetConf().ProxysqlPassword, "proxysql-password")
	}
	vkv := cluster.primaryVault()
	user := cluster.Conf.Secrets.Get("proxysql-user").Value
	pass := cluster.Conf.Secrets.Get("proxysql-password").Value
	var err error
	if cluster.Conf.IsPath(cluster.Conf.ProxysqlUser) {
		if user, err = vkv.Read(context.Background(), client, cluster.Conf.ProxysqlUser, "proxysql-user"); err != nil {
			return "", "", err
		}
	}
	if cluster.Conf.IsPath(cluster.Conf.ProxysqlPassword) {
		if pass, err = vkv.Read(context.Background(), client, cluster.GetConf().ProxysqlPassword, "proxysql-password"); err != nil {
			return "", "", err
		}
	}
	return user, pass, nil
}

func (cluster *Cluster) GetVaultReplicationCredentials(client *vault.Client) (string, string, error) {
	return cluster.vaultPair(client, cluster.GetConf().RplUser, "replication-credential")
}

// GetVaultConnection signs in to the primary Vault (approle or jwt); a failure raises ERR00089.
func (cluster *Cluster) GetVaultConnection() (*vault.Client, error) {
	if !cluster.Conf.IsVaultUsed() {
		return nil, errors.New("Not using Vault")
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModVault, config.LvlDbg, "Vault authentication (%s)", cluster.Conf.VaultAuth)
	client, err := cluster.primaryVault().Connect(context.Background())
	if err != nil {
		cluster.SetState("ERR00089", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["ERR00089"], err), ErrFrom: "TOPO"})
		cluster.CanConnectVault = false
		cluster.errorConnectVault = err
		return nil, err
	}
	cluster.CanConnectVault = true
	return client, nil
}

func (cluster *Cluster) GetCloudSubDomain() string {
	return cluster.GetConf().Cloud18SubDomain
}

func (cluster *Cluster) GetUniqueId() uint64 {
	var sid uint64
	sid, _ = strconv.ParseUint(strconv.FormatUint(crc64.Checksum([]byte(cluster.Name+cluster.GetCloudSubDomain()), cluster.GetCrcTable()), 10), 10, 64)
	return sid
}

// GetVaultToken keeps the primary Vault's session token (vault-token), sent by mail on demand.
func (cluster *Cluster) GetVaultToken() {
	if !cluster.Conf.IsVaultUsed() {
		return
	}
	client, err := cluster.primaryVault().Connect(context.Background())
	if err != nil {
		return
	}
	cluster.Conf.VaultToken = client.Token()
	cluster.Conf.SetDynamicFlag("vault-token", client.Token())
}

// initResticLocalDir resolves the default local restic archive directory used
// for disk usage checks ahead of a restic backup and, when no repository has
// been configured, persists it into BackupResticLocalRepository so later
// WorkingDir changes don't shift the configured path. It also ensures the
// directory exists on disk. This is called once from InitFromConf() at
// startup; GetResticLocalDir is a pure read and can be called repeatedly
// afterwards without side effects.
func (cluster *Cluster) initResticLocalDir() {
	repo := cluster.Conf.BackupResticLocalRepository
	if repo != "" && !config.IsSftpResticRepository(repo) && !config.IsS3ResticRepository(repo) {
		return
	}

	defaultDir := cluster.Conf.WorkingDir + "/" + config.ConstStreamingSubDir + "/archive/" + cluster.Name
	if repo == "" {
		// Persist the restic local repo path to prevent wrong paths if WorkingDir change during runtime
		cluster.Conf.BackupResticLocalRepository = defaultDir
	}
	if _, err := os.Stat(defaultDir); os.IsNotExist(err) {
		if err := os.MkdirAll(defaultDir, os.ModePerm); err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Create archive directory failed: %s,%s", defaultDir, err)
		}
	}
}

// GetResticLocalDir returns a local filesystem directory to use for disk usage
// checks ahead of a restic backup. For non-local repositories (s3:, sftp:),
// backup-restic-local-repository holds the remote spec rather than a local
// path, so the default per-cluster archive directory is returned instead.
// This is a pure read; initResticLocalDir performs the one-time directory
// creation and config persistence during startup.
func (cluster *Cluster) GetResticLocalDir() string {
	repo := cluster.Conf.BackupResticLocalRepository
	if repo != "" && !config.IsSftpResticRepository(repo) && !config.IsS3ResticRepository(repo) {
		return repo
	}
	return cluster.Conf.WorkingDir + "/" + config.ConstStreamingSubDir + "/archive/" + cluster.Name
}

// GetResticEffectiveLocalRepoPath returns the local filesystem path restic
// actually uses as its repository for local backups, applying the same
// backup-restic-repo-append-cluster resolution as ResticGetEnv (cluster_bck.go).
// GetResticLocalDir does not apply that join, so on its own it can point at
// the parent of the real per-cluster repo directory when append-cluster is
// enabled. Remote specs (s3:, sftp:) never reach resolveResticRepoPolicy's
// join logic; they fall back to the local per-cluster staging directory,
// same as GetResticLocalDir. This is a pure read: no filesystem writes.
func (cluster *Cluster) GetResticEffectiveLocalRepoPath() string {
	defaultDir := filepath.Join(cluster.Conf.WorkingDir, config.ConstStreamingSubDir, "archive", cluster.Name)

	repo := cluster.Conf.BackupResticLocalRepository
	if repo == "" || config.IsSftpResticRepository(repo) || config.IsS3ResticRepository(repo) {
		return defaultDir
	}

	localRepoPath, appendCluster := resolveResticRepoPolicy(cluster.Conf, repo, cluster)
	if localRepoPath == "" {
		return defaultDir
	}
	if appendCluster && shouldAppendClusterNameLocal(localRepoPath, cluster.Name) {
		return filepath.Join(localRepoPath, cluster.Name)
	}
	return localRepoPath
}

// GetBackupDiskPaths returns the local filesystem paths this cluster relies
// on for backup storage: each server's backup output directory, plus the
// local restic repository/staging directory when restic backups are
// enabled. Used to scope disk space monitoring to backup-relevant storage
// instead of every mount visible to the process. It performs no filesystem
// writes and never returns remote restic repo specs (s3:, sftp:) since
// GetResticEffectiveLocalRepoPath already resolves those to a local staging
// path.
func (cluster *Cluster) GetBackupDiskPaths() []string {
	seen := make(map[string]bool)
	paths := make([]string, 0, len(cluster.Servers)+1)

	add := func(p string) {
		if p == "" || seen[p] {
			return
		}
		seen[p] = true
		paths = append(paths, p)
	}

	for _, server := range cluster.Servers {
		if server == nil {
			continue
		}
		add(server.GetMyBackupDirectoryPath())
	}

	if cluster.Conf.BackupRestic {
		add(cluster.GetResticEffectiveLocalRepoPath())
	}

	return paths
}

func (cluster *Cluster) GetExecEnv() []string {
	adminuser := "admin"
	adminpassword := "repman"
	if user, ok := cluster.GetAPIUsers()[adminuser]; ok {
		adminpassword = user.Password
	}
	return append(
		os.Environ(),
		`REPLICATION_MANAGER_URL=`+cluster.Conf.MonitorAPIURL(),
		`REPLICATION_MANAGER_USER=`+adminuser,
		`REPLICATION_MANAGER_PASSWORD=`+adminpassword,
		`REPLICATION_MANAGER_CLUSTER_NAME=`+cluster.Name,
	)
}

func (cluster *Cluster) GetExternalCost(role string) float64 {
	if role == config.RoleExtDBOps {
		return cluster.Conf.Cloud18MonthlyExternalDbopsCost
	} else if role == config.RoleExtSysOps {
		return cluster.Conf.Cloud18MonthlyExternalSysopsCost
	}
	return 0
}

func (cluster *Cluster) GetTerminalManager() tty.TerminalManager {
	var terminalMgr tty.TerminalManager
	if cluster.Conf.TerminalSessionManager == "tmux" {
		terminalMgr = &tty.TmuxManager{}
	} else if cluster.Conf.TerminalSessionManager == "screen" {
		terminalMgr = &tty.ScreenManager{}
	}

	return terminalMgr
}

func (cluster *Cluster) GetAppConfig(apphost, port string) *config.AppConfig {
	// Conf.Apps is mutated under cluster.Lock() elsewhere; match that here.
	cluster.Lock()
	var cnf *config.AppConfig
	for _, c := range cluster.Conf.Apps {
		if c.AppHost == apphost && c.AppPort == port {
			cnf = c
			break
		}
	}
	cluster.Unlock()

	if cnf != nil {
		if cnf.Deployment.Variables == nil {
			cnf.Deployment.Variables = make(config.VariableMaps, 0)
		}
		if cnf.Deployment.Routes == nil {
			cnf.Deployment.Routes = make(config.Routes, 0)
		}
		if cnf.Deployment.Storages.GitClones == nil {
			cnf.Deployment.Storages.GitClones = make(config.GitClones, 0)
		}
		if cnf.Deployment.Storages.S3Mounts == nil {
			cnf.Deployment.Storages.S3Mounts = make(config.S3Mounts, 0)
		}
		if cnf.Deployment.Storages.Volumes == nil {
			cnf.Deployment.Storages.Volumes = make(config.Volumes, 0)
		}
		if cnf.Deployment.Paths == nil {
			cnf.Deployment.Paths = make(config.PathMaps, 0)
		}
		return cnf
	}

	cnf = cluster.NewAppConfig(apphost, port)
	if cnf.Deployment.Variables == nil {
		cnf.Deployment.Variables = make(config.VariableMaps, 0)
	}
	if cnf.Deployment.Routes == nil {
		cnf.Deployment.Routes = make(config.Routes, 0)
	}
	if cnf.Deployment.Storages.GitClones == nil {
		cnf.Deployment.Storages.GitClones = make(config.GitClones, 0)
	}
	if cnf.Deployment.Storages.Volumes == nil {
		cnf.Deployment.Storages.Volumes = make(config.Volumes, 0)
	}
	if cnf.Deployment.Storages.S3Mounts == nil {
		cnf.Deployment.Storages.S3Mounts = make(config.S3Mounts, 0)
	}
	if cnf.Deployment.Storages.Volumes == nil {
		cnf.Deployment.Storages.Volumes = make(config.Volumes, 0)
	}
	if cnf.Deployment.Paths == nil {
		cnf.Deployment.Paths = make(config.PathMaps, 0)
	}
	if cnf.ProvAppAgents == "" {
		cnf.ProvAppAgents = cluster.Conf.ProvAgents
	}

	return cnf
}

// SetAppLocalVolume finds the saved app volume row whose VolumeDir tokens
// include dir (e.g. "mnt"), matching whole directory tokens rather than a
// string prefix so a merged row (e.g. "data mnt") matches on "mnt". Under an
// intentional V2 multi-volume layout, more than one saved row may expose dir;
// in that case SetAppLocalVolume fails closed instead of silently returning
// the first match, so callers must require an explicit volume selection.
func (cluster *Cluster) SetAppLocalVolume(app *App, dir string) (*config.Volume, error) {
	var match *config.Volume
	for _, volume := range app.AppConfig.Deployment.Storages.Volumes {
		for _, d := range volume.GetVolumeDirs() {
			if d == dir {
				if match != nil {
					return nil, fmt.Errorf("multiple saved app volumes expose directory %q: explicit volume selection is required", dir)
				}
				match = volume
				break
			}
		}
	}

	if match == nil {
		return nil, fmt.Errorf("no existing app volume found for directory %q: explicit volume/pool selection is required", dir)
	}

	return match, nil
}

// SetAppLocalMountVolume returns the default saved volume row to place an
// ad-hoc S3 mount on when the caller has not specified VolumeName/VolumeDir
// explicitly. Selection is fail-closed under ambiguity (Phase 14):
//   - if exactly one saved volume row exposes the "mnt" directory token, use it
//   - else if the app has exactly one saved volume row in total, use it
//   - otherwise return an error: explicit placement is required
func (cluster *Cluster) SetAppLocalMountVolume(app *App) (*config.Volume, error) {
	vol, err := cluster.SetAppLocalVolume(app, config.AppMountVolumeDir)
	if err == nil {
		return vol, nil
	}

	if volumes := app.AppConfig.Deployment.Storages.Volumes; len(volumes) == 1 {
		return volumes[0], nil
	}

	return nil, fmt.Errorf("default S3 mount volume is ambiguous: %w", err)
}

func (cluster *Cluster) GetOpenSVCStats() ([]opensvc.DaemonNodeStats, error) {
	stats := make([]opensvc.DaemonNodeStats, 0)

	if cluster.Conf.ProvOrchestrator != "opensvc" {
		return stats, nil
	}

	stats, ok := cluster.OpenSVCStats.Load().([]opensvc.DaemonNodeStats)
	if !ok {
		return stats, errors.New("Failed to load OpenSVC stats")
	}
	return stats, nil
}

func (cluster *Cluster) GetStagingServerFromConfig() *ServerMonitor {
	if !cluster.Conf.TopologyStaging {
		return nil
	}

	for _, srv := range cluster.Servers {
		if srv.HostCnf == cluster.Conf.StagingServerHost {
			return srv
		}
	}

	return nil
}

func (cluster *Cluster) GetToolsVersion(name string) (*version.Version, bool) {
	toolVer, ok := cluster.VersionsMap.CheckAndGet(name)
	return toolVer, ok
}

// MarshalForWire marshals the cluster as the API sends it, before each endpoint trims it.
// It never walks the live servers, proxies and apps: they are written by the monitor under
// their own locks and have their own endpoints; "servers", "proxies" and "apps" come out as
// empty placeholders for the caller to drop or replace. encoding/json gives a field of the
// view precedence over the embedded Cluster's field of the same JSON name, so the live one
// is never visited (a json:"-" shadow would not suppress it). The configuration is the wire
// snapshot taken under the cluster lock, with its own Apps cleared (cluster.Conf.Apps[i] is
// the App's AppConfig), and the API users the map published by GetAPIUsers. Secrets are
// not masked here. Every map the walk still reads is either published whole (copy on write,
// published[T]) or marshaled under its owner's lock: a map written during the marshal kills
// the process ("concurrent map iteration and map write"), no recover catches it.
func (cluster *Cluster) MarshalForWire() ([]byte, error) {
	view := struct {
		*Cluster
		Servers  struct{}           `json:"servers"`
		Proxies  struct{}           `json:"proxies"`
		Apps     struct{}           `json:"apps"`
		Conf     *config.Config     `json:"config"`
		APIUsers map[string]APIUser `json:"apiUsers"`
	}{Cluster: cluster, Conf: cluster.GetConfigSnapshotForWire(), APIUsers: cluster.GetAPIUsers()}
	return json.Marshal(&view)
}

func (cluster *Cluster) GetCompactJson() ([]byte, error) {
	result, err := cluster.MarshalForWire()
	if err != nil {
		return nil, err
	}

	result, err = sjson.SetBytes(result, "servers", []interface{}{})
	if err != nil {
		return nil, err
	}

	result, err = sjson.SetBytes(result, "proxies", []interface{}{})
	if err != nil {
		return nil, err
	}

	result, err = sjson.SetBytes(result, "apps", []interface{}{})
	if err != nil {
		return nil, err
	}

	result, err = cluster.Conf.MaskSecretsJSON(result, "config.")
	if err != nil {
		return nil, err
	}

	// Overwrite clusterS3Providers with a safe snapshot acquired under the mutex
	// to prevent races with concurrent CRUD mutations.
	s3snap := cluster.GetS3ProvidersSnapshot()
	s3JSON, merr := json.Marshal(s3snap)
	if merr != nil {
		return nil, fmt.Errorf("marshal clusterS3Providers snapshot: %w", merr)
	}
	result, err = sjson.SetRawBytes(result, "clusterS3Providers", s3JSON)
	if err != nil {
		return nil, fmt.Errorf("set clusterS3Providers snapshot: %w", err)
	}

	// Slim the cluster-LIST payload. These subtrees are single-cluster DETAIL — the
	// dashboard reads them ONLY from the per-cluster /api/clusters/{name} fetch
	// (clusterData), never from the list (verified via a dashboard-wide read audit).
	// The full cluster object is ~77 KB/row; dropping these cuts ~48% for EVERY user's
	// cluster page on every refresh. config + apiUsers still stay (the list does read
	// those) and are handled in a follow-up. See project_api_clusters_bloat.
	for _, field := range []string{
		"configurator", "securityStates", "securityScore", "securityRemediations",
		"Whitelist", "diskStat", "workloadStates", "schemaStates",
	} {
		result, _ = sjson.DeleteBytes(result, field)
	}

	// Slim `config`: the ~500-field config struct is 36% of the row (~31 KB), but the
	// LIST reads only a handful of keys (the columns it renders + NewServerModal's
	// default-port lookup). Replace it with just those keys — GUI `row.config?.x` reads
	// still resolve, AND this drops EVERY config value (incl. secrets) that the list
	// never needed. ACLs are enforced server-side (IsValidClusterACL on the request
	// path), so this changes payload weight, not access control. Audit-derived key set;
	// full config still comes from /api/clusters/{name} on drill-in. project_api_clusters_bloat.
	leanCfg := []byte("{}")
	for _, k := range []string{
		"arbitrationExternal", "monitoringPause", "provOrchestrator",
		"backupRestic", "backupPhysicalType", "backupLogicalType", "schedulerEnabled",
		"dbServersHosts", "proxysqlPort", "maxscalePort", "haproxyWritePort",
		"haproxyReadPort", "shardproxyServers", "sphinxSqlPort", "sphinxPort",
		"provProxyRoutePort",
	} {
		if v := gjson.GetBytes(result, "config."+k); v.Exists() {
			leanCfg, _ = sjson.SetRawBytes(leanCfg, k, []byte(v.Raw))
		}
	}
	result, _ = sjson.SetRawBytes(result, "config", leanCfg)

	return result, nil
}

func (cluster *Cluster) GetWebLogsByType(logtype string) any {
	switch logtype {
	case "task":
		return &cluster.LogTask
	case "general":
		return &cluster.Log
	case "security":
		return &cluster.LogSecurity
	case "workload":
		return &cluster.LogWorkload
	case "ddl":
		return &cluster.LogDDL
	case "schema":
		return &cluster.LogSchema
	case "variable-change":
		return &cluster.LogVariableChange
	case "sysbench":
		return &cluster.SysbenchHistory
	default:
		return nil
	}
}

func (cluster *Cluster) GetAllWebLogs() map[string]any {
	logs := make(map[string]any)
	logs["general"] = &cluster.Log
	logs["task"] = &cluster.LogTask
	logs["security"] = &cluster.LogSecurity
	logs["workload"] = &cluster.LogWorkload
	logs["ddl"] = &cluster.LogDDL
	logs["schema"] = &cluster.LogSchema
	logs["variable-change"] = &cluster.LogVariableChange
	logs["sysbench"] = &cluster.SysbenchHistory
	return logs
}

func (cluster *Cluster) GetGlobalDeprecatedKeys() []string {
	aliasMap := config.GetKeyAliasMap()
	keys := make([]string, 0)
	if globalkeys, ok := cluster.deprecatedKeys["default"]; ok {
		for key := range globalkeys {
			keys = append(keys, key+" ("+aliasMap[key]+")")
		}
	}
	return keys
}

func (cluster *Cluster) GetGlobalDeprecatedKeyMap() map[string]bool {
	keys := make(map[string]bool)
	if globalkeys, ok := cluster.deprecatedKeys["default"]; ok {
		return globalkeys
	}
	return keys
}

func (cluster *Cluster) GetDeprecatedKeys() []string {
	aliasMap := config.GetKeyAliasMap()
	keys := make([]string, 0)
	if clusterkeys, ok := cluster.deprecatedKeys[cluster.Name]; ok {
		for key := range clusterkeys {
			keys = append(keys, key+" ("+aliasMap[key]+")")
		}
	}
	return keys
}

func (cluster *Cluster) GetDeprecatedKeyMap() map[string]bool {
	keys := make(map[string]bool)
	if clusterkeys, ok := cluster.deprecatedKeys[cluster.Name]; ok {
		return clusterkeys
	}
	return keys
}

func (cluster *Cluster) GetChangeMasterBaseOptForSlave(sl *ServerMonitor, master *ServerMonitor, delayed bool) dbhelper.ChangeMasterOpt {
	opt := dbhelper.ChangeMasterOpt{
		Host:        master.Host,
		Port:        master.Port,
		User:        cluster.GetRplUser(),
		Password:    cluster.GetRplPass(),
		Retry:       strconv.Itoa(cluster.Conf.ForceSlaveHeartbeatRetry),
		Heartbeat:   strconv.Itoa(cluster.Conf.ForceSlaveHeartbeatTime),
		RetryCount:  strconv.Itoa(cluster.Conf.MasterRetryCount),
		SSL:         cluster.Conf.ReplicationSSL,
		Channel:     cluster.Conf.MasterConn,
		IsDelayed:   delayed,
		PostgressDB: master.PostgressDB,
	}

	if delayed {
		opt.Delay = strconv.Itoa(cluster.Conf.HostsDelayedTime)
	}

	return opt
}

func (cluster *Cluster) GetChangeMasterBaseOptForReplGroup(sl *ServerMonitor) dbhelper.ChangeMasterOpt {
	opt := dbhelper.ChangeMasterOpt{
		User:        cluster.GetRplUser(),
		Password:    cluster.GetRplPass(),
		Retry:       strconv.Itoa(cluster.Conf.ForceSlaveHeartbeatRetry),
		Heartbeat:   strconv.Itoa(cluster.Conf.ForceSlaveHeartbeatTime),
		RetryCount:  strconv.Itoa(cluster.Conf.MasterRetryCount),
		Mode:        "GROUP_REPL",
		Channel:     "group_replication_recovery",
		IsDelayed:   sl.IsDelayed,
		Delay:       strconv.Itoa(cluster.Conf.HostsDelayedTime),
		SSL:         cluster.Conf.ReplicationSSL,
		PostgressDB: sl.PostgressDB,
	}

	return opt
}

func (cluster *Cluster) GetChangeMasterBaseOptForMxs(sl *ServerMonitor, master *ServerMonitor) dbhelper.ChangeMasterOpt {
	return dbhelper.ChangeMasterOpt{
		Host:      master.Host,
		Port:      master.Port,
		User:      cluster.GetRplUser(),
		Password:  cluster.GetRplPass(),
		Retry:     strconv.Itoa(cluster.Conf.ForceSlaveHeartbeatRetry),
		Heartbeat: strconv.Itoa(cluster.Conf.ForceSlaveHeartbeatTime),
		Mode:      "MXS",
		SSL:       cluster.Conf.ReplicationSSL,
	}
}

func (cluster *Cluster) GetDiskStat(dirpath string) (*misc.DiskUsageStat, error) {
	diskstat := cluster.DiskStatManager.GetStatByClosestMount(dirpath)
	if diskstat == nil {
		err := cluster.UpdateDiskStat(dirpath)
		if err != nil {
			return nil, fmt.Errorf("No disk stat found for backup directory %s", dirpath)
		}

		diskstat = cluster.DiskStatManager.GetStatByClosestMount(dirpath)
		if diskstat == nil {
			return nil, fmt.Errorf("No disk stat found for backup directory %s", dirpath)
		}
	}
	return diskstat, nil
}

func (cluster *Cluster) GetEstimatedBackupSize(backtype string) (uint64, error) {
	if !cluster.Conf.BackupEstimateSize {
		return 0, nil
	}

	bcksrv := cluster.GetBackupServer()
	if bcksrv == nil {
		bcksrv = cluster.GetMaster()
		if bcksrv == nil {
			return 0, fmt.Errorf("No backup server or master server found for cluster %s", cluster.Name)
		}
	}

	// Estimate size if disk usage is over treshold and estimate size is enabled. For binlog we will always estimate size to 2GB
	required := uint64(0)

	switch backtype {
	case "logical", "physical":
		_, prev := bcksrv.GetLatestMeta(backtype)
		if prev != nil && prev.Completed {
			required = uint64(prev.Size * int64(100+cluster.Conf.BackupGrowthPercentage) / 100)

			// If not keep until valid, we need to add the size of the previous backup to the free space
			if cluster.Conf.BackupKeepUntilValid {
				required += required
			}

		} else {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "No previous %s backup found for size estimation on server %s. Skipping size estimation.", backtype, bcksrv.URL)
			return 0, nil
		}
	case "binlog":
		// Max binlog size per file is 1GB, additional 1GB for unexpected growth
		required = 2 * 1024 * 1024 * 1024
	}

	return required, nil
}

func (cluster *Cluster) GetSchedule(myname string) *cron.Entry {
	if entry, ok := cluster.Schedule[myname]; ok {
		return &entry
	}

	return nil
}

// ownsServer: the server belongs to this cluster. A child's or staging cluster's server that
// this cluster monitors because it replicates from it (AddChildServers) has its own cluster as
// SourceClusterName; a server with no source cluster known is this cluster's own.
func (cluster *Cluster) ownsServer(s *ServerMonitor) bool {
	return s != nil && (s.SourceClusterName == "" || s.SourceClusterName == cluster.Name)
}

// ownServers are the servers this cluster owns: the ones a service or link action of this
// cluster may act on (provision, unprovision, bootstrap, resize). The others are only monitored
// here (and repointed by a failover, which handles them on purpose).
func (cluster *Cluster) ownServers() []*ServerMonitor {
	own := make([]*ServerMonitor, 0, len(cluster.Servers))
	for _, s := range cluster.Servers {
		if cluster.ownsServer(s) {
			own = append(own, s)
		}
	}
	return own
}
