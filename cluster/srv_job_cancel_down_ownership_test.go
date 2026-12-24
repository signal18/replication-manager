//go:build linux

package cluster

// The cancel of a replica that is down, and the reservation and staged copy of an archive reseed it did not name (#2398).
//
// JobsCancelTasks on a down replica releases the reservations of the tasks it names (cancelReleaseReseed, which also says who
// removes the staged copy) and then released whatever else was armed (SetInReseedBackup("")), the behaviour of the base. A
// request for an archived backup that had published its job and whose job had not started held its reservation and its copy
// under that release: a cancel of another task freed the reservation, left the task entry waiting and removed nothing, so the
// copy stayed until the 24 h rule of a later staging request (a new request for the same backup directory is refused as busy).
//
// What is real: the request (ReseedFromBackupID with its staging into the backup directory), the dispatcher tick and the
// logical reseed job, JobsCancelTasks (the real function, both routes: job-cancel names one task and forces, reseed-cancel
// names the four physical tasks), the ownership checks and the removal. What is simulated: the replica's state, set to
// failed for the cancel (IsDown) and back to running after, as a replica that goes down and comes back would be; the archive
// reader; the replica's database (the recording fake). No part of this is a naturally occurring server failure, and the
// order of the steps is fixed by calling them one after the other.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type dcRoute struct {
	name  string
	force bool
	tasks []string
}

// the two routes of the API: server/api_database.go handlerMuxServerTaskCancel (job-cancel/{task}) and
// handlerMuxServerReseedCancel (reseed-cancel)
var dcRoutes = []dcRoute{
	{"job-cancel", true, []string{"reseedmariabackup"}},
	{"reseed-cancel", false, []string{"reseedmariabackup", "reseedxtrabackup", "flashbackmariabackup", "flashbackxtrabackup"}},
}

type dcMode struct {
	name      string
	scheduler bool
}

// the cancel also marks the entries cancelled when the monitor's scheduler is off (cancelledByUser, before the down branch)
var dcModes = []dcMode{{"monitor-scheduler", true}, {"no-scheduler", false}}

// dcCancel is a cancel of a replica that is down: the state is failed for the call only (simulated).
func dcCancel(r *arFixture, m dcMode, force bool, tasks ...string) error {
	r.t.Helper()
	s := r.fx.replica
	st := s.State
	s.State = stateFailed
	r.fx.cluster.Conf.MonitorScheduler = m.scheduler
	defer func() {
		s.State = st
		r.fx.cluster.Conf.MonitorScheduler = true
	}()
	return s.JobsCancelTasks(force, tasks...)
}

// dcStage is the observable state of the scenario at one step.
type dcStage struct {
	armed   string
	gen     uint64
	entry   string
	result  string
	dirs    []string
	removed int
}

func dcRead(r *arFixture) dcStage {
	armed, gen, _ := dgState(r.fx.replica)
	return dcStage{armed, gen, r.entry(), r.entryResult(), scStageDirs(r.t, r), scRemovals(r)}
}

func (s dcStage) String() string {
	return "IsReseeding=" + s.armed + " gen=" + itoa64(int64(s.gen)) + " entry=[" + s.entry + "] result=" + s.result +
		" staging=" + strings.Join(s.dirs, ",") + " removals-logged=" + itoa64(int64(s.removed))
}

func dcLine(t *testing.T, label string, s dcStage) { t.Helper(); t.Logf("%-40s %s", label, s) }

// dcOwnerFile: the staging directory still carries the owner file the removal checks.
func dcOwnerFile(t *testing.T, r *arFixture, dir string) {
	t.Helper()
	if _, err := os.Lstat(filepath.Join(r.fx.dir, dir, archiveStageOwnerFile)); err != nil {
		t.Errorf("the staging directory %s lost its owner file: %v", dir, err)
	}
}

