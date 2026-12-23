// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/version"
)

// The golden of the database monitor's engine predicates (the Has*/Is* reads of a server's
// variables, status and version that the HA paths, the checks and the GUI call), recorded on
// develop before they move to plugins/monitors/rdbms: for each engine and version, the answers on
// an empty server, then, for each variable or status a predicate reads and each value it compares
// with, the answers that change. Every commit of the move keeps it byte-identical.
// -update-rdbms-golden rewrites it (only when recording).
var updateRdbmsGolden = flag.Bool("update-rdbms-golden", false, "rewrite the rdbms predicates golden (only when recording it)")

// rdbmsPredicates: the predicates recorded, by name, each as a string.
var rdbmsPredicates = map[string]func(s *ServerMonitor) string{
	"GetDatabaseUptime":              func(s *ServerMonitor) string { return fmt.Sprint(s.GetDatabaseUptime()) },
	"GetServerConnections":           func(s *ServerMonitor) string { return fmt.Sprint(s.GetServerConnections()) },
	"GetStatusDeltaValue(QUERIES)":   func(s *ServerMonitor) string { return fmt.Sprint(s.GetStatusDeltaValue("QUERIES")) },
	"GetStatusDeltaValue(UPTIME)":    func(s *ServerMonitor) string { return fmt.Sprint(s.GetStatusDeltaValue("UPTIME")) },
	"HasBinlog":                      func(s *ServerMonitor) string { return fmt.Sprint(s.HasBinlog()) },
	"HasBinlogCompress":              func(s *ServerMonitor) string { return fmt.Sprint(s.HasBinlogCompress()) },
	"HasBinlogDurable":               func(s *ServerMonitor) string { return fmt.Sprint(s.HasBinlogDurable()) },
	"HasBinlogMixed":                 func(s *ServerMonitor) string { return fmt.Sprint(s.HasBinlogMixed()) },
	"HasBinlogRow":                   func(s *ServerMonitor) string { return fmt.Sprint(s.HasBinlogRow()) },
	"HasBinlogRowAnnotate":           func(s *ServerMonitor) string { return fmt.Sprint(s.HasBinlogRowAnnotate()) },
	"HasBinlogSlaveUpdates":          func(s *ServerMonitor) string { return fmt.Sprint(s.HasBinlogSlaveUpdates()) },
	"HasBinlogSlowSlaveQueries":      func(s *ServerMonitor) string { return fmt.Sprint(s.HasBinlogSlowSlaveQueries()) },
	"HasBinlogStatement":             func(s *ServerMonitor) string { return fmt.Sprint(s.HasBinlogStatement()) },
	"HasEventScheduler":              func(s *ServerMonitor) string { return fmt.Sprint(s.HasEventScheduler()) },
	"HasGtidStrictMode":              func(s *ServerMonitor) string { return fmt.Sprint(s.HasGtidStrictMode()) },
	"HasInnoDBChecksum":              func(s *ServerMonitor) string { return fmt.Sprint(s.HasInnoDBChecksum()) },
	"HasInnoDBRedoLogDurable":        func(s *ServerMonitor) string { return fmt.Sprint(s.HasInnoDBRedoLogDurable()) },
	"HasLogGeneral":                  func(s *ServerMonitor) string { return fmt.Sprint(s.HasLogGeneral()) },
	"HasLogPFS":                      func(s *ServerMonitor) string { return fmt.Sprint(s.HasLogPFS()) },
	"HasLogSlowQuery":                func(s *ServerMonitor) string { return fmt.Sprint(s.HasLogSlowQuery()) },
	"HasLogsInSystemTables":          func(s *ServerMonitor) string { return fmt.Sprint(s.HasLogsInSystemTables()) },
	"HasSSL":                         func(s *ServerMonitor) string { return fmt.Sprint(s.HasSSL()) },
	"HasSemiSync":                    func(s *ServerMonitor) string { return fmt.Sprint(s.HasSemiSync()) },
	"HasSlaveIndempotent":            func(s *ServerMonitor) string { return fmt.Sprint(s.HasSlaveIndempotent()) },
	"HasSlaveParallelAggressive":     func(s *ServerMonitor) string { return fmt.Sprint(s.HasSlaveParallelAggressive()) },
	"HasSlaveParallelConservative":   func(s *ServerMonitor) string { return fmt.Sprint(s.HasSlaveParallelConservative()) },
	"HasSlaveParallelMinimal":        func(s *ServerMonitor) string { return fmt.Sprint(s.HasSlaveParallelMinimal()) },
	"HasSlaveParallelOptimistic":     func(s *ServerMonitor) string { return fmt.Sprint(s.HasSlaveParallelOptimistic()) },
	"HasSlaveParallelSerialized":     func(s *ServerMonitor) string { return fmt.Sprint(s.HasSlaveParallelSerialized()) },
	"HasSuperReadOnlyCapability":     func(s *ServerMonitor) string { return fmt.Sprint(s.HasSuperReadOnlyCapability()) },
	"HasUserStats":                   func(s *ServerMonitor) string { return fmt.Sprint(s.HasUserStats()) },
	"HasWsrep":                       func(s *ServerMonitor) string { return fmt.Sprint(s.HasWsrep()) },
	"HasWsrepDonor":                  func(s *ServerMonitor) string { return fmt.Sprint(s.HasWsrepDonor()) },
	"HasWsrepPrimary":                func(s *ServerMonitor) string { return fmt.Sprint(s.HasWsrepPrimary()) },
	"HasWsrepSync":                   func(s *ServerMonitor) string { return fmt.Sprint(s.HasWsrepSync()) },
	"IsAcid":                         func(s *ServerMonitor) string { return fmt.Sprint(s.IsAcid()) },
	"IsMariaDB":                      func(s *ServerMonitor) string { return fmt.Sprint(s.IsMariaDB()) },
	"IsMySQL":                        func(s *ServerMonitor) string { return fmt.Sprint(s.IsMySQL()) },
	"IsMysqlDumpUValidOption(gtid)":  func(s *ServerMonitor) string { return fmt.Sprint(s.IsMysqlDumpUValidOption("--gtid")) },
	"IsMysqlDumpUValidOption(other)": func(s *ServerMonitor) string { return fmt.Sprint(s.IsMysqlDumpUValidOption("--set-gtid-purged")) },
	"IsReplicationUsingGtidStrict":   func(s *ServerMonitor) string { return fmt.Sprint(s.IsReplicationUsingGtidStrict()) },
	"IsSemiSyncMaster":               func(s *ServerMonitor) string { return fmt.Sprint(s.IsSemiSyncMaster()) },
	"IsSemiSyncReplica":              func(s *ServerMonitor) string { return fmt.Sprint(s.IsSemiSyncReplica()) },
	"IsSemiSyncReplicaEnabled":       func(s *ServerMonitor) string { return fmt.Sprint(s.IsSemiSyncReplicaEnabled()) },
}

