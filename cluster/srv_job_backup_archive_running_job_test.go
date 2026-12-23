// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/config"
	"github.com/sirupsen/logrus"
)

// A job that is already running when its reservation is cancelled keeps running while the request that comes next
// reserves the same task name. These tests start job A (a request for a local backup, run by the dispatcher), hold it
// in its first statement to the replica, cancel it (JobsCancelTasks, the real function: the entry is ended and the
// reservation released), let the request B for an archived backup reserve the task and store its job, and then let A
// go on and end. Real code throughout: the dispatcher, the cancel, the request, the job; the replica's SQL is
// mocked, held at a channel barrier. What the barrier forces is the order of the events; whether the cancel of a
// running job and a new request are ever that close on a real server is not shown by it.

// holdJobAtItsFirstStatement installs a recorder for the replica's SQL that holds the job at its first RESET SLAVE
// until release is closed; started is closed when the job is there.
func (r *arFixture) holdJobAtItsFirstStatement() (started <-chan struct{}, release chan struct{}) {
	r.t.Helper()
	cl, server := r.fx.cluster, r.fx.replica
	cl.SqlErrorLog, cl.SqlGeneralLog = logrus.New(), logrus.New()
	cl.Conf.Secrets = config.NewSecrets(map[string]config.Secret{"replication-credential": {Value: "repl:s3cr3t"}})
	seen := &seenStatements{}
	st, rel := make(chan struct{}), make(chan struct{})
	var taken atomic.Bool
	matcher := sqlmock.QueryMatcherFunc(func(expectedSQL, actualSQL string) error {
		seen.add(actualSQL)
		if strings.HasPrefix(strings.TrimSpace(actualSQL), "RESET SLAVE") && taken.CompareAndSwap(false, true) {
			close(st)
			<-rel
		}
		return sqlmock.QueryMatcherRegexp.Match(expectedSQL, actualSQL)
	})
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(matcher))
	if err != nil {
		r.t.Fatal(err)
	}
	r.t.Cleanup(func() { db.Close() })
	server.Conn = sqlx.NewDb(db, "sqlmock")
	mock.ExpectExec("STOP (SLAVE|REPLICA)").WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec("CHANGE MASTER").WillReturnResult(sqlmock.NewResult(0, 0))
	r.seen = seen
	return st, rel
}

// startRunningJobA: request A (the local backup 200) stored its job; the dispatcher runs it in a goroutine of
// its own; the job is held inside its first statement. done is closed when the dispatcher's tick returns.
func (r *arFixture) startRunningJobA() (release chan struct{}, done <-chan struct{}) {
	r.t.Helper()
	fx := r.fx
	if err := fx.cluster.ReseedFromBackupID(fx.replica, 200); err != nil {
		r.t.Fatalf("request A refused: %v", err)
	}
	started, rel := r.holdJobAtItsFirstStatement()
	tickDone := make(chan struct{})
	go func() { defer close(tickDone); r.tick() }()
	select {
	case <-started:
	case <-time.After(30 * time.Second):
		r.t.Fatal("job A did not reach its first statement")
	}
	if !fx.replica.HasReseedingState(r.task) {
		r.t.Fatal("job A runs and the replica is not armed for it")
	}
	return rel, tickDone
}

// publishRequestB: the request for the archived backup 100 reserves the task and stores its job. It returns the
// task entry B stored and the directory of its staged copy.
func (r *arFixture) publishRequestB() (entry, stagedDir string) {
	r.t.Helper()
	fx := r.fx
	done := make(chan error, 1)
	go func() { done <- fx.cluster.ReseedFromBackupID(fx.replica, 100) }()
	select {
	case err := <-done:
		if err != nil {
			r.t.Fatalf("request B refused: %v", err)
		}
	case <-time.After(30 * time.Second):
		r.t.Fatal("request B did not return")
	}
	return r.bStored()
}

func (r *arFixture) bStored() (entry, stagedDir string) {
	fx := r.fx
	entry = r.entry()
	if !fx.replica.HasReseedingState(r.task) || !strings.HasPrefix(entry, "state=0,done=0,staged-id-100") {
		r.t.Fatalf("request B is not armed and published: armed=%v entry=%s", fx.replica.HasReseedingState(r.task), entry)
	}
	if e := fx.replica.JobResults.Get(r.task); e != nil {
		m := map[string]string{}
		_ = json.Unmarshal([]byte(e.Payload), &m)
		stagedDir = m["staged_backup_path"]
	}
	return entry, stagedDir
}

