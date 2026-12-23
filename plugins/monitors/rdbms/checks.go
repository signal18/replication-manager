// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package rdbms

import (
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/dbhelper"
)

// Finding is one check's result: the state of the server the cluster opens, exactly as it opened
// it before the check moved here (its key, its severity word, its origin). The
// cluster turns it into the state (clusterError[Key] formatted with Args, or Text), in the
// cluster's main state machine (Domain "", as today), so T3/T5 stay in one place.
type Finding struct {
	Key      string        // the clusterError key: ERR00076, WARN0060, MDEV20821...
	Severity string        // the state's ErrType, as the check always wrote it (WARN, WARNING, ERROR, INFO)
	From     string        // the state's ErrFrom: MON, TOPO, CONF
	Domain   string        // the state machine: "" the cluster's (HA), as today
	Args     []interface{} // the arguments of the clusterError message
	Text     string        // a fixed description, used instead of the message when set
	// NoServer: the state names no server (no ServerUrl), as its check always opened it
	NoServer bool
}

// The groups of checks, each run where the cluster always ran it.
const (
	ChecksVersion     = "version"      // the known bugs of the version (start of the check, on the previous observation)
	ChecksSlowQueries = "slow-queries" // after the status read: slow queries a second
	ChecksConnections = "connections"  // at the end of the refresh: connections near the limit
	ChecksDisks       = "disks"        // the DISKS plugin's disks (with the scheduler)
	ChecksMaster      = "master"       // the topology detection's settings check of the master
	ChecksReplica     = "replica"      // the topology detection's settings check of a replica

	// the checks of the reads of a Refresh (Settings.Reads), each where the cluster applies its read
	ChecksEvents            = "events"              // the events read failed (ERR00073)
	ChecksProcessList       = "processlist"         // the processlist read failed (ERR00075)
	ChecksBinlogDumpThreads = "binlog-dump-threads" // the binlog dump threads read: disk full (WARN0100) or failed (ERR00014)
	ChecksPluginsDiskFull   = "plugins-disk-full"   // the binlog dump threads read with the plugins found the disk full (WARN0100)
	ChecksMetaDataLocks     = "metadata-locks"      // the metadata locks read failed (WARN0122)
	ChecksWalArchive        = "wal-archive"         // the PostgreSQL WAL archiver fails (WARN0232)
	ChecksColumnstore       = "columnstore"         // ColumnStore serves no query at its last probe (ERR00142)
)

// Settings: what the checks read besides the Observation, copied per call.
type Settings struct {
	Group string // one of the Checks* groups
	URL   string // the server's URL, the argument of its messages

	PostgreSQL bool   // the server is a PostgreSQL host
	Topology   string // the cluster's topology
	Discovered bool   // the cluster is discovered
	Elapsed    int64  // seconds between this check and the previous one (slow queries)

	DiskUsagePct int // monitoring-disk-usage-pct

	AutorejoinFlashback  bool
	ForceSlaveSemisync   bool
	ForceBinlogRow       bool
	ForceSyncBinlog      bool
	ForceSyncInnoDB      bool
	ForceBinlogAnnotate  bool
	ForceBinlogChecksum  bool
	ForceBinlogCompress  bool
	ForceBinlogSlowQ     bool
	ForceSlaveGtid       bool
	ForceSlaveGtidStrict bool

	ReplicationUsingGtid string // the replica's Using_Gtid (GetReplicationUsingGtid)

	Reads           *RefreshReads // the reads of this check's Refresh (the read groups)
	ColumnstoreDown string        // why ColumnStore served no query at its last probe, "" it did

	// what the server's last refresh made of its observation (the Have* flags the HA paths read
	// on the server, set by ServerMonitor.Refresh) and the disks the DISKS plugin reported
	HaveSemiSync, HaveInnodbTrxCommit, HaveChecksum, HaveBinlogSync, HaveBinlogRow, HaveBinlogAnnotate bool
	HaveBinlogSlowqueries, HaveBinlogCompress, HaveBinlogSlaveUpdates, HaveGtidStrictMode              bool
	Disks                                                                                              []dbhelper.Disk
}

func (s Settings) server(key, severity, from string, args ...interface{}) Finding {
	return Finding{Key: key, Severity: severity, From: from, Args: append([]interface{}{s.URL}, args...)}
}

// ColumnstoreDownReason is the reason a ColumnStore probe error means the engine cannot serve
// queries (its PrimProc gone, its system catalog unreachable), "" for any other error (the table
// dropped since the dictionary was read, a timeout of a busy server).
func ColumnstoreDownReason(err error) string {
	var me *mysql.MySQLError
	if err == nil || !errors.As(err, &me) {
		return ""
	}
	// ER_INTERNAL_ERROR: ColumnStore's own errors, the engine's message kept
	if me.Number == 1815 {
		return me.Message
	}
	return ""
}

