// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.
// Redistribution/Reuse of this code is permitted under the GNU v3 license, as
// an additional term, ALL code must carry the original Author(s) credit in comment form.
// See LICENSE in this directory for the integral text.

package cluster

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/go-mysql-org/go-mysql/mysql"
	"github.com/go-mysql-org/go-mysql/replication"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/s18log"
	"github.com/signal18/replication-manager/utils/state"
)

// The capture of the lost events at rejoin, when the client fails (#2555). The capture reads the
// old master's binary log from the failover position (backupBinlog): mariadb-binlog
// --read-from-remote-server from replication-manager's host first, as before. A client older
// than the server refuses it (a MariaDB 11.4 client and a 13.0 server: "Master reported
// unrecognized MariaDB version"), and a refused capture was only a line of the job log module: the
// rejoin ended "success", WARN0182 closed at the next tick, and the crash kept no trace, so the
// lost-events view showed nothing, as for no lost event. Now the capture is read again with the
// replication protocol (go-mysql, the reader of the binary log metadata), and a capture that
// fails both ways is recorded in the crash (DeltaCaptureError, crash.json) and keeps WARN0182 open
// until a capture of that crash succeeds.

// lostEventsCaptureReadAttempts bounds the reads with the replication protocol after the client
// failed; lostEventsCaptureRetryDelay is the wait between two of them.
const (
	lostEventsCaptureReadAttempts = 2
	lostEventsCaptureRetryDelay   = 2 * time.Second
	// lostEventsCaptureIdle: under the read lock the old master writes nothing more; no event for
	// this long is the end of what it has to send.
	lostEventsCaptureIdle = 3 * time.Second
	// lostEventsCaptureErrorMax bounds the reason kept in the crash and in the state
	lostEventsCaptureErrorMax = 600
)