// Job A is running, its reservation is cancelled, request B reserves the same task and stores its job, and A ends
// (here with an error: the mock refuses the statements it did not expect). A must not release B's reservation, write
// B's task entry or mark the reseed failed; B stays armed with its own entry, and the next tick runs the staged copy of
// backup 100, not the file of backup 200.
func TestRunningJob_CancelledThenArchivedRequestPublished_JobEnds_RequestKeepsItsReservationAndEntry(t *testing.T) {
	r := arNew(t, false)
	fx := r.fx
	release, tickDone := r.startRunningJobA()

	r.cancelEarlierRequest()
	entryB, stagedDir := r.publishRequestB()
	logFrom := len(r.log())

	close(release) // A goes on and ends
	select {
	case <-tickDone:
	case <-time.After(30 * time.Second):
		t.Fatal("job A did not end")
	}

	if !fx.replica.HasReseedingState(r.task) {
		t.Errorf("the end of the older job released the reservation of request B")
	}
	if got := r.entry(); got != entryB {
		t.Errorf("the older job changed the entry of request B: %q -> %q (%s)", entryB, got, r.jobResult())
	}
	if _, err := os.Stat(stagedDir); err != nil {
		t.Errorf("the staged copy of request B is gone before its job ran: %v", err)
	}
	if fx.replica.ReseedFailedSince(0) != "" {
		t.Errorf("the older job marked the reseed failed: %s", fx.replica.ReseedFailedSince(0))
	}

	r.logFrom = logFrom
	r.tick() // the dispatcher launches the job of the request that holds the reservation
	if !strings.Contains(r.log()[logFrom:], "Using staged copy") {
		t.Errorf("the job of request B did not run on the next tick:\n%s", r.log()[logFrom:])
	}
}

