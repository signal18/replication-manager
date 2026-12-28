// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/plugins/replication/wire"
	"github.com/signal18/replication-manager/utils/dbhelper"
)

// A Manticore index is a distributed table <t> over real-time tables (CDC_CORE.md, "Sphinx and
// Manticore"): one per partition of the index's partitioning (partition_column, partition_period:
// a time period or a width, 25 warehouses each), or one ("all") for an index without one or with
// ManticoreSingleTable. The queries read <t>, its tables searched in parallel, GROUP BY and SUM
// merged exactly. The init's lanes follow the partitions, so a part is one partition's rows and
// the 16 writers fill different tables: one real-time table took their REPLACEs nearly one at a
// time (40k rows/s, a test host, 07/12).
//
// Every build is a version beside the live index (VersionTables, the core's lifecycle): the
// version is its own distributed table <t>_<uuid> over its own real-time tables
// <t>_<uuid>_<partition>, written from the version's sub-stream while <t> keeps applying the live
// stream; the switch redefines <t> over the version's tables in one statement (ALTER TABLE <t>
// local=...), so a reader sees the old tables or the new ones, never an empty or missing <t>; the
// version switched out keeps the old tables under <t>_<its uuid> until the core drops it. A new
// partition adds its table to its distributed table with the same one statement.

// manticoreAllPart: the one real-time table of an index written without partitions
const manticoreAllPart = "all"

// manticorePartName: a partition's name as the partitioning writes it (p<start>), or "all"
var manticorePartName = regexp.MustCompile(`^(p[0-9]+|all)$`)

// manticoreLayout is a logical table's tables on the app: a distributed table over real-time
// tables (one per partition), or a plain real-time table (an index made before versions: kept
// until the next build replaces it), or nothing yet.
type manticoreLayout struct {
	// kind: "distributed", "rt" (a plain real-time table of the logical name), "" none yet
	kind string
	// locals: each partition's real-time table (distributed)
	locals map[string]string
	// body: the CREATE TABLE of a partition's table after its name (MakeTable); "" after a
	// restart: a new partition's table is then made LIKE an existing one
	body string
}

// tables are the real-time tables of logical table t, sorted (t itself for a plain one).
func (l *manticoreLayout) tables(t string) []string {
	if l.kind == "rt" {
		return []string{t}
	}
	out := make([]string, 0, len(l.locals))
	for _, pt := range l.locals {
		out = append(out, pt)
	}
	sort.Strings(out)
	return out
}

// manticorePartOf is the partition of physical table pt of logical table t: the last part of
// its name after t_ that names a partition ("" none).
func manticorePartOf(t, pt string) string {
	rest, ok := strings.CutPrefix(strings.ToLower(pt), strings.ToLower(t)+"_")
	if !ok {
		return ""
	}
	parts := strings.Split(rest, "_")
	for i := len(parts) - 1; i >= 0; i-- {
		if manticorePartName.MatchString(parts[i]) {
			return parts[i]
		}
	}
	return ""
}

// manticorePartTableName is the name of a new real-time table of partition p of logical table t:
// <t>_<p>, and for the live table (no version uuid in its name) a stamp after it, so a table of
// an older layout still kept by a version switched out is never reused.
func manticorePartTableName(t, p string, live bool) string {
	if !live {
		return t + "_" + p
	}
	return t + "_" + p + "_v" + strconv.FormatInt(time.Now().UnixNano()/1e6, 36)
}

// manticoreLocalsDDL is the list of locals of a distributed table.
func manticoreLocalsDDL(locals []string) string {
	l := make([]string, 0, len(locals))
	for _, s := range locals {
		l = append(l, "local='"+s+"'")
	}
	return strings.Join(l, " ")
}

