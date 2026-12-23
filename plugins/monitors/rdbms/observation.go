// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

// Package rdbms is the database monitor (monitor_rdbms) of MariaDB, MySQL, Percona and
// PostgreSQL: one monitor for the four, their differences in dbhelper's engine branches (T1, T23).
// It imports utils and config, never the cluster package.
//
// Today it holds the Observation, what the monitor read of a server (its version, variables and
// status), and the engine predicates over it. cluster.ServerMonitor embeds the Observation: its
// fields and predicates are promoted, so the HA paths, the checks and the GUI read them unchanged
// (server.Variables, server.HasGtidStrictMode()). The engine reads and the per-server checks move
// here next, behind the seam of doc/implementation/plugins/monitors/RDBMS_SEAM.md.
package rdbms

import (
	"strconv"
	"strings"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/version"
)

// Observation is what the database monitor read of a server at its last check.
type Observation struct {
	DBVersion  *version.Version   `json:"dbVersion"`
	Variables  *config.StringsMap `json:"-"`
	Status     *config.StringsMap `json:"-"`
	PrevStatus *config.StringsMap `json:"-"`
}

// GetDatabaseUptime returns the database server's uptime in seconds, read from
// the already-collected status snapshot (dbhelper.GetStatus normalises the
// per-vendor uptime to the UPTIME key), so it costs no extra query. A
// reprovisioned or restarted server reports a freshly reset (low) uptime, which
// is what lets a test confirm the servers were actually cycled.
func (o *Observation) GetDatabaseUptime() int64 {
	if o.Status == nil {
		return 0
	}
	uptime, _ := strconv.ParseInt(o.Status.Get("UPTIME"), 10, 64)
	return uptime
}

func (o *Observation) GetServerConnections() int {
	res, _ := strconv.Atoi(o.Status.Get("THREADS_RUNNING"))
	return res
}

func (o *Observation) GetStatusDeltaValue(name string) int {
	cur, err := strconv.Atoi(o.Status.Get(name))
	prev, err2 := strconv.Atoi(o.PrevStatus.Get(name))
	if err != nil || err2 != nil {
		return 0
	}
	return cur - prev
}

func (o *Observation) GetVersion() *version.Version {
	return o.DBVersion
}

func (o *Observation) HasBinlog() bool {
	return o.Variables.Get("LOG_BIN") == "ON"
}

func (o *Observation) HasBinlogCompress() bool {
	return o.Variables.Get("LOG_BIN_COMPRESS") == "ON"
}

func (o *Observation) HasBinlogDurable() bool {
	return o.Variables.Get("SYNC_BINLOG") == "1"
}

func (o *Observation) HasBinlogMixed() bool {
	return o.Variables.Get("BINLOG_FORMAT") == "MIXED"
}

func (o *Observation) HasBinlogRow() bool {
	return o.Variables.Get("BINLOG_FORMAT") == "ROW"
}

func (o *Observation) HasBinlogRowAnnotate() bool {
	return o.Variables.Get("BINLOG_ANNOTATE_ROW_EVENTS") == "ON"
}

func (o *Observation) HasBinlogSlaveUpdates() bool {
	return o.Variables.Get("LOG_SLAVE_UPDATES") == "ON"
}

func (o *Observation) HasBinlogSlowSlaveQueries() bool {
	return o.Variables.Get("LOG_SLOW_SLAVE_STATEMENTS") == "ON"
}

func (o *Observation) HasBinlogStatement() bool {
	return o.Variables.Get("BINLOG_FORMAT") == "STATEMENT"
}

func (o *Observation) HasEventScheduler() bool {
	return o.Variables.Get("EVENT_SCHEDULER") == "ON"
}

func (o *Observation) HasGtidStrictMode() bool {
	return o.Variables.Get("GTID_STRICT_MODE") == "ON"
}

func (o *Observation) HasInnoDBChecksum() bool {
	return o.Variables.Get("INNODB_CHECKSUM") != "NONE"
}

func (o *Observation) HasInnoDBRedoLogDurable() bool {
	return o.Variables.Get("INNODB_FLUSH_LOG_AT_TRX_COMMIT") == "1"
}

func (o *Observation) HasLogGeneral() bool {
	return o.Variables.Get("GENERAL_LOG") == "ON"
}

func (o *Observation) HasLogPFS() bool {
	return o.Variables.Get("PERFORMANCE_SCHEMA") == "ON"
}

func (o *Observation) HasLogSlowQuery() bool {
	return o.Variables.Get("SLOW_QUERY_LOG") == "ON"
}

func (o *Observation) HasLogsInSystemTables() bool {
	return o.Variables.Get("LOG_OUTPUT") == "TABLE"
}

func (o *Observation) HasSSL() bool {
	if o.DBVersion.IsMySQLOrPerconaGreater84() {
		return o.Variables.Get("SSL_CA") != "" && o.Variables.Get("SSL_CERT") != "" && o.Variables.Get("SSL_KEY") != ""
	}
	return o.Variables.Get("HAVE_SSL") == "YES"
}

func (o *Observation) HasSemiSync() bool {
	return o.IsSemiSyncReplica() || o.IsSemiSyncMaster()
}

func (o *Observation) HasSlaveIndempotent() bool {
	return o.Variables.Get("SLAVE_EXEC_MODE") == "IDEMPOTENT"
}

func (o *Observation) HasSlaveParallelAggressive() bool {
	return o.Variables.Get("SLAVE_PARALLEL_MODE") == "AGGRESSIVE"
}

func (o *Observation) HasSlaveParallelConservative() bool {
	return o.Variables.Get("SLAVE_PARALLEL_MODE") == "CONSERVATIVE"
}