// The job's own end-of-job write is a check of its generation and a write. A request that reserves the task after
// the check and stores its entry before the write would have its entry written by the older job. The test holds job
// A inside the guarded section of its failure write (the generation is checked, the write not made: reseedEntryWriteHook),
// lets request B reserve the task (held at its own seam, reserved and not published), and lets B go on to store its job.
// B's publication is excluded from the guarded section: it does not complete while A is in it. A's write lands on the
// entry of the earlier request, B stores its entry after it, and B ends armed with its own entry. Without the
// exclusion B stores its entry first and A writes on it.
func TestRunningJob_CheckAndWrite_RequestReservesBetweenCheckAndWrite_OldJobWritesBeforeRequestPublishes(t *testing.T) {
	r := arNew(t, false)
	fx := r.fx
	releaseStatement, tickDone := r.startRunningJobA()

	atWrite, resumeWrite := make(chan struct{}), make(chan struct{})
	old := reseedEntryWriteHook
	reseedEntryWriteHook = func(s *ServerMonitor, task, what string) {
		if s == fx.replica && task == r.task && what == "entry state=5 done=1" {
			select {
			case <-atWrite:
			default:
				close(atWrite)
				<-resumeWrite
			}
		}
	}
	t.Cleanup(func() { reseedEntryWriteHook = old })

	r.cancelEarlierRequest()
	close(releaseStatement) // A goes on, fails, and reaches its write of the failure on the entry
	select {
	case <-atWrite:
	case <-time.After(30 * time.Second):
		t.Fatal("job A did not reach its write")
	}
	if fx.replica.HasReseedingState(r.task) {
		t.Fatal("the reservation is not released at the barrier")
	}

	// request B reserves the task (generation moves on) and is held before it stores its job
	armed, armedRelease := make(chan struct{}), make(chan struct{})
	oldArmed := reseedArmedHook
	reseedArmedHook = func(s *ServerMonitor, task string) {
		if s == fx.replica && task == r.task {
			close(armed)
			<-armedRelease
		}
	}
	t.Cleanup(func() { reseedArmedHook = oldArmed })
	bDone := make(chan error, 1)
	go func() { bDone <- fx.cluster.ReseedFromBackupID(fx.replica, 100) }()
	select {
	case <-armed:
	case <-time.After(30 * time.Second):
		t.Fatal("request B did not reserve the task")
	}
	if fx.replica.reseedCurrent(0) || !fx.replica.HasReseedingState(r.task) {
		t.Fatal("request B holds no reservation at its seam")
	}
	close(armedRelease) // B goes on to store its job

	// B's publication waits for A's guarded section: it does not complete while A is in it
	select {
	case err := <-bDone:
		t.Fatalf("request B stored its job while the older job was between its check and its write (err=%v): entry=%s", err, r.jobResult())
	case <-time.After(500 * time.Millisecond):
	}

	close(resumeWrite) // A writes (on the entry of the earlier request) and ends
	select {
	case <-tickDone:
	case <-time.After(30 * time.Second):
		t.Fatal("job A did not end")
	}
	select {
	case err := <-bDone:
		if err != nil {
			t.Fatalf("request B refused: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("request B did not return")
	}

	entryB, _ := r.bStored() // armed, published, its own entry
	if !fx.replica.HasReseedingState(r.task) {
		t.Error("request B is not armed after the older job ended")
	}
	r.logFrom = len(r.log())
	r.tick()
	if !strings.Contains(r.log()[r.logFrom:], "Using staged copy") {
		t.Errorf("the job of request B (%s) did not run on the next tick:\n%s", entryB, r.log()[r.logFrom:])
	}
}

// The three restore functions a logical reseed job calls end by releasing the armed state: JobReseedMysqldump,
// jobReseedMyLoader and restoreSplitdumpWithMysql. Run by a job whose reservation was released and taken again by a
// request, the release is of the job's own reservation (named by its context) and leaves the request's; run with no
// reservation named (any other caller) it releases by name as it always did; run by the job of the current reservation
// it releases that. Each function is called on a path that ends in an error right after its release is registered
// (a missing artifact, an empty directory with no restore tool): the release is the one thing observed.
func TestRestoreFunctions_ReleaseTheReservationOfTheirJobOnly(t *testing.T) {
	type restore struct {
		name string
		run  func(r *arFixture, ctx context.Context, dir string) error
	}
	restores := []restore{
		{"JobReseedMysqldump", func(r *arFixture, ctx context.Context, dir string) error {
			return r.fx.replica.JobReseedMysqldump(ctx, filepath.Join(dir, "missing.sql.gz"), false)
		}},
		{"jobReseedMyLoader", func(r *arFixture, ctx context.Context, dir string) error {
			return r.fx.replica.jobReseedMyLoader(ctx, dir, false, false, true)
		}},
		{"restoreSplitdumpWithMysql", func(r *arFixture, ctx context.Context, dir string) error {
			return r.fx.replica.restoreSplitdumpWithMysql(ctx, dir, false)
		}},
	}
	gen := func(s *ServerMonitor) uint64 {
		s.reseedMutex.Lock()
		defer s.reseedMutex.Unlock()
		return s.reseedGen
	}
	for _, rs := range restores {
		rs := rs
		t.Run(rs.name, func(t *testing.T) {
			r := arNew(t, false)
			s := r.fx.replica
			dir := t.TempDir()

			// the job's reservation, released (a cancel), the task reserved again by request B
			if ok, cur := s.TrySetInReseedBackup(r.task); !ok {
				t.Fatalf("A cannot reserve: %s", cur)
			}
			aGen := gen(s)
			s.SetInReseedBackup("")
			if ok, cur := s.TrySetInReseedBackup(r.task); !ok {
				t.Fatalf("B cannot reserve: %s", cur)
			}
			bGen := gen(s)
			if bGen == aGen {
				t.Fatalf("the generation did not move on: %d", bGen)
			}

			err := rs.run(r, withReseedGen(context.Background(), aGen), dir)
			if err == nil {
				t.Logf("(the restore returned no error)")
			}
			if !s.HasReseedingState(r.task) || !s.reseedCurrent(bGen) {
				t.Errorf("%s of the older job released the reservation of request B (err=%v)", rs.name, err)
			}

			// compatibility: no reservation named in the context, released by name as before
			err = rs.run(r, context.Background(), dir)
			if s.HasReseedingState(r.task) {
				t.Errorf("%s with no reservation named did not release by name (err=%v)", rs.name, err)
			}

			// the job of the current reservation releases it
			if ok, cur := s.TrySetInReseedBackup(r.task); !ok {
				t.Fatalf("cannot reserve: %s", cur)
			}
			err = rs.run(r, withReseedGen(context.Background(), gen(s)), dir)
			if s.HasReseedingState(r.task) {
				t.Errorf("%s of the current reservation did not release it (err=%v)", rs.name, err)
			}
		})
	}
}
