// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package dbhelper

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/utils/version"
)

// The engine differences of a binlog replication's position, its wait and its promotion, kept
// here so that the native binlog plugin (cluster/replication_binlog.go) holds no engine branch
// (laws T1, T23). Each one sends exactly the statements the plugin sent before it moved here.

// ErrGTIDStateNotEmpty: SetReplicaPosition on MySQL or Percona refused, the server already has
// a GTID state (gtid_executed not empty): GTID_PURGED is set only right after a restore.
var ErrGTIDStateNotEmpty = errors.New("the server's GTID state is not empty")

// ErrReplicaPositionPostgreSQL: a PostgreSQL replication's position is its replication origin
// (a subscription) or the WAL it replays (a standby), which these helpers do not set nor wait
// for: nothing is sent.
var ErrReplicaPositionPostgreSQL = errors.New("no binlog position on PostgreSQL")

// ReplicaWaitReached waits until the replica applied up to a position, timeout seconds at most:
// true once it did, false at the timeout. MariaDB: MASTER_GTID_WAIT on gtid
// (MasterWaitGTIDReached). MySQL, Percona (and any other flavor, as before): MASTER_POS_WAIT /
// SOURCE_POS_WAIT on file:pos of channel (MasterPosWaitReached). PostgreSQL:
// ErrReplicaPositionPostgreSQL, nothing sent. A NULL result is ErrWaitAborted, as each helper's.
func ReplicaWaitReached(db *sqlx.DB, myver *version.Version, gtid, file, pos string, timeout int, channel string) (bool, string, error) {
	switch {
	case myver.IsPostgreSQL():
		return false, "", ErrReplicaPositionPostgreSQL
	case myver.IsMariaDB():
		return MasterWaitGTIDReached(db, gtid, timeout)
	}
	return MasterPosWaitReached(db, myver, file, pos, timeout, channel)
}

// SetReplicaPosition sets where the replica's apply resumes. MariaDB (and any flavor neither
// MySQL nor PostgreSQL, as before): gtid_slave_pos, the link's resume position
// (SetGTIDSlavePos). MySQL and Percona: GTID_PURGED (SetGtidPurged), the server's whole GTID
// state, valid only once RESET MASTER emptied gtid_executed (after a restore): read first
// through GetVariableByName, ErrGTIDStateNotEmpty when it is not empty, nothing set.
// PostgreSQL: ErrReplicaPositionPostgreSQL, nothing sent.
func SetReplicaPosition(db *sqlx.DB, myver *version.Version, gtid string) (string, error) {
	switch {
	case myver.IsPostgreSQL():
		return "", ErrReplicaPositionPostgreSQL
	case myver.IsMySQLOrPercona():
		executed, logs, err := GetVariableByName(db, "GTID_EXECUTED", myver)
		if err != nil {
			return logs, err
		}
		if strings.TrimSpace(executed) != "" {
			return logs, fmt.Errorf("%w: gtid_executed is %q, GTID_PURGED is set only on a server just reset (RESET MASTER after a restore)", ErrGTIDStateNotEmpty, executed)
		}
		return SetGtidPurged(db, myver, gtid)
	}
	return SetGTIDSlavePos(db, gtid)
}

// GetGTIDBinlogState reads the source's whole GTID binary log state, to be recorded with a physical
// backup and given back to a server restored from it (SetRestoredGTIDState). MariaDB:
// @@GLOBAL.gtid_binlog_state, the last GTID of every domain and server_id pair its binary logs hold;
// a backup tool records only the last GTID of each domain (mariabackup's binlog info), so a server
// restored from it lost the pairs of the domain's former masters, and a reader positioned at one of
// them got error 1236 in strict mode once that server was promoted. MySQL and Percona: "", nothing
// sent: their GTID set (gtid_executed, recorded by the backup and given back as GTID_PURGED) is
// already complete, every server's transactions in it. PostgreSQL: "", nothing sent: no binary log
// state (a base backup carries its WAL position). It returns the query sent.
func GetGTIDBinlogState(db *sqlx.DB, myver *version.Version) (string, string, error) {
	if myver == nil || myver.IsPostgreSQL() || myver.IsMySQLOrPercona() {
		return "", "", nil
	}
	query := "SELECT @@GLOBAL.gtid_binlog_state"
	var state sql.NullString
	if err := db.QueryRowx(query).Scan(&state); err != nil {
		return "", query, err
	}
	return strings.TrimSpace(state.String), query, nil
}

