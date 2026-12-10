// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

// A plugin's stderr log rotates at its bound, one previous file kept: never more than twice it.
func TestBoundedLog(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "logs", "index-x.toml.stderr.log")
	l, err := openBoundedLog(p, 100)
	if err != nil {
		t.Fatal(err)
	}
	l.Write([]byte(strings.Repeat("a", 60)))
	l.Write([]byte(strings.Repeat("b", 60))) // past 100: rotated
	l.Write([]byte(strings.Repeat("c", 60))) // past 100 again: the a's gone
	l.Close()
	cur, _ := os.ReadFile(p)
	old, _ := os.ReadFile(p + ".1")
	if string(cur) != strings.Repeat("c", 60) || string(old) != strings.Repeat("b", 60) {
		t.Fatalf("current %q, previous %q", cur, old)
	}
	if got := replPluginStderrLogPath("/var/lib/rm/c/replication-plugins/index-x.toml"); got != "/var/lib/rm/c/replication-plugins/logs/index-x.toml.stderr.log" {
		t.Fatal(got)
	}
}

// A process left running a plugin's TOML is found by its command line and ended: SIGTERM, then
// SIGKILL when it outlives its grace; another TOML's process is left alone.
func TestReapReplPluginProcs(t *testing.T) {
	root := t.TempDir()
	toml := "/var/lib/rm/dm/replication-plugins/index-sales_es_b4.toml"
	proc := func(pid string, args ...string) {
		os.MkdirAll(filepath.Join(root, pid), 0755)
		os.WriteFile(filepath.Join(root, pid, "cmdline"), []byte(strings.Join(args, "\x00")+"\x00"), 0644)
	}
	proc("101", "/plugins/replplugin-elasticsearch", "-config", toml)
	proc("102", "/plugins/replplugin-elasticsearch", "-config", toml)
	proc("103", "/plugins/replplugin-manticore", "-config", "/var/lib/rm/dm/replication-plugins/index-other.toml")
	proc("self")
	if got := replPluginStaleProcs(root, toml, 102); !slices.Equal(got, []int{101}) {
		t.Fatalf("except the running child: %v", got)
	}
	defer func(g time.Duration) { replPluginStaleGrace = g }(replPluginStaleGrace)
	replPluginStaleGrace = 300 * time.Millisecond
	sent := map[int][]syscall.Signal{}
	alive := map[int]bool{101: true, 102: false}
	pids := reapReplPluginProcs(root, toml, func(pid int, sig syscall.Signal) error {
		sent[pid] = append(sent[pid], sig)
		return nil
	}, func(pid int) bool { return alive[pid] })
	slices.Sort(pids)
	if !slices.Equal(pids, []int{101, 102}) || len(sent[103]) != 0 {
		t.Fatalf("%v %v", pids, sent)
	}
	// 102 ended on SIGTERM; 101 outlived its grace: SIGKILL
	if !slices.Equal(sent[102], []syscall.Signal{syscall.SIGTERM}) || !slices.Equal(sent[101], []syscall.Signal{syscall.SIGTERM, syscall.SIGKILL}) {
		t.Fatalf("%v", sent)
	}
}