func (o *Observation) HasSlaveParallelMinimal() bool {
	return o.Variables.Get("SLAVE_PARALLEL_MODE") == "MINIMAL"
}

func (o *Observation) HasSlaveParallelOptimistic() bool {
	return o.Variables.Get("SLAVE_PARALLEL_MODE") == "OPTIMISTIC"
}

func (o *Observation) HasSlaveParallelSerialized() bool {
	return o.Variables.Get("SLAVE_PARALLEL_MODE") == "NONE"
}

func (o *Observation) HasSuperReadOnlyCapability() bool {
	return o.DBVersion.IsMySQLOrPerconaGreater57()
}

func (o *Observation) HasUserStats() bool {
	return o.Variables.Get("USERSTAT") == "ON"
}

func (o *Observation) HasWsrep() bool {
	return o.Variables.Get("WSREP_ON") == "ON"
}

func (o *Observation) HasWsrepDonor() bool {
	if o.Status.Get("WSREP_LOCAL_STATE") == "2" {
		return true
	}
	return false
}

func (o *Observation) HasWsrepPrimary() bool {
	if o.Status.Get("WSREP_CLUSTER_STATUS") == "PRIMARY" {
		return true
	}
	return false
}

func (o *Observation) HasWsrepSync() bool {
	if o.Status.Get("WSREP_LOCAL_STATE") == "4" {
		return true
	}
	return false
}

func (o *Observation) IsAcid() bool {
	if o.DBVersion.IsPostgreSQL() {
		if o.Variables.Get("FSYNC") == "ON" && o.Variables.Get("SYNCHRONOUS_COMMIT") == "ON" {
			return true
		}
	} else {
		syncBin := o.Variables.Get("SYNC_BINLOG")
		logFlush := o.Variables.Get("INNODB_FLUSH_LOG_AT_TRX_COMMIT")
		if syncBin == "1" && logFlush == "1" {
			return true
		}
	}

	return false
}

func (o *Observation) IsMariaDB() bool {
	if o.DBVersion == nil {
		return true
	}
	return o.DBVersion.IsMariaDB()
}

func (o *Observation) IsMySQL() bool {
	return o.DBVersion.IsMySQL()
}

func (o *Observation) IsMysqlDumpUValidOption(option string) bool {
	if strings.Contains(strings.ToLower(option), "system") && strings.Contains(strings.ToLower(option), "all") {
		if o.IsMySQL() {
			return false
		}
		if o.IsMariaDB() {
			if o.DBVersion.Major == 10 && o.DBVersion.Minor == 2 && o.DBVersion.Release >= 36 {
				return true
			}
			if o.DBVersion.Major == 10 && o.DBVersion.Minor == 3 && o.DBVersion.Release >= 27 {
				return true
			}
			if o.DBVersion.Major == 10 && o.DBVersion.Minor == 4 && o.DBVersion.Release >= 17 {
				return true
			}
			if o.DBVersion.Major == 10 && o.DBVersion.Minor == 5 && o.DBVersion.Release >= 8 {
				return true
			}
			if o.DBVersion.Major > 10 || (o.DBVersion.Major == 10 && o.DBVersion.Minor > 5) {
				return true
			}
		}
		return false
	}
	return true
	//BackupMysqldumpOptions
}

func (o *Observation) IsReplicationUsingGtidStrict() bool {
	if o.IsMariaDB() {
		if o.Variables.Get("GTID_STRICT_MODE") == "ON" {
			return true
		} else {
			return false
		}
	} else {
		return true
	}
}

func (o *Observation) IsSemiSyncMaster() bool {
	return o.Status.Get("RPL_SEMI_SYNC_MASTER_STATUS") == "ON" || o.Status.Get("RPL_SEMI_SYNC_SOURCE_STATUS") == "ON"
}

func (o *Observation) IsSemiSyncReplica() bool {
	// If MySQL or Percona 8.0 or greater
	if o.DBVersion.IsMySQLOrPercona() && o.DBVersion.GreaterEqual("8.0") {
		return o.Status.Get("RPL_SEMI_SYNC_SLAVE_STATUS") == "ON" || o.Status.Get("RPL_SEMI_SYNC_REPLICA_STATUS") == "ON"
	}
	if o.DBVersion.IsMariaDB() || (o.DBVersion.IsMySQLOrPercona() && o.DBVersion.Lower("8.0")) {
		return o.Status.Get("RPL_SEMI_SYNC_SLAVE_STATUS") == "ON"
	}

	return false
}

// IsSemiSyncReplicaEnabled reports whether semi-sync is enabled on the replica side of this server as
// configured (SHOW VARIABLES: rpl_semi_sync_slave_enabled on MariaDB and MySQL / Percona before 8.0.26,
// rpl_semi_sync_replica_enabled from 8.0.26), not as operating: it stays true while the replica status
// (IsSemiSyncReplica) turns OFF, which is the difference the election check relies on.
// Either name set to ON counts (a contradiction reads as enabled); a variable that is absent (plugin not
// loaded, variables not read yet, PostgreSQL) reads as not enabled.
func (o *Observation) IsSemiSyncReplicaEnabled() bool {
	if o.Variables == nil || o.Variables.Map == nil {
		return false
	}
	for _, name := range []string{"RPL_SEMI_SYNC_SLAVE_ENABLED", "RPL_SEMI_SYNC_REPLICA_ENABLED"} {
		if v := o.Variables.Get(name); strings.EqualFold(v, "ON") || v == "1" {
			return true
		}
	}
	return false
}
