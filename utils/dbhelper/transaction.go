// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

// This file contains transaction control, locking, and InnoDB configuration functions.
// It provides utilities for managing locks, configuring InnoDB monitoring,
// controlling transaction isolation levels, and handling long-running queries.

package dbhelper

import (
	"context"
	"errors"
	"fmt"
	"strconv"

	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/utils/version"
)

func SetInnoDBLockMonitor(db *sqlx.DB) (string, error) {
	query := "SET GLOBAL innodb_status_output=ON"
	logs := query
	_, err := db.Exec(query)
	if err != nil {
		return logs, err
	}
	query = "SET GLOBAL innodb_status_output_locks=ON"
	logs += "\n" + query
	_, err = db.Exec(query)
	if err != nil {
		return logs, err
	}
	return logs, nil
}

func UnsetInnoDBLockMonitor(db *sqlx.DB) (string, error) {
	query := "SET GLOBAL innodb_status_output_locks=0"
	logs := query
	_, err := db.Exec(query)

	if err != nil {
		return logs, err
	}
	query = "SET GLOBAL innodb_status_output=0"
	logs += "\n" + query
	_, err = db.Exec(query)
	if err != nil {
		return logs, err
	}
	return logs, nil
}

func SetRelayLogSpaceLimit(db *sqlx.DB, size string) (string, error) {
	// Validate numeric value before using
	if err := ValidateNumeric(size); err != nil {
		return "", fmt.Errorf("invalid relay_log_space_limit value: %w", err)
	}

	// Convert to int64 for type-safe query execution
	sizeValue, err := strconv.ParseInt(size, 10, 64)
	if err != nil {
		return "", fmt.Errorf("invalid relay_log_space_limit value: %w", err)
	}

	query := "SET GLOBAL relay_log_space_limit = ?"
	_, err = db.Exec(query, sizeValue)
	if err != nil {
		return query, err
	}
	return query, nil
}

func SetSyncBinlog(db *sqlx.DB) (string, error) {
	query := "SET GLOBAL sync_binlog=1"
	_, err := db.Exec(query)
	if err != nil {
		return query, err
	}
	return query, nil
}

func SetSyncInnodb(db *sqlx.DB) (string, error) {
	query := "SET GLOBAL innodb_flush_log_at_trx_commit=1"
	_, err := db.Exec(query)
	if err != nil {
		return query, err
	}
	return query, nil
}

// errNoFlushTablesPostgreSQL: PostgreSQL has no FLUSH TABLES, no table cache to flush and no global read
// lock (its freeze is default_transaction_read_only): the lock helpers answer it on a PostgreSQL session
// instead of sending MariaDB SQL there (T23).
var errNoFlushTablesPostgreSQL = errors.New("FLUSH TABLES and FLUSH TABLES WITH READ LOCK are MariaDB and MySQL statements: PostgreSQL has neither")

// SetSessionLockWaitTimeout sets how long the server lets a statement of conn's session wait for a lock
// before it gives up: lock_wait_timeout (seconds) on MariaDB and MySQL, lock_timeout on PostgreSQL. A
// statement that waits for a lock (FLUSH TABLES, FLUSH TABLES WITH READ LOCK, BACKUP STAGE, LOCK TABLES)
// runs on a session of its own with it, under a client deadline a little longer: the client deadline
// alone ends replication-manager's wait, not the server's, and a FLUSH TABLES left waiting on the server
// makes every new query on the tables it flushes wait behind it (#2553). seconds <= 0 changes nothing.
func SetSessionLockWaitTimeout(ctx context.Context, conn *sqlx.Conn, seconds int) (string, error) {
	if seconds <= 0 {
		return "", nil
	}
	query := "SET SESSION lock_wait_timeout = " + strconv.Itoa(seconds)
	if IsPostgresConn(conn) {
		query = "SET lock_timeout = '" + strconv.Itoa(seconds) + "s'"
	}
	_, err := conn.ExecContext(ctx, query)
	return query, err
}

