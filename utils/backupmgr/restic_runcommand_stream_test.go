package backupmgr

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/sirupsen/logrus"
)

// #2542: the snapshot list is decoded while restic prints it (runResticWith's stdout consumer).
// These tests run the real runner with a script for restic: the consumer never blocks restic,
// the run keeps every #2537 guarantee, and nothing is published unless both the command and the
// decoding succeeded.

func withWaitDelay(t *testing.T, d time.Duration) {
	saved := resticWaitDelay
	resticWaitDelay = d
	t.Cleanup(func() { resticWaitDelay = saved })
}

// settledGoroutines waits until the goroutine count is back to at most n (the consumer goroutine
// and exec's copy goroutines ended).
func settledGoroutines(t *testing.T, n int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for runtime.NumGoroutine() > n {
		if time.Now().After(deadline) {
			buf := make([]byte, 1<<16)
			t.Fatalf("goroutines %d > %d after the run:\n%s", runtime.NumGoroutine(), n, buf[:runtime.Stack(buf, true)])
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func knownList(repo *ResticManager) {
	repo.UpdateSnapshotList([]BackupSnapshot{{Id: "known-1"}, {Id: "known-2"}})
}

func listIs(repo *ResticManager, ids ...string) bool {
	repo.Mutex.Lock()
	defer repo.Mutex.Unlock()
	if len(repo.Backups) != len(ids) {
		return false
	}
	for i, id := range ids {
		if repo.Backups[i].Id != id {
			return false
		}
	}
	return true
}

// An output that is invalid from its first bytes, followed by 64 MiB more: the consumer stops
// at once, the runner drains the rest, restic is never blocked, the previous list stays.
func TestSnapshotsStreamEarlyParseErrorThenMoreOutput(t *testing.T) {
	repo := fakeRestic(t, `printf '[{"id": }]'
head -c 67108864 /dev/zero | tr '\0' 'x'
echo done >&2`)
	knownList(repo)
	base := runtime.NumGoroutine()
	var err error
	runWithin(t, time.Minute, "fetchRepoSnapshots", func() { err = repo.fetchRepoSnapshots() })
	if err == nil || !strings.Contains(err.Error(), "failed to unmarshal backups") {
		t.Fatalf("want a decode error, got %v", err)
	}
	if !listIs(repo, "known-1", "known-2") {
		t.Fatal("the previous list was replaced")
	}
	settledGoroutines(t, base)
}

// Valid list then a non-zero exit: the command error wins, nothing is published.
func TestSnapshotsStreamValidOutputThenExitError(t *testing.T) {
	repo := fakeRestic(t, `echo '[{"id":"new"}]'; exit 3`)
	knownList(repo)
	list, _, runErr, decodeErr := repo.runSnapshotsJSON(context.Background(), []string{"snapshots", "--json"})
	var ee *exec.ExitError
	if list != nil || decodeErr != nil || !errors.As(runErr, &ee) || ee.ExitCode() != 3 {
		t.Fatalf("list %v runErr %v decodeErr %v", list, runErr, decodeErr)
	}
	if err := repo.fetchRepoSnapshots(); err == nil || !strings.Contains(err.Error(), "failed to fetch repo: command execution failed: exit status 3") {
		t.Fatalf("fetch: %v", err)
	}
	if !listIs(repo, "known-1", "known-2") {
		t.Fatal("published on a failed command")
	}
}

// Truncated list at EOF (exit 0): a decode error, nothing published.
func TestSnapshotsStreamTruncatedAtEOF(t *testing.T) {
	repo := fakeRestic(t, `printf '[{"id":"a"},{"id":"b"'`)
	knownList(repo)
	err := repo.fetchRepoSnapshots()
	if err == nil || !strings.Contains(err.Error(), "failed to unmarshal backups: unexpected end of JSON input") {
		t.Fatalf("got %v", err)
	}
	if !listIs(repo, "known-1", "known-2") {
		t.Fatal("published a cut list")
	}
}

// The command never starts: its error, nothing published, no goroutine left.
func TestSnapshotsStreamStartFailure(t *testing.T) {
	repo := fakeRestic(t, `exit 0`)
	repo.BinaryPath = filepath.Join(t.TempDir(), "no-such-restic")
	knownList(repo)
	base := runtime.NumGoroutine()
	err := repo.fetchRepoSnapshots()
	if err == nil || !strings.Contains(err.Error(), "error starting command") {
		t.Fatalf("got %v", err)
	}
	if !listIs(repo, "known-1", "known-2") {
		t.Fatal("published on a start failure")
	}
	settledGoroutines(t, base)
}

// Caller cancellation while the list is being decoded: the run stops (SIGINT), the command error
// (context.Canceled) is returned, not the cut-list decode error.
func TestSnapshotsStreamCancelDuringParsing(t *testing.T) {
	withWaitDelay(t, 5*time.Second)
	repo := fakeRestic(t, `printf '[{"id":"a"},'
exec sleep 30`)
	repo.SetOperationTimeout(time.Hour)
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(300*time.Millisecond, cancel)
	base := runtime.NumGoroutine()
	start := time.Now()
	var list []BackupSnapshot
	var runErr, decodeErr error
	runWithin(t, 20*time.Second, "runSnapshotsJSON", func() {
		list, _, runErr, decodeErr = repo.runSnapshotsJSON(ctx, []string{"snapshots", "--json"})
	})
	if list != nil || decodeErr != nil || !errors.Is(runErr, context.Canceled) || !strings.Contains(runErr.Error(), "command canceled") {
		t.Fatalf("list %v runErr %v decodeErr %v", list, runErr, decodeErr)
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("returned after %v: SIGINT did not stop it", d)
	}
	settledGoroutines(t, base)
}

// Operation timeout while the list is being decoded.
func TestSnapshotsStreamTimeoutDuringParsing(t *testing.T) {
	repo := fakeRestic(t, `printf '[{"id":"a"},'
exec sleep 30`)
	repo.SetOperationTimeout(time.Second)
	knownList(repo)
	_, _, runErr, _ := repo.runSnapshotsJSON(context.Background(), []string{"snapshots", "--json"})
	if !errors.Is(runErr, context.DeadlineExceeded) || !strings.Contains(runErr.Error(), "command timeout") {
		t.Fatalf("runErr %v", runErr)
	}
	if err := repo.fetchRepoSnapshots(); err == nil || !strings.Contains(err.Error(), "timeout") || !listIs(repo, "known-1", "known-2") {
		t.Fatalf("fetch %v", err)
	}
}

// SIGINT ignored and a grandchild holding the pipes while the consumer waits for more of the
// list: killed after WaitDelay, the group killed, the consumer goroutine ends.
func TestSnapshotsStreamSigintIgnoredWithGrandchild(t *testing.T) {
	withWaitDelay(t, time.Second)
	pidFile := filepath.Join(t.TempDir(), "gpid")
	repo := fakeRestic(t, `trap '' INT
printf '[{"id":"a"},'
sleep 30 &
echo $! > `+pidFile+`
sleep 30`)
	repo.SetOperationTimeout(time.Second)
	base := runtime.NumGoroutine()
	start := time.Now()
	var runErr error
	runWithin(t, 20*time.Second, "runSnapshotsJSON", func() {
		_, _, runErr, _ = repo.runSnapshotsJSON(context.Background(), []string{"snapshots", "--json"})
	})
	if !errors.Is(runErr, context.DeadlineExceeded) {
		t.Fatalf("runErr %v", runErr)
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Fatalf("returned after %v", d)
	}
	settledGoroutines(t, base)
	b, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	pid := strings.TrimSpace(string(b))
	deadline := time.Now().Add(5 * time.Second)
	for {
		st, err := os.ReadFile("/proc/" + pid + "/stat")
		if err != nil || strings.Contains(string(st), ") Z ") {
			break // gone, or dead awaiting reaping
		}
		if time.Now().After(deadline) {
			t.Fatalf("grandchild %s still running", pid)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// The worker: a FetchTask whose streamed listing never ends fails at the timeout, the next one
// publishes the list.
func TestSnapshotsStreamWorkerRecovery(t *testing.T) {
	withWaitDelay(t, time.Second)
	repoDir, dir := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(repoDir, "config"), nil, 0o600); err != nil { // satisfies the local os.Stat only
		t.Fatal(err)
	}
	hang := filepath.Join(dir, "hang")
	os.WriteFile(hang, nil, 0o600)
	repo := fakeRestic(t, `case "$*" in
"list locks --no-lock -q") exit 0 ;;
"snapshots --json") if [ -e '`+hang+`' ]; then printf '[{"id":"x"},'; exec sleep 30; fi; echo '[{"id":"s1"},{"id":"s2"}]' ;;
"stats --mode raw-data --json") echo '{"total_size":1,"total_file_count":1}' ;;
*) echo "unexpected $*" >&2; exit 97 ;;
esac`)
	repo.SetEnv([]string{"RESTIC_REPOSITORY=" + repoDir, "RESTIC_PASSWORD=unused"})
	repo.SetOperationTimeout(time.Second)
	repo.AddFetchTask()
	repo.ResumeWorker()
	wait := func(what string, cond func() bool) {
		deadline := time.Now().Add(30 * time.Second)
		for !cond() {
			if time.Now().After(deadline) {
				t.Fatalf("timeout waiting for %s", what)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	wait("the first task's error", repo.HasAnyError)
	if e := repo.FetchAndClearErrors()[FetchTask]; e == nil || !strings.Contains(e.Error(), "timeout") {
		t.Fatalf("first task error %v", e)
	}
	os.Remove(hang)
	repo.AddFetchTask()
	wait("the second task's list", func() bool { return listIs(repo, "s1", "s2") })
}

// The runner's error keeps errors.Is/As behaviour and carries the complete-stream stderr facts;
// RunCommand returns the bounded end of stderr.
func TestRunCommandBoundedStderrAndCommandError(t *testing.T) {
	dir := t.TempDir()
	se := filepath.Join(dir, "stderr")
	content := "Fatal: wrong password or no key found\n" + strings.Repeat("Load(<data/0>) returned error, retrying after 1s\n", 30000)
	os.WriteFile(se, []byte(content), 0o644)
	repo := fakeRestic(t, `cat '`+se+`' >&2; exit 12`)
	_, stderr, err := repo.RunCommand([]string{"cat", "config"}, logrus.DebugLevel, true)
	var ee *exec.ExitError
	var rce *ResticCommandError
	if !errors.As(err, &ee) || ee.ExitCode() != 12 || !errors.As(err, &rce) || err.Error() != "command execution failed: exit status 12" {
		t.Fatalf("err %v", err)
	}
	if len(stderr) > resticStderrDefaultMax+100 || !strings.HasPrefix(string(stderr), "[restic stderr: last 65536 of ") {
		t.Fatalf("stderr %d bytes", len(stderr))
	}
	f := ResticStderrFacts(err, stderr)
	if !f.WrongPassword || !f.FatalLine || f.Bytes != int64(len(content)) || strings.Contains(string(stderr), "wrong password") {
		t.Fatalf("facts %+v", f)
	}
	// cancellation and deadline still found through the error
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, _, err = repo.RunCommandWithContext(ctx, []string{"cat", "config"}, logrus.DebugLevel, false)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled: %v", err)
	}
}

// 8 MiB of stdout and 8 MiB of stderr written concurrently: stdout comes back whole, stderr as
// its exact last resticStderrDefaultMax bytes after the truncation line, the run completes and
// the next run on the same manager succeeds (#2537 drain guarantee with the #2542 bound).
func TestRunCommandConcurrentStdoutStderrBounded(t *testing.T) {
	dir := t.TempDir()
	lines := func(prefix string, size int) []byte {
		var b strings.Builder
		for i := 0; b.Len() < size; i++ {
			b.WriteString(prefix + " line " + fmt.Sprintf("%09d", i) + "\n")
		}
		return []byte(b.String()[:size])
	}
	out, errb := lines("out", 8<<20), lines("err", 8<<20)
	outF, errF := filepath.Join(dir, "stdout"), filepath.Join(dir, "stderr")
	if err := os.WriteFile(outF, out, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(errF, errb, 0o644); err != nil {
		t.Fatal(err)
	}
	repo := fakeRestic(t, `case "$*" in
"check") cat '`+errF+`' >&2 & cat '`+outF+`'; wait ;;
"cat config") echo '{}' ;;
*) exit 97 ;;
esac`)
	var stdout, stderr []byte
	var err error
	runWithin(t, time.Minute, "RunCommand", func() {
		stdout, stderr, err = repo.RunCommand([]string{"check"}, logrus.DebugLevel, true)
	})
	if err != nil {
		t.Fatalf("RunCommand: %v", err)
	}
	if !bytes.Equal(stdout, out) {
		t.Fatalf("stdout %d bytes, not the %d bytes written", len(stdout), len(out))
	}
	want := append([]byte("[restic stderr: last 65536 of 8388608 bytes]\n"), errb[len(errb)-resticStderrDefaultMax:]...)
	if !bytes.Equal(stderr, want) {
		t.Fatalf("stderr %d bytes, not the marker + last %d bytes", len(stderr), resticStderrDefaultMax)
	}
	if next, _, err := repo.RunCommand([]string{"cat", "config"}, logrus.DebugLevel, true); err != nil || strings.TrimSpace(string(next)) != "{}" {
		t.Fatalf("next run: %q %v", next, err)
	}
}

// The archive push keeps its progress callback and last-line result.
func TestRunBackupCommandKeepsLastLine(t *testing.T) {
	repo := fakeRestic(t, `echo '{"message_type":"status","percent_done":0.5}'
echo '{"message_type":"summary","snapshot_id":"abc"}'`)
	last, _, err := repo.runBackupCommand([]string{"backup", "--json", "/x"})
	if err != nil || !strings.Contains(string(last), `"snapshot_id":"abc"`) {
		t.Fatalf("last %q err %v", last, err)
	}
}
