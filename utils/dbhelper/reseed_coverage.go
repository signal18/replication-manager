// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package dbhelper

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/utils/gtid"
	"github.com/signal18/replication-manager/utils/version"
)

// The reads of the reseed coverage check take a context: the check runs on the monitor's tick and
// in a request, and a primary that accepted the connection and then does not answer would hold it
// for the DSN's read timeout (db-servers-read-timeout, an hour by default). The caller's deadline
// cancels the statement and the driver drops its connection (#2398).

// BinlogGtidPosChecked is the GTID position at the start of a MariaDB binary log file, with
// whether the server answered one. BINLOG_GTID_POS answers NULL when it cannot read the file
// (unknown name, unreadable header): known false then, which a caller must not take for the
// empty position of a file that purged nothing (known true, ""). BinlogGtidPos returns both
// as "": that is right for a test restore's go/no-go, not for a reseed that stops replication
// on the strength of the answer (#2398). MariaDB only: ErrGtidRetentionNotMySQL elsewhere.
func BinlogGtidPosChecked(ctx context.Context, db *sqlx.DB, myver *version.Version, file string) (pos string, known bool, query string, err error) {
	if !myver.IsMariaDB() {
		return "", false, "", ErrGtidRetentionNotMySQL
	}
	query = "SELECT BINLOG_GTID_POS(?, 4)"
	var p sql.NullString
	if err = db.QueryRowxContext(ctx, query, file).Scan(&p); err != nil {
		return "", false, query, err
	}
	return p.String, p.Valid, query, nil
}

// FirstBinlogGTIDs returns the first GTID event of each domain, in event order, among the first
// limit events of one binary log. MariaDB only: MySQL, Percona, PostgreSQL and an unknown version
// return ErrGtidRetentionNotMySQL without sending SQL.
func FirstBinlogGTIDs(ctx context.Context, db *sqlx.DB, myver *version.Version, file string, limit int) (gtid.List, string, error) {
	if myver == nil || !myver.IsMariaDB() {
		return nil, "", ErrGtidRetentionNotMySQL
	}
	if err := ValidateFilename(file); err != nil {
		return nil, "", err
	}
	if limit < 1 || limit > 60 {
		return nil, "", fmt.Errorf("binary log event limit %d is outside 1..60", limit)
	}
	// MariaDB accepts a literal, not a prepared parameter, after IN. ValidateFilename excludes
	// quotes, separators and whitespace.
	query := "SHOW BINLOG EVENTS IN '" + file + "' LIMIT " + strconv.Itoa(limit)
	rows, err := db.QueryxContext(ctx, query)
	if err != nil {
		return nil, query, err
	}
	defer rows.Close()
	var first gtid.List
	seen := make(map[uint64]bool)
	for rows.Next() {
		var log, pos, event, server, end, info sql.RawBytes
		if err := rows.Scan(&log, &pos, &event, &server, &end, &info); err != nil {
			return nil, query, err
		}
		if string(event) != "Gtid" {
			continue
		}
		g, ok := parseBinlogGTIDEvent(string(info))
		if !ok {
			// Skipping an unreadable event could mistake a later GTID for the first one. Do not
			// include arbitrary Info text in the error passed to LogSQL.
			return nil, query, fmt.Errorf("unreadable GTID event in %s at position %s", file, pos)
		}
		if !seen[g.DomainID] {
			first = append(first, g)
			seen[g.DomainID] = true
		}
	}
	if err := rows.Err(); err != nil {
		return nil, query, err
	}
	return first, query, nil
}

func parseBinlogGTIDEvent(info string) (gtid.Gtid, bool) {
	var g gtid.Gtid
	switch {
	case strings.HasPrefix(info, "GTID "):
		info = strings.TrimPrefix(info, "GTID ")
	case strings.HasPrefix(info, "BEGIN GTID "):
		info = strings.TrimPrefix(info, "BEGIN GTID ")
	case strings.HasPrefix(info, "XA START "):
		xid, rest, ok := strings.Cut(info, " GTID ")
		if !ok || len(xid) == len("XA START ") {
			return g, false
		}
		info = rest
	default:
		return g, false
	}
	value, _, _ := strings.Cut(info, " ") // any following fields are event flags, not part of the GTID
	domain, rest, dOK := strings.Cut(value, "-")
	server, seq, sOK := strings.Cut(rest, "-")
	if !dOK || !sOK {
		return g, false
	}
	d, e1 := strconv.ParseUint(domain, 10, 32)
	s, e2 := strconv.ParseUint(server, 10, 32)
	n, e3 := strconv.ParseUint(seq, 10, 64)
	return gtid.Gtid{DomainID: d, ServerID: s, SeqNo: n}, e1 == nil && e2 == nil && e3 == nil
}

