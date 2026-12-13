// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/dbhelper"
	"github.com/signal18/replication-manager/utils/state"
)

// A lock on a database server belongs to the session that took it: the global read lock (FLUSH TABLES
// WITH READ LOCK), a backup stage, table locks. Taken through a pool (server.Conn), the statement that
// releases it could run on another session of the pool, and the lock stayed on an idle one: every write of
// the server waited on it, and the next switchover's FLUSH TABLES waited behind it inside the monitoring
// tick, 17 minutes in a lab, with no log (#2553). A lock is taken on a lockSession: one session pinned out
// of a pool for the lock's lifetime, every statement on it bounded by a client deadline and by the
// session's lock_wait_timeout (the server gives up too), and the session discarded at the end, never given
// back to the pool, whatever happened: a closed session holds no lock. See
// doc/implementation/cluster/SWITCHOVER_READ_LOCK_SESSION.md.

// lockSessionMargin is added to a lock wait for the client deadline of the statement: the server's own
// lock wait timeout answers first, and its error names what waited. A variable for the tests.
var lockSessionMargin = 2 * time.Second

// lockSessionAttempts bounds the sessions of a pool tried before one answers: every idle session of a pool
// can be dead (killed by the KillThreads of a switchover), each one is checked and dropped.
const lockSessionAttempts = 32

// errNoLockSessionPostgreSQL: the locks taken on a lockSession are MariaDB's and MySQL's (T23); PostgreSQL's
// freeze is its read-only default, set by SetReadOnly.
var errNoLockSessionPostgreSQL = errors.New("no table lock, global read lock or backup stage on PostgreSQL")

// errLockSessionOpen wraps the failure to pin a session for a lock (the server down, the pool refusing, the
// connect timeout): no lock was waited for, lockWaitExpired is false for it.
var errLockSessionOpen = errors.New("no session for the lock")

// lockSession is one session pinned out of a pool for statements that take or wait for a lock.
type lockSession struct {
	url  string
	conn *sqlx.Conn
}

// openLockSession pins one live session of db, a pool of the server, with lock_wait_timeout set to
// lockWait on it, within db-servers-connect-timeout: the opening never eats into the deadline of the
// statement that follows, which the server's own lock wait timeout must beat. Its failures wrap
// errLockSessionOpen. PostgreSQL: an error.
func (server *ServerMonitor) openLockSession(db *sqlx.DB, lockWait time.Duration) (*lockSession, string, error) {
	if db == nil {
		return nil, "", fmt.Errorf("%w on %s: %v", errLockSessionOpen, server.URL, errNoServerConn)
	}
	if server.IsPostgreSQLHost() {
		return nil, "", errNoLockSessionPostgreSQL
	}
	ctx, cancel := context.WithTimeout(context.Background(), server.ClusterGroup.lockSessionOpenTimeout())
	defer cancel()
	var lastErr error
	for i := 0; i < lockSessionAttempts && ctx.Err() == nil; i++ {
		conn, err := db.Connx(ctx)
		if err != nil {
			return nil, "", fmt.Errorf("%w on %s: %v", errLockSessionOpen, server.URL, err)
		}
		// an idle session of the pool may have been killed on the server: the ping finds it, and the
		// pool gives the next idle session, then a new one
		if err := conn.PingContext(ctx); err != nil {
			_ = dbhelper.DiscardConn(conn)
			lastErr = err
			continue
		}
		s := &lockSession{url: server.URL, conn: conn}
		logs, err := dbhelper.SetSessionLockWaitTimeout(ctx, conn, lockWaitSeconds(lockWait))
		if err != nil {
			s.close()
			return nil, logs, fmt.Errorf("%w on %s: %v", errLockSessionOpen, server.URL, err)
		}
		return s, logs, nil
	}
	if lastErr == nil {
		lastErr = ctx.Err()
	}
	return nil, "", fmt.Errorf("%w on %s, no session answered: %v", errLockSessionOpen, server.URL, lastErr)
}

