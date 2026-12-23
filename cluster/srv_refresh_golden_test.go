// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"bytes"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/plugins/monitors/rdbms"
	"github.com/signal18/replication-manager/utils/dbhelper"
	"github.com/signal18/replication-manager/utils/gtid"
	"github.com/signal18/replication-manager/utils/s18log"
	"github.com/signal18/replication-manager/utils/state"
	"github.com/signal18/replication-manager/utils/version"
	"github.com/sirupsen/logrus"
)

// The golden of a whole database monitor check (ServerMonitor.Refresh), recorded on develop before
// its engine reads move to plugins/monitors/rdbms (Engine.Observe) and its pure checks to
// Engine.Checks (RDBMS_SEAM.md): a MariaDB primary, a MariaDB replica, a MySQL 8.0 replica, a MySQL
// 8.4 primary and a PostgreSQL 16 primary, each checked over four ticks against a scripted database
// (srv_refresh_golden_driver_test.go): a periodic tick (heartbeat 60: the privileges, the saved
// infos, the plugins), a tick whose values move, a tick whose variables read fails (the last
// values are kept) and a tick whose status read fails; then the settings checks of the topology
// detection (CheckMasterSettings, CheckSlaveSettings), the enforcement off and on.
//
// Recorded per tick: what the monitor read (the read statements, as a sorted list with their
// count: a read is read only, F1, so its order against the writes is not behaviour), what it wrote
// (the write statements, in their order), the error Refresh returned, the states open after the
// tick in every state machine and the ones the tick opened and resolved, the files it saved, and
// the server as the HA paths and the GUI read it (every exported field but the clocks).
//
// The binary log check Refresh starts on its own goroutine (CheckBinaryLogs) is held before its
// first statement (IsRefreshingBinlog), so the golden records the check itself.
// -update-refresh-golden rewrites it (only when recording).
var updateRefreshGolden = flag.Bool("update-refresh-golden", false, "rewrite the database monitor Refresh golden (only when recording it)")

const refreshGoldenPath = "testdata/rdbms_refresh.golden.json"

type refreshGoldenTick struct {
	Heartbeat int64             `json:"heartbeat"`
	Err       string            `json:"err"`
	Reads     []string          `json:"reads"`
	Writes    []string          `json:"writes"`
	Unmatched []string          `json:"unmatched"`
	Open      []string          `json:"open"`
	Opened    []string          `json:"opened"`
	Resolved  []string          `json:"resolved"`
	Files     map[string]string `json:"files"`
	Server    map[string]string `json:"server"`
}

type refreshGoldenScenario struct {
	Ticks    []refreshGoldenTick `json:"ticks"`
	Settings []refreshGoldenTick `json:"settings"`
}