// manticoreRTMemLimitMB is the rt_mem_limit of each of n real-time tables written into an app of
// memMB, set when it is not 0: one table 1/32 of the memory; one per partition, an eighth of it
// over them, never over more than threads at the start (the partitions come one after the other:
// counted from the threads, the first tables do not take the whole budget), between Manticore's
// default (128 MB) and 2 GB. The RAM chunks of a version built beside the live index add to the
// live one's, each saved at up to twice its size, beside 16 writers' batches: a quarter of 16 GB
// over the first tables (2 GB each) took searchd past its 16 GB, OOM-killed (a test host, 07/12).
// The default made a bulk init of 212M rows write dozens of 128 MB disk chunks, merged again and
// again by auto-optimize; a larger RAM chunk writes fewer, larger ones. 0 when the memory is
// unknown: Manticore's default.
func manticoreRTMemLimitMB(memMB, n, threads int, partitioned bool, set int) int {
	if set > 0 {
		return set
	}
	if memMB <= 0 {
		return 0
	}
	if !partitioned {
		return min(max(memMB/32, 128), 2048)
	}
	return min(max(memMB/8/max(n, threads, 1), 128), 2048)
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
	if l == nil {
		delete(m.layout, strings.ToLower(t))
		return
	}
	m.layout[strings.ToLower(t)] = l
}

// partitioningFor is the partitioning of logical table t: its own (MakeTable), or the index's
// it is a version of (<index table>_<uuid>, Configure).
func (m *Manticore) partitioningFor(t string) *partitioning {
	if p := m.partitioningOf(t); p != nil {
		return p
	}
	if i := strings.LastIndex(t, "_"); i > 0 {
		return m.partitioningOf(t[:i])
	}
	return nil
}

// layoutOf is t's layout, read from the app once (manticoreTableOnApp) and kept up to date by
// this process (MakeTable, ensurePartition, the version operations).
func (m *Manticore) layoutOf(ctx context.Context, conn *sqlx.Conn, t string) (*manticoreLayout, error) {
	m.mu.Lock()
	l, ok := m.layout[strings.ToLower(t)]
	m.mu.Unlock()
	if ok {
		return l, nil
	}
	kind, locals, err := manticoreTableOnApp(ctx, conn, t)
	if err != nil {
		return nil, err
	}
	l = &manticoreLayout{kind: kind, locals: map[string]string{}}
	for _, pt := range locals {
		if p := manticorePartOf(t, pt); p != "" {
			l.locals[p] = pt
		}
	}
	m.setLayout(t, l)
	return l, nil
}

// manticoreTableOnApp is t's kind on the app ("" none, "rt", "distributed", ...) and, for a
// distributed table, its local tables (DESC lists them as its agents).
func manticoreTableOnApp(ctx context.Context, conn *sqlx.Conn, t string) (string, []string, error) {
	kinds, err := manticoreTables(ctx, conn, t)
	if err != nil {
		return "", nil, err
	}
	kind := kinds[strings.ToLower(t)]
	if kind != "distributed" {
		return kind, nil, nil
	}
	locals, err := manticoreLocals(ctx, conn, t)
	return kind, locals, err
}

// manticoreTables are the tables named like prefix% and their kind, names lowered.
func manticoreTables(ctx context.Context, conn *sqlx.Conn, prefix string) (map[string]string, error) {
	rows, err := conn.QueryContext(ctx, "SHOW TABLES LIKE '"+prefix+"%'")
	if err != nil {
		return nil, fmt.Errorf("SHOW TABLES LIKE '%s%%': %w", prefix, err)
	}
	defer rows.Close()
	names, _ := rows.Columns()
	out := map[string]string{}
	for rows.Next() {
		vals := make([]interface{}, len(names))
		for i := range vals {
			vals[i] = new(string)
		}
		if err := rows.Scan(vals...); err != nil {
			return nil, err
		}
		kind := ""
		if len(vals) > 1 {
			kind = strings.ToLower(*vals[1].(*string))
		}
		out[strings.ToLower(*vals[0].(*string))] = kind
	}
	return out, rows.Err()
}

// manticoreLocals are the local tables of distributed table t (DESC: Agent, Type local).
func manticoreLocals(ctx context.Context, conn *sqlx.Conn, t string) ([]string, error) {
	rows, err := conn.QueryContext(ctx, "DESC "+t)
	if err != nil {
		return nil, fmt.Errorf("DESC %s: %w", t, err)
	}
	defer rows.Close()
	names, _ := rows.Columns()
	var out []string
	for rows.Next() {
		vals := make([]interface{}, len(names))
		for i := range vals {
			vals[i] = new(string)
		}
		if err := rows.Scan(vals...); err != nil {
			return nil, err
		}
		if len(vals) > 1 && strings.EqualFold(*vals[1].(*string), "local") {
			out = append(out, *vals[0].(*string))
		}
	}
	sort.Strings(out)
	return out, rows.Err()
}

