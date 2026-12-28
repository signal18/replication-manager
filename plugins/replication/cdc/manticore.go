// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/plugins/replication/wire"
)

// Manticore is the destination of repl-mariadb-manticore-cdc: an index (index mode) written into
// a Manticore real-time table over its MySQL protocol (SphinxQL), the table named after the
// index's slave_table (Manticore has no schemas). Its document id is the index's
// replication_manager_doc_id (docid.go), so an index without it is refused. The apply deletes the
// rows the changed source keys reach (DELETE ... WHERE on their attributes), then REPLACEs the
// rows re-queried by id: a checkpoint applied twice gives the same table, so the position is the
// reader's applied record (no Positioner: Manticore commits no position with the rows). Before
// a REPLACE, the ids are looked up: one held by another key is a collision, reported (WARN0376)
// and not written, the row already there kept (CDC_CORE.md, "Sphinx and Manticore").
type Manticore struct {
	mu     sync.Mutex
	cols   map[string][]manticoreColumn // a table's columns, id excluded, in the rows' order
	order  map[string][]string          // the rows' column order of each table (ColumnOrderer)
	report func([]string)
	// memMB: the memory of the app the table is written into (Configure), its rt_mem_limit's base
	memMB int
	// diskMB: the disk of the app (Configure, wire.Config.TargetDiskMB), 0 unknown: the room for a
	// version is checked against it (SpaceForVersion)
	diskMB int
	// tags: the target's configurator tags (Configure, wire.Config.TargetTags), the DDL of the tables
	// MakeTable makes (manticoreDDL)
	tags []string
	// db: the app's pool the version operations run on (VersionTables, Configure)
	db *sqlx.DB
	// single, rtMemMB: one real-time table per index instead of one per partition
	// (ManticoreSingleTable), each table's rt_mem_limit (0: from memMB)
	single  bool
	rtMemMB int
	// threads: the writers (Configure), the least number of partitions a RAM chunk budget is
	// shared by
	threads int
	// part: each index table's partitioning (Configure, MakeTable), nil none
	part map[string]*partitioning
	// layout: each index table's real-time tables as found on the app (manticore_layout.go)
	layout map[string]*manticoreLayout
	// partMu: one partition table made at a time (its distributed table defined again after it)
	partMu sync.Mutex
	// restored: the tables whose load settings this process gave back (restoreLoadSettings)
	restored map[string]bool
	// fresh: the tables this process made (or emptied) for an init and not finished yet: their
	// batches are written without the id lookup, the init's end checks the count (InitFinished)
	fresh map[string]bool
	// scales: the decimal columns of each table and their scale, written as integers of
	// value * 10^scale (Manticore has no exact decimal: its float is 32 bits)
	scales map[string]map[string]int
}

// SetColumnScales is ColumnScaler: the scale of each decimal column of table, from the source's
// description at the plugin's start (MakeTable also sets them from the index's columns).
func (m *Manticore) SetColumnScales(table string, scales map[string]int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.scales == nil {
		m.scales = map[string]map[string]int{}
	}
	t := map[string]int{}
	for c, sc := range scales {
		t[strings.ToLower(c)] = sc
	}
	m.scales[strings.ToLower(table)] = t
	delete(m.cols, strings.ToLower(table))
}

// Configure is Configurable: the app's memory sizes the RT tables' rt_mem_limit; each index's
// partitioning makes its real-time tables, one per partition (unless ManticoreSingleTable).
func (m *Manticore) Configure(cfg wire.Config) {
	m.memMB = cfg.TargetMemoryMB
	m.diskMB = cfg.TargetDiskMB
	m.tags = append([]string(nil), cfg.TargetTags...)
	m.single = cfg.ManticoreSingleTable
	m.rtMemMB = cfg.ManticoreRTMemLimitMB
	m.threads = threadsOf(cfg.Threads)
	if m.db == nil {
		if db, err := manticoreVersionDB(cfg); err == nil && db != nil {
			m.db = db
		}
	}
	for _, idx := range cfg.Indexes {
		if p, err := newPartitioning(idx); err == nil && p != nil && idx.Table != "" {
			m.setPartitioning(idx.Table, p)
		}
	}
}

// MarkInitTable is InitTableMarker: table is loaded by its init (the core's tracked state), so its
// batches go without the id lookup and the key deletes, as in the process that made it.
func (m *Manticore) MarkInitTable(table string) { m.setFresh(table, true) }

