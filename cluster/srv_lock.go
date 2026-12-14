// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"context"
	"errors"
	"fmt"

	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/utils/dbhelper"
)

// The global read lock a switchover takes on the master it demotes (FLUSH TABLES WITH READ LOCK) belongs to
// the session that took it. Taken and released through the server's pool, UNLOCK TABLES could run on another
// session of the pool and the lock stayed on an idle one: every write of the server waited on it, and the next
// switchover promoting it back waited behind it inside the monitoring tick (#2553). The switchover pins one
// session out of the pool, a lockSession, from its kills to the release: the kills of that span run on it, so
// none ends it (KillThreads leaves the session it runs on), the read lock is taken on it, and UNLOCK TABLES runs
// on it. See doc/implementation/cluster/SWITCHOVER_READ_LOCK.md.

// lockSessionAttempts bounds the sessions of a pool tried before one answers: an idle session of the pool can
// be dead (killed by a KillThreads), each one is checked and dropped.
const lockSessionAttempts = 32

// errNoLockSessionPostgreSQL: the global read lock is MariaDB's and MySQL's; PostgreSQL's freeze is its
// read-only default, set by SetReadOnly.
var errNoLockSessionPostgreSQL = errors.New("no global read lock on PostgreSQL")

// lockSession is one session pinned out of a pool for the statements of a lock.
type lockSession struct {
	url  string
	conn *sqlx.Conn
}

// openLockSession pins one live session of db, a pool of the server. PostgreSQL: an error.
func (server *ServerMonitor) openLockSession(ctx context.Context, db *sqlx.DB) (*lockSession, error) {
	if db == nil {
		return nil, errNoServerConn
	}
	if server.IsPostgreSQLHost() {
		return nil, errNoLockSessionPostgreSQL
	}
	var lastErr error
	for i := 0; i < lockSessionAttempts; i++ {
		conn, err := db.Connx(ctx)
		if err != nil {
			return nil, err
		}
		// an idle session of the pool may have been killed on the server: the ping finds it, and the pool
		// gives the next idle session, then a new one
		if err := conn.PingContext(ctx); err != nil {
			_ = dbhelper.DiscardConn(conn)
			lastErr = err
			continue
		}
		return &lockSession{url: server.URL, conn: conn}, nil
	}
	return nil, fmt.Errorf("no session of %s answered: %w", server.URL, lastErr)
}

// on is where a statement of the lock's span runs: the pinned session, or db when none is pinned (the
// switchover then goes on without its read lock, as when FLUSH TABLES WITH READ LOCK failed before).
func (s *lockSession) on(db *sqlx.DB) dbhelper.RebindQueryExecer {
	if s == nil || s.conn == nil {
		return db
	}
	return s.conn
}

// close ends the session: discarded, whatever it holds ends with it. Nil-safe and idempotent.
func (s *lockSession) close() {
	if s == nil || s.conn == nil {
		return
	}
	_ = dbhelper.DiscardConn(s.conn)
	s.conn = nil
}

// release runs UNLOCK TABLES on the session, then gives the session back to the pool when the lock is gone: it
// holds nothing, and the statements of the switchover that follow need a session of the pool while the old
// master's max_connections is still lowered (the kills ended the other ones). When UNLOCK TABLES fails, the
// session is discarded and the lock ends with it. Nil-safe and idempotent: a released session, or none, is a
// no-op.
func (s *lockSession) release() (string, error) {
	if s == nil || s.conn == nil {
		return "", nil
	}
	logs, err := dbhelper.UnlockTablesConn(context.Background(), s.conn)
	if err != nil {
		s.close()
		return logs, err
	}
	_ = s.conn.Close()
	s.conn = nil
	return logs, nil
}
