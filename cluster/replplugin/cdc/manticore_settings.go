// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/jmoiron/sqlx"
)

// The load settings of a Manticore table given back, crash-safe (CDC_CORE.md, "Sphinx and
// Manticore"): a table made for an init holds its merges (optimize_cutoff = manticoreInitCutoff)
// until InitFinished gives them back; an init cut (a stop, a kill, a crash, a reload that
// superseded it) left them held for good: 45 disk chunks of a 131M-row table never merged (a test
// host, 08/12). The first write of a table outside an init (no InitTableMarker for it: a live
// checkpoint, a version's catch-up) in this process reads its tables' settings and gives back
// what an init left: the merges (optimize_cutoff, one OPTIMIZE in the background) and a RAM chunk
// above its share of the app's memory (rt_mem_limit, a table made before the budget); read from
// the table, never from this process's memory, so a restart after a crash finds them.

var (
	manticoreCutoffRe = regexp.MustCompile(`optimize_cutoff='?([0-9]+)'?`)
	manticoreMemRe    = regexp.MustCompile(`rt_mem_limit='?([0-9]+)'?`)
)

// manticoreTableSettings reads a table's optimize_cutoff and rt_mem_limit (bytes) from SHOW CREATE
// TABLE; 0 when it states none.
func manticoreTableSettings(ctx context.Context, conn *sqlx.Conn, table string) (cutoff int, memBytes int64, err error) {
	rows, err := conn.QueryContext(ctx, "SHOW CREATE TABLE "+table)
	if err != nil {
		return 0, 0, fmt.Errorf("SHOW CREATE TABLE %s: %w", table, err)
	}
	defer rows.Close()
	names, _ := rows.Columns()
	ddl := ""
	for rows.Next() {
		vals := make([]interface{}, len(names))
		for i := range vals {
			vals[i] = new(string)
		}
		if err := rows.Scan(vals...); err != nil {
			return 0, 0, err
		}
		ddl = *vals[len(vals)-1].(*string)
	}
	if err := rows.Err(); err != nil {
		return 0, 0, err
	}
	if m := manticoreCutoffRe.FindStringSubmatch(ddl); m != nil {
		cutoff, _ = strconv.Atoi(m[1])
	}
	if m := manticoreMemRe.FindStringSubmatch(ddl); m != nil {
		memBytes, _ = strconv.ParseInt(m[1], 10, 64)
	}
	return cutoff, memBytes, nil
}

// restoreLoadSettings gives back, once per table in this process, what a cut init left on the
// real-time tables of table (see above); never for a table in its init (fresh).
func (m *Manticore) restoreLoadSettings(ctx context.Context, conn *sqlx.Conn, table string, layout *manticoreLayout) (string, error) {
	if m.isFresh(table) {
		return "", nil
	}
	k := strings.ToLower(table)
	m.mu.Lock()
	done := m.restored[k]
	m.mu.Unlock()
	if done {
		return "", nil
	}
	tables := layout.tables(table)
	partitioned := len(tables) > 1 || (len(tables) == 1 && manticorePartOf(table, tables[0]) != manticoreAllPart && layout.kind != "rt")
	share := int64(manticoreRTMemLimitMB(m.memMB, len(tables), m.threads, partitioned, m.rtMemMB)) << 20
	for _, t := range tables {
		cutoff, mem, err := manticoreTableSettings(ctx, conn, t)
		if err != nil {
			return "", err
		}
		if cutoff == manticoreInitCutoff {
			if q, err := manticoreEndInitMerge(ctx, conn, t); err != nil {
				return q, err
			}
		}
		if share > 0 && mem > share {
			q := fmt.Sprintf("ALTER TABLE %s rt_mem_limit='%dM'", t, share>>20)
			if _, err := conn.ExecContext(ctx, q); err != nil {
				return q, err
			}
		}
	}
	m.mu.Lock()
	if m.restored == nil {
		m.restored = map[string]bool{}
	}
	m.restored[k] = true
	m.mu.Unlock()
	return "", nil
}