// The engines and versions, the variables and status the predicates read, and the values they
// compare with (a number for the counters).
var (
	rdbmsGoldenVersions  = [][2]string{{"MariaDB", "11.4.4"}, {"MariaDB", "10.3.39"}, {"MySQL", "8.4.3"}, {"MySQL", "8.0.40"}, {"MySQL", "5.7.44"}, {"Percona", "8.0.36"}, {"PostgreSQL", "16.4"}}
	rdbmsGoldenVariables = []string{"BINLOG_ANNOTATE_ROW_EVENTS", "BINLOG_FORMAT", "EVENT_SCHEDULER", "FSYNC", "GENERAL_LOG", "GTID_STRICT_MODE", "HAVE_SSL", "INNODB_CHECKSUM",
		"INNODB_FLUSH_LOG_AT_TRX_COMMIT", "LOG_BIN", "LOG_BIN_COMPRESS", "LOG_OUTPUT", "LOG_SLAVE_UPDATES", "LOG_SLOW_SLAVE_STATEMENTS", "PERFORMANCE_SCHEMA", "SLAVE_EXEC_MODE",
		"SLAVE_PARALLEL_MODE", "SLOW_QUERY_LOG", "SSL_CA", "SSL_CERT", "SSL_KEY", "SYNCHRONOUS_COMMIT", "SYNC_BINLOG", "USERSTAT", "WSREP_ON",
		"RPL_SEMI_SYNC_REPLICA_ENABLED", "RPL_SEMI_SYNC_SLAVE_ENABLED"}
	rdbmsGoldenStatus = []string{"RPL_SEMI_SYNC_MASTER_STATUS", "RPL_SEMI_SYNC_REPLICA_STATUS", "RPL_SEMI_SYNC_SLAVE_STATUS", "RPL_SEMI_SYNC_SOURCE_STATUS", "THREADS_RUNNING",
		"THREADS_CONNECTED", "UPTIME", "QUERIES", "WSREP_CLUSTER_STATUS", "WSREP_LOCAL_STATE"}
	rdbmsGoldenValues = []string{"ON", "OFF", "1", "0", "2", "4", "YES", "ROW", "MIXED", "STATEMENT", "TABLE", "FILE", "NONE", "OPTIMISTIC", "AGGRESSIVE", "CONSERVATIVE", "MINIMAL",
		"IDEMPOTENT", "STRICT", "PRIMARY", "Primary", "all", "system", "crc32", "/etc/ssl/x.pem", "100"}
)

