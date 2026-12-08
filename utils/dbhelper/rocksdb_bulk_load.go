// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package dbhelper

import (
	"context"
	"fmt"
	"strings"

	"github.com/jmoiron/sqlx"
)

// RocksDBBulkSession is what a session had before RocksDBBulkLoadBegin: the values
// RocksDBBulkLoadEnd gives back.
type RocksDBBulkSession struct {
	SqlLogBin, UniqueChecks, AllowSk, AllowUnsorted int
}

// RocksDBBulkLoadPrevious reads the session values the bulk load mode changes.
const RocksDBBulkLoadPrevious = "SELECT @@SESSION.sql_log_bin, @@SESSION.unique_checks, @@SESSION.rocksdb_bulk_load_allow_sk, @@SESSION.rocksdb_bulk_load_allow_unsorted"

// RocksDBBulkLoadBeginStatements put a session in MyRocks' bulk load mode (MyRocks wiki, "Data
// Loading"): out of the binary log, no unique checks, secondary keys and unsorted rows allowed
// (allow_unsorted only changes while rocksdb_bulk_load is 0: set before it), then the mode on. The
// rows of the next LOAD DATA are written to SST files, ingested when the mode ends.
var RocksDBBulkLoadBeginStatements = rocksDBBulkLoadBegin(false)

// RocksDBBulkLoadSortedBeginStatements are RocksDBBulkLoadBeginStatements for rows in primary key
// order (allow_unsorted 0): written straight to the SST files, no merge buffer. An unsorted bulk
// load sorts in memory, about 130 MB per session, part of it kept after the load: 16 sessions
// killed a 16 GB server; sorted, about 3 MB per session and a quarter faster (MyRocks, 08/12).
var RocksDBBulkLoadSortedBeginStatements = rocksDBBulkLoadBegin(true)

func rocksDBBulkLoadBegin(sorted bool) []string {
	unsorted := 1
	if sorted {
		unsorted = 0
	}
	return []string{
		"SET SESSION sql_log_bin = 0",
		"SET SESSION unique_checks = 0",
		"SET SESSION rocksdb_bulk_load_allow_sk = 1",
		fmt.Sprintf("SET SESSION rocksdb_bulk_load_allow_unsorted = %d", unsorted),
		"SET SESSION rocksdb_bulk_load = 1",
	}
}

// RocksDBBulkLoadRefusedOrder says whether err is MyRocks refusing a sorted bulk load's rows: a
// key out of primary key order, or rows overlapping the table's (its errors 2014 and 2015 text).
func RocksDBBulkLoadRefusedOrder(err error) bool {
	if err == nil {
		return false
	}
	m := strings.ToLower(err.Error())
	return strings.Contains(m, "primary key order") || strings.Contains(m, "must not overlap")
}

// RocksDBBulkLoadEndStatement ends the mode: the SST files are ingested here and the rows become
// visible, so its error is the load's.
const RocksDBBulkLoadEndStatement = "SET SESSION rocksdb_bulk_load = 0"

// RocksDBBulkLoadBegin puts conn in MyRocks' bulk load mode for one table's load and returns what
// the session had (for RocksDBBulkLoadEnd) and the statements run (F11). On an error the mode is
// ended and the session given back before returning. MariaDB and MySQL with MyRocks; PostgreSQL has
// no such mode: an explicit error, nothing run.
func RocksDBBulkLoadBegin(ctx context.Context, conn *sqlx.Conn) (RocksDBBulkSession, []string, error) {
	return RocksDBBulkLoadBeginWith(ctx, conn, false)
}

// RocksDBBulkLoadBeginWith is RocksDBBulkLoadBegin, its rows in primary key order when sorted
// (RocksDBBulkLoadSortedBeginStatements).
func RocksDBBulkLoadBeginWith(ctx context.Context, conn *sqlx.Conn, sorted bool) (RocksDBBulkSession, []string, error) {
	var prev RocksDBBulkSession
	if IsPostgresConn(conn) {
		return prev, nil, fmt.Errorf("MyRocks bulk load: no such mode on PostgreSQL")
	}
	run := []string{RocksDBBulkLoadPrevious}
	if err := conn.QueryRowxContext(ctx, RocksDBBulkLoadPrevious).Scan(&prev.SqlLogBin, &prev.UniqueChecks, &prev.AllowSk, &prev.AllowUnsorted); err != nil {
		return prev, run, err
	}
	statements := RocksDBBulkLoadBeginStatements
	if sorted {
		statements = RocksDBBulkLoadSortedBeginStatements
	}
	for _, q := range statements {
		run = append(run, q)
		if _, err := conn.ExecContext(ctx, q); err != nil {
			// whatever was set is given back: never a session left half in the mode
			end, _ := RocksDBBulkLoadEnd(context.WithoutCancel(ctx), conn, prev)
			return prev, append(run, end...), fmt.Errorf("%s: %w", q, err)
		}
	}
	return prev, run, nil
}

// RocksDBBulkLoadEnd ends the bulk load mode (the SST files ingested: its error is the load's) and
// gives the session back its values, whatever happened. The first error is returned with the
// statements run; a caller holding a pooled connection discards it on an error (a session that may
// still be in the mode is never reused). PostgreSQL: nothing to end.
func RocksDBBulkLoadEnd(ctx context.Context, conn *sqlx.Conn, prev RocksDBBulkSession) ([]string, error) {
	if IsPostgresConn(conn) {
		return nil, nil
	}
	restore := fmt.Sprintf("SET SESSION rocksdb_bulk_load_allow_unsorted = %d, rocksdb_bulk_load_allow_sk = %d, unique_checks = %d, sql_log_bin = %d",
		prev.AllowUnsorted, prev.AllowSk, prev.UniqueChecks, prev.SqlLogBin)
	run := []string{RocksDBBulkLoadEndStatement}
	_, err := conn.ExecContext(ctx, RocksDBBulkLoadEndStatement)
	if err != nil {
		err = fmt.Errorf("%s (the bulk load's ingestion): %w", RocksDBBulkLoadEndStatement, err)
	}
	run = append(run, restore)
	if _, rerr := conn.ExecContext(ctx, restore); rerr != nil && err == nil {
		err = fmt.Errorf("%s: %w", restore, rerr)
	}
	return run, err
}
