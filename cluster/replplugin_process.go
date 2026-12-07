// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// A replication plugin's process (the supervisor's, execReplPlugin): its stderr kept whole in a
// bounded file, so a goroutine dump survives (each CDC plugin writes one on SIGQUIT and keeps
// running, cdc.dumpGoroutinesOnQuit; a plugin killed by a signal leaves its last words there too),
// and never two processes of one plugin TOML (F2): a process left by a previous repman (killed
// before its children) is ended before a new one starts, and the new one dies with repman (its
// parent-death signal, Linux).

// replPluginStderrLogMax: the bytes of a plugin's stderr log before it rotates; one rotated file
// is kept (<log>.1): at most twice this per plugin TOML (F3, F4).
const replPluginStderrLogMax = 16 << 20

// replPluginStderrLogPath is the stderr log of a plugin TOML: logs/<toml name>.stderr.log beside it.
func replPluginStderrLogPath(tomlPath string) string {
	return filepath.Join(filepath.Dir(tomlPath), "logs", filepath.Base(tomlPath)+".stderr.log")
}

// boundedLog is an append-only file rotated at max bytes to <path>.1 (the previous one replaced).
type boundedLog struct {
	mu   sync.Mutex
	path string
	max  int64
	f    *os.File
	n    int64
}

func openBoundedLog(path string, max int64) (*boundedLog, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0750); err != nil {
		return nil, err
	}
	l := &boundedLog{path: path, max: max}
	if err := l.open(); err != nil {
		return nil, err
	}
	return l, nil
}

func (l *boundedLog) open() error {
	f, err := os.OpenFile(l.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0640)
	if err != nil {
		return err
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return err
	}
	l.f, l.n = f, st.Size()
	return nil
}

// Write appends p, the file rotated first when p would take it past max.
func (l *boundedLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.f == nil {
		return len(p), nil // a failed rotation: the plugin's stderr is never blocked by its log
	}
	if l.n > 0 && l.n+int64(len(p)) > l.max {
		l.f.Close()
		l.f = nil
		if err := os.Rename(l.path, l.path+".1"); err != nil {
			return len(p), nil
		}
		if err := l.open(); err != nil {
			return len(p), nil
		}
	}
	n, err := l.f.Write(p)
	l.n += int64(n)
	if err != nil {
		return len(p), nil
	}
	return len(p), nil
}

func (l *boundedLog) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.f == nil {
		return nil
	}
	err := l.f.Close()
	l.f = nil
	return err
}

// replPluginStaleProcs are the processes of procRoot (/proc) whose command line runs the plugin
// TOML tomlPath ("-config <path>"), except except (the running child of this repman, 0 none).
func replPluginStaleProcs(procRoot, tomlPath string, except int) []int {
	entries, err := os.ReadDir(procRoot)
	if err != nil {
		return nil
	}
	var out []int
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid == except || pid == os.Getpid() {
			continue
		}
		b, err := os.ReadFile(filepath.Join(procRoot, e.Name(), "cmdline"))
		if err != nil || len(b) == 0 {
			continue
		}
		args := strings.Split(strings.TrimRight(string(b), "\x00"), "\x00")
		for i := 0; i+1 < len(args); i++ {
			if args[i] == "-config" && args[i+1] == tomlPath {
				out = append(out, pid)
				break
			}
		}
	}
	return out
}

// replPluginStaleGrace: how long a stale plugin process is given to end on SIGTERM before SIGKILL.
var replPluginStaleGrace = 10 * time.Second

// reapReplPluginProcs ends every process left running the plugin TOML tomlPath (by a previous
// repman, killed before its children): SIGTERM, then SIGKILL past replPluginStaleGrace. It returns
// the pids ended. Two processes of one TOML would publish into and apply from one stream at once
// (seen: eleven Elasticsearch plugins of one index, a Manticore one beside its successor, 07/12).
func reapReplPluginProcs(procRoot, tomlPath string, signal func(pid int, sig syscall.Signal) error, alive func(pid int) bool) []int {
	pids := replPluginStaleProcs(procRoot, tomlPath, 0)
	for _, pid := range pids {
		signal(pid, syscall.SIGTERM)
	}
	deadline := time.Now().Add(replPluginStaleGrace)
	for _, pid := range pids {
		for alive(pid) && time.Now().Before(deadline) {
			time.Sleep(200 * time.Millisecond)
		}
		if alive(pid) {
			signal(pid, syscall.SIGKILL)
		}
	}
	return pids
}

func signalPid(pid int, sig syscall.Signal) error { return syscall.Kill(pid, sig) }

func pidAlive(pid int) bool {
	if syscall.Kill(pid, 0) != nil {
		return false
	}
	// a zombie (exited, not reaped by its parent) counts as gone
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return true
	}
	if i := strings.LastIndexByte(string(b), ')'); i > 0 && i+2 < len(b) {
		return b[i+2] != 'Z'
	}
	return true
}