func (m *Manticore) isFresh(table string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.fresh[strings.ToLower(table)]
}

func (m *Manticore) setFresh(table string, on bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fresh == nil {
		m.fresh = map[string]bool{}
	}
	if on {
		m.fresh[strings.ToLower(table)] = true
	} else {
		delete(m.fresh, strings.ToLower(table))
	}
}

// InitFinished is InitFinisher: an init written without the id lookup is checked here, one
// document per row it applied; fewer is two keys under one id (a collision): reported (WARN0376)
// and an error, the index fails with its state. Unknown rows (the process restarted during the
// init, its batches since looked up one by one) leave the core's distinct-id check alone. The
// lookups come back for the checkpoints after.
func (m *Manticore) InitFinished(ctx context.Context, conn *sqlx.Conn, table string, rows int64, known bool) error {
	fresh := m.isFresh(table)
	m.setFresh(table, false)
	// the merges held during the init (MakeTable): back to Manticore's merging, then one merge
	// now, in the background (whatever the init's process: idempotent)
	layout, err := m.layoutOf(ctx, conn, table)
	if err != nil {
		return err
	}
	tables := layout.tables(table)
	for _, t := range tables {
		if q, err := manticoreEndInitMerge(ctx, conn, t); err != nil {
			return fmt.Errorf("%s: %w", q, err)
		}
	}
	if !fresh || !known {
		return nil
	}
	var n int64
	if len(tables) == 0 {
		// partitioned, no row written: no table yet
	} else if err := conn.QueryRowxContext(ctx, "SELECT COUNT(*) FROM "+table).Scan(&n); err != nil {
		return fmt.Errorf("the documents of %s after its init: %w", table, err)
	}
	if n != rows {
		msg := fmt.Sprintf("index table %s: its init applied %d rows and holds %d documents: %d rows share a document id with another key (a collision), written over", table, rows, n, rows-n)
		if m.report != nil {
			m.report([]string{msg})
		}
		return fmt.Errorf("%s", msg)
	}
	return nil
}

// manticoreInitCutoff is the optimize_cutoff of a table during its init: so high that
// auto-optimize never merges its disk chunks while it loads (the 212M-row init fell from 63,000 to
// 34,000 rows/s as the merges of the growing table took Manticore's cores); manticoreCutoff is the
// one given back after it (Manticore's default is twice its cores: 16 cores), then one OPTIMIZE.
const (
	manticoreInitCutoff = 100000
	manticoreCutoff     = 32
)

// manticoreHoldMerges stops the merges of table's disk chunks for its init.
func manticoreHoldMerges(ctx context.Context, conn *sqlx.Conn, table string) (string, error) {
	q := fmt.Sprintf("ALTER TABLE %s optimize_cutoff='%d'", table, manticoreInitCutoff)
	_, err := conn.ExecContext(ctx, q)
	return q, err
}

// manticoreEndInitMerge gives table its merges back and merges its chunks once, in the background.
func manticoreEndInitMerge(ctx context.Context, conn *sqlx.Conn, table string) (string, error) {
	for _, q := range []string{
		fmt.Sprintf("ALTER TABLE %s optimize_cutoff='%d'", table, manticoreCutoff),
		fmt.Sprintf("OPTIMIZE TABLE %s OPTION cutoff=%d", table, manticoreCutoff),
	} {
		if _, err := conn.ExecContext(ctx, q); err != nil {
			return q, err
		}
	}
	return "", nil
}

// SetColumnOrder is ColumnOrderer: Manticore's DESC lists the full-text fields first, the rows
// come in the index's order; describe puts DESC's columns in this order.
func (m *Manticore) SetColumnOrder(table string, columns []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.order == nil {
		m.order = map[string][]string{}
	}
	m.order[strings.ToLower(table)] = append([]string(nil), columns...)
	delete(m.cols, strings.ToLower(table))
}

type manticoreColumn struct {
	name, typ string
	// scale: a decimal column written as an integer of value * 10^scale (0: not a decimal)
	scale int
}

func (*Manticore) Name() string            { return "manticore" }
func (*Manticore) Refuse(TableDesc) string { return "" }
func (*Manticore) Session() []string       { return nil }
func (*Manticore) Create(context.Context, *sqlx.Conn, TableDesc) error {
	return nil
}

