// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package opensvc

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/signal18/replication-manager/opensvc"
)

// The agent's answers the lifecycle actions read, and the retries built on them. Every action of
// the backend goes through these: the cluster package keeps no copy.

var (
	ErrAbortNotSupported = errors.New("abort not supported for this OpenSVC API version")
	ErrClearNotSupported = errors.New("clear not supported for this OpenSVC API version")
)

// DefaultV3ProvisionDelay is the pause between the creation of a v3 object and its provision
// (prov-opensvc-v3-provision-delay unset or negative).
const DefaultV3ProvisionDelay = 10

// OrchestrationSettleTimeout is how long an action waits for an orchestration in progress (an
// abort just sent) to settle.
const OrchestrationSettleTimeout = 45 * time.Second

// StartStoppingTimeout and StartStoppingPause bound the retries of a start refused while the
// instance is still in its stop (StartWhenStopped).
var (
	StartStoppingTimeout = 3 * time.Minute
	StartStoppingPause   = 5 * time.Second
)

// IsStatus checks if an error from the OpenSVC v3 API has a specific HTTP status code.
func IsStatus(err error, statusCode int) bool {
	if err == nil {
		return false
	}
	var statusErr *opensvc.StatusError
	if errors.As(err, &statusErr) {
		return statusErr.StatusCode == statusCode
	}
	return false
}

// IsAlreadyExists: the object exists already (the client's sentinel, or a 409).
func IsAlreadyExists(err error) bool {
	if err == nil {
		return false
	}

	if errors.Is(err, opensvc.ErrObjectAlreadyExists) {
		return true
	}

	var se *opensvc.StatusError
	return errors.As(err, &se) && se != nil && se.StatusCode == 409
}

// NormalizeV3ProvisionDelay is the configured delay, DefaultV3ProvisionDelay when negative.
func NormalizeV3ProvisionDelay(delay int) int {
	if delay < 0 {
		return DefaultV3ProvisionDelay
	}

	return delay
}

// StartOrRecoverWarn sends a start and, on a refusal of an object in warn state, recovers with
// recoverWarn (abort then restart); while the orchestrator answers 409, an orchestration in
// progress or a stop still running, it sends the start again every pause until the deadline.
func StartOrRecoverWarn(start func() error, recoverWarn func(refusal error) error, deadline, pause time.Duration) error {
	until := time.Now().Add(deadline)
	for {
		err := start()
		if err == nil || AlreadyStarted(err) {
			return nil
		}
		if IsWarnObjectRefusal(err) {
			if rerr := recoverWarn(err); rerr != nil {
				return fmt.Errorf("start refused (%w), restart after abort failed: %w", err, rerr)
			}
			return nil
		}
		if !(strings.Contains(err.Error(), "409") || strings.Contains(err.Error(), "in progress") || IsStopStillRunning(err)) || time.Now().After(until) {
			return err
		}
		time.Sleep(pause)
	}
}

// IsStopStillRunning: the orchestrator's answer to a start sent while the instance stops
// (408 "<svc> is stopping on <node>: the instance monitor reads the request when the action
// ends, and may refuse it").
func IsStopStillRunning(err error) bool {
	return err != nil && strings.Contains(err.Error(), " is stopping on ")
}

// AlreadyStarted: the orchestrator's 409 on a start of a started service.
func AlreadyStarted(err error) bool {
	return err != nil && strings.Contains(err.Error(), "409") && strings.Contains(err.Error(), "already started")
}

// StartWhenStopped sends a start and, while the orchestrator refuses it because the instance is
// still in its stop (408 "<svc> is stopping on <node>: the instance monitor reads the request
// when the action ends, and may refuse it then"), sends it again every pause until it is
// accepted or the deadline passes. The restart's stop step waits on the orchestrator's stopped
// state first; this covers a start sent by hand, or one that races a stop asked elsewhere. Any
// other answer is returned as is.
func StartWhenStopped(start func() error, deadline, pause time.Duration) error {
	until := time.Now().Add(deadline)
	for {
		err := start()
		if err == nil || !IsStopStillRunning(err) || time.Now().After(until) {
			return err
		}
		time.Sleep(pause)
	}
}

// AllNodes: no node, ALL or * means every instance.
func AllNodes(node string) bool {
	return node == "" || strings.ToUpper(node) == "ALL" || node == "*"
}