// GtidSetInExecuted tells whether every GTID of gtidSet is in the server's gtid_executed: a
// replica that executed gtidSet has nothing the server lacks, so it can resume from it with
// auto-position; one that holds a GTID the server never executed is on another history (the server
// answers error 1236, "the replica has more GTIDs than the source"). MySQL and Percona only:
// ErrGtidRetentionNotMySQL elsewhere, nothing is sent.
func GtidSetInExecuted(ctx context.Context, db *sqlx.DB, myver *version.Version, gtidSet string) (bool, string, error) {
	if myver.IsPostgreSQL() || myver.IsMariaDB() {
		return false, "", ErrGtidRetentionNotMySQL
	}
	query := "SELECT GTID_SUBSET(?, @@GLOBAL.gtid_executed)"
	var ok sql.NullInt64
	if err := db.QueryRowxContext(ctx, query, gtidSet).Scan(&ok); err != nil {
		return false, query, err
	}
	if !ok.Valid {
		return false, query, errors.New("GTID_SUBSET answered NULL")
	}
	return ok.Int64 == 1, query, nil
}

// BinaryLogFile is one row of SHOW BINARY LOGS.
type BinaryLogFile struct {
	Name string
	Size uint64
}

// ListBinaryLogs is SHOW BINARY LOGS, oldest first, with the size of each file. An empty list is an
// error: a server that answers none has no binary log to serve a replica from.
func ListBinaryLogs(ctx context.Context, db *sqlx.DB, myver *version.Version) ([]BinaryLogFile, string, error) {
	query := "SHOW BINARY LOGS"
	if myver.IsPostgreSQL() {
		return nil, query, errors.New("no binary logs on PostgreSQL")
	}
	rows, err := db.QueryxContext(ctx, query)
	if err != nil {
		return nil, query, err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return nil, query, err
	}
	if len(cols) < 2 {
		return nil, query, fmt.Errorf("SHOW BINARY LOGS answered %d column(s)", len(cols))
	}
	var out []BinaryLogFile
	for rows.Next() {
		raw := make([]sql.RawBytes, len(cols))
		ptrs := make([]any, len(cols))
		for i := range raw {
			ptrs[i] = &raw[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, query, err
		}
		size, err := strconv.ParseUint(string(raw[1]), 10, 64)
		if err != nil {
			return nil, query, fmt.Errorf("binary log %s: size %q: %w", raw[0], raw[1], err)
		}
		out = append(out, BinaryLogFile{Name: string(raw[0]), Size: size})
	}
	if err := rows.Err(); err != nil {
		return nil, query, err
	}
	if len(out) == 0 {
		return nil, query, errors.New("the server lists no binary log")
	}
	return out, query, nil
}

// GtidBinlogStateContext is the GTID binary log state of a MariaDB server (@@gtid_binlog_state: every
// domain and server_id pair with the last sequence number logged), "" on MySQL and Percona, which have
// none. GetGTIDBinlogState without a deadline.
func GtidBinlogStateContext(ctx context.Context, db *sqlx.DB, myver *version.Version) (string, string, error) {
	if myver == nil || myver.IsPostgreSQL() || myver.IsMySQLOrPercona() {
		return "", "", nil
	}
	query := "SELECT @@GLOBAL.gtid_binlog_state"
	var st sql.NullString
	if err := db.QueryRowxContext(ctx, query).Scan(&st); err != nil {
		return "", query, err
	}
	return strings.TrimSpace(st.String), query, nil
}

// ServerIDContext is the server's own @@GLOBAL.server_id, read live (the monitor's copy is a
// placeholder until its first refresh and is not changed by a later SET GLOBAL). A NULL, a zero
// and a value a server_id cannot take (it is an unsigned 32-bit number) are errors, never an id.
func ServerIDContext(ctx context.Context, db *sqlx.DB) (uint32, string, error) {
	query := "SELECT @@GLOBAL.server_id"
	var raw sql.NullString
	if err := db.QueryRowxContext(ctx, query).Scan(&raw); err != nil {
		return 0, query, err
	}
	if !raw.Valid {
		return 0, query, errors.New("server_id is NULL")
	}
	n, err := strconv.ParseUint(strings.TrimSpace(raw.String), 10, 32)
	if err != nil {
		return 0, query, fmt.Errorf("server_id %q is not an unsigned 32-bit number", raw.String)
	}
	if n == 0 {
		return 0, query, errors.New("server_id is 0: the server has no identity of its own")
	}
	return uint32(n), query, nil
}

// GtidPurgedSubsetOfContext is GtidPurgedSubsetOf under a deadline: whether every GTID the server purged
// from its binary logs is in gtidSet. MySQL and Percona only: ErrGtidRetentionNotMySQL elsewhere.
func GtidPurgedSubsetOfContext(ctx context.Context, db *sqlx.DB, myver *version.Version, gtidSet string) (bool, string, error) {
	if myver.IsPostgreSQL() || myver.IsMariaDB() {
		return false, "", ErrGtidRetentionNotMySQL
	}
	query := "SELECT GTID_SUBSET(@@GLOBAL.gtid_purged, ?)"
	var ok sql.NullInt64
	if err := db.QueryRowxContext(ctx, query, gtidSet).Scan(&ok); err != nil {
		return false, query, err
	}
	if !ok.Valid {
		return false, query, errors.New("GTID_SUBSET answered NULL")
	}
	return ok.Int64 == 1, query, nil
}