// captureLostEventsWithProtocol writes to staging the old master's binary log
// crash.FailoverMasterLogFile from crash.FailoverMasterLogPos to its end, as mariadb-binlog --raw
// writes it: the binary log header, the format description the server sends first, then the
// events, up to the rotate that ends the file (included) or the end of what the server has
// (lostEventsCaptureIdle without an event). Read with the replication protocol under a replica
// server id leased from the pool, with the monitoring account and TLS of the other binary log
// readers. The file is written beside staging and renamed into place once whole.
func (server *ServerMonitor) captureLostEventsWithProtocol(crash *Crash, staging string) error {
	cluster := server.ClusterGroup
	pos, err := strconv.ParseUint(strings.TrimSpace(crash.FailoverMasterLogPos), 10, 32)
	if err != nil || crash.FailoverMasterLogFile == "" {
		return fmt.Errorf("no failover position to read from (%q:%q)", crash.FailoverMasterLogFile, crash.FailoverMasterLogPos)
	}
	port, err := strconv.Atoi(server.Port)
	if err != nil {
		return fmt.Errorf("port %q: %w", server.Port, err)
	}
	serverID, release, err := cluster.binlogServerIDPool().Acquire("rejoin-fetch")
	if err != nil {
		return err
	}
	defer release()
	// go-mysql's own flavor names: with "mariadb" it announces the GTID capability
	// (@mariadb_slave_capability=4) and the server sends its GTID events; under another
	// spelling ("MariaDB") it sent a BEGIN in their place and the capture held no GTID
	flavor := mysql.MySQLFlavor
	if server.IsMariaDB() {
		flavor = mysql.MariaDBFlavor
	}
	cfg := replication.BinlogSyncerConfig{
		ServerID:       serverID,
		Flavor:         flavor,
		Host:           server.Host,
		Port:           uint16(port),
		User:           server.User,
		Password:       server.Pass,
		RawModeEnabled: true,
		Logger:         s18log.NewBinlogSyncerLogger(cluster, server.URL, "rejoin-fetch", config.ConstLogModGeneral),
	}
	cfg.TLSConfig = server.binlogSyncerTLSConfig()
	syncer, err := newSafeBinlogSyncer(cfg)
	if err != nil {
		return err
	}
	defer syncer.Close()
	streamer, err := syncer.StartSync(mysql.Position{Name: crash.FailoverMasterLogFile, Pos: uint32(pos)})
	if err != nil {
		return err
	}
	part := staging + ".part"
	f, err := os.OpenFile(part, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
	if err != nil {
		return err
	}
	written := false
	err = copyLostEvents(f, func() (*replication.BinlogEvent, error) {
		ctx, cancel := context.WithTimeout(context.Background(), lostEventsCaptureIdle)
		defer cancel()
		return streamer.GetEvent(ctx)
	}, &written)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil && !written {
		err = errors.New("the server sent no format description event")
	}
	if err != nil {
		os.Remove(part)
		return err
	}
	return os.Rename(part, staging)
}

// copyLostEvents writes the events next returns into w as a raw binary log file: the header before
// the first format description event, every event's raw bytes, the fake rotate the server sends
// at the start of a dump left out. It stops at the rotate event that ends the file (written, as it
// is the file's last event) or when next reaches its deadline; written tells whether the header
// and a format description were written.
func copyLostEvents(w io.Writer, next func() (*replication.BinlogEvent, error), written *bool) error {
	for {
		e, err := next()
		if errors.Is(err, context.DeadlineExceeded) {
			return nil
		}
		if err != nil {
			return err
		}
		if e == nil || e.Header == nil {
			continue
		}
		switch e.Header.EventType {
		case replication.ROTATE_EVENT:
			if e.Header.Timestamp == 0 || e.Header.LogPos == 0 {
				continue // the fake rotate that names the file at the start of the dump
			}
		case replication.FORMAT_DESCRIPTION_EVENT:
			if !*written {
				if _, err := w.Write(replication.BinLogFileHeader); err != nil {
					return err
				}
				*written = true
			}
		}
		if !*written {
			return fmt.Errorf("event %s before any format description event", e.Header.EventType)
		}
		if _, err := w.Write(e.RawData); err != nil {
			return err
		}
		if e.Header.EventType == replication.ROTATE_EVENT {
			return nil // the end of the file: the next one is not part of the capture
		}
	}
}

// lostEventsNotCaptured records a capture of the lost events that failed every way: the reason
// (bounded) and the time in the crash, written to its crash.json, WARN0182 opened at once (and kept
// every tick by assertLostEventsCaptureStates), and no flashback. It returns err.
func (server *ServerMonitor) lostEventsNotCaptured(crash *Crash, err error) error {
	cluster := server.ClusterGroup
	reason := err.Error()
	if len(reason) > lostEventsCaptureErrorMax {
		reason = reason[:lostEventsCaptureErrorMax] + " [cut]"
	}
	crash.DeltaCaptureError = reason
	crash.DeltaCaptureTs = time.Now().Unix()
	cluster.canFlashBack = false
	cluster.SetState("WARN0182", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["WARN0182"], server.URL, reason), ErrFrom: "REJOIN", ServerUrl: server.URL})
	if crash.ArchiveDir != "" {
		cluster.ensureCrashArchive(crash)
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr,
		"Lost events of %s not captured: %s -- the crash keeps it and WARN0182 stays open until a capture of this crash succeeds (re-arm the rejoin of %s)", server.URL, reason, server.URL)
	return err
}

// lostEventsCaptured clears a failure an earlier capture of this crash recorded.
func (crash *Crash) lostEventsCaptured() {
	crash.DeltaCaptureError = ""
	crash.DeltaCaptureTs = time.Now().Unix()
}

// assertLostEventsCaptureStates keeps WARN0182 open, every tick, for each server whose latest crash
// has its lost events not captured (DeltaCaptureError), until a capture of that crash succeeds or a
// newer crash of the server takes its place: what it lost is unknown, and the rejoin result alone
// does not say it.
func (cluster *Cluster) assertLostEventsCaptureStates() {
	for _, srv := range cluster.Servers {
		if srv == nil {
			continue
		}
		crash := cluster.GetLatestCrashForServer(srv.URL)
		if crash == nil || crash.DeltaCaptureError == "" {
			continue
		}
		cluster.SetState("WARN0182", state.State{ErrType: "WARNING", ErrDesc: fmt.Sprintf(clusterError["WARN0182"], srv.URL, crash.DeltaCaptureError), ErrFrom: "REJOIN", ServerUrl: srv.URL})
	}
}