func newRefreshGoldenServer(t *testing.T, g *goldenDB, driverName string) *ServerMonitor {
	t.Helper()
	logger := logrus.New()
	logger.SetOutput(io.Discard)
	cl := &Cluster{Name: "golden", Conf: &config.Config{WorkingDir: t.TempDir(), MonitorProcessList: true, MonitorInnoDBStatus: true, MonitorPlugins: true, MonitorCheckGrants: true,
		MonitorProcessListLimit: "100", MonitorDiskUsagePct: 80, FailMaxDelay: 10, RplChecks: true, MonitorPFSMutex: true, MonitorPFSLatch: true, MonitorPFSMemory: true},
		StateMachine: &state.StateMachine{}, Logrus: logger, crcTable: gtidTestCrc, Status: ConstMonitorActif,
		WorkloadStateMachine: new(state.StateMachine), SecurityStateMachine: new(state.StateMachine), SchemaStateMachine: new(state.StateMachine), ConfigStateMachine: new(state.StateMachine)}
	for _, sm := range cl.goldenStateMachines() {
		sm.Init()
	}
	cl.SqlErrorLog, cl.SqlGeneralLog = logger, logger
	cl.SQLErrorLog, cl.SQLGeneralLog = s18log.NewHttpLog(20), s18log.NewHttpLog(20)
	srv := &ServerMonitor{Observation: rdbms.Observation{Variables: config.NewStringsMap(), Status: config.NewStringsMap(), PrevStatus: config.NewStringsMap()},
		URL: "db1:3306", Host: "db1", Port: "3306", ClusterGroup: cl, Conn: sqlx.NewDb(openGoldenDB(g), driverName),
		SensitiveVariables: config.NewStringsMap(), Datadir: t.TempDir(),
		VariablesMap: config.NewVariablesMap(), EngineInnoDB: config.NewStringsMap(), PFSInstruments: config.NewStringsMap(),
		Plugins: dbhelper.NewPluginsMap(), Users: dbhelper.NewGrantsMap(), BinaryLogFiles: dbhelper.NewBinaryLogMetaMap(), WorkLoad: config.NewWorkLoadsMap(),
		JobResults: config.NewTasksMap(), DelayStat: new(ServerDelayStat), State: stateSuspect, PrevState: stateSuspect,
		// CheckBinaryLogs, started on its own goroutine, waits before its first statement
		IsRefreshingBinlog: true}
	// what the constructor holds before the first read (newServerMonitor)
	srv.DBVersion, _ = version.NewMySQLVersion(serverVersionPlaceholder, "")
	if driverName == "postgres" {
		srv.DBVersion.Flavor = "PostgreSQL"
	}
	srv.DelayStat.ResetDelayStat()
	srv.CurrentWorkLoad()
	srv.WorkLoad.Set("max", srv.WorkLoad.Get("current"))
	srv.WorkLoad.Set("average", srv.WorkLoad.Get("current"))
	cl.Servers = serverList{srv}
	return srv
}

func (cluster *Cluster) goldenStateMachines() []*state.StateMachine {
	return []*state.StateMachine{cluster.StateMachine, cluster.WorkloadStateMachine, cluster.SecurityStateMachine, cluster.SchemaStateMachine, cluster.ConfigStateMachine}
}

var goldenStateMachineNames = []string{"ha", "workload", "security", "schema", "config"}

// refreshGoldenVolatile: the fields that hold a clock or a timing, not what was read.
var refreshGoldenVolatile = map[string]bool{"MonitorTime": true, "PrevMonitorTime": true, "WorkLoad": true, "DelayStat": true, "ReplicationLastReceivedAt": true,
	"PFSLastSnapshot": true, "PFSLastExplainPurge": true, "Process": true, "ClusterGroup": true, "Conn": true, "GraphiteHost": true, "Datadir": true}

// goldenServer: every exported field of the server, the embedded Observation's included, as text.
func goldenServer(s *ServerMonitor) map[string]string {
	out := map[string]string{}
	var walk func(v reflect.Value, t reflect.Type)
	walk = func(v reflect.Value, t reflect.Type) {
		for i := 0; i < t.NumField(); i++ {
			f := t.Field(i)
			if f.Anonymous && f.Type.Kind() == reflect.Struct {
				walk(v.Field(i), f.Type)
				continue
			}
			if !f.IsExported() || refreshGoldenVolatile[f.Name] {
				continue
			}
			out[f.Name] = goldenValue(v.Field(i).Interface())
		}
	}
	walk(reflect.ValueOf(s).Elem(), reflect.TypeOf(s).Elem())
	return out
}

func goldenValue(x interface{}) string {
	switch v := x.(type) {
	case *config.StringsMap:
		if v == nil {
			return "<nil>"
		}
		return goldenJSON(v.ToNewMap())
	case *gtid.List:
		if v == nil {
			return "<nil>"
		}
		return v.Sprint()
	case *dbhelper.GrantsMap:
		if v == nil {
			return "<nil>"
		}
		return goldenJSON(v.ToNewMap())
	case *dbhelper.PluginsMap:
		if v == nil {
			return "<nil>"
		}
		return goldenJSON(v.ToNewMap())
	case *config.TasksMap, *dbhelper.BinaryLogMetaMap, *dbhelper.PFSQueriesMap, *dbhelper.TablesMap, *config.VariablesMap:
		if reflect.ValueOf(v).IsNil() {
			return "<nil>"
		}
		return "set"
	case time.Time:
		if v.IsZero() {
			return "zero"
		}
		return "set"
	}
	return goldenJSON(x)
}