// lockWaitSeconds is a lock wait in the whole seconds of lock_wait_timeout, at least 1.
func lockWaitSeconds(d time.Duration) int {
	s := int((d + time.Second - 1) / time.Second)
	if s < 1 {
		return 1
	}
	return s
}

// close ends the session: discarded, whatever it holds ends with it. Nil-safe and idempotent.
func (s *lockSession) close() {
	if s == nil || s.conn == nil {
		return
	}
	_ = dbhelper.DiscardConn(s.conn)
	s.conn = nil
}

// release runs UNLOCK TABLES on the session within timeout and closes it, whatever UNLOCK TABLES
// answered: the lock ends with the session in any case. A session already ended on the server (the
// KillThreads of the switchover kills it before the old master is unlocked) answers an error here, its
// lock gone with it. Nil-safe and idempotent: a released session is a no-op.
func (s *lockSession) release(timeout time.Duration) (string, error) {
	if s == nil || s.conn == nil {
		return "", nil
	}
	defer s.close()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return dbhelper.UnlockTablesConn(ctx, s.conn)
}

// takeReadLock takes the global read lock of the server on a session of its own: the session pinned with
// its lock_wait_timeout set to timeout (openLockSession), then FLUSH TABLES WITH READ LOCK within timeout
// plus lockSessionMargin; or nothing is held (the session closed). The lock lasts until release, or the
// session's end.
func (server *ServerMonitor) takeReadLock(timeout time.Duration) (*lockSession, string, error) {
	s, logs, err := server.openLockSession(server.Conn, timeout)
	if err != nil {
		return nil, logs, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout+lockSessionMargin)
	defer cancel()
	q, err := dbhelper.FlushTablesWithReadLock(ctx, s.conn)
	logs = joinSQLLogs(logs, q)
	if err != nil {
		s.close()
		return nil, logs, err
	}
	return s, logs, nil
}

// execOnLockSession runs fn on a session of its own of the server's pool, the session's lock_wait_timeout
// set to timeout, fn's statements within timeout plus lockSessionMargin, and discards the session after:
// for a statement that waits for a lock and holds none once done (FLUSH TABLES). The server gives up its
// wait when replication-manager does, and no session of the pool keeps the session's setting.
func (server *ServerMonitor) execOnLockSession(timeout time.Duration, fn func(ctx context.Context, conn *sqlx.Conn) (string, error)) (string, error) {
	s, logs, err := server.openLockSession(server.Conn, timeout)
	if err != nil {
		return logs, err
	}
	defer s.close()
	ctx, cancel := context.WithTimeout(context.Background(), timeout+lockSessionMargin)
	defer cancel()
	q, err := fn(ctx, s.conn)
	return joinSQLLogs(logs, q), err
}

