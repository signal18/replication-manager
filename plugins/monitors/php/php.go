// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

// Package php is the product monitor of a PHP-FPM app (app-monitor-mode = php), the
// signal18/php-fpm image (nginx in front of PHP-FPM). Two reads under the check's deadline:
//   - the site: GET / on the app's port, any answer below 500 (a 502 or 504 is nginx without its
//     PHP-FPM): the app's check, a failure is the app's (APPERR013);
//   - the pool: GET /fpm-status?json on FPMStatusPort, a server the php configurator writes with
//     the php tag status (ensured by this monitor, ConfiguratorTags)
//     (an nginx conf.d server on that port, not routed, passing to the pool's pm.status_listen, so
//     a pool busy with long requests still answers). Its values: the pool's processes (active,
//     idle, total, the most active), the connections accepted, the listen queue, how many times
//     the pool hit pm.max_children, the slow requests. A status not served (an app whose
//     configuration files predate the php configurator's status server) is a config state of the
//     app (APPERR024), never its failure.
//
// Findings: the pool at pm.max_children since the last check, or requests waiting in its listen
// queue (workload, WARN: the plan is too small for the traffic, or a request is slow).
package php

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"

	"github.com/signal18/replication-manager/cluster/configurator"
	"github.com/signal18/replication-manager/plugins/monitors"
)

func init() { monitors.Register(Monitor{}) }

// Monitor is the php product monitor.
type Monitor struct{}

func (Monitor) Product() string          { return "php" }
func (Monitor) ConfiguratorType() string { return configurator.TypePHP }

// Graphs: what the Graphs page draws of a php app.
func (Monitor) Graphs() []monitors.Graph {
	return []monitors.Graph{
		{Key: "accepted_conn", Label: "Requests", Chart: "Requests", Unit: "requests", Counter: true},
		{Key: "slow_requests", Label: "Slow requests", Chart: "Slow requests", Unit: "requests", Counter: true},
		{Key: "active_processes", Label: "Active", Chart: "Processes", Unit: "processes"},
		{Key: "idle_processes", Label: "Idle", Chart: "Processes", Unit: "processes"},
		{Key: "listen_queue", Label: "Listen queue", Chart: "Listen queue", Unit: "requests"},
		{Key: "max_children_reached", Label: "Pool full", Chart: "Pool full (max children reached)", Unit: "times", Counter: true},
	}
}

// ConfiguratorTags: the php tag status renders the pool status this monitor reads (collector ruleset
// php.svc.mrm.db.cnf.monitorstatus, filterset php.monitor.status).
func (Monitor) ConfiguratorTags() []string { return []string{StatusTag} }

// IsApplication: a php app is an application, never a row of the database servers table.
func (Monitor) IsApplication() bool { return true }

// StatusTag is the php configurator tag of the pool status.
const StatusTag = "status"

// FPMStatusPort: the port of the pool status server the php configurator writes (nginx conf.d).
const FPMStatusPort = "9180"

// maxPHPBody bounds the bytes read of one answer (F4).
const maxPHPBody = 64 << 10

// phpFPMStatus is the pool status of php-fpm's status page (?json).
type phpFPMStatus struct {
	Pool               string `json:"pool"`
	ProcessManager     string `json:"process manager"`
	StartSince         int64  `json:"start since"`
	AcceptedConn       int64  `json:"accepted conn"`
	ListenQueue        int64  `json:"listen queue"`
	MaxListenQueue     int64  `json:"max listen queue"`
	ListenQueueLen     int64  `json:"listen queue len"`
	IdleProcesses      int64  `json:"idle processes"`
	ActiveProcesses    int64  `json:"active processes"`
	TotalProcesses     int64  `json:"total processes"`
	MaxActiveProcesses int64  `json:"max active processes"`
	MaxChildrenReached int64  `json:"max children reached"`
	SlowRequests       int64  `json:"slow requests"`
}

