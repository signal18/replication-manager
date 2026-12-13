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
	"github.com/signal18/replication-manager/utils/dbhelper"
	"github.com/signal18/replication-manager/utils/s18log"
	"github.com/signal18/replication-manager/utils/sqlmask"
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
// events, up to the end of that one file (copyLostEvents) or of what the server has
// (lostEventsCaptureIdle without an event). The end is checked: the server's binary log position
// is read before the read (under the rejoin's read lock, the end of what it wrote), and a read
// that stops on the idle deadline short of it, or in a file the server no longer writes without
// its closing rotate, is an error, never a capture (lostEventsCaptureComplete). Read with the
// replication protocol under a replica server id leased from the pool, with the replication
// account of the client capture and the TLS of the other binary log readers. The file is written
// beside staging and renamed into place once whole.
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
	if server.Conn == nil {
		return fmt.Errorf("no database connection pool to %s to read the end of its binary log", server.URL)
	}
	end, logs, err := dbhelper.GetMasterStatus(server.Conn, server.DBVersion)
	cluster.LogSQL(logs, err, server.URL, "Rejoin", config.LvlErr, "Could not read the binary log position of %s: %s", server.URL, err)
	if err != nil {
		return fmt.Errorf("the end of its binary log not read: %w", err)
	}
	if end.File == crash.FailoverMasterLogFile && pos > uint64(end.Position) {
		// the file the failover recorded ends before the failover position: reset (RESET MASTER
		// reuses the name) or cut by the crash; what followed that position cannot be read, and
		// an empty read is no proof that nothing did
		return fmt.Errorf("its binary log %s ends at %d, before the failover position %d: it was reset or cut since, the lost events cannot be read", end.File, end.Position, pos)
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
		User:           cluster.GetRplUser(), // the account of the client capture, which reads the binary log
		Password:       cluster.GetRplPass(),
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
	// in the file the server writes, the read ends at the position read before it: a server still
	// written (no read lock) never holds the capture
	var stopAt uint32
	if end.File == crash.FailoverMasterLogFile {
		stopAt = uint32(end.Position)
	}
	got, err := copyLostEvents(f, func() (*replication.BinlogEvent, error) {
		ctx, cancel := context.WithTimeout(context.Background(), lostEventsCaptureIdle)
		defer cancel()
		return streamer.GetEvent(ctx)
	}, uint32(pos), stopAt)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil && !got.Written {
		err = errors.New("the server sent no format description event")
	}
	if err == nil {
		err = lostEventsCaptureComplete(crash.FailoverMasterLogFile, uint32(pos), got, end)
	}
	if err != nil {
		os.Remove(part)
		return err
	}
	how := "the end of the file"
	if !got.FileEnded {
		how = fmt.Sprintf("the server's end %s:%d, read before the capture", end.File, end.Position)
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Lost events of %s read with the replication protocol from %s:%d to position %d, %s", server.URL, crash.FailoverMasterLogFile, pos, max(uint32(pos), got.LastPos), how)
	return os.Rename(part, staging)
}

// lostEventsCopy is what copyLostEvents read: whether the header and a format description were
// written, the end position of the last event of the file read (its LogPos, where the next one
// starts; 0 when no event carried one), and whether the read reached the end of the file (its
// closing rotate, or the server moving to the next file after a stop event or a crash); else it
// ended at its stop position or on the read deadline.
type lostEventsCopy struct {
	Written   bool
	LastPos   uint32
	FileEnded bool
}

// lostEventsCaptureComplete tells whether the read of file from start holds all the server had
// written when the read began (end, its binary log position read before it): a file read to its
// end is whole; a read that stopped on the deadline must be in the file the server writes and have
// reached that position. A read short of it (a slow or stalled link) is an error: a truncated
// capture taken for whole would let a flashback run on part of the lost events.
func lostEventsCaptureComplete(file string, start uint32, got lostEventsCopy, end dbhelper.MasterStatus) error {
	if got.FileEnded {
		return nil
	}
	reached := max(start, got.LastPos)
	if end.File != file {
		return fmt.Errorf("the read of %s stopped at position %d, %s without an event and before the end of the file, while the server writes %s: the capture is not whole", file, reached, lostEventsCaptureIdle, end.File)
	}
	if uint(reached) < end.Position {
		return fmt.Errorf("the read of %s stopped at position %d, %s without an event, while the server had written it up to %d: the capture is not whole", file, reached, lostEventsCaptureIdle, end.Position)
	}
	return nil
}

// copyLostEvents writes the events next returns into w as a raw binary log file, as mariadb-binlog
// --raw writes the one file it is asked for, read from position start: the header before the first
// format description event, every event's raw bytes, the fake rotate the server sends at the start
// of a dump left out. It stops at the end of the file: its rotate event (written, as it is the
// file's last event), or the fake rotate the server sends when it moves to the next file (a file
// closed by a stop event or cut by a crash has no rotate), not written; at stopAt when it is not 0
// (the end of the file the server writes, read before: reached with the event that ends there, or
// right after the format description event when start is already there); or when next reaches its
// deadline. It returns what it read.
func copyLostEvents(w io.Writer, next func() (*replication.BinlogEvent, error), start, stopAt uint32) (lostEventsCopy, error) {
	var got lostEventsCopy
	for {
		e, err := next()
		if errors.Is(err, context.DeadlineExceeded) {
			return got, nil
		}
		if err != nil {
			return got, err
		}
		if e == nil || e.Header == nil {
			continue
		}
		switch e.Header.EventType {
		case replication.ROTATE_EVENT:
			if e.Header.Timestamp == 0 || e.Header.LogPos == 0 {
				if !got.Written {
					continue // the fake rotate that names the file at the start of the dump
				}
				got.FileEnded = true
				return got, nil // the server moves to the next file: not part of the capture
			}
		case replication.FORMAT_DESCRIPTION_EVENT:
			if !got.Written {
				if _, err := w.Write(replication.BinLogFileHeader); err != nil {
					return got, err
				}
				got.Written = true
			}
		}
		if !got.Written {
			return got, fmt.Errorf("event %s before any format description event", e.Header.EventType)
		}
		if _, err := w.Write(e.RawData); err != nil {
			return got, err
		}
		got.LastPos = max(got.LastPos, e.Header.LogPos)
		if e.Header.EventType == replication.ROTATE_EVENT {
			got.FileEnded = true
			return got, nil // the end of the file: the next one is not part of the capture
		}
		if stopAt > 0 && max(start, got.LastPos) >= stopAt {
			return got, nil // all the server had written when the read began
		}
	}
}

// lostEventsNotCaptured records a capture of the lost events that failed every way: the reason
// (bounded) and the time in the crash, written to its crash.json, WARN0182 opened at once (and kept
// every tick by assertLostEventsCaptureStates), and no flashback. It returns err.
func (server *ServerMonitor) lostEventsNotCaptured(crash *Crash, err error) error {
	cluster := server.ClusterGroup
	reason := sqlmask.Secrets(err.Error()) // a server error can quote a statement with a password (F10)
	if len(reason) > lostEventsCaptureErrorMax {
		// cut on a byte count: a character it splits (a localized client message) is dropped
		reason = strings.ToValidUTF8(reason[:lostEventsCaptureErrorMax], "") + " [cut]"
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
