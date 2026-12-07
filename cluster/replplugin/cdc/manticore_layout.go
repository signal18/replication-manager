// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/jmoiron/sqlx"
)

// One Manticore real-time table per partition of the index (CDC_CORE.md, "Sphinx and Manticore"):
// an index with a partitioning (partition_column, partition_period: a time period or a width, 25
// warehouses each) is written into <t>_<partition> real-time tables (<t>_p00000000000025), each
// row in its partition's, under a distributed table <t> listing them that the queries read (its
// tables searched in parallel, GROUP BY and SUM merged exactly). The init's lanes follow the
// partitions, so a part is one partition's rows and the 16 writers fill different tables: one
// real-time table took their REPLACEs nearly one at a time (40k rows/s, RapidSpace 07/12). A new
// partition adds its table and defines the distributed table again; the RAM chunks share a quarter
// of the app's memory over the partitions. ManticoreSingleTable, or an index without a
// partitioning: one real-time table <t>, as before.

// manticoreLayout is an index table's real-time tables on the app.
type manticoreLayout struct {
	// partitioned: one table per partition under a distributed <t>; false: one table <t>
	partitioned bool
	// parts: the partitions that have their table (partitioned)
	parts map[string]bool
	// body: the CREATE TABLE of a partition's table after its name (MakeTable); "" after a
	// restart: a new partition's table is then made LIKE an existing one
	body string
}

// manticorePartName: a partition's name as the partitioning writes it (p<start>)
var manticorePartName = regexp.MustCompile(`^p[0-9]+$`)

// manticorePartTable is the real-time table of partition p of index table t.
func manticorePartTable(t, p string) string { return t + "_" + p }

// tables are the real-time tables of t under l, sorted (t itself when not partitioned).
func (l *manticoreLayout) tables(t string) []string {
	if !l.partitioned {
		return []string{t}
	}
	out := make([]string, 0, len(l.parts))
	for p := range l.parts {
		out = append(out, manticorePartTable(t, p))
	}
	sort.Strings(out)
	return out
}

// manticoreDistributedDDL is the distributed table t over its real-time tables locals.
func manticoreDistributedDDL(t string, locals []string) string {
	var l []string
	for _, s := range locals {
		l = append(l, "local='"+s+"'")
	}
	return fmt.Sprintf("CREATE TABLE %s type='distributed' %s", t, strings.Join(l, " "))
}

// manticoreRTMemLimitMB is the rt_mem_limit of each of n real-time tables written into an app of
// memMB, set when it is not 0: one table 1/32 of the memory; one per partition, a quarter of it
// over them (25 partitions in 16 GB: 163 MB each, 4 GB of RAM chunks, each saved at twice its size
// at most), between Manticore's default (128 MB) and 2 GB. The default made a bulk init of 212M
// rows write dozens of 128 MB disk chunks, merged again and again by auto-optimize; a larger RAM
// chunk writes fewer, larger ones. 0 when the memory is unknown: Manticore's default.
func manticoreRTMemLimitMB(memMB, n int, partitioned bool, set int) int {
	if set > 0 {
		return set
	}
	if memMB <= 0 {
		return 0
	}
	if !partitioned {
		return min(max(memMB/32, 128), 2048)
	}
	return min(max(memMB/4/max(n, 1), 128), 2048)
}

func (m *Manticore) partitioningOf(t string) *partitioning {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.part[strings.ToLower(t)]
}

func (m *Manticore) setPartitioning(t string, p *partitioning) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.part == nil {
		m.part = map[string]*partitioning{}
	}
	if p == nil {
		delete(m.part, strings.ToLower(t))
		return
	}
	m.part[strings.ToLower(t)] = p
}

func (m *Manticore) setLayout(t string, l *manticoreLayout) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.layout == nil {
		m.layout = map[string]*manticoreLayout{}
	}
	m.layout[strings.ToLower(t)] = l
}

// layoutOf is t's layout, read from the app once (manticoreTablesOnApp): partitioned when t is a
// distributed table or a table of a partition exists, or when nothing is there yet and the index is
// to be partitioned; a changed setting applies when the table is made again (an init, a reload).
func (m *Manticore) layoutOf(ctx context.Context, conn *sqlx.Conn, t string) (*manticoreLayout, error) {
	m.mu.Lock()
	l, ok := m.layout[strings.ToLower(t)]
	m.mu.Unlock()
	if ok {
		return l, nil
	}
	typ, parts, err := manticoreTablesOnApp(ctx, conn, t)
	if err != nil {
		return nil, err
	}
	l = &manticoreLayout{parts: map[string]bool{}}
	for _, p := range parts {
		l.parts[p] = true
	}
	l.partitioned = typ == "distributed" || len(parts) > 0 || (typ == "" && !m.single && m.partitioningOf(t) != nil)
	m.setLayout(t, l)
	return l, nil
}