// PartitionsItsTables is PartitionOwner: an index is a distributed table over one real-time
// table per partition (manticore_layout.go), made by the destination, not a MariaDB PARTITION BY
// RANGE.
func (*Manticore) PartitionsItsTables() bool { return true }

// SplitsInitRows is InitRowsSplitter: a REPLACE by document id is independent of the others, so
// an init's part is applied by several workers (the apply of one part on one session left the
// plugin on one core, about 9,400 rows/s, with Manticore nearly idle).
func (*Manticore) SplitsInitRows() bool { return true }

// DeletesBySourceKey: the micro checkpoints carry the changed source keys, the rows they reach
// deleted by their attributes (the core cannot look destination keys up in SQL on Manticore).
func (*Manticore) DeletesBySourceKey() bool { return true }

func (m *Manticore) SetCollisionReport(f func([]string)) { m.report = f }

// RefuseEngine: Manticore writes its own tables, target_engine manticore (or none).
func (*Manticore) RefuseEngine(engine string) string {
	if engine == "" || strings.EqualFold(engine, "manticore") {
		return ""
	}
	return fmt.Sprintf("target_engine %s: the Manticore destination writes Manticore real-time tables only", engine)
}

var manticoreName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// manticoreType is the Manticore type of a MariaDB column type: integers bigint (uint for an
// unsigned type that fits 32 bits: Manticore's int), decimals and floats float, dates timestamp, strings a
// full-text field that is also a string attribute (searchable and groupable), JSON json; "" for
// a type it does not take.
func manticoreType(mariadb string) string {
	t := strings.ToLower(strings.TrimSpace(mariadb))
	unsigned := strings.Contains(t, "unsigned")
	base := t
	if i := strings.IndexAny(base, "( "); i >= 0 {
		base = base[:i]
	}
	switch base {
	case "tinyint", "smallint", "mediumint", "int", "integer":
		if unsigned {
			return "int"
		}
		return "bigint"
	case "bigint", "year":
		return "bigint"
	case "decimal", "numeric":
		// exact: an integer of value * 10^scale (manticoreScale); Manticore's float is 32 bits,
		// a SUM of amounts in it is wrong past a few cents
		return "bigint"
	case "float", "double", "real":
		return "float"
	case "date", "datetime", "timestamp":
		return "timestamp"
	case "char", "varchar", "tinytext", "text", "mediumtext", "longtext", "enum", "set":
		return "string attribute indexed"
	case "json":
		return "json"
	}
	return ""
}

// The Manticore DDL tags (prov-manticore-tags, CONFIGURATOR_TYPES.md step 3), applied to the tables
// of a new version: rowwise (row-wise attribute storage; columnar, the default, its exclusive
// alternative), notextsearch (strings attributes only, no full-text field), nofastfetch (no copy of
// the columnar attributes in the docstore, fast_fetch='0': the .spds of a columnar table is that
// copy, 9 GB of a 177-chunk index), compression (docstore_compression='lz4hc'). nosecondary and
// stored were dropped (08/12): Manticore 32.1.3 builds the secondary indexes whatever the option,
// and a stored text field cannot be filtered on.
const (
	ManticoreTagRowwise      = "rowwise"
	ManticoreTagColumnar     = "columnar"
	ManticoreTagNoTextSearch = "notextsearch"
	ManticoreTagNoFastFetch  = "nofastfetch"
	ManticoreTagCompression  = "compression"
)

// manticoreDDLOptions are the DDL settings the tags give (defaults: columnar, strings full-text
// indexed, fast fetch, the docstore's default compression).
type manticoreDDLOptions struct {
	rowwise, noText, noFastFetch, lz4hc bool
}

func manticoreOptionsOf(tags []string) manticoreDDLOptions {
	return manticoreDDLOptions{
		rowwise:     hasTag(tags, ManticoreTagRowwise) && !hasTag(tags, ManticoreTagColumnar),
		noText:      hasTag(tags, ManticoreTagNoTextSearch),
		noFastFetch: hasTag(tags, ManticoreTagNoFastFetch),
		lz4hc:       hasTag(tags, ManticoreTagCompression),
	}
}

// DDLSignature is DDLTagged.
func (m *Manticore) DDLSignature(tags []string) string {
	o := manticoreOptionsOf(tags)
	engine, text, fetch, comp := "engine=columnar", "text=indexed", "fast_fetch=1", "docstore=lz4"
	if o.rowwise {
		engine, fetch = "engine=rowwise", "fast_fetch=-"
	} else if o.noFastFetch {
		fetch = "fast_fetch=0"
	}
	if o.noText {
		text = "text=none"
	}
	if o.lz4hc {
		comp = "docstore=lz4hc"
	}
	return ddlSigOf(engine, text, fetch, comp)
}