func (Monitor) Refresh(ctx context.Context, t monitors.Target) (*monitors.Status, error) {
	get := func(port, path string) (int, []byte, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+net.JoinHostPort(t.Host, port)+path, nil)
		if err != nil {
			return 0, nil, err
		}
		// the site's own redirects (to https, to a login) are answers: never followed
		resp, err := monitors.HTTPNoRedirect.Do(req)
		if err != nil {
			return 0, nil, err
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(io.LimitReader(resp.Body, maxPHPBody))
		return resp.StatusCode, b, err
	}
	code, _, err := get(t.Port, "/")
	if err != nil {
		return nil, err
	}
	if code >= 500 {
		return nil, fmt.Errorf("GET / answers %d (nginx without its PHP-FPM)", code)
	}
	code, body, err := get(FPMStatusPort, "/fpm-status?json")
	var fpm *phpFPMStatus
	why := ""
	switch {
	case err != nil:
		why = err.Error()
	case code != http.StatusOK:
		why = fmt.Sprintf("GET /fpm-status answers %d", code)
	default:
		fpm = &phpFPMStatus{}
		if err := json.Unmarshal(body, fpm); err != nil {
			fpm, why = nil, "the status does not parse: "+err.Error()
		}
	}
	return phpStatusFrom(fpm, why, t.Prev), nil
}

// phpObserved: the pool status read, or why it was not.
type phpObserved struct {
	fpm *phpFPMStatus
	why string
}

// phpStatusFrom builds the status: the site's answer, the pool's status when it was read; its
// findings (why the pool status was not read: a config state) are the Checks'. Pure, for tests.
func phpStatusFrom(fpm *phpFPMStatus, why string, prev *monitors.Status) *monitors.Status {
	st := &monitors.Status{Flavor: "php-fpm", Role: monitors.RoleStandalone, Values: map[string]string{}, Counters: map[string]int64{}, Observed: phpObserved{fpm: fpm, why: why}}
	st.Values["flavor"] = st.Flavor
	if fpm == nil {
		return st
	}
	i := func(v int64) string { return strconv.FormatInt(v, 10) }
	for k, v := range map[string]string{
		"pool": fpm.Pool, "process_manager": fpm.ProcessManager, "uptime": i(fpm.StartSince),
		"accepted_conn": i(fpm.AcceptedConn), "listen_queue": i(fpm.ListenQueue), "max_listen_queue": i(fpm.MaxListenQueue),
		"idle_processes": i(fpm.IdleProcesses), "active_processes": i(fpm.ActiveProcesses), "total_processes": i(fpm.TotalProcesses),
		"max_active_processes": i(fpm.MaxActiveProcesses), "max_children_reached": i(fpm.MaxChildrenReached), "slow_requests": i(fpm.SlowRequests),
		"connected_clients": i(fpm.ActiveProcesses),
	} {
		if v != "" {
			st.Values[k] = v
		}
	}
	st.Counters["uptime"], st.Counters["accepted"] = fpm.StartSince, fpm.AcceptedConn
	st.Counters["max_children_reached"] = fpm.MaxChildrenReached
	if prev != nil && !prev.CheckedAt.IsZero() {
		if up, pup := fpm.StartSince, prev.Counters["uptime"]; up > pup && fpm.AcceptedConn >= prev.Counters["accepted"] {
			st.Values["ops_per_sec"] = i((fpm.AcceptedConn - prev.Counters["accepted"]) / (up - pup))
		}
	}
	return st
}

// Checks: the pool status not served (a config state), the pool at pm.max_children, requests
// waiting for a process.
func (Monitor) Checks(st *monitors.Status, prev *monitors.Status) []monitors.Finding {
	o, _ := st.Observed.(phpObserved)
	fpm := o.fpm
	if fpm == nil {
		return []monitors.Finding{{Key: monitors.ErrStatus, Severity: "WARN",
			Text: fmt.Sprintf("the php-fpm pool status is not served on port %s (%s): the php configurator writes it, a restart of the app renders it", FPMStatusPort, o.why)}}
	}
	var out []monitors.Finding
	if d := monitors.Delta(prev, "max_children_reached", fpm.MaxChildrenReached); d > 0 {
		out = append(out, monitors.Finding{Key: monitors.ErrConnections, Severity: "WARN",
			Text: fmt.Sprintf("the pool hit pm.max_children %d times since the last check (%d of %d processes active)", d, fpm.ActiveProcesses, fpm.TotalProcesses)})
	} else if fpm.ListenQueue > 0 {
		out = append(out, monitors.Finding{Key: monitors.ErrConnections, Severity: "WARN",
			Text: fmt.Sprintf("%d requests waiting for a PHP process (%d of %d active)", fpm.ListenQueue, fpm.ActiveProcesses, fpm.TotalProcesses)})
	}
	return out
}