// readChecks: the findings of the reads of a Refresh (the read groups).
func (s Settings) readChecks() []Finding {
	r := s.Reads
	if r == nil {
		return nil
	}
	var out []Finding
	switch s.Group {
	case ChecksEvents:
		if r.Events.Err != nil {
			out = append(out, Finding{Key: "ERR00073", Severity: config.LvlErr, From: "MON", Args: []interface{}{s.URL}, NoServer: true})
		}
	case ChecksProcessList:
		if err := r.ProcessList.Err; err != nil {
			out = append(out, Finding{Key: "ERR00075", Severity: config.LvlWarn, From: "MON", Args: []interface{}{err}})
		}
	case ChecksBinlogDumpThreads:
		if err := r.BinlogDumpThreads.Err; diskFull(err) {
			out = append(out, s.server("WARN0100", config.LvlWarn, "CONF", err)) // no space left on device
		} else if err != nil {
			out = append(out, s.server("ERR00014", config.LvlErr, "CONF", err))
		}
	case ChecksPluginsDiskFull:
		if err := r.PluginsBinlogDumpThreads.Err; diskFull(err) {
			out = append(out, s.server("WARN0100", config.LvlWarn, "CONF", err))
		}
	case ChecksMetaDataLocks:
		if err := r.MetaDataLocks.Err; err != nil {
			out = append(out, Finding{Key: "WARN0122", Severity: config.LvlWarn, From: "SRV", Args: []interface{}{fmt.Sprintf("Could not get Metat data locks  %s %s", s.URL, err.Error())}})
		}
	case ChecksWalArchive:
		// the archive_command of a segment keeps failing and segments wait in pg_wal: the
		// primary's disk fills up while they wait
		if st := r.Archiver.Value; r.Archiver.Done && r.Archiver.Err == nil && st.Ready > 0 && st.LastFailed.After(st.LastArchived) {
			out = append(out, s.server("WARN0232", "WARNING", "MON", st.Ready, st.FailedCount, st.LastFailed.Format(time.RFC3339)))
		}
	}
	return out
}

// HasHighNumberSlowQueries: more than 20 slow queries a second since the previous check
// (elapsed seconds), long_query_time not set to log every query.
func (o *Observation) HasHighNumberSlowQueries(elapsed int64) bool {
	if o.Variables.Get("LONG_QUERY_TIME") == "0" || o.Variables.Get("LONG_QUERY_TIME") == "0.000010" {
		return false
	}
	slowquerynow, _ := strconv.ParseInt(o.Status.Get("SLOW_QUERIES"), 10, 64)
	slowquerybefore, _ := strconv.ParseInt(o.PrevStatus.Get("SLOW_QUERIES"), 10, 64)
	if elapsed > 0 {
		if (slowquerynow-slowquerybefore)/elapsed > 20 {
			return true
		}
	}
	return false
}