func rdbmsGoldenServer(flavor, v string, vars, status, prev map[string]string) *ServerMonitor {
	dv, _ := version.NewVersionFromString(flavor, v)
	s := &ServerMonitor{}
	s.DBVersion = dv
	s.Variables = config.FromNormalStringMap(nil, vars)
	s.Status = config.FromNormalStringMap(nil, status)
	s.PrevStatus = config.FromNormalStringMap(nil, prev)
	return s
}

func rdbmsAnswers(s *ServerMonitor) map[string]string {
	out := map[string]string{}
	for n, f := range rdbmsPredicates {
		out[n] = f(s)
	}
	return out
}

// TestRdbmsPredicatesGolden: the answers of the engine predicates, per engine and version.
func TestRdbmsPredicatesGolden(t *testing.T) {
	type engineGolden struct {
		Empty   map[string]string   `json:"empty"`
		Changes map[string][]string `json:"changes"` // "VARIABLE=value" or "status:KEY=value" -> the predicates whose answer changes, with it
	}
	out := map[string]engineGolden{}
	for _, fv := range rdbmsGoldenVersions {
		empty := rdbmsAnswers(rdbmsGoldenServer(fv[0], fv[1], map[string]string{}, map[string]string{}, map[string]string{}))
		g := engineGolden{Empty: empty, Changes: map[string][]string{}}
		diff := func(key string, s *ServerMonitor) {
			var ch []string
			for n, a := range rdbmsAnswers(s) {
				if a != empty[n] {
					ch = append(ch, n+"="+a)
				}
			}
			if len(ch) > 0 {
				sort.Strings(ch)
				g.Changes[key] = ch
			}
		}
		for _, k := range rdbmsGoldenVariables {
			for _, v := range rdbmsGoldenValues {
				diff(k+"="+v, rdbmsGoldenServer(fv[0], fv[1], map[string]string{k: v}, map[string]string{}, map[string]string{}))
			}
		}
		for _, k := range rdbmsGoldenStatus {
			for _, v := range rdbmsGoldenValues {
				diff("status:"+k+"="+v, rdbmsGoldenServer(fv[0], fv[1], map[string]string{}, map[string]string{k: v}, map[string]string{k: "10"}))
			}
		}
		// the combinations the HA paths read together
		diff("semi-sync master", rdbmsGoldenServer(fv[0], fv[1], map[string]string{"RPL_SEMI_SYNC_MASTER_ENABLED": "ON"}, map[string]string{"RPL_SEMI_SYNC_MASTER_STATUS": "ON", "RPL_SEMI_SYNC_SOURCE_STATUS": "ON"}, map[string]string{}))
		diff("galera synced primary", rdbmsGoldenServer(fv[0], fv[1], map[string]string{"WSREP_ON": "ON"}, map[string]string{"WSREP_LOCAL_STATE": "4", "WSREP_CLUSTER_STATUS": "Primary"}, map[string]string{}))
		diff("durable row binlog", rdbmsGoldenServer(fv[0], fv[1], map[string]string{"LOG_BIN": "ON", "BINLOG_FORMAT": "ROW", "SYNC_BINLOG": "1", "INNODB_FLUSH_LOG_AT_TRX_COMMIT": "1", "LOG_SLAVE_UPDATES": "ON"}, map[string]string{}, map[string]string{}))
		diff("ssl", rdbmsGoldenServer(fv[0], fv[1], map[string]string{"HAVE_SSL": "YES", "SSL_CA": "/ca.pem", "SSL_CERT": "/c.pem", "SSL_KEY": "/k.pem"}, map[string]string{}, map[string]string{}))
		out[fv[0]+" "+fv[1]] = g
	}
	got, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	got = append(got, '\n')
	path := filepath.Join("testdata", "rdbms_predicates.golden.json")
	if *updateRdbmsGolden {
		if err := os.WriteFile(path, got, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%s: %v (record it with -update-rdbms-golden)", path, err)
	}
	if string(want) != string(got) {
		t.Fatalf("%s differs from the golden; got:\n%s", path, strings.TrimSpace(string(got)))
	}
}
