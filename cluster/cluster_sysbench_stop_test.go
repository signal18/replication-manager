// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"errors"
	"os/exec"
	"testing"
	"time"
)

// TestSysbenchRunStop: the stop kills the running command, refuses the next one, is not
// reported when nothing runs, and a new benchmark clears it.
func TestSysbenchRunStop(t *testing.T) {
	var r sysbenchRun
	if r.stop() {
		t.Fatal("stop with nothing running must answer false")
	}
	r.begin()
	done := make(chan error, 1)
	go func() { done <- r.exec(exec.Command("sleep", "30")) }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		r.mu.Lock()
		started := r.cmd != nil
		r.mu.Unlock()
		if started {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("command did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !r.stop() {
		t.Fatal("stop of a running benchmark must answer true")
	}
	select {
	case err := <-done:
		if !errors.Is(err, errSysbenchStopped) {
			t.Fatalf("killed command: got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the stop did not kill the command")
	}
	if err := r.exec(exec.Command("true")); !errors.Is(err, errSysbenchStopped) {
		t.Fatalf("next step after a stop must be refused, got %v", err)
	}
	r.end()
	r.begin()
	if err := r.exec(exec.Command("true")); err != nil {
		t.Fatalf("a new benchmark must clear the stop, got %v", err)
	}
	r.end()
}
