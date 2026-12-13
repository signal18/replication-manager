// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.
// Redistribution/Reuse of this code is permitted under the GNU v3 license, as
// an additional term, ALL code must carry the original Author(s) credit in comment form.
// See LICENSE in this directory for the integral text.

package dbhelper

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/utils/version"
)

// PreparedXALimit bounds the identifiers GetPreparedXATransactions returns: the count is exact, the
// list is the first ones (a state names a few, not thousands).
const PreparedXALimit = 20

// GetPreparedXATransactions returns how many transactions a server holds prepared (XA PREPARE, or
// PREPARE TRANSACTION, without the commit or the rollback that ends them) and the identifiers of the
// first PreparedXALimit, as the statement that ends one names them. They keep their locks until
// ended, across a restart: a replica applying the same rows waits on them.
//   - MariaDB, MySQL, Percona: XA RECOVER (formatID, gtrid_length, bqual_length, data, where data is
//     the gtrid then the bqual), each given as XA COMMIT takes it: 'gtrid','bqual',formatID, printable
//     parts quoted, others in hexadecimal (X'..'). MySQL 8 needs XA_RECOVER_ADMIN: its refusal is
//     returned as the error.
//   - PostgreSQL: pg_prepared_xacts, the gid of each, as COMMIT PREPARED takes it.
//
// The read is bounded by timeout: a server that does not answer never holds its caller.
func GetPreparedXATransactions(db *sqlx.DB, myver *version.Version, timeout time.Duration) (int, []string, string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	if myver != nil && myver.IsPostgreSQL() {
		query := "SELECT gid FROM pg_prepared_xacts ORDER BY prepared"
		rows, err := db.QueryxContext(ctx, query)
		if err != nil {
			return 0, nil, query, err
		}
		defer rows.Close()
		count := 0
		var ids []string
		for rows.Next() {
			var gid string
			if err := rows.Scan(&gid); err != nil {
				return 0, nil, query, err
			}
			count++
			if len(ids) < PreparedXALimit {
				// a PostgreSQL literal: quotes doubled, backslashes as they are
				ids = append(ids, "'"+strings.ReplaceAll(gid, "'", "''")+"'")
			}
		}
		return count, ids, query, rows.Err()
	}
	query := "XA RECOVER"
	rows, err := db.QueryxContext(ctx, query)
	if err != nil {
		return 0, nil, query, err
	}
	defer rows.Close()
	count := 0
	var ids []string
	for rows.Next() {
		var formatID, gtridLength, bqualLength int64
		var data []byte
		if err := rows.Scan(&formatID, &gtridLength, &bqualLength, &data); err != nil {
			return 0, nil, query, err
		}
		count++
		if len(ids) < PreparedXALimit {
			ids = append(ids, xaIdentifier(formatID, gtridLength, bqualLength, data))
		}
	}
	return count, ids, query, rows.Err()
}

// xaIdentifier writes one XA RECOVER row as XA COMMIT names it: 'gtrid','bqual',formatID. A part
// with a byte that does not print is written in hexadecimal (X'..'), lengths out of range of data
// are cut to it.
func xaIdentifier(formatID, gtridLength, bqualLength int64, data []byte) string {
	clamp := func(n int64) int64 {
		if n < 0 {
			return 0
		}
		if n > int64(len(data)) {
			return int64(len(data))
		}
		return n
	}
	g := clamp(gtridLength)
	b := clamp(g + bqualLength)
	return xaPart(data[:g]) + "," + xaPart(data[g:b]) + "," + strconv.FormatInt(formatID, 10)
}

func xaPart(p []byte) string {
	for _, r := range string(p) {
		if !unicode.IsPrint(r) || r == unicode.ReplacementChar {
			return fmt.Sprintf("X'%X'", p)
		}
	}
	return QuoteMySQLString(string(p))
}
