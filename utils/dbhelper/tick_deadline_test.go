// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package dbhelper

import (
	"context"
	"errors"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	_ "github.com/go-sql-driver/mysql"
	"github.com/jmoiron/sqlx"
	_ "github.com/lib/pq"
	"github.com/signal18/replication-manager/utils/version"
)

// silentServer accepts connections and never answers: a database host a network partition cut off after the TCP
// connect, the case where a call without a deadline waits for the pool's read timeout.
func silentServer(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var conns []net.Conn
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			conns = append(conns, c)
			mu.Unlock()
		}
	}()
	t.Cleanup(func() {
		ln.Close()
		mu.Lock()
		for _, c := range conns {
			c.Close()
		}
		mu.Unlock()
	})
	return ln.Addr().String()
}

// silentMySQL is a pool on a silent server with the read timeout of the monitor's pools (db-servers-read-timeout,
// an hour by default).
func silentMySQL(t *testing.T) *sqlx.DB {
	t.Helper()
	db, err := sqlx.Open("mysql", "u:p@tcp("+silentServer(t)+")/?timeout=3600s&readTimeout=3600s&writeTimeout=3600s")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// within fails the test when call does not return within the bound: the deadline it was given and a margin.
func within(t *testing.T, name string, bound time.Duration, call func()) {
	t.Helper()
	done := make(chan struct{})
	start := time.Now()
	go func() {
		defer close(done)
		call()
	}()
	select {
	case <-done:
		if took := time.Since(start); took > bound {
			t.Fatalf("%s returned after %s, over %s", name, took, bound)
		}
	case <-time.After(bound + 5*time.Second):
		t.Fatalf("%s still waiting after %s: no deadline", name, bound+5*time.Second)
	}
}

// The calls of the monitoring tick that a partition can block return within their deadline on a server that never
// answers, whatever the pool's read timeout: the replica check of the candidate election, the errant transaction
// check, and the read-only switches of the minority fail-safe, MariaDB/MySQL and PostgreSQL.
func TestTickCallsReturnWithinDeadline(t *testing.T) {
	const deadline = 300 * time.Millisecond
	bound := deadline + 2*time.Second
	mariadb, _ := version.NewVersion("MariaDB", 10, 11, 0)
	pg, _ := version.NewVersion("PostgreSQL", 16, 0, 0)

	within(t, "CheckSlavePrerequisites (MariaDB)", bound, func() {
		if CheckSlavePrerequisites(silentMySQL(t), "silent", mariadb, deadline) {
			t.Error("a replica that never answers taken as electable")
		}
	})
	within(t, "HaveErrantTransactions", bound, func() {
		if _, _, err := HaveErrantTransactions(silentMySQL(t), "a:1-2", "a:1", deadline); err == nil {
			t.Error("no error from a replica that never answers")
		}
	})
	within(t, "SetReadOnlyContext", bound, func() {
		ctx, cancel := context.WithTimeout(context.Background(), deadline)
		defer cancel()
		if _, err := SetReadOnlyContext(ctx, silentMySQL(t), true); err == nil {
			t.Error("no error from a master that never answers")
		}
	})
	within(t, "SetSuperReadOnlyContext", bound, func() {
		ctx, cancel := context.WithTimeout(context.Background(), deadline)
		defer cancel()
		if _, err := SetSuperReadOnlyContext(ctx, silentMySQL(t), true); err == nil {
			t.Error("no error from a master that never answers")
		}
	})
	within(t, "PostgresSetDefaultReadOnlyContext", bound, func() {
		host, port, _ := net.SplitHostPort(silentServer(t))
		// connect_timeout as in the monitor's PostgreSQL DSN (db-servers-connect-timeout): lib/pq bounds its connect by
		// it. The silent server never answers the startup, so this covers the connect; a statement in flight on an open
		// connection is not interrupted by lib/pq (PostgresExecReadWriteContext)
		db, err := sqlx.Open("postgres", "host="+host+" port="+port+" user=u password=p dbname=d sslmode=disable connect_timeout=1")
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		ctx, cancel := context.WithTimeout(context.Background(), deadline)
		defer cancel()
		if _, err := PostgresSetDefaultReadOnlyContext(ctx, db, true); err == nil {
			t.Error("no error from a primary that never answers")
		}
	})
	within(t, "CheckSlavePrerequisites (PostgreSQL)", bound, func() {
		host, port, _ := net.SplitHostPort(silentServer(t))
		// connect_timeout as in the monitor's PostgreSQL DSN (db-servers-connect-timeout): lib/pq bounds its connect by
		// it. The silent server never answers the startup, so this covers the connect; a statement in flight on an open
		// connection is not interrupted by lib/pq (PostgresExecReadWriteContext)
		db, err := sqlx.Open("postgres", "host="+host+" port="+port+" user=u password=p dbname=d sslmode=disable connect_timeout=1")
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		if CheckSlavePrerequisites(db, "silent", pg, deadline) {
			t.Error("a standby that never answers taken as electable")
		}
	})
	if CheckSlavePrerequisites(nil, "none", mariadb, deadline) {
		t.Error("a replica without a pool taken as electable")
	}
}

// The binary log check reads the same variables row as before and keeps its meaning: OFF is not electable, ON is, and a
// read that fails says nothing (electable), as the full variables read it replaces. PostgreSQL: the ping only.
func TestCheckSlavePrerequisitesLogBin(t *testing.T) {
	mariadb, _ := version.NewVersion("MariaDB", 10, 11, 0)
	pg, _ := version.NewVersion("PostgreSQL", 16, 0, 0)
	for _, c := range []struct {
		name  string
		ver   *version.Version
		value string
		err   error
		want  bool
	}{
		{"log_bin ON", mariadb, "ON", nil, true},
		{"log_bin OFF", mariadb, "OFF", nil, false},
		{"read failed", mariadb, "", errors.New("read failed"), true},
		{"PostgreSQL", pg, "", nil, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			mdb, mock, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			defer mdb.Close()
			if !c.ver.IsPostgreSQL() {
				q := mock.ExpectQuery("information_schema.global_variables WHERE Variable_Name").WithArgs("LOG_BIN")
				if c.err != nil {
					q.WillReturnError(c.err)
				} else {
					q.WillReturnRows(sqlmock.NewRows([]string{"Value"}).AddRow(c.value))
				}
			}
			if got := CheckSlavePrerequisites(sqlx.NewDb(mdb, "sqlmock"), "r", c.ver, time.Second); got != c.want {
				t.Errorf("electable %v, want %v", got, c.want)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Error(err)
			}
		})
	}
}
