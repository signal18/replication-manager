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
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/state"
)

// lockTestServer is a database server of the lock tests: each session (connection) has its id, the global
// read lock belongs to the session that took it, as on MariaDB and MySQL. A FLUSH TABLES of another session
// waits for it (MariaDB's "Waiting for backup lock", #2553), and so does a FLUSH TABLES WITH READ LOCK while
// ftwrlGate is set: each until its context ends.
type lockTestServer struct {
	mu        sync.Mutex
	nextID    int
	stmts     []lockTestStmt
	holder    int           // session holding the global read lock, 0 none
	killed    map[int]bool  // sessions ended on the server: they answer ErrBadConn
	closed    map[int]bool  // sessions closed by the client
	ftwrlGate chan struct{} // when set, FLUSH TABLES WITH READ LOCK waits for it to close
}

type lockTestStmt struct {
	conn  int
	query string
}

var lockTestDrivers atomic.Int64

// newLockTestServer registers a driver for one test and returns a server on it, with a cluster whose
// switchover-wait-trx and db-servers-exec-timeout are 1 s.
func newLockTestServer(t *testing.T) (*lockTestServer, *ServerMonitor) {
	t.Helper()
	srv := &lockTestServer{killed: map[int]bool{}, closed: map[int]bool{}}
	name := fmt.Sprintf("locktest%d", lockTestDrivers.Add(1))
	sql.Register(name, lockTestDriver{srv})
	db, err := sqlx.Open(name, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	cl := &Cluster{Name: "locktest", Conf: &config.Config{SwitchWaitTrx: 1, ExecTimeout: 1, WorkingDir: t.TempDir()}, StateMachine: &state.StateMachine{}}
	cl.StateMachine.Init()
	server := &ServerMonitor{Host: "db1", Port: "3306", URL: "db1:3306", ClusterGroup: cl, Conn: db}
	saved := lockSessionMargin
	lockSessionMargin = 200 * time.Millisecond
	t.Cleanup(func() { lockSessionMargin = saved })
	return srv, server
}

// sessionsOf lists the sessions that ran a statement starting with prefix, in order.
func (s *lockTestServer) sessionsOf(prefix string) []int {
	s.mu.Lock()
	defer s.mu.Unlock()
	var ids []int
	for _, st := range s.stmts {
		if strings.HasPrefix(st.query, prefix) {
			ids = append(ids, st.conn)
		}
	}
	return ids
}

func (s *lockTestServer) lockHolder() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.holder
}

func (s *lockTestServer) isClosed(id int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed[id]
}

// kill ends every session open on the server, as the KillThreads of a switchover does: its locks end.
func (s *lockTestServer) killAll() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id := 1; id <= s.nextID; id++ {
		s.killed[id] = true
	}
	s.holder = 0
}

type lockTestDriver struct{ srv *lockTestServer }

func (d lockTestDriver) Open(string) (driver.Conn, error) {
	d.srv.mu.Lock()
	defer d.srv.mu.Unlock()
	d.srv.nextID++
	return &lockTestConn{srv: d.srv, id: d.srv.nextID}, nil
}

type lockTestConn struct {
	srv *lockTestServer
	id  int
}

func (c *lockTestConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("not supported") }
func (c *lockTestConn) Begin() (driver.Tx, error)           { return nil, errors.New("not supported") }

func (c *lockTestConn) Close() error {
	c.srv.mu.Lock()
	defer c.srv.mu.Unlock()
	c.srv.closed[c.id] = true
	if c.srv.holder == c.id {
		c.srv.holder = 0 // a closed session holds no lock
	}
	return nil
}

func (c *lockTestConn) IsValid() bool {
	c.srv.mu.Lock()
	defer c.srv.mu.Unlock()
	return !c.srv.closed[c.id]
}

func (c *lockTestConn) Ping(context.Context) error {
	c.srv.mu.Lock()
	defer c.srv.mu.Unlock()
	if c.srv.killed[c.id] {
		return driver.ErrBadConn
	}
	return nil
}

