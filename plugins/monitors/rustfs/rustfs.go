// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

// Package rustfs is the product monitor of RustFS, an S3 object store (app-monitor-mode =
// rustfs), over its unauthenticated health endpoint on the app's port (9000): GET /health/ready,
// under the check's deadline. It reads its version, whether it is ready, its degraded reasons and
// its storage (drives missing or unavailable, read and write quorum). Not ready, or a quorum lost,
// is an ERROR state of the app (APPERR021, HA view); a drive missing with the quorum kept a WARNING.
package rustfs

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"

	"github.com/signal18/replication-manager/plugins/monitors"
)

func init() { monitors.Register(Monitor{}) }

// Monitor is the rustfs product monitor.
type Monitor struct{}

func (Monitor) Product() string { return "rustfs" }

// ConfiguratorType: none, the object store has no moduleset.
func (Monitor) ConfiguratorType() string { return "" }

// Graphs: what the Graphs page draws of a rustfs app.
func (Monitor) Graphs() []monitors.Graph {
	return []monitors.Graph{
		{Key: "ready", Label: "Ready", Chart: "Ready and quorum (1 = yes)", Unit: monitors.GraphUnitBool},
		{Key: "read_quorum", Label: "Read quorum", Chart: "Ready and quorum (1 = yes)", Unit: monitors.GraphUnitBool},
		{Key: "write_quorum", Label: "Write quorum", Chart: "Ready and quorum (1 = yes)", Unit: monitors.GraphUnitBool},
		{Key: "missing_drives", Label: "Missing", Chart: "Drives", Unit: "drives"},
		{Key: "unavailable_drives", Label: "Unavailable", Chart: "Drives", Unit: "drives"},
	}
}

// The bounds of one check (F4): the bytes read of the answer, the reasons and drives kept.
const (
	maxRustfsBody  = 1 << 16
	maxRustfsItems = 8
)

type rustfsReady struct {
	Ready           bool     `json:"ready"`
	Status          string   `json:"status"`
	Version         string   `json:"version"`
	DegradedReasons []string `json:"degradedReasons"`
	Details         struct {
		Storage struct {
			Ready             bool     `json:"ready"`
			Status            string   `json:"status"`
			ReadQuorum        bool     `json:"readQuorum"`
			WriteQuorum       bool     `json:"writeQuorum"`
			MissingDrives     []string `json:"missingDrives"`
			UnavailableDrives []string `json:"unavailableDrives"`
		} `json:"storage"`
	} `json:"details"`
}

func (Monitor) Refresh(ctx context.Context, t monitors.Target) (*monitors.Status, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+net.JoinHostPort(t.Host, t.Port)+"/health/ready", nil)
	if err != nil {
		return nil, err
	}
	resp, err := monitors.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxRustfsBody))
	if err != nil {
		return nil, err
	}
	var r rustfsReady
	if err := json.Unmarshal(b, &r); err != nil {
		// a 503 not ready still answers its JSON; anything else is not a RustFS
		return nil, fmt.Errorf("GET /health/ready: %d, not a RustFS health answer", resp.StatusCode)
	}
	return rustfsStatusFrom(r), nil
}

// rustfsStatusFrom builds the status from the health answer (its findings are the Checks'). Pure,
// for tests.
func rustfsStatusFrom(r rustfsReady) *monitors.Status {
	st := &monitors.Status{Flavor: "rustfs", Version: r.Version, Role: monitors.RoleStandalone, Values: map[string]string{}, Counters: map[string]int64{}, Observed: r}
	put := func(k, v string) {
		if v != "" {
			st.Values[k] = v
		}
	}
	s := r.Details.Storage
	put("version", r.Version)
	put("flavor", st.Flavor)
	put("health", r.Status)
	put("ready", strconv.FormatBool(r.Ready))
	put("storage_status", s.Status)
	put("read_quorum", strconv.FormatBool(s.ReadQuorum))
	put("write_quorum", strconv.FormatBool(s.WriteQuorum))
	put("missing_drives", strconv.Itoa(len(s.MissingDrives)))
	put("unavailable_drives", strconv.Itoa(len(s.UnavailableDrives)))
	put("degraded_reasons", first(r.DegradedReasons))
	switch {
	case notReady(r):
		st.Status = "NOT READY"
	case degraded(r):
		st.Status = "DEGRADED"
	default:
		st.Status = "READY"
	}
	return st
}

// first: the first maxRustfsItems of a list, joined.
func first(l []string) string {
	if len(l) > maxRustfsItems {
		l = l[:maxRustfsItems]
	}
	return strings.Join(l, ", ")
}

func notReady(r rustfsReady) bool {
	s := r.Details.Storage
	return !r.Ready || !s.WriteQuorum || !s.ReadQuorum
}

func degraded(r rustfsReady) bool {
	s := r.Details.Storage
	return len(s.MissingDrives) > 0 || len(s.UnavailableDrives) > 0 || len(r.DegradedReasons) > 0
}

// Checks: not ready or a quorum lost (ERROR), else a drive missing or unavailable, or a degraded
// reason (WARN).
func (Monitor) Checks(st *monitors.Status, prev *monitors.Status) []monitors.Finding {
	r, _ := st.Observed.(rustfsReady)
	s := r.Details.Storage
	switch {
	case notReady(r):
		return []monitors.Finding{{Key: monitors.ErrHealth, Severity: "ERROR",
			Text: fmt.Sprintf("not ready (read quorum %t, write quorum %t, storage %s, %s)", s.ReadQuorum, s.WriteQuorum, s.Status, first(r.DegradedReasons))}}
	case degraded(r):
		return []monitors.Finding{{Key: monitors.ErrHealth, Severity: "WARN",
			Text: fmt.Sprintf("degraded: drives missing [%s], unavailable [%s], %s", first(s.MissingDrives), first(s.UnavailableDrives), first(r.DegradedReasons))}}
	}
	return nil
}
