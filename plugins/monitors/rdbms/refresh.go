// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package rdbms

import (
	"context"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/dbhelper"
	"github.com/signal18/replication-manager/utils/version"
)

// Read is one read of a check: what it returned, the statement it ran (its SQL log) and its
// error. Done is false when the check did not run it (its setting off, or the check stopped
// before it).
type Read[T any] struct {
	Value T
	Logs  string
	Err   error
	Done  bool
}

func read[T any](v T, logs string, err error) Read[T] {
	return Read[T]{Value: v, Logs: logs, Err: err, Done: true}
}

// RefreshReads is what one Refresh read of a database server, each read as it came back: the values,
// the statements and the errors. Refresh makes no decision on them beyond the ones that choose
// the next read; the cluster applies them to the server (its Observation and its fields) in the
// order they were always applied, and opens the states.
type RefreshReads struct {
	// Maxscale: the server answered as a MaxScale binlog relay (maxscale binlog mode only)
	Maxscale        bool
	MaxscaleVersion int

	Version Read[*version.Version]
	// Variables: the server's variables, upper-cased; GTIDExecuted is the complete GTID set this
	// read acquired, GTIDRead whether it acquired one
	Variables     Read[map[string]string]
	GTIDExecuted  string
	GTIDRead      bool
	CaseVariables Read[map[string]string] // the values as the server has them (SensitiveVariables)
	// PFSConsumers: the performance schema consumers, read when the performance schema is on
	// and the cluster allows it (RefreshSettings.PFSSlowQuery)
	PFSConsumers Read[map[string]string]

	GroupReplicationMaster Read[bool]
	GroupReplicationSlave  Read[bool]
	Events                 Read[[]dbhelper.Event]
	Users                  Read[map[string]*dbhelper.Grant]
	ProcessList            Read[[]dbhelper.Processlist]

	MasterStatus      Read[dbhelper.MasterStatus]
	BinlogDumpThreads Read[int]
	// Archiver: the PostgreSQL WAL archiver (pg_stat_archiver), read on a server that archives
	Archiver     Read[dbhelper.PostgresArchiver]
	EngineInnoDB Read[map[string]string]
	Disks        Read[[]dbhelper.Disk]

	Status         Read[map[string]string]
	PFSInstruments Read[map[string]string]

	Plugins Read[map[string]*dbhelper.Plugin]
	// PluginsBinlogDumpThreads: the binlog dump threads read again with the plugins
	PluginsBinlogDumpThreads Read[int]
	// ColumnstoreProbe: the read of one row of a ColumnStore table, with the plugins, on a server
	// whose ColumnStore plugin is active (its Value is the statement)
	ColumnstoreProbe Read[string]
	MetaDataLocks    Read[[]dbhelper.MetaDataLock]
}

// RefreshSettings: the settings the reads of a check depend on, and what the cluster holds of
// the server's previous checks that chooses a read, copied per call.
type RefreshSettings struct {
	Host string // the monitored host name: group replication member, PostgreSQL HOSTNAME

	MaxscaleBinlog  bool // mxs-binlog-on
	MaxscalePinloki bool // the MaxScale relay is pinloki

	GroupReplication bool // multi-master-grouprep

	ProcessList                  bool // monitoring-processlist
	ProcessListInactive          bool
	ProcessListTransactions      bool
	ProcessListInformationSchema bool
	ProcessListLimit             string
	ProcessListQueryLength       int

	InnoDBStatus bool // monitoring-innodb-status
	PFSMutex     bool // monitoring-performance-schema-mutex
	PFSLatch     bool // monitoring-performance-schema-latch
	PFSMemory    bool // monitoring-performance-schema-memory

	Plugins     bool // monitoring-plugins
	PluginsTick bool // this check is the one that reads the plugins (every 60 ticks)

	// PFSSlowQuery: the performance schema consumers may be read (no reseed of the server runs
	// and it is not the server of a running backup)
	PFSSlowQuery bool

	// ColumnstoreSchema, ColumnstoreTable: the ColumnStore table the probe reads (the first of
	// the server's table dictionary), "" none; ColumnstoreTimeout bounds the probe
	ColumnstoreSchema  string
	ColumnstoreTable   string
	ColumnstoreTimeout time.Duration

	// the previous checks
	DiskMonitor   bool   // the DISKS plugin is installed (HaveDiskMonitor)
	MetaDataLocks bool   // the METADATA_LOCK_INFO plugin is installed (HaveMetaDataLocksLog)
	GTIDKnown     bool   // a GTID snapshot was acquired before (GTIDBinlogPos set)
	GTIDExecuted  string // that snapshot's set
}