func goldenJSON(x interface{}) string {
	b, err := json.Marshal(x)
	if err != nil {
		return fmt.Sprintf("<%T: %v>", x, err)
	}
	return string(b)
}

func goldenStateLines(m map[string]state.State) []string {
	out := []string{}
	for k, s := range m {
		out = append(out, fmt.Sprintf("%s|%s|%s|%s|%s", k, s.ErrType, s.ErrFrom, s.ServerUrl, s.ErrDesc))
	}
	sort.Strings(out)
	return out
}

// goldenTick runs one tick of the monitor on the server: the states turn over as the cluster tick
// turns them (ClearState), Refresh runs at the given heartbeat, and the tick is recorded.
func goldenTick(t *testing.T, srv *ServerMonitor, g *goldenDB, heartbeat int64, run func() error) refreshGoldenTick {
	t.Helper()
	cl := srv.ClusterGroup
	for _, sm := range cl.goldenStateMachines() {
		sm.ClearState()
		for sm.GetHeartbeats() < heartbeat {
			sm.SetMasterUpAndSync(true, true, true)
		}
	}
	g.take()
	_ = os.Remove(srv.Datadir + "/serverstate.json")
	err := run()
	tick := refreshGoldenTick{Heartbeat: heartbeat, Reads: []string{}, Writes: []string{}, Unmatched: []string{}, Files: map[string]string{}, Server: goldenServer(srv)}
	if err != nil {
		tick.Err = err.Error()
	}
	counts := map[string]int{}
	for _, st := range g.take() {
		line := st.SQL
		if len(st.Args) > 0 {
			line += " ARGS " + strings.Join(st.Args, ",")
		}
		if st.Kind == "read" {
			counts[line]++
		} else {
			tick.Writes = append(tick.Writes, line)
		}
		if !st.Matched {
			tick.Unmatched = append(tick.Unmatched, line)
		}
	}
	for line, n := range counts {
		tick.Reads = append(tick.Reads, fmt.Sprintf("%dx %s", n, line))
	}
	sort.Strings(tick.Reads)
	tick.Unmatched = dedupSorted(tick.Unmatched)
	for i, sm := range cl.goldenStateMachines() {
		name := goldenStateMachineNames[i]
		open := map[string]state.State{}
		for _, s := range sm.GetOpenStates() {
			open[state.BuildStateKey(s.ErrKey, s.ServerUrl)] = s
		}
		for _, l := range goldenStateLines(open) {
			tick.Open = append(tick.Open, name+" "+l)
		}
		for _, l := range goldenStateLines(sm.GetLastOpenedStates()) {
			tick.Opened = append(tick.Opened, name+" "+l)
		}
		for _, l := range goldenStateLines(sm.GetLastResolvedStates()) {
			tick.Resolved = append(tick.Resolved, name+" "+l)
		}
	}
	if b, err := os.ReadFile(srv.Datadir + "/serverstate.json"); err == nil {
		tick.Files["serverstate.json"] = string(b)
	}
	return tick
}

func dedupSorted(in []string) []string {
	sort.Strings(in)
	out := []string{}
	for i, s := range in {
		if i == 0 || s != in[i-1] {
			out = append(out, s)
		}
	}
	return out
}

func goldenRow(v ...interface{}) []driver.Value {
	out := make([]driver.Value, len(v))
	for i, x := range v {
		out[i] = x
	}
	return out
}

func lowerValues(m map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range m {
		out[k] = strings.ToLower(v)
	}
	return out
}

func withValues(m map[string]string, kv ...string) map[string]string {
	out := map[string]string{}
	for k, v := range m {
		out[k] = v
	}
	for i := 0; i+1 < len(kv); i += 2 {
		out[kv[i]] = kv[i+1]
	}
	return out
}

var errGoldenLost = errors.New("connection lost")

var goldenVarCols = []string{"variable_name", "value"}