// manticoreDDL is the CREATE TABLE of e: the document id is Manticore's id, every other column
// an attribute or field of its type, columnar storage (an analytic index) unless the tags say
// otherwise (manticoreOptionsOf).
func manticoreDDL(e wire.SchemaElement, tags []string) (string, error) {
	o := manticoreOptionsOf(tags)
	if !manticoreName.MatchString(e.Table) {
		return "", fmt.Errorf("table %q: a Manticore table name is letters, digits and _", e.Table)
	}
	if e.Mode == wire.IndexModeTable {
		return "", fmt.Errorf("the Manticore destination takes an index of a query, not a table copy")
	}
	if len(e.Columns) == 0 || e.Columns[len(e.Columns)-1].Name != wire.DocIDColumn {
		return "", fmt.Errorf("the index has no document id (doc_id off): Manticore needs it as its document id, set doc_id on")
	}
	var defs []string
	for _, c := range e.Columns[:len(e.Columns)-1] {
		if strings.EqualFold(c.Name, "id") {
			return "", fmt.Errorf("column id: reserved for Manticore's document id, give it another alias in the query")
		}
		if !manticoreName.MatchString(c.Name) {
			return "", fmt.Errorf("column %q: a Manticore name is letters, digits and _", c.Name)
		}
		mt := manticoreType(c.Type)
		if mt == "" {
			return "", fmt.Errorf("column %s: Manticore has no type for %s, cast it in the query", c.Name, c.Type)
		}
		if o.noText {
			mt = strings.TrimSuffix(mt, " indexed")
		}
		if o.noFastFetch && !o.rowwise {
			mt += " fast_fetch='0'"
		}
		defs = append(defs, c.Name+" "+mt)
	}
	engine := "columnar"
	if o.rowwise {
		engine = "rowwise"
	}
	opts := ""
	if o.lz4hc {
		opts = " docstore_compression='lz4hc'"
	}
	return fmt.Sprintf("CREATE TABLE %s (%s) engine='%s'%s", e.Table, strings.Join(defs, ", "), engine, opts), nil
}

// withRTMemLimit adds the table option rt_mem_limit to a CREATE TABLE (0: Manticore's default).
func withRTMemLimit(ddl string, mb int) string {
	if mb <= 0 {
		return ddl
	}
	return ddl + fmt.Sprintf(" rt_mem_limit='%dM'", mb)
}

// MakeTable is TableMaker: the logical table of e (the index's, or a version's <t>_<uuid> beside
// the live one: VersionTables) made for an init: what is there under its name dropped
// (dropLogical: its distributed table and its own real-time tables, never a table another
// distributed table lists), then nothing made yet: each partition's real-time table (or the one
// "all" table) is made with its first rows under the distributed table of its name
// (ensurePartitions).
func (m *Manticore) MakeTable(ctx context.Context, conn *sqlx.Conn, e wire.SchemaElement) error {
	ddl, err := manticoreDDL(e, m.tags)
	if err != nil {
		return err
	}
	p, err := newPartitioning(wire.Index{Name: e.Table, PartitionColumn: e.PartitionColumn, PartitionPeriod: e.PartitionPeriod})
	if err != nil {
		return err
	}
	if p != nil && m.single {
		p = nil
	}
	m.setPartitioning(e.Table, p)
	scales := map[string]int{}
	for _, c := range e.Columns {
		if sc, ok := manticoreScale(c.Type); ok {
			scales[c.Name] = sc
		}
	}
	m.SetColumnScales(e.Table, scales)
	m.forget(e.Table)
	// made for an init: its batches go without the id lookup until InitFinished
	m.setFresh(e.Table, true)
	if _, err := dropLogical(ctx, conn, e.Table, true); err != nil {
		return err
	}
	// the columns known from e (no table to describe until a partition's is made)
	cols := make([]manticoreColumn, 0, len(e.Columns)-1)
	for _, c := range e.Columns[:len(e.Columns)-1] {
		cols = append(cols, manticoreColumn{name: c.Name, typ: strings.Fields(manticoreType(c.Type))[0], scale: scales[c.Name]})
	}
	m.mu.Lock()
	if m.cols == nil {
		m.cols = map[string][]manticoreColumn{}
	}
	m.cols[strings.ToLower(e.Table)] = cols
	m.mu.Unlock()
	m.setLayout(e.Table, &manticoreLayout{locals: map[string]string{}, body: strings.TrimPrefix(ddl, "CREATE TABLE "+e.Table+" ")})
	return nil
}