// Engine is the database monitor of one engine family: its reads (F1, under the context's
// deadline, F2) and its checks.
type Engine interface {
	Refresh(ctx context.Context, db *sqlx.DB, prev *Observation, s RefreshSettings) (*RefreshReads, error)
	Checks(o *Observation, s Settings) []Finding
}

// Monitor is the engine of MariaDB, MySQL, Percona and PostgreSQL: their reads differ by
// version branches in dbhelper (T1, T23), not by package.
var Monitor Engine = engine{}

type engine struct{}

// diskFull: the error of a read the server could not answer for lack of space.
func diskFull(err error) bool {
	return err != nil && (strings.Contains(err.Error(), "Errcode: 28 ") || strings.Contains(err.Error(), "errno: 28 "))
}

// DiskFull tells whether a read failed for lack of space on the server (ERRCODE 28).
func DiskFull(err error) bool { return diskFull(err) }

// Refresh reads the server, in the order and under the conditions of the monitor's check, and
// stops where the check stops: a variables read that failed, a binlog dump threads read that
// found the disk full, a MaxScale relay before its status. prev is the server's Observation of
// the previous check (its version chooses the reads when this check does not read it). The error
// is ctx's, checked between reads; each read's own error is in its Read.
func (engine) Refresh(ctx context.Context, db *sqlx.DB, prev *Observation, s RefreshSettings) (*RefreshReads, error) {
	r := &RefreshReads{}
	ver := prev.DBVersion
	if s.MaxscaleBinlog {
		if s.MaxscalePinloki {
			// pinloki does not answer @@maxscale_version (it echoes the text back): it names itself
			// in @@version_comment, and gives no version number
			r.Maxscale = dbhelper.IsMaxscalePinloki(db)
		} else {
			mxsversion, _ := dbhelper.GetMaxscaleVersion(db)
			r.Maxscale = mxsversion != ""
			r.MaxscaleVersion = dbhelper.MariaDBVersion(mxsversion)
		}
	}
	relay := s.MaxscaleBinlog && r.Maxscale
	if !relay {
		// maxscale does not answer the variables
		if err := ctx.Err(); err != nil {
			return r, err
		}
		v, logs, err := dbhelper.GetDBVersion(db)
		r.Version = read(v, logs, err)
		ver = v

		vars, logs, err := dbhelper.GetServerVariables(db, ver)
		r.GTIDExecuted, r.GTIDRead = vars["GTID_EXECUTED"]
		if err == nil && ver != nil && ver.IsPostgreSQL() {
			if _, ok := vars["HOSTNAME"]; !ok {
				// PostgreSQL has no hostname setting: the graphite series of the server
				// (mysql.<hostname>.*) and the dashboard graphs key on it, so the monitored
				// name stands for it, uppercased like every value the read returns
				vars["HOSTNAME"] = strings.ToUpper(s.Host)
			}
		}
		if !r.GTIDRead && ver.IsMySQLOrPerconaGreater57() && s.GTIDKnown {
			// a read that did not acquire a GTID set keeps the last set a read did acquire, the
			// one the GTID fields hold: the raw and the derived values agree. That set is not
			// fresh. With no such set (a first read that failed) the key stays absent.
			vars["GTID_EXECUTED"] = s.GTIDExecuted
		}
		r.Variables = read(vars, logs, err)
		if err != nil {
			return r, nil // the last complete read stays: the check stops
		}
		cvars, logs, err := dbhelper.GetServerVariablesCase(db, ver, "LOWER")
		r.CaseVariables = read(cvars, logs, err)
		if err != nil {
			return r, nil
		}
		if err := ctx.Err(); err != nil {
			return r, err
		}
		if !ver.IsPostgreSQL() {
			if s.PFSSlowQuery && vars["PERFORMANCE_SCHEMA"] == "ON" {
				// the performance schema slow query consumer (HavePFSSlowQueryLog)
				consumers, logs, err := dbhelper.GetPFSVariablesConsumer(db)
				r.PFSConsumers = read(consumers, logs, err)
			}
			if s.GroupReplication {
				// group replication is MySQL/Percona: read on every engine but PostgreSQL (#2170)
				m, err := dbhelper.IsGroupReplicationMaster(db, ver, s.Host)
				r.GroupReplicationMaster = read(m, "", err)
				sl, err := dbhelper.IsGroupReplicationSlave(db, ver, s.Host)
				r.GroupReplicationSlave = read(sl, "", err)
			}
			ev, logs, err := dbhelper.GetEventStatus(db, ver)
			r.Events = read(ev, logs, err)
		}
		users, logs, err := dbhelper.GetUsers(db, ver)
		r.Users = read(users, logs, err)
		if s.ProcessList {
			pl, logs, err := dbhelper.GetProcesslistTable(db, ver, s.ProcessListInactive, s.ProcessListTransactions, s.ProcessListInformationSchema, s.ProcessListLimit, "", s.ProcessListQueryLength)
			r.ProcessList = read(pl, logs, err)
		}
	}
	if err := ctx.Err(); err != nil {
		return r, err
	}
	ms, logs, err := dbhelper.GetMasterStatus(db, ver)
	r.MasterStatus = read(ms, logs, err)

	threads, logs, err := dbhelper.GetBinlogDumpThreads(db, ver)
	r.BinlogDumpThreads = read(threads, logs, err)
	if ver.IsPostgreSQL() {
		if mode := r.Variables.Value["ARCHIVE_MODE"]; mode == "ON" || mode == "ALWAYS" {
			// a server that archives its WAL: the archiver's failures (WARN0232)
			st, logs, err := dbhelper.PostgresArchiverStatus(db)
			r.Archiver = read(st, logs, err)
		}
	} else {
		if diskFull(err) {
			return r, nil // no space left on the server: the check stops
		}
		if s.InnoDBStatus {
			engine, logs, err := dbhelper.GetEngineInnoDBVariables(db)
			r.EngineInnoDB = read(engine, logs, err)
		}
		if s.DiskMonitor {
			disks, logs, err := dbhelper.GetDisks(db, ver)
			r.Disks = read(disks, logs, err)
		}
	}
	if relay {
		return r, nil // maxscale does not answer the status
	}
	if err := ctx.Err(); err != nil {
		return r, err
	}
	// the status read depends on the variables this check read (the performance schema waits)
	cur := &Observation{DBVersion: ver, Variables: config.FromNormalStringMap(nil, r.Variables.Value)}
	mutex, latch := cur.HasLogMutexWith(s.PFSMutex), cur.HasLogLatchWith(s.PFSLatch)
	status, logs, err := dbhelper.GetStatus(db, ver, mutex, latch, cur.HasLogPFSMemoryWith(s.PFSMemory))
	r.Status = read(status, logs, err)
	if mutex || latch {
		inst, logs, err := dbhelper.GetPFSVariablesInstruments(db)
		r.PFSInstruments = read(inst, logs, err)
	}
	if ver.IsPostgreSQL() {
		return r, nil
	}
	metaDataLocks := s.MetaDataLocks
	if s.PluginsTick {
		if s.Plugins {
			plugins, logs, err := dbhelper.GetPlugins(db, ver)
			r.Plugins = read(plugins, logs, err)
			p, ok := plugins["METADATA_LOCK_INFO"]
			metaDataLocks = ok && p.Status == "ACTIVE"
			if p, ok := plugins["Columnstore"]; ok && p.Status == "ACTIVE" && ver != nil && s.ColumnstoreTable != "" {
				// ColumnStore loaded: its engine serves queries (ERR00142)
				q, err := dbhelper.ColumnstoreProbe(db, ver, s.ColumnstoreSchema, s.ColumnstoreTable, s.ColumnstoreTimeout)
				r.ColumnstoreProbe = read(q, "", err)
			}
		}
		threads, logs, err := dbhelper.GetBinlogDumpThreads(db, ver)
		r.PluginsBinlogDumpThreads = read(threads, logs, err)
		if diskFull(err) {
			return r, nil
		}
	}
	if ver.Suffix != "ShardProxy" && metaDataLocks {
		locks, logs, err := dbhelper.GetMetaDataLock(db, ver)
		r.MetaDataLocks = read(locks, logs, err)
	}
	return r, nil
}

// HasLogMutexWith: the performance schema mutex waits are read with the status (enabled: the
// monitoring-performance-schema-mutex setting).
func (o *Observation) HasLogMutexWith(enabled bool) bool {
	if !o.HasLogPFS() {
		return false
	}
	if !o.IsMariaDB() && !o.DBVersion.IsMySQLOrPercona() {
		return false
	}
	return enabled
}

// HasLogLatchWith: the performance schema rwlock waits are read with the status (enabled: the
// monitoring-performance-schema-latch setting), MariaDB 10.5 and later.
func (o *Observation) HasLogLatchWith(enabled bool) bool {
	if !o.HasLogPFS() {
		return false
	}
	if !o.IsMariaDB() && !o.DBVersion.IsMySQLOrPercona() {
		return false
	}
	if !enabled {
		return false
	}
	return o.IsMariaDB() && o.DBVersion.GreaterEqual("10.5")
}

// HasLogPFSMemoryWith: the performance schema memory is read with the status (enabled: the
// monitoring-performance-schema-memory setting).
func (o *Observation) HasLogPFSMemoryWith(enabled bool) bool {
	return enabled && o.HasLogPFS()
}