// FlushTables runs FLUSH TABLES on conn, one session (a pool runs each statement on any of its sessions).
// Written to the binary log, it is the transaction that gives a new master its first GTID. It waits for
// the tables in use and for a global read lock another session holds: bound it with ctx and the session's
// lock_wait_timeout (SetSessionLockWaitTimeout), never through a pool without a deadline (a switchover
// waited 17 minutes on it, #2553). PostgreSQL has no FLUSH TABLES: an error.
func FlushTables(ctx context.Context, conn *sqlx.Conn) (string, error) {
	query := "FLUSH TABLES"
	if IsPostgresConn(conn) {
		return query, errNoFlushTablesPostgreSQL
	}
	_, err := conn.ExecContext(ctx, query)
	return query, err
}

// FlushTablesNoLog is FlushTables kept out of the binary log (NO_WRITE_TO_BINLOG): the switchover's check
// that no query holds the master's tables before it freezes it. Bounded the same way; PostgreSQL: an error.
func FlushTablesNoLog(ctx context.Context, conn *sqlx.Conn) (string, error) {
	query := "FLUSH NO_WRITE_TO_BINLOG TABLES"
	if IsPostgresConn(conn) {
		return query, errNoFlushTablesPostgreSQL
	}
	_, err := conn.ExecContext(ctx, query)
	return query, err
}

// FlushTablesWithReadLock takes the global read lock on conn: every write and every commit of the server
// waits until UNLOCK TABLES on that same session (UnlockTablesConn) or the end of the session. The lock is
// the session's: taken or released through a pool, UNLOCK TABLES could run on another session of it and
// the lock stayed on an idle one, every write of the server waiting on it (#2553). Taking it waits for the
// running statements and commits: bound it with ctx and the session's lock_wait_timeout. PostgreSQL has no
// global read lock: an error.
func FlushTablesWithReadLock(ctx context.Context, conn *sqlx.Conn) (string, error) {
	query := "FLUSH NO_WRITE_TO_BINLOG TABLES WITH READ LOCK"
	if IsPostgresConn(conn) {
		return query, errNoFlushTablesPostgreSQL
	}
	_, err := conn.ExecContext(ctx, query)
	return query, err
}

func SetMaxConnections(db *sqlx.DB, connections string, myver *version.Version) (string, error) {
	// Convert to int64 for type-safe query execution
	connValue, err := strconv.ParseInt(connections, 10, 64)
	if err != nil {
		return "", fmt.Errorf("invalid max_connections value: %w", err)
	}

	query := "SET GLOBAL max_connections = ?"
	_, err = db.Exec(query, connValue)
	return query, err
}

// SetReadOnly turns read_only on or off within ctx. Turning it on waits, as the global read lock it takes
// for a moment, for the running writes and commits: a monitor that sets it without a deadline waits as
// long as they do (#2553). PostgreSQL: its read-only default (PostgresSetDefaultReadOnly), which waits for
// no lock.
func SetReadOnly(ctx context.Context, db *sqlx.DB, flag bool) (string, error) {
	if IsPostgresConn(db) {
		return PostgresSetDefaultReadOnly(db, flag)
	}
	query := "SET GLOBAL read_only=0"
	if flag {
		query = "SET GLOBAL read_only=1"
	}
	_, err := db.ExecContext(ctx, query)
	return query, err
}

// SetSuperReadOnly turns super_read_only (MySQL, Percona) on or off within ctx, as SetReadOnly.
// PostgreSQL has none: an error.
func SetSuperReadOnly(ctx context.Context, db *sqlx.DB, flag bool) (string, error) {
	query := "SET GLOBAL super_read_only=0"
	if flag {
		query = "SET GLOBAL super_read_only=1"
	}
	if IsPostgresConn(db) {
		return query, errors.New("super_read_only is MySQL's: PostgreSQL has none, its read-only default is set by SetReadOnly")
	}
	_, err := db.ExecContext(ctx, query)
	return query, err
}