func (m *Manticore) forget(table string) {
	m.mu.Lock()
	delete(m.cols, strings.ToLower(table))
	m.mu.Unlock()
}

// describe: the columns of table, id excluded, in order (DESC; a text field that is also an
// attribute listed once).
func (m *Manticore) describe(ctx context.Context, conn *sqlx.Conn, table string) ([]manticoreColumn, error) {
	k := strings.ToLower(table)
	m.mu.Lock()
	cols, ok := m.cols[k]
	m.mu.Unlock()
	if ok {
		return cols, nil
	}
	// a partition's real-time table (a distributed table describes its agents)
	l, err := m.layoutOf(ctx, conn, table)
	if err != nil {
		return nil, err
	}
	tables := l.tables(table)
	if len(tables) == 0 {
		return nil, fmt.Errorf("index table %s: no real-time table to describe (made again by a reload)", table)
	}
	phys := tables[0]
	rows, err := conn.QueryContext(ctx, "DESC "+phys)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	names, _ := rows.Columns()
	seen := map[string]bool{}
	for rows.Next() {
		vals := make([]interface{}, len(names))
		for i := range vals {
			vals[i] = new(string)
		}
		if err := rows.Scan(vals...); err != nil {
			return nil, err
		}
		name, typ := *vals[0].(*string), *vals[1].(*string)
		if strings.EqualFold(name, "id") || seen[strings.ToLower(name)] {
			continue
		}
		seen[strings.ToLower(name)] = true
		cols = append(cols, manticoreColumn{name: name, typ: strings.ToLower(typ)})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	m.mu.Lock()
	if order := m.order[k]; len(order) > 0 {
		cols = orderColumns(cols, order)
	}
	if m.cols == nil {
		m.cols = map[string][]manticoreColumn{}
	}
	for i := range cols {
		cols[i].scale = m.scales[k][strings.ToLower(cols[i].name)]
	}
	m.cols[k] = cols
	m.mu.Unlock()
	return cols, nil
}

// orderColumns puts cols in the order of names (a column not named keeps its place after them).
func orderColumns(cols []manticoreColumn, names []string) []manticoreColumn {
	pos := map[string]int{}
	for i, n := range names {
		pos[strings.ToLower(n)] = i
	}
	out := append([]manticoreColumn(nil), cols...)
	sort.SliceStable(out, func(i, j int) bool {
		pi, iok := pos[strings.ToLower(out[i].name)]
		pj, jok := pos[strings.ToLower(out[j].name)]
		switch {
		case iok && jok:
			return pi < pj
		case iok:
			return true
		}
		return false
	})
	return out
}

// manticoreScale is the scale of a MariaDB DECIMAL or NUMERIC type (decimal(6,2): 2; decimal(10)
// or decimal: 0), false for another type.
func manticoreScale(mariadb string) (int, bool) {
	t := strings.ToLower(strings.TrimSpace(mariadb))
	if !strings.HasPrefix(t, "decimal") && !strings.HasPrefix(t, "numeric") {
		return 0, false
	}
	if i, j := strings.Index(t, ","), strings.Index(t, ")"); i > 0 && j > i {
		if n, err := strconv.Atoi(strings.TrimSpace(t[i+1 : j])); err == nil && n >= 0 {
			return n, true
		}
	}
	return 0, true
}

// manticoreScaled is a decimal value as the integer value * 10^scale, exact (text, no float):
// "12.3" at scale 2 is 1230, "-0.05" is -5; NULL is 0 (Manticore has no NULL). Digits past the
// scale are cut (the source's DECIMAL never has more).
func manticoreScaled(v []byte, scale int) string {
	if v == nil {
		return "0"
	}
	s := strings.TrimSpace(string(v))
	neg := strings.HasPrefix(s, "-")
	s = strings.TrimLeft(s, "+-")
	ip, fp, _ := strings.Cut(s, ".")
	if len(fp) > scale {
		fp = fp[:scale]
	}
	fp += strings.Repeat("0", scale-len(fp))
	d := strings.TrimLeft(ip+fp, "0")
	if d == "" {
		return "0"
	}
	for _, r := range d {
		if r < '0' || r > '9' {
			return "0"
		}
	}
	if neg {
		return "-" + d
	}
	return d
}

// manticoreColLiteral is v as a literal of column c: a decimal column's value scaled.
func manticoreColLiteral(v []byte, c manticoreColumn) string {
	if c.scale > 0 {
		return manticoreScaled(v, c.scale)
	}
	return manticoreLiteral(v, c.typ)
}

// manticoreLiteral is v (as the source sent it, nil for NULL) as a literal of a column of typ:
// Manticore has no NULL (0, or an empty string); a date is a Unix timestamp.
func manticoreLiteral(v []byte, typ string) string {
	switch typ {
	case "bigint", "uint", "integer", "int", "bool":
		if v == nil {
			return "0"
		}
		return string(v)
	case "float":
		if v == nil {
			return "0"
		}
		return string(v)
	case "timestamp":
		if v == nil {
			return "0"
		}
		s := string(v)
		for _, layout := range []string{"2006-01-02 15:04:05.999999", "2006-01-02 15:04:05", "2006-01-02"} {
			if t, err := time.Parse(layout, s); err == nil {
				if t.Unix() < 0 {
					return "0"
				}
				return strconv.FormatInt(t.Unix(), 10)
			}
		}
		return "0"
	}
	if v == nil {
		return "''"
	}
	return manticoreQuote(string(v))
}

func manticoreQuote(s string) string {
	return "'" + strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(s) + "'"
}

// Apply: the rows the changed source keys (and the deleted keys) reach are deleted, then the rows
// written by id, each batch's ids looked up first (a collision is reported, its row not written).
func (m *Manticore) Apply(ctx context.Context, conn *sqlx.Conn, schema, table string, t wire.TableFiles, files map[string][]byte, name string, keys func([][]interface{}) error) (string, error) {
	cols, err := m.describe(ctx, conn, table)
	if err != nil {
		return "DESC " + table, err
	}
	layout, err := m.layoutOf(ctx, conn, table)
	if err != nil {
		return "SHOW TABLES", err
	}
	shards := layout.tables(table)
	// what a cut init left on the tables (held merges, a RAM chunk above its share), given back at
	// the first write outside an init, read from the tables: a crash never leaves them held
	if q, err := m.restoreLoadSettings(ctx, conn, table, layout); err != nil {
		return q, err
	}
	typeOf := map[string]manticoreColumn{}
	for _, c := range cols {
		typeOf[strings.ToLower(c.name)] = c
	}
	empty := false
	if t.Deletes != "" || len(t.SourceKeys) > 0 {
		var one int64
		if err := conn.QueryRowxContext(ctx, "SELECT id FROM "+table+" LIMIT 1").Scan(&one); err != nil && strings.Contains(err.Error(), "no rows") {
			empty = true // nothing to delete (the first part of an init)
		}
	}
	if !empty {
		// the deletes by attribute on each real-time table (a key's rows can be in any partition's)
		for _, sk := range t.SourceKeys {
			for _, phys := range shards {
				if q, err := m.deleteWhere(ctx, conn, phys, sk.Columns, files[sk.Keys], typeOf); err != nil {
					return q, err
				}
			}
		}
		// the keys of an init's part (its rows' own keys, a part applied first or again) are not
		// deleted while the table is in the init this process made it for (fresh): each row is
		// written by REPLACE on its document id, the key's, so a row there already is replaced, and
		// a DELETE per key (grouped by all its columns but the last: one statement per row of a
		// TPC-C key) took the first load window of a reload for hours (a test host, 07/12)
		if t.Deletes != "" && !(m.isFresh(table) && len(t.SourceKeys) == 0) {
			for _, phys := range shards {
				if q, err := m.deleteWhere(ctx, conn, phys, t.KeyColumns, files[t.Deletes], typeOf); err != nil {
					return q, err
				}
			}
		}
	}
	if t.Inserts == "" {
		return "", nil
	}
	keyPos := make([]int, 0, len(t.KeyColumns))
	for _, k := range t.KeyColumns {
		for i, c := range cols {
			if strings.EqualFold(c.name, k) {
				keyPos = append(keyPos, i)
			}
		}
	}
	var batch [][][]byte
	size := 0
	flush := func() (string, error) {
		if len(batch) == 0 {
			return "", nil
		}
		q, err := m.replace(ctx, conn, table, layout, cols, keyPos, batch)
		batch, size = nil, 0
		return q, err
	}
	var ferr error
	var fq string
	forEachTSV(files[t.Inserts], func(f [][]byte) {
		if ferr != nil {
			return
		}
		if len(f) != len(cols)+1 {
			ferr = fmt.Errorf("a row of %d values for the %d columns and the id of %s", len(f), len(cols), table)
			return
		}
		batch = append(batch, f)
		for _, v := range f {
			size += len(v) + 4
		}
		if len(batch) >= manticoreBatchRows || size >= manticoreBatchBytes {
			fq, ferr = flush()
		}
	})
	if ferr != nil {
		return fq, ferr
	}
	return flush()
}

// manticoreBatchRows, manticoreBatchBytes: one REPLACE, under searchd's max_packet_size.
const (
	manticoreBatchRows  = 20000
	manticoreBatchBytes = 32 << 20
)

// replace writes rows (the columns of cols then the id) by id, after their ids are looked up: an
// id held by another key is a collision, its row not written. Partitioned, each row goes to its
// partition's table (made when it has none: ensurePartitions), one REPLACE per table.
func (m *Manticore) replace(ctx context.Context, conn *sqlx.Conn, table string, layout *manticoreLayout, cols []manticoreColumn, keyPos []int, rows [][][]byte) (string, error) {
	ids := make([]uint64, 0, len(rows))
	written := map[uint64]string{}
	for _, f := range rows {
		id, err := strconv.ParseUint(string(f[len(f)-1]), 10, 64)
		if err != nil {
			return "", fmt.Errorf("document id %q: %w", f[len(f)-1], err)
		}
		ids = append(ids, id)
		written[id] = m.keyText(f, cols, keyPos)
	}
	held := map[uint64][]string{}
	if !m.isFresh(table) && len(layout.tables(table)) > 0 {
		// an init into the table this process made skips the lookup (one SELECT per 1000 ids
		// cost more than the REPLACE itself past 60M documents): InitFinished checks the count
		var err error
		if held, err = m.DocIDHolders(ctx, conn, "", table, keyNames(cols, keyPos), ids); err != nil {
			return "", err
		}
	}
	skip := map[uint64]bool{}
	var collisions []string
	for id, k := range held {
		if got := strings.Join(k, "|"); got != written[id] {
			skip[id] = true
			collisions = append(collisions, fmt.Sprintf("index table %s: document id %d is held by key (%s), the row of key (%s) is not written", table, id, got, written[id]))
		}
	}
	if len(collisions) > 0 && m.report != nil {
		m.report(collisions)
	}
	names := []string{"id"}
	for _, c := range cols {
		names = append(names, c.name)
	}
	// each row's table: its partition's, or the one "all" table (no partitioning, or the single
	// table setting); a plain real-time table of the name (before versions) as it is
	part := m.partitioningFor(table)
	if m.single {
		part = nil
	}
	pos := -1
	if part != nil && layout.kind != "rt" {
		for j, c := range cols {
			if strings.EqualFold(c.name, part.column) {
				pos = j
			}
		}
		if pos < 0 {
			return "", fmt.Errorf("index table %s: no column %s to partition by", table, part.column)
		}
	}
	vals := map[string][]string{}
	var order []string
	for i, f := range rows {
		if skip[ids[i]] {
			continue
		}
		lits := []string{strconv.FormatUint(ids[i], 10)}
		for j, c := range cols {
			lits = append(lits, manticoreColLiteral(f[j], c))
		}
		into := manticoreAllPart
		if pos >= 0 {
			into = part.route(f[pos], 0)
		}
		if _, ok := vals[into]; !ok {
			order = append(order, into)
		}
		vals[into] = append(vals[into], "("+strings.Join(lits, ",")+")")
	}
	if layout.kind != "rt" {
		if q, err := m.ensurePartitions(ctx, conn, table, layout, order); err != nil {
			return q, err
		}
	}
	sort.Strings(order)
	for _, into := range order {
		v := vals[into]
		t := table
		if layout.kind != "rt" {
			m.mu.Lock()
			t = layout.locals[into]
			m.mu.Unlock()
		}
		q := "REPLACE INTO " + t + " (" + strings.Join(names, ",") + ") VALUES " + strings.Join(v, ",")
		if _, err := conn.ExecContext(ctx, q); err != nil {
			return "REPLACE INTO " + t + fmt.Sprintf(" (%d rows)", len(v)), err
		}
	}
	return "", nil
}

// keyText is a row's key as the comparison reads it: each key value as Manticore returns it.
func (m *Manticore) keyText(f [][]byte, cols []manticoreColumn, keyPos []int) string {
	parts := make([]string, len(keyPos))
	for i, p := range keyPos {
		l := manticoreColLiteral(f[p], cols[p])
		if strings.HasPrefix(l, "'") {
			l = string(f[p])
		}
		parts[i] = l
	}
	return strings.Join(parts, "|")
}

func keyNames(cols []manticoreColumn, keyPos []int) []string {
	out := make([]string, len(keyPos))
	for i, p := range keyPos {
		out[i] = cols[p].name
	}
	return out
}

// deleteWhere deletes the rows whose columns cols hold one of the keys of a TSV file: the keys
// grouped by all their columns but the last, one DELETE per group with an IN on the last.
func (m *Manticore) deleteWhere(ctx context.Context, conn *sqlx.Conn, table string, cols []string, keys []byte, typeOf map[string]manticoreColumn) (string, error) {
	if len(cols) == 0 || len(keys) == 0 {
		return "", nil
	}
	lit := func(v []byte, col string) string { return manticoreColLiteral(v, typeOf[strings.ToLower(col)]) }
	groups := map[string][]string{}
	var order []string
	forEachTSV(keys, func(f [][]byte) {
		if len(f) != len(cols) {
			return
		}
		var conds []string
		for i := 0; i < len(cols)-1; i++ {
			conds = append(conds, cols[i]+"="+lit(f[i], cols[i]))
		}
		g := strings.Join(conds, " AND ")
		if _, ok := groups[g]; !ok {
			order = append(order, g)
		}
		groups[g] = append(groups[g], lit(f[len(f)-1], cols[len(cols)-1]))
	})
	last := cols[len(cols)-1]
	for _, g := range order {
		in := groups[g]
		for start := 0; start < len(in); start += 1000 {
			end := min(start+1000, len(in))
			where := last + " IN (" + strings.Join(in[start:end], ",") + ")"
			if g != "" {
				where = g + " AND " + where
			}
			q := "DELETE FROM " + table + " WHERE " + where
			if _, err := conn.ExecContext(ctx, q); err != nil {
				return q, err
			}
		}
	}
	return "", nil
}

// DocIDHolders is DocIDChecker: the key of the document of each id of ids (Manticore returns an id
// above 2^63 signed over SQL, and takes it signed in a filter).
func (m *Manticore) DocIDHolders(ctx context.Context, conn *sqlx.Conn, _ string, table string, keyCols []string, ids []uint64) (map[uint64][]string, error) {
	out := map[uint64][]string{}
	for start := 0; start < len(ids); start += docIDLookupBatch {
		end := min(start+docIDLookupBatch, len(ids))
		in := make([]string, 0, end-start)
		for _, id := range ids[start:end] {
			in = append(in, strconv.FormatInt(int64(id), 10))
		}
		sel := append([]string{"id"}, keyCols...)
		q := fmt.Sprintf("SELECT %s FROM %s WHERE id IN (%s) LIMIT %d", strings.Join(sel, ","), table, strings.Join(in, ","), len(in))
		rows, err := conn.QueryContext(ctx, q)
		if err != nil {
			return nil, fmt.Errorf("%w (%s)", err, q)
		}
		for rows.Next() {
			vals := make([]interface{}, len(sel))
			for i := range vals {
				vals[i] = new(string)
			}
			if err := rows.Scan(vals...); err != nil {
				rows.Close()
				return nil, err
			}
			signed, err := strconv.ParseInt(*vals[0].(*string), 10, 64)
			if err != nil {
				continue
			}
			k := make([]string, len(keyCols))
			for i := range keyCols {
				k[i] = *vals[i+1].(*string)
			}
			out[uint64(signed)] = k
		}
		rows.Close()
	}
	return out, nil
}

// DocIDCount is DocIDChecker: the documents of the table, each its own id (a collision never
// gives two documents: the REPLACE check reports it before).
func (m *Manticore) DocIDCount(ctx context.Context, conn *sqlx.Conn, _ string, table string) (int64, int64, error) {
	var n int64
	if err := conn.QueryRowxContext(ctx, "SELECT COUNT(*) FROM "+table).Scan(&n); err != nil {
		return 0, 0, err
	}
	return n, n, nil
}
