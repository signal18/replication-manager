// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/signal18/replication-manager/cluster/replplugin/wire"
)

// The two ends of a stream that travels between replication-manager instances (CDC_CORE.md
// "The stream and its transport", #2473): wire.Config.Role capture publishes into the S3
// transport and applies nothing, apply reads it and never connects to the source. Empty, the
// plugin does both, as before.

// checkRoleTransport refuses a role or a transport the plugin can not run, with the reason.
func checkRoleTransport(cfg wire.Config, ownSource bool) error {
	switch cfg.Transport {
	case "", wire.TransportS3:
	default:
		return fmt.Errorf("transport %q: \"\" (the local-disk queue) or %q", cfg.Transport, wire.TransportS3)
	}
	switch cfg.Role {
	case "":
	case wire.RoleCapture, wire.RoleApply:
		if cfg.Transport != wire.TransportS3 {
			return fmt.Errorf("role %s: the other end of the stream needs the S3 transport", cfg.Role)
		}
	default:
		return fmt.Errorf("role %q: \"\", %q or %q", cfg.Role, wire.RoleCapture, wire.RoleApply)
	}
	if cfg.Transport == wire.TransportS3 {
		if ownSource {
			return fmt.Errorf("the S3 transport carries a MariaDB binlog capture only")
		}
		for _, idx := range cfg.Indexes {
			if !idx.TableMode() {
				return fmt.Errorf("index %s: the denormalize mode does not travel through S3 (its unpack queries the source at the apply): use the table mode", idx.Name)
			}
		}
		if cfg.Role == wire.RoleCapture && len(cfg.Rules) > 0 {
			return fmt.Errorf("the rules' copy needs a seed restore on this side: an S3 stream carries table-mode indexes only")
		}
	}
	return nil
}

// readS3Credentials renews keys from the InputS3Credentials frames of r until it ends, and
// sets the publisher's cap from its InputStreamCap frames (q nil: an apply end, no cap).
func readS3Credentials(r io.Reader, keys *S3Keys, q *S3Queue) {
	br := bufio.NewReader(r)
	for {
		in, payload, err := wire.ReadInput(br)
		if err != nil {
			return
		}
		if in.Type == wire.InputStreamCap {
			var c wire.StreamCap
			if q != nil && json.Unmarshal(payload, &c) == nil {
				q.SetCap(c)
			}
			continue
		}
		if in.Type != wire.InputS3Credentials {
			continue
		}
		var c wire.S3Credentials
		if json.Unmarshal(payload, &c) == nil && c.AccessKey != "" && c.SecretKey != "" {
			keys.Set(c)
		}
	}
}

// runApplyOnly is the apply end: it waits for the capture's stream manifest, takes its
// table-mode indexes as its own (where each table goes: the same schema and name on this
// side), and applies the checkpoints in order, a status line per period; it never connects
// to the source.
func runApplyOnly(cfg wire.Config, dest Destination, configPath, statePath string, state wire.State, q *S3Queue) {
	c := &capture{cfg: cfg, statePath: statePath, state: state}
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT)
	statusEvery := time.Duration(cfg.BatchTimeoutMs) * time.Millisecond
	for {
		m, ok, err := q.StreamManifest()
		if err != nil {
			fail(c, err)
		}
		if ok {
			cfg.Indexes = m.Indexes
			break
		}
		c.mu.Lock()
		c.st.Description = "waiting for the capture's first publication in the bucket"
		c.mu.Unlock()
		c.status(wire.StateStarting, "")
		select {
		case <-sig:
			os.Exit(0)
		case <-time.After(statusEvery):
		}
	}
	if err := checkRoleTransport(cfg, false); err != nil {
		fail(c, err)
	}
	ap := &applier{dest: dest, cfg: cfg, path: configPath, tr: q}
	if r, ok := dest.(CollisionReporter); ok {
		r.SetCollisionReport(ap.addDocIDCollisions)
	}
	var err error
	if ap.copies, err = copyDests(cfg); err != nil {
		fail(c, err)
	}
	setDestIndexes(cfg, ap.copies)
	c.cfg, c.ap, c.w = cfg, ap, q
	c.mu.Lock()
	c.st.Description = ""
	c.mu.Unlock()
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	go ap.run(ctx)
	c.status(wire.StateRunning, "")
	ticker := time.NewTicker(statusEvery)
	defer ticker.Stop()
	for {
		select {
		case <-sig:
			os.Exit(0)
		case <-ticker.C:
			c.mu.Lock()
			c.state.GTID = ap.appliedGTID() // this end captures nothing: its position is the apply's
			c.mu.Unlock()
			c.status(wire.StateRunning, "")
		}
	}
}

func (a *applier) appliedGTID() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.done.GTID
}