// the MySQL-family answers shared by the scenarios
func goldenMySQLFamily(g *goldenDB, versionString, comment string, vars, status map[string]string) {
	g.on(`^SELECT version\(\)$`, []string{"version()"}, goldenRow(versionString))
	g.on(`^SELECT @@version_comment$`, []string{"@@version_comment"}, goldenRow(comment))
	g.on(`UPPER\((Variable_Value|CASE .*END)\) AS value FROM \w+\.global_variables`, goldenVarCols, kv(vars)...)
	g.on(`, (Variable_Value|CASE .*END) AS value FROM \w+\.global_variables`, goldenVarCols, kv(lowerValues(vars))...)
	g.on(`FROM \w+\.global_status`, goldenVarCols, kv(status)...)
	g.on(`(?i)FROM mysql\.user`, []string{"user", "host", "password", "conv", "plugin", "account_locked"},
		goldenRow("repl", "%", "*AAAA", "123", "mysql_native_password", "N"), goldenRow("app", "10.0.0.%", "*BBBB", "456", "mysql_native_password", "Y"))
	g.on(`(?i)(FROM mysql\.event|FROM information_schema\.EVENTS)`, []string{"Db", "Name", "Definer", "Status"}, goldenRow("app", "purge_sessions", "root@%", 1))
	g.on(`(?i)COUNT\(\*\) AS n FROM INFORMATION_SCHEMA\.PROCESSLIST WHERE command LIKE 'binlog dump%'`, []string{"n"}, goldenRow(1))
	g.on(`(?i)^SHOW ENGINE INNODB STATUS`, []string{"Type", "Name", "Status"}, goldenRow("InnoDB", "", "History list length 12\nLog sequence number 123456\n"))
	g.on(`(?i)FROM information_schema\.plugins|SHOW PLUGINS`, []string{"Name", "Status", "Type", "Library", "License"},
		goldenRow("METADATA_LOCK_INFO", "ACTIVE", "INFORMATION SCHEMA", "metadata_lock_info.so", "GPL"),
		goldenRow("DISKS", "ACTIVE", "INFORMATION SCHEMA", "disks.so", "GPL"))
}

func goldenMariaDBVars(serverID, readOnly string) map[string]string {
	return map[string]string{"VERSION": "11.4.4-MARIADB-LOG", "HOSTNAME": "DB1", "SERVER_ID": serverID, "GTID_DOMAIN_ID": "0",
		"GTID_BINLOG_POS": "0-1-100", "GTID_CURRENT_POS": "0-1-100", "GTID_SLAVE_POS": "0-1-100", "GTID_STRICT_MODE": "ON",
		"LOG_BIN": "ON", "BINLOG_FORMAT": "ROW", "SYNC_BINLOG": "1", "INNODB_FLUSH_LOG_AT_TRX_COMMIT": "1", "LOG_SLAVE_UPDATES": "ON",
		"READ_ONLY": readOnly, "EVENT_SCHEDULER": "ON", "MAX_CONNECTIONS": "10", "SLOW_QUERY_LOG": "ON", "LONG_QUERY_TIME": "1.000000",
		"LOG_OUTPUT": "FILE", "PERFORMANCE_SCHEMA": "OFF", "BINLOG_ANNOTATE_ROW_EVENTS": "ON", "LOG_BIN_COMPRESS": "OFF",
		"SLAVE_PARALLEL_MODE": "OPTIMISTIC", "SLAVE_EXEC_MODE": "STRICT", "SLAVE_PARALLEL_THREADS": "4", "RELAY_LOG_SPACE_LIMIT": "0",
		"WSREP_ON": "OFF", "INNODB_AUTOINC_LOCK_MODE": "2", "LOG_SLOW_SLAVE_STATEMENTS": "ON", "INNODB_CHECKSUM_ALGORITHM": "FULL_CRC32",
		"DATADIR": "/VAR/LIB/MYSQL/", "USERSTAT": "OFF", "RPL_SEMI_SYNC_MASTER_ENABLED": "ON", "RPL_SEMI_SYNC_SLAVE_ENABLED": "ON"}
}

