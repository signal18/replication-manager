// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/signal18/replication-manager/config"
)

// settledGoroutines waits until the goroutine count drops to at most want, and returns
// the last count read (the tail library's goroutines end a moment after their tomb dies).
func settledGoroutines(want int) int {
	n := runtime.NumGoroutine()
	for deadline := time.Now().Add(5 * time.Second); n > want && time.Now().Before(deadline); {
		time.Sleep(20 * time.Millisecond)
		runtime.GC()
		n = runtime.NumGoroutine()
	}
	return n
}

// stableGoroutines is the goroutine count once the ones just stopped have ended.
func stableGoroutines() int {
	time.Sleep(200 * time.Millisecond)
	runtime.GC()
	return runtime.NumGoroutine()
}

// newReleaseTestCluster is a cluster of n servers whose monitors run their log tailers and
// watchers, as newServerMonitor starts them.
func newReleaseTestCluster(t *testing.T, dir string, name string, n int) *Cluster {
	t.Helper()
	cl := &Cluster{Name: name, Conf: &config.Config{WorkingDir: dir}}
	for i := 0; i < n; i++ {
		s := &ServerMonitor{
			ClusterGroup: cl,
			Host:         fmt.Sprintf("db%d", i),
			Port:         "3306",
			Datadir:      filepath.Join(dir, name, fmt.Sprintf("db%d_3306", i)),
		}
		if err := os.MkdirAll(filepath.Join(s.Datadir, "log"), 0755); err != nil {
			t.Fatal(err)
		}
		s.InitLogTailers()
		if s.ErrorLogTailer == nil || s.SlowLogTailer == nil || s.AuditLogTailer == nil || s.SqlErrorLogTailer == nil {
			t.Fatalf("%s: tailers not started", s.Host)
		}
		cl.Servers = append(cl.Servers, s)
	}
	return cl
}

// TestClusterChurnReleasesMonitorGoroutines creates and deletes clusters N times: after
// each delete (the Stop phase "monitors") the goroutine count is back at its baseline.
// Before the fix each deleted server left 4 tailers, 4 watchers and their inotify
// goroutines running for the life of the process (dev3: log tails 40 -> 108).
func TestClusterChurnReleasesMonitorGoroutines(t *testing.T) {
	dir := t.TempDir()
	// warm up the shared inotify tracker (one goroutine for the process, never ended)
	warm := newReleaseTestCluster(t, dir, "warm", 1)
	warm.releaseMonitors()
	baseline := stableGoroutines()

	const rounds, servers = 5, 3
	for r := 0; r < rounds; r++ {
		cl := newReleaseTestCluster(t, dir, fmt.Sprintf("churn%d", r), servers)
		// a line written to a collected log reaches the ring buffer: the watchers run
		errLog := cl.Servers[0].DBLogFilePath(DBLogError)
		f, err := os.OpenFile(errLog, os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintln(f, "2026-12-03 10:00:00 0 [Note] churn line")
		f.Close()
		running := runtime.NumGoroutine()
		if running < baseline+servers*4 {
			t.Fatalf("round %d: expected at least %d goroutines with the monitors running, got %d", r, baseline+servers*4, running)
		}
		cl.releaseMonitors()
		for _, s := range cl.Servers {
			if s.ErrorLogTailer != nil || s.SlowLogTailer != nil || s.AuditLogTailer != nil || s.SqlErrorLogTailer != nil {
				t.Fatalf("round %d: %s still holds a tailer after release", r, s.Host)
			}
		}
		if n := settledGoroutines(baseline); n > baseline {
			t.Fatalf("round %d: %d goroutines after the delete, baseline %d (leak)", r, n, baseline)
		}
	}
}

// TestInitLogTailersTwiceDoesNotLeak covers ForgetInstance, which re-arms the tailers of a
// running monitor: the previous tailers and watchers are stopped, not left behind.
func TestInitLogTailersTwiceDoesNotLeak(t *testing.T) {
	dir := t.TempDir()
	cl := newReleaseTestCluster(t, dir, "forget", 1)
	s := cl.Servers[0]
	once := stableGoroutines()
	for i := 0; i < 3; i++ {
		s.InitLogTailers()
	}
	if n := settledGoroutines(once); n > once {
		t.Fatalf("re-arming the tailers 3 times grew the goroutines from %d to %d", once, n)
	}
	cl.releaseMonitors()
}

// TestStopLogTailerWithoutReader: a tailer whose watcher is gone is blocked sending a
// line on its unbuffered channel; the stop drains it and ends, within its bound.
func TestStopLogTailerWithoutReader(t *testing.T) {
	dir := t.TempDir()
	s := newTestServerForDBLogs(t, dir)
	if err := os.MkdirAll(s.legacyDBLogDir(), 0755); err != nil {
		t.Fatal(err)
	}
	before := runtime.NumGoroutine()
	tl, err := s.NewLogTailer("error")
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(tl.Filename, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 10; i++ {
		fmt.Fprintf(f, "line %d\n", i)
	}
	f.Close()
	time.Sleep(200 * time.Millisecond) // the tailer reads the first line and blocks on the send
	start := time.Now()
	stopLogTailer(tl)
	if d := time.Since(start); d >= logTailerStopTimeout {
		t.Fatalf("stop took %s: the tailer did not end", d)
	}
	select {
	case <-tl.Dead():
	default:
		t.Fatal("the tailer is still running after its stop")
	}
	if n := settledGoroutines(before + 1); n > before+1 { // +1: the shared inotify tracker
		t.Fatalf("%d goroutines after the stop, %d before", n, before)
	}
}

// TestReleaseIsFinal: a released monitor never starts tailers again (a late
// RestartLogTailers from a settings change must not resurrect them).
func TestReleaseIsFinal(t *testing.T) {
	dir := t.TempDir()
	cl := newReleaseTestCluster(t, dir, "final", 1)
	s := cl.Servers[0]
	s.Release()
	s.Release() // idempotent
	s.RestartLogTailers()
	if s.ErrorLogTailer != nil {
		t.Fatal("a released monitor restarted its tailers")
	}
}