// Checks: the findings of the pure checks of one group on the observation.
func (engine) Checks(o *Observation, s Settings) []Finding {
	var out []Finding
	add := func(f Finding) { out = append(out, f) }
	multi := s.Topology == config.TopoMultiMasterWsrep || s.Topology == config.TopoMultiMasterGrouprep
	mariadb := o.IsMariaDB()
	switch s.Group {
	case ChecksEvents, ChecksProcessList, ChecksBinlogDumpThreads, ChecksPluginsDiskFull, ChecksMetaDataLocks, ChecksWalArchive:
		return s.readChecks()
	case ChecksColumnstore:
		if s.ColumnstoreDown != "" {
			// the engine serves no query: nothing is restarted, the operator restarts the database
			add(s.server("ERR00142", config.LvlErr, "MON", s.ColumnstoreDown))
		}
	case ChecksVersion:
		v := o.DBVersion
		if v.IsMariaDB() && v.LowerReleaseList("10.4.12", "10.5.1") {
			add(s.server("MDEV20821", "WARNING", "MON"))
		}
		if v.IsMariaDB() && !o.HasBinlogRow() && v.LowerReleaseList("10.2.44", "10.3.35", "10.4.25", "10.5.16", "10.6.8", "10.7.4", "10.8.3", "10.9.1") {
			add(s.server("MDEV28310", "WARNING", "MON"))
		}
		if v.IsMariaDB() && !o.HasBinlogRow() && o.Variables.Get("INNODB_AUTOINC_LOCK_MODE") == "2" && (v.GreaterEqualRelease("10.2") || v.LowerReleaseList("10.3.35", " 10.4.25", " 10.5.16", " 10.6.8", " 10.7.4", " 10.8.3")) {
			add(s.server("MDEV19577", "WARNING", "MON"))
		}
	case ChecksSlowQueries:
		if o.HasHighNumberSlowQueries(s.Elapsed) {
			add(s.server("WARN0088", config.LvlInfo, "MON"))
		}
	case ChecksConnections:
		maxCx, _ := strconv.ParseInt(o.Variables.Get("MAX_CONNECTIONS"), 10, 64)
		curCx, _ := strconv.ParseInt(o.Status.Get("THREADS_CONNECTED"), 10, 64)
		if curCx > maxCx*80/100 {
			add(s.server("ERR00076", config.LvlWarn, "MON"))
		}
	case ChecksDisks:
		for _, d := range s.Disks {
			if d.Used/d.Total*100 > int32(s.DiskUsagePct) {
				add(s.server("ERR00079", "WARNING", "MON"))
			}
		}
	case ChecksMaster:
		// every warning is the else of an enforcement: none when the setting enforces it
		if !s.PostgreSQL && !(s.ForceSlaveSemisync && !s.HaveSemiSync) && !s.HaveSemiSync && !multi {
			add(s.server("WARN0060", "WARNING", "TOPO"))
		}
		if !s.ForceBinlogRow && !s.HaveBinlogRow && s.AutorejoinFlashback {
			add(s.server("WARN0061", "WARNING", "TOPO"))
		}
		if !s.ForceSyncBinlog && !s.HaveBinlogSync {
			add(s.server("WARN0062", "WARNING", "TOPO"))
		}
		if !s.ForceSyncInnoDB && !s.HaveBinlogSync {
			add(s.server("WARN0064", "WARNING", "TOPO"))
		}
		if !s.ForceBinlogAnnotate && !s.HaveBinlogAnnotate && mariadb {
			add(s.server("WARN0067", "WARNING", "TOPO"))
		}
		if !s.ForceBinlogChecksum && !s.HaveChecksum {
			add(s.server("WARN0065", "WARNING", "TOPO"))
		}
		if !(s.ForceBinlogCompress && mariadb) && !s.HaveBinlogCompress && o.DBVersion.IsMariaDB() && o.DBVersion.Major >= 10 && o.DBVersion.Minor >= 2 {
			add(s.server("WARN0068", "WARNING", "TOPO"))
		}
		if !s.HaveBinlogSlaveUpdates && !s.PostgreSQL {
			add(s.server("WARN0069", "WARNING", "TOPO"))
		}
		if !s.HaveGtidStrictMode && o.DBVersion.Flavor == "MariaDB" && !multi {
			add(s.server("WARN0070", "WARNING", "TOPO"))
		}
		if !o.IsAcid() && s.Discovered {
			add(Finding{Key: "WARN0007", Severity: "WARNING", From: "CONF", Text: notAcidText})
		}
	case ChecksReplica:
		if !s.PostgreSQL && !(s.ForceSlaveSemisync && !s.HaveSemiSync && !multi) && !s.HaveSemiSync && !multi {
			add(s.server("WARN0048", config.LvlWarn, "TOPO"))
		}
		if !s.ForceBinlogRow && !s.HaveBinlogRow && (s.AutorejoinFlashback || s.Topology == config.TopoMultiMasterWsrep) {
			add(s.server("WARN0049", config.LvlWarn, "TOPO"))
		}
		if !s.ForceSlaveGtid && s.ReplicationUsingGtid == "No" && s.Topology != config.TopoMultiMasterWsrep && mariadb {
			add(s.server("WARN0051", config.LvlWarn, "TOPO"))
		}
		if !(s.ForceSlaveGtidStrict && !o.IsReplicationUsingGtidStrict() && s.Topology != config.TopoMultiMasterWsrep && mariadb) && !o.IsReplicationUsingGtidStrict() && s.Topology != config.TopoMultiMasterWsrep && mariadb {
			add(s.server("WARN0058", config.LvlWarn, "TOPO"))
		}
		if !s.ForceSyncInnoDB && !s.HaveInnodbTrxCommit {
			add(s.server("WARN0052", config.LvlWarn, "TOPO"))
		}
		if !s.ForceBinlogChecksum && !s.HaveChecksum {
			add(s.server("WARN0053", config.LvlWarn, "TOPO"))
		}
		if !s.ForceBinlogSlowQ && !s.HaveBinlogSlowqueries {
			add(s.server("WARN0054", config.LvlWarn, "TOPO"))
		}
		if !(s.ForceBinlogAnnotate && mariadb) && !s.HaveBinlogAnnotate && mariadb {
			add(s.server("WARN0055", config.LvlWarn, "TOPO"))
		}
		compressible := o.DBVersion.IsMariaDB() && o.DBVersion.Major >= 10 && o.DBVersion.Minor >= 2
		if !s.ForceBinlogCompress && !s.HaveBinlogCompress && compressible {
			add(s.server("WARN0056", config.LvlWarn, "TOPO"))
		}
		if !s.HaveBinlogSlaveUpdates && !s.PostgreSQL {
			add(s.server("WARN0057", config.LvlWarn, "TOPO"))
		}
		if !o.IsAcid() && s.Discovered {
			add(Finding{Key: "WARN0007", Severity: config.LvlWarn, From: "CONF", Text: notAcidText})
		}
	}
	return out
}

const notAcidText = "At least one server is not ACID-compliant. Please make sure that sync_binlog and innodb_flush_log_at_trx_commit are set to 1"