func goldenMySQLStatus(threads, queries string) map[string]string {
	return map[string]string{"THREADS_CONNECTED": threads, "THREADS_RUNNING": "2", "QUERIES": queries, "UPTIME": "3600", "COM_SELECT": "500",
		"RPL_SEMI_SYNC_MASTER_STATUS": "ON", "RPL_SEMI_SYNC_SLAVE_STATUS": "OFF", "BINLOG_COMMITS": "40", "BINLOG_GROUP_COMMITS": "20",
		"SLOW_QUERIES": "0", "ARIA_PAGECACHE_BLOCKS_USED": "10"}
}

var goldenMariaDBSlaveCols = []string{"Connection_name", "Master_Host", "Master_User", "Master_Port", "Master_Log_File", "Read_Master_Log_Pos",
	"Relay_Master_Log_File", "Slave_IO_Running", "Slave_SQL_Running", "Exec_Master_Log_Pos", "Seconds_Behind_Master", "Last_IO_Errno",
	"Last_IO_Error", "Last_SQL_Errno", "Last_SQL_Error", "Master_Server_Id", "Using_Gtid", "Gtid_IO_Pos", "Gtid_Slave_Pos",
	"Slave_heartbeat_period", "Replicate_Do_DB", "Slave_received_heartbeats", "Slave_SQL_Running_State"}

func goldenMariaDBSlaveRow(io, sqlRunning string, behind interface{}, sqlErrno, sqlErr string) []driver.Value {
	return goldenRow("", "db0", "repl", "3306", "mariadb-bin.000003", "4567", "mariadb-bin.000003", io, sqlRunning, "4567", behind,
		"0", "", sqlErrno, sqlErr, 1, "Slave_Pos", "0-1-100", "0-1-100", 5.0, "", 12, "Slave has read all relay log")
}

type goldenScenarioDef struct {
	name   string
	driver string
	ticks  []func(g *goldenDB)
	// settings: the topology detection's settings check of this server
	settings func(s *ServerMonitor)
	// conf: the scenario's own settings, nil for none
	conf func(c *config.Config)
}