// defineDistributed makes t the distributed table over locals in one statement: ALTER when t is
// one already (a reader sees the former tables or these, never a missing t), else CREATE (a plain
// real-time table of the name, from before the versions, dropped first: the one time a reader
// can miss t).
func defineDistributed(ctx context.Context, conn *sqlx.Conn, t, kind string, locals []string) ([]string, error) {
	var ran []string
	if len(locals) == 0 {
		return nil, fmt.Errorf("distributed table %s over no table", t)
	}
	if kind == "distributed" {
		q := "ALTER TABLE " + t + " " + manticoreLocalsDDL(locals)
		_, err := conn.ExecContext(ctx, q)
		return append(ran, q), err
	}
	if kind != "" {
		q := "DROP TABLE IF EXISTS " + t
		if _, err := conn.ExecContext(ctx, q); err != nil {
			return append(ran, q), err
		}
		ran = append(ran, q)
	}
	q := "CREATE TABLE " + t + " type='distributed' " + manticoreLocalsDDL(locals)
	_, err := conn.ExecContext(ctx, q)
	return append(ran, q), err
}

// ensurePartitions makes the real-time tables of the partitions parts of logical table t that
// have none yet: each made (from the CREATE TABLE MakeTable kept, or LIKE an existing one after a
// restart), its merges held during an init, then t defined over all of them in one statement and
// each table's rt_mem_limit set to its share (a quarter of the app's memory over the partitions).
func (m *Manticore) ensurePartitions(ctx context.Context, conn *sqlx.Conn, t string, l *manticoreLayout, parts []string) (string, error) {
	m.partMu.Lock()
	defer m.partMu.Unlock()
	var missing []string
	m.mu.Lock()
	for _, p := range parts {
		if l.locals[p] == "" {
			missing = append(missing, p)
		}
	}
	m.mu.Unlock()
	if len(missing) == 0 {
		return "", nil
	}
	sort.Strings(missing)
	existing := l.tables(t)
	if l.kind == "rt" {
		existing = nil
	}
	partitioned := len(missing) > 1 || missing[0] != manticoreAllPart
	mem := manticoreRTMemLimitMB(m.memMB, len(existing)+len(missing), m.threads, partitioned, m.rtMemMB)
	live := !versionSuffixed(t)
	for _, p := range missing {
		pt := manticorePartTableName(t, p, live)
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
		l.locals[p] = pt
		m.mu.Unlock()
	}
	all := l.tables(t)
	if l.kind == "rt" {
		all = nil
		for _, pt := range l.locals {
			all = append(all, pt)
		}
		sort.Strings(all)
	}
	ran, err := defineDistributed(ctx, conn, t, l.kind, all)
	if err != nil {
		return strings.Join(ran, "; "), err
	}
	l.kind = "distributed"
	if mem > 0 && partitioned {
		for _, pt := range all {
			q := fmt.Sprintf("ALTER TABLE %s rt_mem_limit='%dM'", pt, mem)
			if _, err := conn.ExecContext(ctx, q); err != nil {
				return q, err
			}
		}
	}
	return "", nil
}

// versionSuffixed: t is a version's table, <index table>_<32 hex digits>.
func versionSuffixed(t string) bool {
	i := strings.LastIndex(t, "_")
	return i > 0 && manticoreUUID.MatchString(t[i+1:])
}

var manticoreUUID = regexp.MustCompile(`^[0-9a-f]{32}$`)

// The version operations (VersionTables): the core versions a Manticore index as a store's, the
// destination running them on its own connection (the app's pool, Configure).

func (m *Manticore) versionConn(ctx context.Context) (*sqlx.Conn, error) {
	m.mu.Lock()
	db := m.db
	m.mu.Unlock()
	if db == nil {
		return nil, fmt.Errorf("the Manticore app: no connection (not configured)")
	}
	return connectBounded(ctx, db)
}