// lockWaitExpired tells whether err is a wait for a lock that ran out of time: the server's
// (lock_wait_timeout, error 1205) or replication-manager's deadline. A session that could not be opened
// (errLockSessionOpen) waited for no lock: false.
func lockWaitExpired(err error) bool {
	if err == nil || errors.Is(err, errLockSessionOpen) {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var myErr *mysql.MySQLError
	return errors.As(err, &myErr) && myErr.Number == 1205
}

// lockSessionGone tells whether err says the session had already ended on the server (killed, its
// connection lost): its locks ended with it. The KillThreads of a switchover ends the read lock's session
// before the old master is unlocked, so its UNLOCK TABLES usually answers this.
func lockSessionGone(err error) bool {
	if errors.Is(err, driver.ErrBadConn) || errors.Is(err, mysql.ErrInvalidConn) || errors.Is(err, sql.ErrConnDone) {
		return true
	}
	var myErr *mysql.MySQLError
	if errors.As(err, &myErr) {
		switch myErr.Number {
		case 1317, 1927, 2006, 2013: // interrupted, connection killed, server gone, connection lost
			return true
		}
	}
	return false
}

// logReadLockRelease logs the release of server's read lock: INFO when it ended cleanly or with its
// session (lockSessionGone), WARN otherwise. The session is closed in every case.
func (cluster *Cluster) logReadLockRelease(server *ServerMonitor, from, logs string, err error) {
	level := config.LvlInfo
	if err != nil && !lockSessionGone(err) {
		level = config.LvlWarn
	}
	cluster.LogSQL(logs, err, server.URL, from, level, "UNLOCK TABLES on the read-lock session of %s: %s (the session is closed, the lock with it)", server.URL, err)
}

// joinSQLLogs joins the statements a step ran, one per line, for LogSQL.
func joinSQLLogs(logs, query string) string {
	switch {
	case logs == "":
		return query
	case query == "":
		return logs
	}
	return logs + "\n" + query
}

// switchoverLockTimeout bounds each statement of a switchover that waits for a lock (FLUSH TABLES, FLUSH
// TABLES WITH READ LOCK): switchover-wait-trx, the time a switchover waits for its read lock (10 s when
// unset).
func (cluster *Cluster) switchoverLockTimeout() time.Duration {
	return secondsOr(int(cluster.Conf.SwitchWaitTrx), 10*time.Second)
}

// lockSessionOpenTimeout bounds the opening of a lock session: db-servers-connect-timeout (5 s when unset).
func (cluster *Cluster) lockSessionOpenTimeout() time.Duration {
	return secondsOr(cluster.Conf.Timeout, 5*time.Second)
}

// dbExecTimeout bounds a statement that should not wait long (UNLOCK TABLES, SET GLOBAL read_only) and a
// read lock taken outside a switchover: db-servers-exec-timeout (10 s when unset).
func (cluster *Cluster) dbExecTimeout() time.Duration {
	return secondsOr(cluster.Conf.ExecTimeout, 10*time.Second)
}

// setSwitchoverLockWaitState raises WARN0415 on server: a statement of a switchover that waits for a lock
// (what) ran out of switchover-wait-trx, its session closed, with the outcome for the switchover. Set
// during the switchover, it opens at the first tick after it, as ERR00100 and WARN0217 do.
func (cluster *Cluster) setSwitchoverLockWaitState(server *ServerMonitor, what string, err error, outcome string) {
	cluster.SetState("WARN0415", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["WARN0415"], server.URL, what, lockWaitSeconds(cluster.switchoverLockTimeout()), err, outcome), ErrFrom: "SWITCHOVER", ServerUrl: server.URL})
}

// blockDDLForBackup blocks the DDL of the server for a logical backup: BACKUP STAGE START then BLOCK_DDL
// on one session pinned out of db (the backup's own pool), so both stages run on the same session (a pool
// could run BLOCK_DDL on another one, which has no backup stage). BLOCK_DDL waits for a running DDL: each
// stage within db-servers-read-timeout, the session's lock_wait_timeout too, the wait the pool's read
// timeout gave them before. The block lasts until the session is closed (lockSession.close), when the
// backup ends whatever its outcome. A stage that fails is logged and the dump goes on without the block,
// as before; nil when no session could be opened.
func (server *ServerMonitor) blockDDLForBackup(db *sqlx.DB) *lockSession {
	cluster := server.ClusterGroup
	lockWait := secondsOr(cluster.Conf.ReadTimeout, time.Hour)
	s, logs, err := server.openLockSession(db, lockWait)
	if err != nil {
		cluster.LogSQL(joinSQLLogs(logs, "BACKUP STAGE START"), err, server.URL, "JobBackupLogical", config.LvlWarn, "Failed SQL for server %s: %s ", server.URL, err)
		return nil
	}
	for _, stage := range []string{"START", "BLOCK_DDL"} {
		ctx, cancel := context.WithTimeout(context.Background(), lockWait+lockSessionMargin)
		q, err := dbhelper.BackupStage(ctx, s.conn, stage)
		cancel()
		if err != nil {
			cluster.LogSQL(q, err, server.URL, "JobBackupLogical", config.LvlWarn, "Failed SQL for server %s: %s ", server.URL, err)
		}
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTask, config.LvlInfo, "Blocking DDL via BACKUP STAGE")
	return s
}