func refreshGoldenScenarios() []goldenScenarioDef {
	mariaPrimary := func(g *goldenDB) {
		goldenMySQLFamily(g, "11.4.4-MariaDB-log", "mariadb.org binary distribution", goldenMariaDBVars("1", "OFF"), goldenMySQLStatus("9", "1000"))
		g.on(`^SHOW MASTER STATUS$`, []string{"File", "Position", "Binlog_Do_DB", "Binlog_Ignore_DB"}, goldenRow("mariadb-bin.000003", 4567, "", ""))
		g.on(`^SHOW ALL SLAVES STATUS$`, goldenMariaDBSlaveCols)
	}
	mariaReplica := func(g *goldenDB) {
		goldenMySQLFamily(g, "10.11.9-MariaDB", "mariadb.org binary distribution", withValues(goldenMariaDBVars("2", "ON"), "VERSION", "10.11.9-MARIADB", "GTID_STRICT_MODE", "OFF", "LOG_SLAVE_UPDATES", "OFF", "SYNC_BINLOG", "0"), goldenMySQLStatus("3", "1000"))
		g.on(`^SHOW MASTER STATUS$`, []string{"File", "Position", "Binlog_Do_DB", "Binlog_Ignore_DB"}, goldenRow("mariadb-bin.000001", 330, "", ""))
		g.on(`^SHOW ALL SLAVES STATUS$`, goldenMariaDBSlaveCols, goldenMariaDBSlaveRow("Yes", "Yes", int64(0), "0", ""))
	}
	mysqlVars := func(v, serverID, readOnly string) map[string]string {
		return map[string]string{"VERSION": v, "HOSTNAME": "DB1", "SERVER_ID": serverID, "SERVER_UUID": "3E11FA47-71CA-11E1-9E33-C80AA942956" + serverID,
			"GTID_MODE": "ON", "ENFORCE_GTID_CONSISTENCY": "ON", "GTID_EXECUTED": "3E11FA47-71CA-11E1-9E33-C80AA9429561:1-50",
			"LOG_BIN": "ON", "BINLOG_FORMAT": "ROW", "SYNC_BINLOG": "1", "INNODB_FLUSH_LOG_AT_TRX_COMMIT": "1", "LOG_REPLICA_UPDATES": "ON", "LOG_SLAVE_UPDATES": "ON",
			"READ_ONLY": readOnly, "SUPER_READ_ONLY": readOnly, "EVENT_SCHEDULER": "ON", "MAX_CONNECTIONS": "151", "SLOW_QUERY_LOG": "OFF", "LONG_QUERY_TIME": "10.000000",
			"LOG_OUTPUT": "FILE", "PERFORMANCE_SCHEMA": "ON", "REPLICA_PARALLEL_WORKERS": "4", "SLAVE_PARALLEL_WORKERS": "4", "RELAY_LOG_SPACE_LIMIT": "0",
			"DATADIR": "/VAR/LIB/MYSQL/", "BINLOG_CHECKSUM": "CRC32", "INNODB_CHECKSUM_ALGORITHM": "CRC32"}
	}
	mysqlReplica := func(g *goldenDB) {
		goldenMySQLFamily(g, "8.0.40", "MySQL Community Server - GPL", mysqlVars("8.0.40", "2", "ON"), goldenMySQLStatus("4", "2000"))
		g.on(`^SHOW MASTER STATUS$`, []string{"File", "Position", "Binlog_Do_DB", "Binlog_Ignore_DB", "Executed_Gtid_Set"}, goldenRow("binlog.000007", 157, "", "", "3E11FA47-71CA-11E1-9E33-C80AA9429561:1-50"))
		g.on(`^SHOW SLAVE STATUS$`, []string{"Channel_Name", "Master_Host", "Master_User", "Master_Port", "Master_Log_File", "Read_Master_Log_Pos", "Relay_Master_Log_File",
			"Slave_IO_Running", "Slave_SQL_Running", "Exec_Master_Log_Pos", "Seconds_Behind_Master", "Last_IO_Errno", "Last_IO_Error", "Last_SQL_Errno", "Last_SQL_Error",
			"Master_Server_Id", "Executed_Gtid_Set", "Retrieved_Gtid_Set", "Auto_Position"},
			goldenRow("", "db0", "repl", "3306", "binlog.000009", "900", "binlog.000009", "Yes", "Yes", "900", int64(2), "0", "", "0", "", 1,
				"3E11FA47-71CA-11E1-9E33-C80AA9429561:1-50", "3E11FA47-71CA-11E1-9E33-C80AA9429561:1-50", 1))
	}
	mysql84Primary := func(g *goldenDB) {
		goldenMySQLFamily(g, "8.4.3", "MySQL Community Server - GPL", mysqlVars("8.4.3", "1", "OFF"), goldenMySQLStatus("5", "3000"))
		g.on(`^SHOW BINARY LOG STATUS$`, []string{"File", "Position", "Binlog_Do_DB", "Binlog_Ignore_DB", "Executed_Gtid_Set"}, goldenRow("binlog.000002", 1157, "", "", "3E11FA47-71CA-11E1-9E33-C80AA9429561:1-50"))
		g.on(`^SHOW REPLICA STATUS$`, []string{"Channel_Name", "Source_Host"})
	}
	pgPrimary := func(g *goldenDB) {
		g.on(`^SELECT version\(\)$`, []string{"version"}, goldenRow("PostgreSQL 16.4 (Debian 16.4-1.pgdg120+2) on x86_64-pc-linux-gnu, compiled by gcc (Debian 12.2.0-14) 12.2.0, 64-bit"))
		pgVars := map[string]string{"SERVER_ID": "7400000000000000001", "MAX_CONNECTIONS": "100", "WAL_LEVEL": "LOGICAL", "DEFAULT_TRANSACTION_READ_ONLY": "OFF",
			"TRANSACTION_READ_ONLY": "OFF", "IN_HOT_STANDBY": "OFF", "ARCHIVE_MODE": "OFF", "SYNCHRONOUS_COMMIT": "ON", "FSYNC": "ON", "DATA_DIRECTORY": "/VAR/LIB/POSTGRESQL/DATA",
			"PORT": "5432", "SERVER_VERSION": "16.4"}
		g.on(`^SELECT upper\(name\) AS variable_name, upper\(`, goldenVarCols, kv(pgVars)...)
		g.on(`^SELECT upper\(name\) AS variable_name, regexp_replace`, goldenVarCols, kv(lowerValues(pgVars))...)
		g.on(`FROM pg_stat_database`, goldenVarCols, kv(map[string]string{"QUERIES": "700", "THREADS_CONNECTED": "12", "THREADS_RUNNING": "1", "UPTIME": "1700000000", "COM_COMMIT": "650"})...)
		g.on(`FROM pg_catalog\.pg_user`, []string{"user", "host", "password", "conv", "plugin", "account_locked"}, goldenRow("postgres", "%", "unknow", "0", "", "N"), goldenRow("repl", "%", "unknow", "0", "", "N"))
		g.on(`^WITH w AS`, []string{"File", "Position", "Binlog_Do_DB", "Binlog_Ignore_DB"}, goldenRow("master.000000010000000000000003", 1234, "", ""))
		g.on(`pg_stat_replication`, []string{"n"}, goldenRow(1))
	}
	// the scenario ticks: the base answers, then what moves
	moved := func(base func(g *goldenDB), status map[string]string) func(g *goldenDB) {
		return func(g *goldenDB) {
			base(g)
			g.on(`FROM \w+\.global_status`, goldenVarCols, kv(status)...)
		}
	}
	varsFail := func(base func(g *goldenDB)) func(g *goldenDB) {
		return func(g *goldenDB) {
			base(g)
			g.fail(`global_variables|pg_catalog\.pg_settings`, errGoldenLost)
		}
	}
	statusFail := func(base func(g *goldenDB)) func(g *goldenDB) {
		return func(g *goldenDB) {
			base(g)
			g.fail(`global_status|FROM pg_stat_database`, errGoldenLost)
		}
	}
	mariaReplicaLate := func(g *goldenDB) {
		mariaReplica(g)
		g.on(`^SHOW ALL SLAVES STATUS$`, goldenMariaDBSlaveCols, goldenMariaDBSlaveRow("Yes", "No", nil, "1062", "Duplicate entry '1' for key 'PRIMARY'"))
	}
	mariaPrimaryFull := func(g *goldenDB) {
		mariaPrimary(g)
		g.fail(`(?i)COUNT\(\*\) AS n FROM INFORMATION_SCHEMA\.PROCESSLIST WHERE command LIKE 'binlog dump%'`, errors.New("Error 3 (HY000): Error writing file '/tmp/MY3' (Errcode: 28 \"No space left on device\")"))
	}
	maxscaleRelay := func(g *goldenDB) {
		g.on(`^Select @@maxscale_version$`, []string{"@@maxscale_version"}, goldenRow("2.4.17"))
		g.on(`^SHOW MASTER STATUS$`, []string{"File", "Position", "Binlog_Do_DB", "Binlog_Ignore_DB"}, goldenRow("mariadb-bin.000003", 4567, "", ""))
		g.on(`(?i)COUNT\(\*\) AS n FROM INFORMATION_SCHEMA\.PROCESSLIST WHERE command LIKE 'binlog dump%'`, []string{"n"}, goldenRow(2))
		g.on(`^SHOW SLAVE STATUS$`, []string{"Master_Host", "Master_Port", "Slave_IO_Running", "Slave_SQL_Running", "Seconds_Behind_Master", "Master_Server_Id"}, goldenRow("db0", "3306", "Yes", "Yes", int64(0), 1))
	}
	groupReplica := func(g *goldenDB) {
		mysqlReplica(g)
		g.on(`replication_group_members WHERE MEMBER_STATE='ONLINE' AND MEMBER_ROLE='SECONDARY'`, []string{"1"}, goldenRow(1))
	}
	settingsPrimary := func(s *ServerMonitor) { s.CheckMasterSettings() }
	settingsReplica := func(s *ServerMonitor) { s.CheckSlaveSettings() }
	return []goldenScenarioDef{
		{"mariadb-11.4-primary", "mysql", []func(*goldenDB){mariaPrimary, moved(mariaPrimary, goldenMySQLStatus("2", "1600")), varsFail(mariaPrimary), statusFail(mariaPrimary)}, settingsPrimary, nil},
		{"mariadb-11.4-primary-disk-full", "mysql", []func(*goldenDB){mariaPrimary, mariaPrimaryFull}, settingsPrimary, nil},
		{"mariadb-10.11-replica", "mysql", []func(*goldenDB){mariaReplica, mariaReplicaLate, varsFail(mariaReplica), statusFail(mariaReplica)}, settingsReplica, nil},
		{"mysql-8.0-replica", "mysql", []func(*goldenDB){mysqlReplica, moved(mysqlReplica, goldenMySQLStatus("150", "2600")), varsFail(mysqlReplica), statusFail(mysqlReplica)}, settingsReplica, nil},
		{"mysql-8.4-primary", "mysql", []func(*goldenDB){mysql84Primary, moved(mysql84Primary, goldenMySQLStatus("6", "3300")), varsFail(mysql84Primary), statusFail(mysql84Primary)}, settingsPrimary, nil},
		{"postgresql-16-primary", "postgres", []func(*goldenDB){pgPrimary, pgPrimary, varsFail(pgPrimary), statusFail(pgPrimary)}, settingsPrimary, nil},
		{"maxscale-binlog-relay", "mysql", []func(*goldenDB){maxscaleRelay, maxscaleRelay}, settingsReplica, func(c *config.Config) { c.MxsBinlogOn, c.MxsMode = true, "legacy" }},
		{"mysql-8.0-group-replication-secondary", "mysql", []func(*goldenDB){groupReplica, groupReplica}, settingsReplica, func(c *config.Config) { c.MultiMasterGrouprep = true }},
	}
}