func (c *lockTestConn) ExecContext(ctx context.Context, query string, _ []driver.NamedValue) (driver.Result, error) {
	s := c.srv
	s.mu.Lock()
	s.stmts = append(s.stmts, lockTestStmt{c.id, query})
	if s.killed[c.id] {
		s.mu.Unlock()
		return nil, driver.ErrBadConn
	}
	gate := s.ftwrlGate
	s.mu.Unlock()
	switch {
	case strings.HasSuffix(query, "WITH READ LOCK"):
		if gate != nil {
			select {
			case <-gate:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.holder != 0 && s.holder != c.id {
			return nil, &mysql.MySQLError{Number: 1205, Message: "Lock wait timeout exceeded"}
		}
		s.holder = c.id
	case query == "UNLOCK TABLES":
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.holder == c.id {
			s.holder = 0
		}
	case strings.HasPrefix(query, "FLUSH"):
		for {
			s.mu.Lock()
			free := s.holder == 0 || s.holder == c.id
			s.mu.Unlock()
			if free {
				break
			}
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(10 * time.Millisecond):
			}
		}
	}
	return driver.RowsAffected(0), nil
}

// The read lock is taken and released on one session pinned out of the pool, never on another session of
// the pool, even when the pool's other sessions are busy; the session is closed after, never given back
// (#2553: UNLOCK TABLES through the pool left the lock on an idle session).
func TestReadLockTakenAndReleasedOnOneSession(t *testing.T) {
	srv, server := newLockTestServer(t)
	// the pool has idle sessions, as a monitor's pool does
	for i := 0; i < 3; i++ {
		if _, err := server.Conn.Exec("SELECT 1"); err != nil {
			t.Fatal(err)
		}
	}
	lock, logs, err := server.takeReadLock(time.Second)
	if err != nil {
		t.Fatalf("takeReadLock: %v (%s)", err, logs)
	}
	ftwrl := srv.sessionsOf("FLUSH NO_WRITE_TO_BINLOG TABLES WITH READ LOCK")
	if len(ftwrl) != 1 || srv.lockHolder() != ftwrl[0] {
		t.Fatalf("read lock taken by %v, held by %d", ftwrl, srv.lockHolder())
	}
	if set := srv.sessionsOf("SET SESSION lock_wait_timeout = 1"); len(set) != 1 || set[0] != ftwrl[0] {
		t.Fatalf("lock_wait_timeout set on %v, the lock taken on %d", set, ftwrl[0])
	}
	// the monitor keeps using the pool meanwhile: never on the locked session
	for i := 0; i < 5; i++ {
		if _, err := server.Conn.Exec("SELECT 2"); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range srv.sessionsOf("SELECT 2") {
		if id == ftwrl[0] {
			t.Fatalf("a statement of the pool ran on the locked session %d", id)
		}
	}
	if logs, err := lock.release(time.Second); err != nil {
		t.Fatalf("release: %v (%s)", err, logs)
	}
	unlock := srv.sessionsOf("UNLOCK TABLES")
	if len(unlock) != 1 || unlock[0] != ftwrl[0] {
		t.Fatalf("UNLOCK TABLES ran on %v, the lock was taken on %d", unlock, ftwrl[0])
	}
	if srv.lockHolder() != 0 || !srv.isClosed(ftwrl[0]) {
		t.Fatalf("after release: holder %d, session %d closed %t", srv.lockHolder(), ftwrl[0], srv.isClosed(ftwrl[0]))
	}
	for i := 0; i < 3; i++ {
		server.Conn.Exec("SELECT 3")
	}
	for _, id := range srv.sessionsOf("SELECT 3") {
		if id == ftwrl[0] {
			t.Fatalf("the released lock session %d went back to the pool", id)
		}
	}
	// released twice, or never taken: nothing
	if _, err := lock.release(time.Second); err != nil {
		t.Fatalf("second release: %v", err)
	}
	var none *lockSession
	if _, err := none.release(time.Second); err != nil {
		t.Fatalf("release of no lock: %v", err)
	}
}

// A session ended on the server answers its UNLOCK TABLES with an error (the KillThreads of the
// switchover ends it before the old master is unlocked): the release still closes it, the lock is gone.
func TestReadLockReleaseOfAKilledSession(t *testing.T) {
	srv, server := newLockTestServer(t)
	lock, _, err := server.takeReadLock(time.Second)
	if err != nil {
		t.Fatal(err)
	}
	id := srv.sessionsOf("FLUSH NO_WRITE_TO_BINLOG TABLES WITH READ LOCK")[0]
	srv.killAll()
	if _, err := lock.release(time.Second); err == nil {
		t.Fatalf("UNLOCK TABLES on a killed session answered no error")
	}
	if !srv.isClosed(id) || lock.conn != nil {
		t.Fatalf("the killed session %d is not closed", id)
	}
}

// A read lock that cannot be taken within its wait gives up within the wait and the margin, holds nothing
// and closes its session: the switchover goes on (or cancels), the monitoring tick never waits longer.
func TestReadLockGivesUpAtItsDeadline(t *testing.T) {
	srv, server := newLockTestServer(t)
	srv.ftwrlGate = make(chan struct{}) // never opens: running statements that never end
	start := time.Now()
	lock, _, err := server.takeReadLock(300 * time.Millisecond)
	elapsed := time.Since(start)
	if err == nil || lock != nil {
		t.Fatalf("takeReadLock got the lock: %v", err)
	}
	if !lockWaitExpired(err) {
		t.Fatalf("error %v is not a lock wait that ran out of time", err)
	}
	if elapsed > 300*time.Millisecond+lockSessionMargin+500*time.Millisecond {
		t.Fatalf("gave up after %s", elapsed)
	}
	id := srv.sessionsOf("FLUSH NO_WRITE_TO_BINLOG TABLES WITH READ LOCK")[0]
	if !srv.isClosed(id) || srv.lockHolder() != 0 {
		t.Fatalf("session %d closed %t, holder %d", id, srv.isClosed(id), srv.lockHolder())
	}
}

// The new master's FLUSH TABLES behind a read lock another session holds (a leftover lock, #2553) gives up
// at its deadline instead of holding the monitoring tick, and its session is closed.
func TestFlushTablesBehindAReadLockGivesUpAtItsDeadline(t *testing.T) {
	srv, server := newLockTestServer(t)
	lock, _, err := server.takeReadLock(time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.release(time.Second)
	start := time.Now()
	_, err = server.execOnLockSession(300*time.Millisecond, func(ctx context.Context, conn *sqlx.Conn) (string, error) {
		_, err := conn.ExecContext(ctx, "FLUSH TABLES")
		return "FLUSH TABLES", err
	})
	if !lockWaitExpired(err) {
		t.Fatalf("FLUSH TABLES behind the lock: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 300*time.Millisecond+lockSessionMargin+500*time.Millisecond {
		t.Fatalf("gave up after %s", elapsed)
	}
	flush := srv.sessionsOf("FLUSH TABLES")
	if len(flush) != 1 || !srv.isClosed(flush[0]) {
		t.Fatalf("FLUSH TABLES sessions %v, closed %t", flush, len(flush) == 1 && srv.isClosed(flush[0]))
	}
	set := srv.sessionsOf("SET SESSION lock_wait_timeout")
	if len(set) != 2 || set[1] != flush[0] {
		t.Fatalf("lock_wait_timeout set on %v, FLUSH TABLES on %v", set, flush)
	}
}

// Every idle session of the pool can be dead (the switchover's KillThreads ran just before): the lock
// session is the first one that answers, the dead ones are closed.
func TestLockSessionSkipsDeadSessionsOfThePool(t *testing.T) {
	srv, server := newLockTestServer(t)
	server.Conn.SetMaxIdleConns(3)
	var conns []*sqlx.Conn
	for i := 0; i < 3; i++ {
		c, err := server.Conn.Connx(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		conns = append(conns, c)
	}
	for _, c := range conns {
		c.Close() // back to the pool, idle
	}
	srv.killAll()
	lock, _, err := server.takeReadLock(time.Second)
	if err != nil {
		t.Fatalf("takeReadLock with dead idle sessions: %v", err)
	}
	defer lock.release(time.Second)
	if id := srv.sessionsOf("FLUSH NO_WRITE_TO_BINLOG TABLES WITH READ LOCK")[0]; id <= 3 {
		t.Fatalf("the lock was taken on dead session %d", id)
	}
	for id := 1; id <= 3; id++ {
		if !srv.isClosed(id) {
			t.Fatalf("dead session %d kept", id)
		}
	}
}

// FreezeWithReadLock takes the lock outside freezeMu: IsFrozen (read by the monitoring tick) and
// UnfreezeReadLock answer at once while it waits; a freeze released while it was taken lets its lock go.
func TestFreezeNeverHoldsItsMutexAcrossTheLock(t *testing.T) {
	srv, server := newLockTestServer(t)
	gate := make(chan struct{})
	srv.ftwrlGate = gate
	done := make(chan error, 1)
	go func() { done <- server.FreezeWithReadLock() }()
	// the freeze is waiting for its lock
	deadline := time.Now().Add(2 * time.Second)
	for len(srv.sessionsOf("FLUSH NO_WRITE_TO_BINLOG TABLES WITH READ LOCK")) == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	answered := make(chan bool, 1)
	go func() { answered <- server.IsFrozen() }()
	select {
	case frozen := <-answered:
		if frozen {
			t.Fatalf("IsFrozen true before the lock was taken")
		}
	case <-time.After(200 * time.Millisecond):
		t.Fatalf("IsFrozen waited behind the lock being taken")
	}
	unfrozen := make(chan struct{})
	go func() { server.UnfreezeReadLock(); close(unfrozen) }()
	select {
	case <-unfrozen:
	case <-time.After(200 * time.Millisecond):
		t.Fatalf("UnfreezeReadLock waited behind the lock being taken")
	}
	close(gate)
	if err := <-done; !errors.Is(err, errFreezeReleased) {
		t.Fatalf("a freeze released while taken answered %v", err)
	}
	id := srv.sessionsOf("FLUSH NO_WRITE_TO_BINLOG TABLES WITH READ LOCK")[0]
	if server.IsFrozen() || srv.lockHolder() != 0 || !srv.isClosed(id) {
		t.Fatalf("frozen %t, holder %d, session %d closed %t", server.IsFrozen(), srv.lockHolder(), id, srv.isClosed(id))
	}
}

func TestFreezeAndUnfreeze(t *testing.T) {
	srv, server := newLockTestServer(t)
	if err := server.FreezeWithReadLock(); err != nil {
		t.Fatal(err)
	}
	if err := server.FreezeWithReadLock(); err != nil { // idempotent
		t.Fatal(err)
	}
	ftwrl := srv.sessionsOf("FLUSH NO_WRITE_TO_BINLOG TABLES WITH READ LOCK")
	if !server.IsFrozen() || len(ftwrl) != 1 || srv.lockHolder() != ftwrl[0] {
		t.Fatalf("frozen %t, read lock taken by %v, held by %d", server.IsFrozen(), ftwrl, srv.lockHolder())
	}
	server.UnfreezeReadLock()
	server.UnfreezeReadLock() // idempotent
	if unlock := srv.sessionsOf("UNLOCK TABLES"); len(unlock) != 1 || unlock[0] != ftwrl[0] {
		t.Fatalf("UNLOCK TABLES on %v, the lock on %d", unlock, ftwrl[0])
	}
	if server.IsFrozen() || srv.lockHolder() != 0 || !srv.isClosed(ftwrl[0]) {
		t.Fatalf("after unfreeze: frozen %t, holder %d, closed %t", server.IsFrozen(), srv.lockHolder(), srv.isClosed(ftwrl[0]))
	}
}

// The DDL block of a logical backup runs its two stages on one session, closed when the backup ends.
func TestBackupDDLBlockOnOneSession(t *testing.T) {
	srv, server := newLockTestServer(t)
	block := server.blockDDLForBackup(server.Conn)
	if block == nil {
		t.Fatal("no DDL block session")
	}
	start, ddl := srv.sessionsOf("BACKUP STAGE START"), srv.sessionsOf("BACKUP STAGE BLOCK_DDL")
	if len(start) != 1 || len(ddl) != 1 || start[0] != ddl[0] {
		t.Fatalf("BACKUP STAGE START on %v, BLOCK_DDL on %v", start, ddl)
	}
	block.close()
	if !srv.isClosed(start[0]) {
		t.Fatalf("the backup stage session %d is not closed", start[0])
	}
}

// No lock session on PostgreSQL: none of these locks exists there (T23).
func TestNoLockSessionOnPostgreSQL(t *testing.T) {
	srv, server := newLockTestServer(t)
	server.postgresDeclared = true
	if _, _, err := server.takeReadLock(time.Second); !errors.Is(err, errNoLockSessionPostgreSQL) {
		t.Fatalf("read lock on PostgreSQL: %v", err)
	}
	if n := len(srv.sessionsOf("")); n != 0 {
		t.Fatalf("%d statements sent to a PostgreSQL server", n)
	}
}

func TestLockWaitExpired(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want bool
	}{
		{nil, false},
		{context.DeadlineExceeded, true},
		{fmt.Errorf("wrapped: %w", context.DeadlineExceeded), true},
		{&mysql.MySQLError{Number: 1205}, true},
		{&mysql.MySQLError{Number: 1227}, false},
		{errors.New("other"), false},
		// a session that could not be opened waited for no lock, even when its opening timed out
		{fmt.Errorf("%w on db1:3306, no session answered: %w", errLockSessionOpen, context.DeadlineExceeded), false},
	} {
		if got := lockWaitExpired(tc.err); got != tc.want {
			t.Errorf("lockWaitExpired(%v) = %t, want %t", tc.err, got, tc.want)
		}
	}
	for _, tc := range []struct {
		err  error
		want bool
	}{
		{driver.ErrBadConn, true},
		{mysql.ErrInvalidConn, true},
		{sql.ErrConnDone, true},
		{&mysql.MySQLError{Number: 1927}, true},
		{&mysql.MySQLError{Number: 1205}, false},
		{context.DeadlineExceeded, false},
	} {
		if got := lockSessionGone(tc.err); got != tc.want {
			t.Errorf("lockSessionGone(%v) = %t, want %t", tc.err, got, tc.want)
		}
	}
	for d, want := range map[time.Duration]int{0: 1, 300 * time.Millisecond: 1, time.Second: 1, 1500 * time.Millisecond: 2, 10 * time.Second: 10} {
		if got := lockWaitSeconds(d); got != want {
			t.Errorf("lockWaitSeconds(%s) = %d, want %d", d, got, want)
		}
	}
}

// A server with no pool gives no lock session: the error says so (errLockSessionOpen), never a lock wait that
// ran out of time, so the switchover does not report a lock it never waited for.
func TestLockSessionOpenFailureIsNotALockWait(t *testing.T) {
	_, server := newLockTestServer(t)
	server.Conn = nil
	_, _, err := server.takeReadLock(time.Second)
	if !errors.Is(err, errLockSessionOpen) || lockWaitExpired(err) {
		t.Fatalf("no pool: %v (lock wait %t)", err, lockWaitExpired(err))
	}
	if _, err := server.execOnLockSession(time.Second, func(ctx context.Context, conn *sqlx.Conn) (string, error) { return "", nil }); !errors.Is(err, errLockSessionOpen) {
		t.Fatalf("no pool, execOnLockSession: %v", err)
	}
}
