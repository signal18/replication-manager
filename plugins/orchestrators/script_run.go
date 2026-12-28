// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package orchestrators

import (
	"bytes"
	"context"
	"errors"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/misc"
)

// ScriptStdoutMax bounds what is kept of a script's standard output and error (F4): an answer is a
// JSON object or a few lines.
const ScriptStdoutMax = 1 << 20

// ScriptRun is what RunBoundedScript observed of one run.
type ScriptRun struct {
	Stdout   []byte
	Err      error  // nil: exit 0
	Exit     string // "exit N", "not started", "killed after <timeout>"
	ExitCode int    // -1 when the program did not exit by itself
	TimedOut bool
	LastErr  string // the last non-empty line of stderr, its secrets masked
}

// RunBoundedScript runs one program of the client's on the replication-manager host, the one way
// the orchestrator script contract and the pre and post scripts of the actions run theirs: in its
// own process group, killed with its children at timeout (F2: a hung script never holds the
// action), its stdout and stderr kept up to ScriptStdoutMax (F4), each line of them, every secret
// of env masked (F10), handed to onStderr and onStdout. stdin may be nil.
func RunBoundedScript(timeout time.Duration, exe string, args []string, env []string, stdin []byte, onStderr, onStdout func(string)) ScriptRun {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, args...)
	OwnProcessGroup(cmd) // the executable and its children (an ansible run) end at the deadline
	cmd.WaitDelay = 10 * time.Second
	cmd.Env = env
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	stdout, stderr := &scriptOutput{max: ScriptStdoutMax}, &scriptOutput{max: ScriptStdoutMax}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	res := ScriptRun{Err: cmd.Run(), ExitCode: -1}
	// the executable's output may echo a secret of its environment: masked in every line kept
	redact := ScriptRedactor(env)
	misc.ReadLines(bytes.NewReader(stderr.Bytes()), 0, func(line string, _ bool) {
		if line = strings.TrimSpace(redact(line)); line != "" {
			res.LastErr = line
			if onStderr != nil {
				onStderr(line)
			}
		}
	})
	misc.ReadLines(bytes.NewReader(stdout.Bytes()), 0, func(line string, _ bool) {
		if line = strings.TrimSpace(redact(line)); line != "" && onStdout != nil {
			onStdout(line)
		}
	})
	res.Stdout = stdout.Bytes()
	if res.Err == nil {
		res.Exit, res.ExitCode = "exit 0", 0
		return res
	}
	res.Exit = "not started"
	if cmd.ProcessState != nil {
		res.Exit = "exit " + strconv.Itoa(cmd.ProcessState.ExitCode())
	}
	if ctx.Err() == context.DeadlineExceeded {
		res.TimedOut = true
		res.Exit = "killed after " + timeout.String()
		return res
	}
	var exitErr *exec.ExitError
	if errors.As(res.Err, &exitErr) {
		res.ExitCode = exitErr.ExitCode()
	}
	return res
}

// scriptOutput keeps the first max bytes of an output and drops the rest (F4), never blocking
// the executable on a full pipe.
type scriptOutput struct {
	bytes.Buffer
	max int
}

func (w *scriptOutput) Write(p []byte) (int, error) {
	if room := w.max - w.Len(); room > 0 {
		if len(p) > room {
			w.Buffer.Write(p[:room])
		} else {
			w.Buffer.Write(p)
		}
	}
	return len(p), nil
}

// ScriptRedactor masks, in a line of a script's output, every secret its environment carries
// (F10): the database and proxy passwords, the API password, and every setting of a block tagged
// secret:"true" (config.IsOrchestratorBlockSecret, whatever its name ends with), the one list the
// encryption and the API masking read too. A value under 4 characters is not masked (it would
// mask every occurrence of a short word); the pairs of prov-orchestrator-script-env are never a
// secret (design 4.1).
func ScriptRedactor(env []string) func(string) string {
	var secrets []string
	for _, kv := range env {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || len(v) < 4 || !strings.HasPrefix(k, "REPLICATION_MANAGER_") {
			continue
		}
		setting := strings.ToLower(strings.ReplaceAll(strings.TrimPrefix(k, "REPLICATION_MANAGER_"), "_", "-"))
		if strings.HasSuffix(k, "_PASSWORD") || strings.HasSuffix(k, "_TOKEN") || strings.HasSuffix(k, "_CREDENTIAL") ||
			strings.HasSuffix(k, "_SECRET") || config.IsOrchestratorBlockSecret(setting) {
			secrets = append(secrets, v)
		}
	}
	return func(line string) string {
		for _, s := range secrets {
			line = strings.ReplaceAll(line, s, "*****")
		}
		return line
	}
}

// QuoteArgs quotes the empty arguments of a logged command line, so it reproduces the call.
func QuoteArgs(args []string) []string {
	out := make([]string, len(args))
	for i, a := range args {
		if a == "" || strings.ContainsAny(a, " \t'\"") {
			out[i] = strconv.Quote(a)
		} else {
			out[i] = a
		}
	}
	return out
}