// manticoreTablesOnApp reads SHOW TABLES for t: its own type ("" none, rt, distributed) and the
// partitions of its partition tables (<t>_p<digits>).
func manticoreTablesOnApp(ctx context.Context, conn *sqlx.Conn, t string) (string, []string, error) {
	rows, err := conn.QueryContext(ctx, "SHOW TABLES LIKE '"+t+"%'")
	if err != nil {
		return "", nil, fmt.Errorf("SHOW TABLES LIKE '%s%%': %w", t, err)
	}
	defer rows.Close()
	names, _ := rows.Columns()
	typ := ""
	var parts []string
	for rows.Next() {
		vals := make([]interface{}, len(names))
		for i := range vals {
			vals[i] = new(string)
		}
		if err := rows.Scan(vals...); err != nil {
			return "", nil, err
		}
		name, kind := *vals[0].(*string), ""
		if len(vals) > 1 {
			kind = strings.ToLower(*vals[1].(*string))
		}
		if strings.EqualFold(name, t) {
			typ = kind
			continue
		}
		if p, ok := strings.CutPrefix(strings.ToLower(name), strings.ToLower(t)+"_"); ok && manticorePartName.MatchString(p) {
			parts = append(parts, p)
		}
	}
	if err := rows.Err(); err != nil {
		return "", nil, err
	}
	sort.Strings(parts)
	return typ, parts, nil
}

// ensurePartitions makes the tables of the partitions parts of t that have none yet: each made
// (from the CREATE TABLE MakeTable kept, or LIKE an existing partition's table after a restart),
// its merges held during an init, then the distributed table defined again over all of them and
// every table's rt_mem_limit set to its share (a quarter of the app's memory over the partitions).
func (m *Manticore) ensurePartitions(ctx context.Context, conn *sqlx.Conn, t string, l *manticoreLayout, parts []string) (string, error) {
	m.partMu.Lock()
	defer m.partMu.Unlock()
	var missing []string
	m.mu.Lock()
	for _, p := range parts {
		if !l.parts[p] {
			missing = append(missing, p)
		}
	}
	m.mu.Unlock()
	if len(missing) == 0 {
		return "", nil
	}
	sort.Strings(missing)
	existing := l.tables(t)
	n := len(existing) + len(missing)
	mem := manticoreRTMemLimitMB(m.memMB, n, true, m.rtMemMB)
	for _, p := range missing {
		pt := manticorePartTable(t, p)
		var q string
		switch {
		case l.body != "":
			q = withRTMemLimit("CREATE TABLE IF NOT EXISTS "+pt+" "+l.body, mem)
		case len(existing) > 0:
			q = "CREATE TABLE IF NOT EXISTS " + pt + " LIKE " + existing[0]
		default:
			return "", fmt.Errorf("index table %s: no definition for the table of its partition %s (no partition table to copy, made again by a reload)", t, p)
		}
		if _, err := conn.ExecContext(ctx, q); err != nil {
			return q, err
		}
		if m.isFresh(t) {
			if q, err := manticoreHoldMerges(ctx, conn, pt); err != nil {
				return q, err
			}
		} else if l.body == "" {
			// LIKE copies the table's options, an init's held merges included: given back
			q := fmt.Sprintf("ALTER TABLE %s optimize_cutoff='%d'", pt, manticoreCutoff)
			if _, err := conn.ExecContext(ctx, q); err != nil {
				return q, err
			}
		}
		m.mu.Lock()
		l.parts[p] = true
		m.mu.Unlock()
	}
	all := l.tables(t)
	for _, q := range []string{"DROP TABLE IF EXISTS " + t, manticoreDistributedDDL(t, all)} {
		if _, err := conn.ExecContext(ctx, q); err != nil {
			return q, err
		}
	}
	if mem > 0 {
		for _, pt := range all {
			q := fmt.Sprintf("ALTER TABLE %s rt_mem_limit='%dM'", pt, mem)
			if _, err := conn.ExecContext(ctx, q); err != nil {
				return q, err
			}
		}
	}
	return "", nil
}