// A published, not started, replica down, cancel of another task B (both routes, both scheduler modes): A keeps its
// reservation, its task entry and its staged copy; once the replica is back A's job runs, removes the copy and releases; a
// request for the same backup then proceeds.
func TestDownCancel_OtherTask_KeepsPublishedArchiveReseed_JobRunsAfterwards(t *testing.T) {
	for _, m := range dcModes {
		for _, rt := range dcRoutes {
			t.Run(m.name+"/"+rt.name, func(t *testing.T) {
				r := arNew(t, false)
				a := scPublishA(t, r)
				before := dcRead(r)
				dcLine(t, "1. A published, not started", before)

				if err := dcCancel(r, m, rt.force, rt.tasks...); err != nil {
					t.Fatalf("cancel of B on the down replica: %v", err)
				}
				after := dcRead(r)
				dcLine(t, "2. cancel of "+strings.Join(rt.tasks, ",")+" (B), replica down", after)

				if after.armed != before.armed || after.gen != before.gen {
					t.Errorf("cancel B released or replaced A's reservation: before %q gen %d, after %q gen %d", before.armed, before.gen, after.armed, after.gen)
				}
				if after.entry != before.entry || after.result != before.result {
					t.Errorf("cancel B changed A's task entry: before [%s] %q, after [%s] %q", before.entry, before.result, after.entry, after.result)
				}
				scMustHave(t, r, a, true, "cancel B removed A's staged copy")
				dcOwnerFile(t, r, a)
				if after.removed != before.removed {
					t.Errorf("a removal of a staged copy was logged by cancel B: %d -> %d", before.removed, after.removed)
				}

				// A can still progress: the replica is back, the dispatcher starts A's job, which restores (fake database) and
				// removes the copy it carried, then releases the reservation
				dgStubs(t, r)
				dgFakeDB(r)
				r.tick()
				end := dcRead(r)
				dcLine(t, "3. replica back, tick: A's job ran", end)
				if e := r.fx.replica.JobResults.Get(r.task); e == nil || e.Done != 1 {
					t.Errorf("A's job did not run to its end after cancel B: %+v", e)
				}
				if r.fx.replica.HasAnyReseedingState() {
					t.Errorf("the replica is still armed after A's job ended: %q", end.armed)
				}
				scMustHave(t, r, a, false, "A's job did not remove its copy")
				if err := r.fx.cluster.ReseedFromBackupID(r.fx.replica, 100); err != nil {
					t.Errorf("a later request for the same backup is refused: %v", err)
				}
			})
		}
	}
}

// Control: the cancel names A's task. The reservation is released and the cancel removes the copy it is responsible for (the job
// was not started), once; nothing of A runs afterwards; a later request for the same backup proceeds.
func TestDownCancel_NamedTask_ReleasesReservationAndRemovesCopy(t *testing.T) {
	for _, m := range dcModes {
		t.Run(m.name, func(t *testing.T) {
			r := arNew(t, false)
			a := scPublishA(t, r)
			dcLine(t, "1. A published, not started", dcRead(r))
			seen0 := len(r.seen.all())

			if err := dcCancel(r, m, true, r.task); err != nil {
				t.Fatalf("cancel of A on the down replica: %v", err)
			}
			after := dcRead(r)
			dcLine(t, "2. cancel of A, replica down", after)
			if r.fx.replica.HasAnyReseedingState() {
				t.Errorf("A's reservation is still held after its own cancel: %q", after.armed)
			}
			scMustHave(t, r, a, false, "cancel A did not remove A's copy")
			if after.removed != 1 {
				t.Errorf("removals logged by cancel A: %d, want 1", after.removed)
			}
			r.tick()
			dcLine(t, "3. next tick", dcRead(r))
			if n := len(r.seen.all()); n != seen0 {
				t.Errorf("statements were sent to the replica after cancel A: %v", r.seen.all()[seen0:])
			}
			err := r.fx.cluster.ReseedFromBackupID(r.fx.replica, 100)
			if m.scheduler {
				// the base's behaviour, not this correction's: with the monitor's scheduler on, the cancel of a down replica
				// leaves the task entry waiting (done=0), and a request for the same task is refused for it (srv_job.go,
				// "already in progress") until the entry ends. What the staged copy does not do is block the request.
				if err == nil || !strings.Contains(err.Error(), "already in progress") || strings.Contains(err.Error(), "staged copy") {
					t.Errorf("a later request with the scheduler on: want the refusal of the waiting entry, not of the copy: %v", err)
				}
			} else if err != nil {
				t.Errorf("a later request for the same backup is refused: %v", err)
			}
		})
	}
}