// MergeGTIDBinlogState is the GTID binary log state of a server restored from a backup: the state
// recorded when the backup started (recorded, GetGTIDBinlogState), its pairs of domain and server_id
// updated by the backup's own GTID (last, one per domain, the position the backup tool locked at,
// later than the recording), which come last in their domain: MariaDB takes the last GTID listed
// in a domain as that domain's position. recorded "" (a backup taken before the recording): last.
func MergeGTIDBinlogState(recorded, last string) string {
	split := func(s string) []string {
		var out []string
		for _, g := range strings.Split(s, ",") {
			if g = strings.TrimSpace(g); g != "" {
				out = append(out, g)
			}
		}
		return out
	}
	pair := func(g string) string {
		if p := strings.SplitN(g, "-", 3); len(p) == 3 {
			return p[0] + "-" + p[1]
		}
		return g
	}
	lasts := split(last)
	seen := map[string]bool{}
	for _, g := range lasts {
		seen[pair(g)] = true
	}
	var out []string
	for _, g := range split(recorded) {
		if !seen[pair(g)] {
			seen[pair(g)] = true
			out = append(out, g)
		}
	}
	return strings.Join(append(out, lasts...), ",")
}

// SetRestoredGTIDState gives a server just restored from a physical backup, and reset (RESET MASTER:
// its binary log empty), the backup's GTID state, so a reader positioned at any GTID the source's
// binary logs held finds it where it starts. MariaDB: gtid_binlog_state, the state its first
// binlog's Gtid_list carries: the source's state recorded with the backup (binlogState,
// GetGTIDBinlogState) merged with the backup's GTID (MergeGTIDBinlogState); without it the first
// binlog started with an empty list, and once the server was promoted a reader at the backup's GTID
// got error 1236 in strict mode (RapidSpace dm-parent 09/12); with the backup's GTID alone, a reader
// at a former master's GTID of the same domain did (dev3 09/12). binlogState "" (an older backup):
// the backup's GTID alone. Then gtid_slave_pos, the link's resume position: the backup's GTID.
// MySQL and Percona: GTID_PURGED, one variable for both (SetGtidPurged), from the backup's
// gtid_executed, already complete (binlogState unused). PostgreSQL: ErrReplicaPositionPostgreSQL,
// nothing sent (a restored PostgreSQL carries its WAL position in the backup itself). It returns the
// statements sent.
func SetRestoredGTIDState(db *sqlx.DB, myver *version.Version, gtid, binlogState string) ([]string, error) {
	switch {
	case myver.IsPostgreSQL():
		return nil, ErrReplicaPositionPostgreSQL
	case myver.IsMySQLOrPercona():
		q, err := SetGtidPurged(db, myver, gtid)
		return []string{q}, err
	}
	q1, err := SetGTIDBinlogState(db, MergeGTIDBinlogState(binlogState, gtid))
	if err != nil {
		return []string{q1}, err
	}
	q2, err := SetGTIDSlavePos(db, gtid)
	return []string{q1, q2}, err
}

// ResetAllNeedsStop tells whether RESET SLAVE ALL of a channel needs the channel stopped first:
// MySQL and Percona refuse it while a thread runs; MariaDB stops the channel itself. PostgreSQL:
// false, its removal (DROP SUBSCRIPTION) is not a binlog channel's. No statement.
func ResetAllNeedsStop(myver *version.Version) bool {
	return myver.IsMySQLOrPercona()
}
