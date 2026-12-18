// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

//go:build linux || darwin

package assistantplugin

import (
	"errors"
	"fmt"
	"os/exec"
	"syscall"
)

// setProcessGroup starts the plugin in its own process group: a kill reaches every thread and any
// child of it, never replication-manager.
func setProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// killGroup kills the plugin's process group.
func killGroup(cmd *exec.Cmd) {
	if cmd.Process == nil {
		return
	}
	if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); err != nil {
		_ = cmd.Process.Kill()
	}
}

// lowerPriority sets nice 19 and makes the process the OOM killer's first victim.
func lowerPriority(pid int) error {
	var errs []error
	if err := syscall.Setpriority(syscall.PRIO_PROCESS, pid, 19); err != nil {
		errs = append(errs, fmt.Errorf("nice 19: %w", err))
	}
	if err := oomFirst(pid); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// exitDescription names how a process ended: its exit code or the signal that killed it (SIGKILL
// without a kill of ours: the kernel's OOM killer, most likely).
func exitDescription(err error) string {
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			if ws.Signal() == syscall.SIGKILL {
				return "killed (SIGKILL: the kernel's out-of-memory killer, the assistant being its first victim)"
			}
			return "killed by " + ws.Signal().String()
		}
		return fmt.Sprintf("exited with code %d", ee.ExitCode())
	}
	return err.Error()
}
