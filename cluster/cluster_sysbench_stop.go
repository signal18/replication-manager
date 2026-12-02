// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Authors: Guillaume Lefranc <guillaume@signal18.io>
//          Stephane Varoqui  <svaroqui@gmail.com>
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"errors"
	"os/exec"
	"sync"
)

// errSysbenchStopped: the benchmark was stopped by the stop action. It is not a failure
// (no WARN0270) and ends the benchmark at the step it reached: a stopped prepare or run leaves
// its tables, which the Cleanup action drops.
var errSysbenchStopped = errors.New("stopped by an operator")

// sysbenchRun tracks the benchmark launched by the API and its current sysbench process, so
// the stop action can end it. A benchmark is several sysbench commands (cleanup, prepare, one
// run per thread count): stopping kills the running one and refuses every later one.
type sysbenchRun struct {
	mu      sync.Mutex
	active  int // benchmarks in progress
	stopped bool
	cmd     *exec.Cmd
}

// begin marks a benchmark as started, clearing a stop left by the previous one.
func (r *sysbenchRun) begin() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.active == 0 {
		r.stopped = false
	}
	r.active++
}

// end marks a benchmark as over.
func (r *sysbenchRun) end() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.active > 0 {
		r.active--
	}
}

// exec runs cmd to its end, unless the benchmark is stopped: then it is not started, or it is
// killed, and the error is errSysbenchStopped.
func (r *sysbenchRun) exec(cmd *exec.Cmd) error {
	r.mu.Lock()
	if r.stopped {
		r.mu.Unlock()
		return errSysbenchStopped
	}
	if err := cmd.Start(); err != nil {
		r.mu.Unlock()
		return err
	}
	r.cmd = cmd
	r.mu.Unlock()
	err := cmd.Wait()
	r.mu.Lock()
	r.cmd = nil
	stopped := r.stopped
	r.mu.Unlock()
	if stopped {
		return errSysbenchStopped
	}
	return err
}

// stop ends the benchmark in progress: false when none runs.
func (r *sysbenchRun) stop() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.active == 0 && r.cmd == nil {
		return false
	}
	r.stopped = true
	if r.cmd != nil && r.cmd.Process != nil {
		r.cmd.Process.Kill()
	}
	return true
}

// StopSysbench stops the running benchmark (API, GUI): its sysbench process is killed and no
// further step starts. It returns false when no benchmark runs.
func (cluster *Cluster) StopSysbench() bool {
	return cluster.sysbenchRun.stop()
}