// Control: A's job has started (the job recorded its generation, as reseedJobPayload does when the dispatcher launches it).
// Neither a cancel of another task nor a cancel naming A removes the copy: it is the job's while it may read it.
func TestDownCancel_StartedJob_KeepsItsCopy(t *testing.T) {
	for _, m := range dcModes {
		t.Run(m.name, func(t *testing.T) {
			r := arNew(t, false)
			a := scPublishA(t, r)
			if _, gen, published := r.fx.replica.reseedJobPayload(r.task); !published || gen == 0 {
				t.Fatalf("the job did not take its generation: gen=%d published=%v", gen, published)
			}
			dcLine(t, "1. A's job started", dcRead(r))

			if err := dcCancel(r, m, true, "reseedmariabackup"); err != nil {
				t.Fatal(err)
			}
			dcLine(t, "2. cancel of B, replica down", dcRead(r))
			scMustHave(t, r, a, true, "cancel B removed the copy of a started job")

			if err := dcCancel(r, m, true, r.task); err != nil {
				t.Fatal(err)
			}
			dcLine(t, "3. cancel of A, replica down", dcRead(r))
			scMustHave(t, r, a, true, "cancel A removed the copy of a started job")
			if n := scRemovals(r); n != 0 {
				t.Errorf("removals logged while the job may be reading its copy: %d", n)
			}
		})
	}
}

// Control: the legacy catch-all stays for what carries no staged copy. A physical reseed armed by name (and a request for a
// local backup, which stores a job with no staged copy) is still released by a cancel of another task of a down replica, as
// on the base; a cancel naming the physical task releases it too.
func TestDownCancel_NonArchiveReservations_StillReleased(t *testing.T) {
	for _, m := range dcModes {
		for _, rt := range dcRoutes {
			t.Run(m.name+"/"+rt.name+"/physical-armed-by-name", func(t *testing.T) {
				r := arNew(t, false)
				if ok, cur := r.fx.replica.TrySetInReseedBackup("reseedxtrabackup"); !ok {
					t.Fatalf("not armed: %s", cur)
				}
				// a cancel of a task other than the armed one (job-cancel names a task the armed state does not carry)
				tasks := rt.tasks
				if rt.name == "reseed-cancel" {
					tasks = []string{"reseedmariabackup"} // no armed task among them either
				}
				if err := dcCancel(r, m, true, tasks...); err != nil {
					t.Fatal(err)
				}
				if r.fx.replica.HasAnyReseedingState() {
					t.Errorf("the catch-all of the down cancel no longer releases a physical reseed: %q", r.fx.replica.IsReseeding)
				}
			})
		}
		t.Run(m.name+"/physical-named", func(t *testing.T) {
			r := arNew(t, false)
			if ok, cur := r.fx.replica.TrySetInReseedBackup("reseedxtrabackup"); !ok {
				t.Fatalf("not armed: %s", cur)
			}
			if err := dcCancel(r, m, false, dcRoutes[1].tasks...); err != nil {
				t.Fatal(err)
			}
			if r.fx.replica.HasAnyReseedingState() {
				t.Errorf("reseed-cancel did not release the physical reseed it names: %q", r.fx.replica.IsReseeding)
			}
		})
		t.Run(m.name+"/local-backup-job-no-staged-copy", func(t *testing.T) {
			r := arNew(t, false)
			if err := r.fx.cluster.ReseedFromBackupID(r.fx.replica, 200); err != nil {
				t.Fatalf("request for the local backup: %v", err)
			}
			if !r.fx.replica.HasReseedingState(r.task) {
				t.Fatal("the request did not arm the job")
			}
			if err := dcCancel(r, m, true, "reseedmariabackup"); err != nil {
				t.Fatal(err)
			}
			if r.fx.replica.HasAnyReseedingState() {
				t.Errorf("a published job with no staged copy is no longer released by the catch-all: %q", r.fx.replica.IsReseeding)
			}
		})
	}
}
