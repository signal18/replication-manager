package backupmgr

import (
	"strings"
	"testing"
	"time"

	"github.com/sirupsen/logrus"
)

// TestRunCommandKilledAtTimeout: a restic that never ends is stopped at the operation timeout
// (backup-restic-timeout) and RunCommand returns a timeout error: the task fails (its state is
// raised) and the queue moves on (#2537). The child here ignores SIGINT and leaves a grandchild
// holding its output pipes (like the ssh of an sftp repository): it is killed after
// resticWaitDelay and the pipes are closed all the same.
func TestRunCommandKilledAtTimeout(t *testing.T) {
	saved := resticWaitDelay
	resticWaitDelay = time.Second
	t.Cleanup(func() { resticWaitDelay = saved })

	repo := fakeRestic(t, `trap '' INT
sleep 30 &
sleep 30`)
	repo.SetOperationTimeout(time.Second)
	var err error
	start := time.Now()
	runWithin(t, 20*time.Second, "RunCommand", func() {
		_, _, err = repo.RunCommand([]string{"snapshots", "--json"}, logrus.DebugLevel, true)
	})
	if err == nil || !strings.Contains(err.Error(), "timeout") {
		t.Fatalf("want a timeout error, got %v", err)
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Fatalf("returned after %v, want about timeout + wait delay", d)
	}
}

// TestRunCommandInterruptedAtTimeout: a restic that stops on SIGINT (it removes its lock then)
// ends at the deadline, without waiting for the kill.
func TestRunCommandInterruptedAtTimeout(t *testing.T) {
	repo := fakeRestic(t, `exec sleep 30`)
	repo.SetOperationTimeout(time.Second)
	var err error
	start := time.Now()
	runWithin(t, 20*time.Second, "RunCommand", func() {
		_, _, err = repo.RunCommand([]string{"check"}, logrus.DebugLevel, false)
	})
	if err == nil || !strings.Contains(err.Error(), "timeout") {
		t.Fatalf("want a timeout error, got %v", err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("returned after %v: SIGINT did not stop it", d)
	}
}

// TestRunBackupCommandUnderTimeout: the archive push runs under the same timeout.
func TestRunBackupCommandUnderTimeout(t *testing.T) {
	repo := fakeRestic(t, `echo '{"message_type":"status","percent_done":0.5}'
exec sleep 30`)
	repo.SetOperationTimeout(time.Second)
	var err error
	runWithin(t, 20*time.Second, "runBackupCommand", func() {
		_, _, err = repo.runBackupCommand([]string{"backup", "--json", "/nonexistent"})
	})
	if err == nil || !strings.Contains(err.Error(), "timeout") {
		t.Fatalf("want a timeout error, got %v", err)
	}
}