// TableExists is VersionTables: a table of the name, distributed or real-time.
func (m *Manticore) TableExists(ctx context.Context, _, table string) (bool, error) {
	conn, err := m.versionConn(ctx)
	if err != nil {
		return false, err
	}
	defer conn.Close()
	kinds, err := manticoreTables(ctx, conn, table)
	if err != nil {
		return false, err
	}
	return kinds[strings.ToLower(table)] != "", nil
}

// TablesWithSuffix is VersionTables: the logical tables (distributed, or a plain real-time one)
// whose name ends with suffix (a version's: _<uuid>).
func (m *Manticore) TablesWithSuffix(ctx context.Context, _, suffix string) ([]string, error) {
	conn, err := m.versionConn(ctx)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	kinds, err := manticoreTables(ctx, conn, "")
	if err != nil {
		return nil, err
	}
	var out []string
	for name := range kinds {
		if strings.HasSuffix(name, strings.ToLower(suffix)) {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out, nil
}

// DropTable is VersionTables: the logical table dropped (dropLogical).
func (m *Manticore) DropTable(ctx context.Context, _, table string) (string, error) {
	conn, err := m.versionConn(ctx)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	q, err := dropLogical(ctx, conn, table, false)
	m.setLayout(table, nil)
	return q, err
}

// dropLogical drops logical table t: its distributed table and its real-time tables that no other
// distributed table lists (a switch handed them over), or a plain real-time table of the name;
// leftovers too (its partitions' tables <t>_..._<partition> no distributed table lists: a build
// stopped between a table and its distributed table's definition, a layout from before versions).
func dropLogical(ctx context.Context, conn *sqlx.Conn, t string, leftovers bool) (string, error) {
	kinds, err := manticoreTables(ctx, conn, "")
	if err != nil {
		return "", err
	}
	lt := strings.ToLower(t)
	held := map[string]bool{}
	var mine []string
	names := make([]string, 0, len(kinds))
	for name := range kinds {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if kinds[name] != "distributed" {
			continue
		}
		ls, err := manticoreLocals(ctx, conn, name)
		if err != nil {
			return "", err
		}
		for _, l := range ls {
			if name == lt {
				mine = append(mine, strings.ToLower(l))
			} else {
				held[strings.ToLower(l)] = true
			}
		}
	}
	var drops []string
	if kinds[lt] != "" {
		drops = append(drops, lt)
	}
	for _, l := range mine {
		if !held[l] {
			drops = append(drops, l)
		}
	}
	if leftovers {
		for _, name := range names {
			if kinds[name] == "distributed" || held[name] || slices.Contains(drops, name) || manticorePartOf(lt, name) == "" {
				continue
			}
			// a version's own tables (<t>_<uuid>_<p>) belong to that version: not t's leftovers
			if rest := strings.TrimPrefix(name, lt+"_"); versionSuffixed(lt + "_" + strings.SplitN(rest, "_", 2)[0]) {
				continue
			}
			drops = append(drops, name)
		}
	}
	var ran []string
	for _, d := range drops {
		q := "DROP TABLE IF EXISTS " + d
		ran = append(ran, q)
		if _, err := conn.ExecContext(ctx, q); err != nil {
			return strings.Join(ran, "; "), err
		}
	}
	return strings.Join(ran, "; "), nil
}

// RenameTables is VersionTables: each To takes the real-time tables From had (the core's switch:
// the front to <t>_<its uuid>, the version to the front), each distributed table defined in one
// statement (ALTER on the front: a reader sees the former tables or the version's, never a missing
// <t>), then the distributed tables left with no name of theirs dropped (their real-time tables
// handed over). A From that is a plain real-time table (before versions) has no tables to hand:
// its To is not made, and the front it was is replaced.
func (m *Manticore) RenameTables(ctx context.Context, _ string, renames []dbhelper.TableRename) (string, error) {
	conn, err := m.versionConn(ctx)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	kinds, err := manticoreTables(ctx, conn, "")
	if err != nil {
		return "", err
	}
	locals := map[string][]string{}
	for _, r := range renames {
		if kinds[strings.ToLower(r.From)] == "distributed" {
			if locals[r.From], err = manticoreLocals(ctx, conn, r.From); err != nil {
				return "", err
			}
		}
	}
	var ran []string
	tos := map[string]bool{}
	for _, r := range renames {
		tos[strings.ToLower(r.To)] = true
		if len(locals[r.From]) == 0 {
			continue
		}
		qs, err := defineDistributed(ctx, conn, r.To, kinds[strings.ToLower(r.To)], locals[r.From])
		ran = append(ran, qs...)
		if err != nil {
			return strings.Join(ran, "; "), err
		}
		kinds[strings.ToLower(r.To)] = "distributed"
		m.setLayout(r.To, nil)
	}
	for _, r := range renames {
		if tos[strings.ToLower(r.From)] || kinds[strings.ToLower(r.From)] != "distributed" {
			continue
		}
		q := "DROP TABLE IF EXISTS " + r.From
		ran = append(ran, q)
		if _, err := conn.ExecContext(ctx, q); err != nil {
			return strings.Join(ran, "; "), err
		}
		m.setLayout(r.From, nil)
	}
	return strings.Join(ran, "; "), nil
}

// SpaceForVersion is VersionTables: a version of a Manticore index is as large as the live one,
// built beside it on the app's disk. Its SQL does not tell the free space: the app's disk
// (wire.Config.TargetDiskMB, prov-app-disk-size) less what its tables hold (SHOW TABLE ... STATUS
// disk_bytes of each real-time table) must take the live table's size and a tenth more, else the
// build waits with the reason (the version's state, checked again each turn), as on a SQL target.
// "" when it cannot tell (the app's disk unknown, no live table yet, the app not answering). A
// version built on a full app failed every part past the disk's end, searchd's binlog refused (a
// 4 GB app for a 24M-row index, 08/12).
func (m *Manticore) SpaceForVersion(ctx context.Context, _, table string) string {
	m.mu.Lock()
	diskMB := m.diskMB
	m.mu.Unlock()
	if diskMB <= 0 {
		return ""
	}
	conn, err := m.versionConn(ctx)
	if err != nil {
		return ""
	}
	defer conn.Close()
	kinds, err := manticoreTables(ctx, conn, "")
	if err != nil {
		return ""
	}
	live := map[string]bool{}
	switch kinds[strings.ToLower(table)] {
	case "":
		return "" // no live table: its size unknown
	case "distributed":
		locals, err := manticoreLocals(ctx, conn, table)
		if err != nil {
			return ""
		}
		for _, l := range locals {
			live[strings.ToLower(l)] = true
		}
	default:
		live[strings.ToLower(table)] = true
	}
	var used, size int64
	for name, kind := range kinds {
		if kind == "distributed" || kind == "template" {
			continue // no data of its own
		}
		b, err := manticoreDiskBytes(ctx, conn, name)
		if err != nil {
			return ""
		}
		used += b
		if live[name] {
			size += b
		}
	}
	if size == 0 {
		return ""
	}
	need := size + size/10
	free := int64(diskMB)<<20 - used
	if free < need {
		return fmt.Sprintf("its app needs %d MB free for a second copy of %s, %d MB free of its %d MB disk (prov-app-disk-size, its tables hold %d MB): grow the app's disk", need>>20, table, max(free, 0)>>20, diskMB, used>>20)
	}
	return ""
}

// manticoreDiskBytes is the disk_bytes of table t (SHOW TABLE t STATUS).
func manticoreDiskBytes(ctx context.Context, conn *sqlx.Conn, t string) (int64, error) {
	rows, err := conn.QueryContext(ctx, "SHOW TABLE "+t+" STATUS")
	if err != nil {
		return 0, fmt.Errorf("SHOW TABLE %s STATUS: %w", t, err)
	}
	defer rows.Close()
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return 0, err
		}
		if strings.EqualFold(k, "disk_bytes") {
			n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
			if err != nil {
				return 0, fmt.Errorf("SHOW TABLE %s STATUS: disk_bytes %q: %w", t, v, err)
			}
			return n, nil
		}
	}
	return 0, rows.Err()
}

// manticoreVersionDB opens the app's pool the version operations use.
func manticoreVersionDB(cfg wire.Config) (*sqlx.DB, error) {
	if cfg.Target.Host == "" {
		return nil, nil
	}
	return appTargetDB(cfg)
}