// InstancesStopped judges the daemon's instances of a service (the one on node, every one when
// node is "", ALL or *): stopped when none is available (avail up, warn or stdby up) and none is
// in an action (a monitor state ending in "ing": stopping, shutting, starting...). An instance
// whose stop failed is not stopped: the wait reports it at its deadline. No instance (none on
// that node) is stopped. detail lists what was read.
func InstancesStopped(states []opensvc.InstanceStateV3, node string) (bool, string, error) {
	all := AllNodes(node)
	stopped := true
	parts := []string{}
	for _, st := range states {
		if !all && !strings.EqualFold(st.Node, node) {
			continue
		}
		avail, mon := st.Avail, st.MonitorState
		parts = append(parts, fmt.Sprintf("%s avail %q monitor %q", st.Node, avail, mon))
		switch {
		case strings.HasSuffix(mon, "ing"), strings.HasSuffix(mon, "failed"):
			stopped = false
		case avail == "up", avail == "warn", avail == "stdby up":
			stopped = false
		}
	}
	if len(parts) == 0 {
		return true, "no instance", nil
	}
	return stopped, strings.Join(parts, ", "), nil
}

// RetryWhenIdle: run the action; on "already in progress" abort once, then retry every 2 s
// until the action is accepted or the deadline passes. Any other error is returned as is.
func RetryWhenIdle(abort func() error, action func() error, settle time.Duration) error {
	err := action()
	if err == nil || !IsOrchestrationInProgress(err) {
		return err
	}
	_ = abort()
	deadline := time.Now().Add(settle)
	for {
		time.Sleep(2 * time.Second)
		err = action()
		if err == nil || !IsOrchestrationInProgress(err) || time.Now().After(deadline) {
			return err
		}
	}
}

// IsOrchestrationInProgress: the orchestrator's 409 while a previous orchestration runs.
func IsOrchestrationInProgress(err error) bool {
	return err != nil && strings.Contains(strings.ToLower(err.Error()), "already in progress")
}

// IsWarnObjectRefusal: the orchestrator's 409 on a start of an object in warn state.
func IsWarnObjectRefusal(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(strings.ToLower(err.Error()), "warn state")
}

// ConfigValue reads key under [section] of an om3 config file (INI, "key = value"). The keys
// above the first section header are DEFAULT's: om3 writes its DEFAULT section without a header
// once it rewrote the file (a pg keyword set, a config update), so "DEFAULT" matches both that
// leading block and an explicit [DEFAULT].
func ConfigValue(raw, section, key string) string {
	in := section == "DEFAULT"
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "[") {
			in = line == "["+section+"]"
			continue
		}
		if !in || strings.HasPrefix(line, "#") {
			continue
		}
		kv := strings.SplitN(line, "=", 2)
		if len(kv) == 2 && strings.TrimSpace(kv[0]) == key {
			return strings.TrimSpace(kv[1])
		}
	}
	return ""
}

// templateLogBase64 matches a base64 payload embedded in a service template (the xtrabackup
// bundle script is one): 256 characters of the base64 alphabet in a row are never a word, a host
// or a path of the template. The cutoff deliberately leaves short payloads visible for
// diagnostics. It intentionally matches only single-line standard base64: MIME-wrapped and
// base64url payloads must be handled explicitly if added to templates.
var templateLogBase64 = regexp.MustCompile(`[A-Za-z0-9+/]{256,}={0,2}`)

// TemplateForLog is the service template as it is logged: each embedded base64 payload is
// replaced by its size, the template sent to the orchestrator is left as it is.
func TemplateForLog(template string) string {
	return templateLogBase64.ReplaceAllStringFunc(template, func(b64 string) string {
		return fmt.Sprintf("<base64, %d bytes>", len(b64)*3/4-strings.Count(b64, "="))
	})
}

// SplitServiceName is a v3 object path (namespace/kind/name) in its parts.
func SplitServiceName(serviceName string) (ns, kind, name string, err error) {
	parts := strings.SplitN(serviceName, "/", 3)
	if len(parts) != 3 {
		return "", "", "", fmt.Errorf("invalid service name format %q, expected namespace/kind/name", serviceName)
	}
	return parts[0], parts[1], parts[2], nil
}
