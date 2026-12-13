// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

// This file contains database connection helpers and address resolution utilities.
// It provides functions for establishing connections to MySQL, MariaDB, and PostgreSQL,
// as well as parsing and resolving database server addresses.

package dbhelper

import (
	"context"
	"database/sql"
	sqldriver "database/sql/driver"
	"errors"
	"log"
	"net"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/utils/version"
)

// DiscardConn ends the session of conn, a connection taken from a pool (db.Connx): it is closed, never
// given back to the pool. A session keeps what it holds (a lock, a transaction, a session variable)
// until it ends; given back, the next statement of the pool would run in it (#1978, #2553). Nil, or a
// connection already done, is fine.
func DiscardConn(conn *sqlx.Conn) error {
	if conn == nil || conn.Conn == nil {
		return nil
	}
	// Raw returning driver.ErrBadConn makes the pool close the connection instead of keeping it
	_ = conn.Raw(func(any) error { return sqldriver.ErrBadConn })
	if err := conn.Close(); err != nil && !errors.Is(err, sql.ErrConnDone) {
		return err
	}
	return nil
}

// MySQLConnect returns a MySQL/MariaDB database connection
// Parameters can include connection options like "timeout=5s"
func MySQLConnect(user string, password string, address string, parameters ...string) (*sqlx.DB, error) {
	dsn := user + ":" + password + "@" + address + "/"
	if len(parameters) > 0 {
		dsn += "?" + parameters[0]
	}
	db, err := sqlx.Connect("mysql", dsn)
	return db, err
}

// sqliteArbitratorParams opens the arbitrator's SQLite store with a busy timeout, so that a connection
// that finds the file locked by another process (an operator's sqlite3, a copy) waits up to 2 s for it
// instead of failing at once (SQLITE_BUSY), and in WAL mode, one synchronous write per transaction instead
// of the rollback journal's several: a slow disk held the arbitrator's single connection long enough to
// fail the requests queued behind it. WAL keeps arbitrator.db-wal and arbitrator.db-shm next to the file.
const sqliteArbitratorParams = "?_pragma=busy_timeout(2000)&_pragma=journal_mode(WAL)"

// SQLiteConnect returns a SQLite connection for the arbitrator
func SQLiteConnect(path string) (*sqlx.DB, error) {
	db, err := sqlx.Connect("sqlite", path+"/arbitrator.db"+sqliteArbitratorParams)
	return db, err
}

// GetAddress builds a database connection address from host, port, and socket
// Returns tcp(host:port) for network connections or unix(socket) for local socket
func GetAddress(host string, port string, socket string) string {
	var address string
	if host != "" {
		address = "tcp(" + host + ":" + port + ")"
	} else {
		address = "unix(" + socket + ")"
	}
	return address
}

// GetHostFromProcessList retrieves the host from the processlist for a specific user
// Deprecated: This method is not reliable as it depends on active connections
func GetHostFromProcessList(db *sqlx.DB, user string, version *version.Version) (string, string, error) {
	pl := []Processlist{}
	var err error
	logs := ""
	pl, logs, err = GetProcesslistTable(db, version, false, false, false, "50", user, 16384)
	if err != nil {
		return "N/A", logs, err
	}
	for i := range pl {
		if pl[i].User == user {
			return strings.Split(pl[i].Host, ":")[0], logs, err
		}
	}
	return "N/A", logs, err
}

// GetHostFromConnection gets the connected host from the current database connection
func GetHostFromConnection(db *sqlx.DB, user string, version *version.Version) (string, string, error) {
	if version == nil {
		return "N/A", "", errors.New("No database version")
	}
	var value string
	query := "select user()"
	if version.IsPostgreSQL() {
		query = "select inet_client_addr()"
	}
	err := db.QueryRowx(query).Scan(&value)
	if err != nil {
		log.Println("ERROR: Could not get SQL User()", err)
		return "N/A", query, err
	}
	if version.IsPostgreSQL() {
		return value, query, nil
	}
	return strings.Split(value, "@")[1], query, nil
}

// CheckHostAddr checks if a string is an IP address or hostname and returns an IP address
// If input is already an IP, returns it as-is. Otherwise performs DNS lookup, bounded by
// timeoutSeconds so a slow/unreachable resolver can't block the caller indefinitely.
// timeoutSeconds <= 0 falls back to a 5s default.
func CheckHostAddr(h string, timeoutSeconds int) (string, error) {
	if net.ParseIP(h) != nil {
		return h, nil
	}
	if timeoutSeconds <= 0 {
		timeoutSeconds = 5
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(timeoutSeconds)*time.Second)
	defer cancel()
	resolver := &net.Resolver{}
	ha, err := resolver.LookupHost(ctx, h)
	if err != nil {
		return "", err
	}
	return ha[0], nil
}