// TestRdbmsRefreshGolden: the database monitor's check, whole, per engine.
func TestRdbmsRefreshGolden(t *testing.T) {
	out := map[string]refreshGoldenScenario{}
	for _, sc := range refreshGoldenScenarios() {
		g := &goldenDB{}
		srv := newRefreshGoldenServer(t, g, sc.driver)
		if sc.conf != nil {
			sc.conf(srv.ClusterGroup.Conf)
		}
		var res refreshGoldenScenario
		for i, setup := range sc.ticks {
			g.rules = nil
			setup(g)
			res.Ticks = append(res.Ticks, goldenTick(t, srv, g, int64(60+i), srv.Refresh))
		}
		// the settings checks of the topology detection: the enforcement off, then on
		hb := int64(60 + len(sc.ticks))
		res.Settings = append(res.Settings, goldenTick(t, srv, g, hb, func() error { sc.settings(srv); return nil }))
		c := srv.ClusterGroup.Conf
		c.ForceSlaveSemisync, c.ForceBinlogRow, c.ForceSyncBinlog, c.ForceSyncInnoDB, c.ForceBinlogAnnotate, c.ForceBinlogChecksum = true, true, true, true, true, true
		c.ForceBinlogCompress, c.ForceBinlogSlowqueries, c.ForceSlaveGtid, c.ForceSlaveGtidStrict, c.ForceSlaveIdempotent, c.ForceSlaveReadOnly = true, true, true, true, true, true
		res.Settings = append(res.Settings, goldenTick(t, srv, g, hb+1, func() error { sc.settings(srv); return nil }))
		out[sc.name] = res
	}
	got, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	got = append(got, '\n')
	if *updateRefreshGolden {
		if err := os.MkdirAll(filepath.Dir(refreshGoldenPath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(refreshGoldenPath, got, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(refreshGoldenPath)
	if err != nil {
		t.Fatalf("read the golden: %v (record it with -update-refresh-golden)", err)
	}
	if !bytes.Equal(got, want) {
		_ = os.WriteFile(refreshGoldenPath+".got", got, 0o644)
		t.Fatalf("the Refresh golden changed: diff %s %s.got", refreshGoldenPath, refreshGoldenPath)
	}
}
