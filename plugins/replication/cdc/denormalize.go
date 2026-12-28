// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"hash/crc32"
	"maps"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-mysql-org/go-mysql/client"
	gmysql "github.com/go-mysql-org/go-mysql/mysql"
	"github.com/go-mysql-org/go-mysql/schema"
	"github.com/go-sql-driver/mysql"
	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/plugins/replication/wire"
	"github.com/signal18/replication-manager/utils/dbhelper"
)

// The denormalize mode (CDC_CORE.md "Denormalize"). An index is a denormalizing query run on
// the source and the denormalized table it fills on the target. Its source tables and their
// primary keys come from the query's result: the original table and column of each result
// column (the result metadata of the query run with LIMIT 0) and information_schema. The
// denormalized table carries the primary key columns of every source table; together they are
// its primary key (inner joins: none of them is NULL), and each source table's is indexed.
//
//   - Init: the denormalized table made from the description of the empty query result, then
//     filled from the query on a consistent snapshot of the source.
//   - Capture: per source table, the primary keys touched, nothing else: the
//     micro_checkpoint_pack. A deleted key is kept as deleted; inserted again it is back to
//     replace.
//   - Unpack: the denormalized rows whose source-table primary key columns hold a packed key are
//     deleted, and the query restricted to those keys gives the rows to write: the micro
//     checkpoint, applied as any checkpoint (to the destination, or the accumulation).
//
// The unpack reads the source as it is when it runs, past the pack: a change after the pack is
// read now and again at its own pack, which gives the same rows. That is also why the init
// needs no GTID: packs captured before it was done unpack after it on the current source.

const (
	defaultMaxKeysPerBatch = 10000
	// setBasedMaxKeysPerBatch: the default for a destination that applies by source key on its
	// target (SourceKeyApplier): the keys go to the target in a keyed table, never in an IN list,
	// only the source's restricted query lists them (its primary key, maxArgsPerQuery at most)
	setBasedMaxKeysPerBatch = 50000
	// maxArgsPerQuery: the placeholders of one restricted query, under MariaDB's 65535
	maxArgsPerQuery = 60000
)

// sourceTable is a source table of an index: its primary key, and the result columns that hold it.
type sourceTable struct {
	schema, table string
	pk            []string
	cols          []string
}

// indexMeta is an index resolved against the source.
type indexMeta struct {
	idx     wire.Index
	tables  []sourceTable
	key     []string // the denormalized table's primary key: every source table's cols
	columns []string // the result's columns, in order
	keyPos  []int    // the positions of key in columns
	fields  []field  // the result's columns as the source describes them
	part    *partitioning
	// setBased: applied by source key on the target (SourceKeyApplier): no lookup of the rows
	// touched, larger batches
	setBased bool
	// doc: how its document id is computed (docid.go), nil when its doc_id is off
	doc *docIDKey
	// lookupCap: the most keys one lookup of the rows touched may list on the target, learnt
	// from its refusal (0: no refusal yet). ColumnStore refuses an IN list longer than its
	// columnstore_max_allowed_in_values (6000 by default) with error 1178.
	lookupCap int
	// pkOnly: the target is made with its primary key only, and the unpack resolves on the source
	// the rows a dimension's changed keys reach (pkonly.go); pkOnlyRefused, why it was refused
	// (the setting on); factKey, the leading table's column for each key column; dimFK, per
	// dimension (its position in tables), the leading table's columns that hold its key
	pkOnly        bool
	pkOnlyRefused string
	factKey       []string
	dimFK         map[int][]string
}

func (m *indexMeta) maxKeys() int {
	if m.idx.MaxKeysPerBatch > 0 {
		return m.idx.MaxKeysPerBatch
	}
	if m.setBased {
		return setBasedMaxKeysPerBatch
	}
	return defaultMaxKeysPerBatch
}

// lookups are the source tables' key columns, the denormalized table's indexes: none for a
// PK-only index (its unpack never looks a row up on the target but by its primary key prefix).
func (m *indexMeta) lookups() [][]string {
	if m.pkOnly {
		return nil
	}
	out := make([][]string, len(m.tables))
	for i, t := range m.tables {
		out[i] = t.cols
	}
	return out
}

// indexID is an index's name and a checksum of its query and denormalized table: a change of
// either is a new index, its init runs again.
func indexID(idx wire.Index) string {
	def := idx.SQL + "\x00" + idx.Schema + "\x00" + idx.Table
	if idx.Generation != 0 {
		// added again after a removal: a new index, its init runs again
		def += "\x00" + strconv.FormatInt(idx.Generation, 10)
	}
	if idx.DocID != nil {
		// the document id set (on or off, by replication-manager from its creation): part of the
		// definition, an index stored before it (nil) keeps its id
		def += "\x00doc_id=" + strconv.FormatBool(*idx.DocID)
	}
	return fmt.Sprintf("%s@%08x", idx.Name, crc32.ChecksumIEEE([]byte(def)))
}

// IndexID is indexID for a destination that keys its own records by index (a store's position:
// an index removed and added again, or redefined, is another index, never the old one's position).
func IndexID(idx wire.Index) string { return indexID(idx) }

// resolveIndexes resolves the indexes of cfg on the source and returns the source tables they
// read, as schema.table.
func resolveIndexes(ctx context.Context, cfg wire.Config, src *sqlx.DB) ([]*indexMeta, map[string]bool, error) {
	var metas []*indexMeta
	tables := map[string]bool{}
	names := map[string]bool{}
	for _, idx := range cfg.Indexes {
		if idx.TableMode() {
			continue // copyDests
		}
		if names[idx.Name] {
			return nil, nil, fmt.Errorf("index %s: two indexes of the same name", idx.Name)
		}
		names[idx.Name] = true
		m, err := resolveIndex(ctx, cfg, src, idx)
		if err != nil {
			return nil, nil, err
		}
		m.doc = newDocIDKey(m) // the key before a partition column is added
		if m.part, err = newPartitioning(idx); err != nil {
			return nil, nil, err
		}
		if err := m.addPartitionKey(ctx, src); err != nil {
			return nil, nil, err
		}
		m.planPkOnly(ctx, src, !cfg.NoPkOnly)
		for _, t := range m.tables {
			tables[t.schema+"."+t.table] = true
		}
		metas = append(metas, m)
	}
	return metas, tables, nil
}

// resolveIndex derives an index's source tables and keys from the query's result metadata on
// the source.
func resolveIndex(ctx context.Context, cfg wire.Config, src *sqlx.DB, idx wire.Index) (*indexMeta, error) {
	if idx.Name == "" || idx.SQL == "" || idx.Schema == "" || idx.Table == "" {
		return nil, fmt.Errorf("index %q: name, sql, slave_schema and slave_table are required", idx.Name)
	}
	conn, err := client.Connect(fmt.Sprintf("%s:%d", cfg.Source.Host, cfg.Source.Port), cfg.Source.User, os.Getenv(wire.EnvSourcePassword), "")
	if err != nil {
		return nil, fmt.Errorf("index %s: source: %w", idx.Name, err)
	}
	defer conn.Close()
	// the query itself: a derived table would hide the original tables of its columns
	res, err := conn.Execute(strings.TrimRight(strings.TrimSpace(idx.SQL), ";") + " LIMIT 0")
	if err != nil {
		return nil, fmt.Errorf("index %s: the denormalizing query with LIMIT 0 (it takes no LIMIT of its own): %w", idx.Name, err)
	}
	defer res.Close()
	return indexFromFields(ctx, src, idx, fieldsOf(res.Fields))
}

// field is what an index reads of a result column: its name, and its original table and column.
// Its type (the protocol's) describes an expression column in the -schema element.
type field struct {
	name, schema, orgTable, orgName string
	typ                             byte
	flag                            uint16
	decimals                        uint8
	length                          uint32
}

// decimalScales are the DECIMAL columns of fields and their scale (MySQL type 246, NEWDECIMAL).
func decimalScales(fs []field) map[string]int {
	out := map[string]int{}
	for _, f := range fs {
		if f.typ == gmysql.MYSQL_TYPE_NEWDECIMAL || f.typ == gmysql.MYSQL_TYPE_DECIMAL {
			out[f.name] = int(f.decimals)
		}
	}
	return out
}

func fieldsOf(fs []*gmysql.Field) []field {
	out := make([]field, len(fs))
	for i, f := range fs {
		out[i] = field{name: string(f.Name), schema: string(f.Schema), orgTable: string(f.OrgTable), orgName: string(f.OrgName),
			typ: f.Type, flag: f.Flag, decimals: f.Decimal, length: f.ColumnLength}
	}
	return out
}

// primaryKeyOf reads a source table's row key: its primary key, or when it has none its first
// unique key by name whose columns are all NOT NULL (dbhelper.GetRowKeyColumns); none when it
// has neither. A variable for the tests.
var primaryKeyOf = func(ctx context.Context, src *sqlx.DB, schema, table string) ([]string, error) {
	pk, _, q, err := dbhelper.GetRowKeyColumns(ctx, src, schema, table)
	if err != nil {
		return nil, fmt.Errorf("%w (%s)", err, q)
	}
	return pk, nil
}

// indexFromFields builds an index from its query's result columns; refused when a source
// table's primary key is not in the result (a column of it the query joins by an equality to a
// returned column is held by that column: joinkeys.go), two columns share a name, or a table is read twice
// (joined twice: its keys could not be told apart).
func indexFromFields(ctx context.Context, src *sqlx.DB, idx wire.Index, fields []field) (*indexMeta, error) {
	m := &indexMeta{idx: idx, fields: fields}
	type origin struct{ schema, table string }
	byTable := map[origin]map[string]string{} // original column -> result column
	var order []origin
	seen := map[string]bool{}
	for _, f := range fields {
		if seen[f.name] {
			return nil, fmt.Errorf("index %s: two result columns named %s: give each its own alias", idx.Name, f.name)
		}
		seen[f.name] = true
		m.columns = append(m.columns, f.name)
		if f.orgTable == "" {
			continue // an expression
		}
		o := origin{f.schema, f.orgTable}
		if _, ok := byTable[o]; !ok {
			byTable[o] = map[string]string{}
			order = append(order, o)
		}
		if prev, dup := byTable[o][f.orgName]; dup {
			return nil, fmt.Errorf("index %s: %s.%s.%s is returned twice (%s, %s): a table joined twice is not supported", idx.Name, o.schema, o.table, f.orgName, prev, f.name)
		}
		byTable[o][f.orgName] = f.name
	}
	if len(order) == 0 {
		return nil, fmt.Errorf("index %s: the query reads no table", idx.Name)
	}
	// a primary key column the query does not return may be held by a returned column it is
	// equal to on every row (joinkeys.go): the first returned column of its class
	class := equalColumns(joinEqualities(idx.SQL))
	heldBy := map[colRef]string{}
	for _, f := range fields {
		if f.orgTable == "" {
			continue
		}
		if c, ok := class[newColRef(f.schema, f.orgTable, f.orgName)]; ok {
			if _, set := heldBy[c]; !set {
				heldBy[c] = f.name
			}
		}
	}
	inKey := map[string]bool{}
	for _, o := range order {
		if o.schema == "" {
			return nil, fmt.Errorf("index %s: table %s: write its schema in the query", idx.Name, o.table)
		}
		pk, err := primaryKeyOf(ctx, src, o.schema, o.table)
		if err != nil {
			return nil, fmt.Errorf("index %s: %w", idx.Name, err)
		}
		if len(pk) == 0 {
			return nil, fmt.Errorf("index %s: %s.%s has no primary key and no unique key of NOT NULL columns", idx.Name, o.schema, o.table)
		}
		t := sourceTable{schema: o.schema, table: o.table, pk: pk}
		for _, c := range pk {
			rc, ok := byTable[o][c]
			if !ok {
				if cl, eq := class[newColRef(o.schema, o.table, c)]; eq {
					rc, ok = heldBy[cl]
				}
			}
			if !ok {
				return nil, fmt.Errorf("index %s: the query does not return %s.%s.%s, a primary key column of a table it reads: add it, or join it by an equality to a column it returns", idx.Name, o.schema, o.table, c)
			}
			t.cols = append(t.cols, rc)
			if !inKey[rc] {
				// a column held for two tables is one column of the key
				inKey[rc] = true
				m.key = append(m.key, rc)
			}
		}
		m.tables = append(m.tables, t)
	}
	for _, k := range m.key {
		for i, c := range m.columns {
			if c == k {
				m.keyPos = append(m.keyPos, i)
			}
		}
	}
	return m, nil
}

// addPartitionKey: the destination's key is every source table's row key, then the partition
// column when the index is partitioned (MariaDB requires it in the primary key). It must be a
// column of the result, of a source table and NOT NULL there (an expression or a NULL-able
// column is refused: a primary key column is never NULL).
func (m *indexMeta) addPartitionKey(ctx context.Context, src *sqlx.DB) error {
	if m.part == nil {
		return nil
	}
	col := m.part.column
	for _, k := range m.key {
		if k == col {
			return nil
		}
	}
	var f *field
	for i := range m.fields {
		if m.fields[i].name == col {
			f = &m.fields[i]
		}
	}
	if f == nil {
		return fmt.Errorf("index %s: partition_column %s is not a column of the query's result", m.idx.Name, col)
	}
	if f.orgTable == "" {
		return fmt.Errorf("index %s: partition_column %s is an expression: it joins the primary key, it must be a NOT NULL column of a source table", m.idx.Name, col)
	}
	cols, err := columnsOfTable(ctx, src, f.schema, f.orgTable)
	if err != nil {
		return fmt.Errorf("index %s: %w", m.idx.Name, err)
	}
	for _, c := range cols {
		if strings.EqualFold(c.Name, f.orgName) {
			if why := m.part.takes(c.DataType); why != "" {
				return fmt.Errorf("index %s: partition_column %s (%s.%s.%s): %s", m.idx.Name, col, f.schema, f.orgTable, f.orgName, why)
			}
			if c.Nullable {
				return fmt.Errorf("index %s: partition_column %s (%s.%s.%s) may be NULL: it joins the destination's primary key, it must be NOT NULL", m.idx.Name, col, f.schema, f.orgTable, f.orgName)
			}
			m.key = append(m.key, col)
			for i, rc := range m.columns {
				if rc == col {
					m.keyPos = append(m.keyPos, i)
				}
			}
			return nil
		}
	}
	return fmt.Errorf("index %s: partition_column %s: %s.%s.%s not found on the source", m.idx.Name, col, f.schema, f.orgTable, f.orgName)
}

// packBuf is one source table's part of the open micro_checkpoint_pack.
type packBuf struct {
	t       *schema.Table
	replace map[string]row
	delete  map[string]row
}

func newPackBuf(t *schema.Table) *packBuf {
	return &packBuf{t: t, replace: map[string]row{}, delete: map[string]row{}}
}

func (b *packBuf) keyOf(r []interface{}) row {
	k := make(row, len(b.t.PKColumns))
	for i, p := range b.t.PKColumns {
		if p < len(r) {
			k[i] = tsvField(&b.t.Columns[p], r[p])
		}
	}
	return k
}

func (b *packBuf) touch(k row) {
	s := keyString(k)
	delete(b.delete, s)
	b.replace[s] = k
}

func (b *packBuf) remove(k row) {
	s := keyString(k)
	delete(b.replace, s)
	b.delete[s] = k
}

func (b *packBuf) empty() bool { return len(b.replace) == 0 && len(b.delete) == 0 }

// pack records the rows of an event of a source table: insert, update or delete, the
// update's before and after images in turn.
func (b *packBuf) pack(action string, rows [][]interface{}) {
	switch action {
	case "insert":
		for _, r := range rows {
			b.touch(b.keyOf(r))
		}
	case "delete":
		for _, r := range rows {
			b.remove(b.keyOf(r))
		}
	case "update":
		for i := 0; i+1 < len(rows); i += 2 {
			before, after := b.keyOf(rows[i]), b.keyOf(rows[i+1])
			if keyString(before) != keyString(after) {
				b.remove(before) // its primary key changed: the old key is gone
			}
			b.touch(after)
		}
	}
}

// renderPacks renders the open pack into a manifest's packs and their files.
func renderPacks(packs map[string]*packBuf) ([]wire.PackTable, map[string][]byte) {
	names := make([]string, 0, len(packs))
	for n := range packs {
		names = append(names, n)
	}
	sort.Strings(names)
	var out []wire.PackTable
	files := map[string][]byte{}
	render := func(set map[string]row) []byte {
		keys := make([]string, 0, len(set))
		for k := range set {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		var buf []byte
		for _, k := range keys {
			buf = wire.EncodeTSV(buf, set[k])
		}
		return buf
	}
	for i, n := range names {
		b := packs[n]
		if b.empty() {
			continue
		}
		cols := make([]string, len(b.t.PKColumns))
		for j, p := range b.t.PKColumns {
			cols[j] = b.t.Columns[p].Name
		}
		pt := wire.PackTable{Schema: b.t.Schema, Table: b.t.Name, KeyColumns: cols, Keys: int64(len(b.replace) + len(b.delete))}
		if len(b.replace) > 0 {
			pt.Replace = fmt.Sprintf("p%d.replace.tsv", i)
			files[pt.Replace] = render(b.replace)
		}
		if len(b.delete) > 0 {
			pt.Delete = fmt.Sprintf("p%d.delete.tsv", i)
			files[pt.Delete] = render(b.delete)
		}
		out = append(out, pt)
	}
	return out, files
}

// decodeKeys reads a pack file's keys.
func decodeKeys(b []byte) [][]interface{} {
	var out [][]interface{}
	for _, line := range strings.Split(string(b), "\n") {
		if line == "" {
			continue
		}
		fields := wire.DecodeTSV([]byte(line))
		k := make([]interface{}, len(fields))
		for i, f := range fields {
			if f != nil {
				k[i] = f
			}
		}
		out = append(out, k)
	}
	return out
}

// keyBatches splits the packed keys of meta's source tables into the conditions of one
// restricted query each: max_keys_per_batch keys and maxArgsPerQuery values at most. Keys are
// split across batches, never dropped.
func keyBatches(meta *indexMeta, m wire.Manifest, files map[string][]byte) [][]dbhelper.KeyCondition {
	var batches [][]dbhelper.KeyCondition
	var cur []dbhelper.KeyCondition
	keys, args := 0, 0
	for _, t := range meta.tables {
		for _, p := range m.Packs {
			if !strings.EqualFold(p.Schema, t.schema) || !strings.EqualFold(p.Table, t.table) {
				continue
			}
			all := append(decodeKeys(files[p.Replace]), decodeKeys(files[p.Delete])...)
			for start := 0; start < len(all); {
				room := meta.maxKeys() - keys
				if r := (maxArgsPerQuery - args) / len(t.cols); r < room {
					room = r
				}
				if room <= 0 {
					batches = append(batches, cur)
					cur, keys, args = nil, 0, 0
					continue
				}
				end := start + room
				if end > len(all) {
					end = len(all)
				}
				cur = append(cur, dbhelper.KeyCondition{Columns: t.cols, Keys: all[start:end]})
				keys += end - start
				args += (end - start) * len(t.cols)
				start = end
			}
		}
	}
	if len(cur) > 0 {
		batches = append(batches, cur)
	}
	return batches
}

// unpack turns the micro_checkpoint_pack of m into the micro checkpoints of index meta, one per
// batch of keys, as the tables of a checkpoint and their files: the keys of the denormalized
// rows the packed keys touch (on the target, and in the accumulation when there is one), then
// the query restricted to the same keys on the source gives the rows to write, whose keys are
// deleted too (a micro checkpoint applied twice gives the same table).
func unpack(ctx context.Context, src *sqlx.DB, target *sqlx.Conn, meta *indexMeta, m wire.Manifest, files map[string][]byte, staging bool) ([]wire.TableFiles, map[string][]byte, error) {
	var tables []wire.TableFiles
	out := map[string][]byte{}
	for i, conds := range keyBatches(meta, m, files) {
		t, f, err := unpackBatch(ctx, src, target, meta, conds, staging, fmt.Sprintf("%s-%d-%d", meta.idx.Name, m.Seq, i))
		if err != nil {
			return nil, nil, err
		}
		tables = append(tables, t)
		for k, v := range f {
			out[k] = v
		}
	}
	return tables, out, nil
}

func unpackBatch(ctx context.Context, src *sqlx.DB, target *sqlx.Conn, meta *indexMeta, conds []dbhelper.KeyCondition, staging bool, name string) (wire.TableFiles, map[string][]byte, error) {
	seen := map[string]bool{}
	var dels []byte
	addKey := func(k []interface{}) {
		s := string(wire.EncodeTSV(nil, k))
		if !seen[s] {
			seen[s] = true
			dels = wire.EncodeTSV(dels, k)
		}
	}
	for _, c := range conds {
		if err := meta.lookupTouched(ctx, target, c, staging, addKey); err != nil {
			return wire.TableFiles{}, nil, err
		}
	}
	ins, n, err := restrictedRows(ctx, src, meta, conds, func(r, k []interface{}, out []byte) []byte {
		addKey(k)
		return wire.EncodeTSV(out, r)
	})
	if err != nil {
		return wire.TableFiles{}, nil, err
	}
	t := wire.TableFiles{Schema: meta.idx.Schema, Table: meta.idx.Table, KeyColumns: meta.key, DeleteRows: int64(len(seen)), InsertRows: n}
	files := map[string][]byte{}
	if len(dels) > 0 {
		t.Deletes = "d-" + name + ".deletes.tsv"
		files[t.Deletes] = dels
	}
	if len(ins) > 0 {
		t.Inserts = "d-" + name + ".inserts.tsv"
		files[t.Inserts] = ins
	}
	return t, files, nil
}

// lookupTouched gives addKey the keys of the denormalized rows whose cond.Columns hold one of
// cond.Keys, on the target (and in its staging rows table when staging).
func (meta *indexMeta) lookupTouched(ctx context.Context, target *sqlx.Conn, c dbhelper.KeyCondition, staging bool, addKey func([]interface{})) error {
	type place struct{ schema, table string }
	where := []place{{meta.idx.Schema, meta.idx.Table}}
	if staging {
		rows, _ := StagingNames(meta.idx.Name, meta.idx.Schema, meta.idx.Table)
		where = append(where, place{wire.CDCSchema, rows})
	}
	for _, w := range where {
		keys, q, err := meta.selectKeysCapped(c, func(c dbhelper.KeyCondition) ([][]interface{}, string, error) {
			return dbhelper.SelectKeysWhere(ctx, target, w.schema, w.table, meta.key, c)
		})
		if err != nil {
			if w.schema == wire.CDCSchema && isNoSuchTable(err) {
				continue // nothing accumulated for it yet
			}
			return fmt.Errorf("index %s: the rows touched: %w (%s)", meta.idx.Name, err, q)
		}
		for _, k := range keys {
			addKey(k)
		}
	}
	return nil
}

// selectKeysCapped runs lookup on cond's keys, at most meta.lookupCap keys per call. A call the
// target refuses for the length of its IN list (error 1178: ColumnStore's
// columnstore_max_allowed_in_values) is split in halves and tried again, and the cap is lowered
// to the half for the next lookups of the index: the rows touched are never dropped, and the
// checkpoint never fails on the target's limit whatever max_keys_per_batch says.
func (m *indexMeta) selectKeysCapped(cond dbhelper.KeyCondition, lookup func(dbhelper.KeyCondition) ([][]interface{}, string, error)) ([][]interface{}, string, error) {
	var out [][]interface{}
	for start := 0; start < len(cond.Keys); {
		end := len(cond.Keys)
		if m.lookupCap > 0 && end-start > m.lookupCap {
			end = start + m.lookupCap
		}
		part := dbhelper.KeyCondition{Columns: cond.Columns, Keys: cond.Keys[start:end]}
		keys, q, err := lookup(part)
		if err != nil {
			if !isTooManyInValues(err) || end-start < 2 {
				return out, q, err
			}
			m.lookupCap = (end - start) / 2
			continue // the same start, at the lowered cap
		}
		out = append(out, keys...)
		start = end
	}
	return out, "", nil
}

// isTooManyInValues: error 1178 (ER_CHECK_NOT_IMPLEMENTED), what ColumnStore answers to an IN
// list longer than its columnstore_max_allowed_in_values.
func isTooManyInValues(err error) bool {
	var me *mysql.MySQLError
	return errors.As(err, &me) && me.Number == 1178
}

// unpackBySourceKey is the unpack for a destination that deletes by source key
// (SourceKeyDeleter: S3, whose rows may be in its delta only): no destination key is looked up.
// Each batch gives, per source table, the packed keys (replaced and deleted: the rows they reach
// are deleted when older than the checkpoint) and the query restricted to them, re-run after the
// change (its rows put with the checkpoint's order, so they survive the delete). A row that no
// longer matches (a JOIN) is gone; a row of a LEFT JOIN comes back with its NULLs.
func unpackBySourceKey(ctx context.Context, src *sqlx.DB, meta *indexMeta, m wire.Manifest, files map[string][]byte) ([]wire.TableFiles, map[string][]byte, error) {
	var tables []wire.TableFiles
	out := map[string][]byte{}
	for i, conds := range keyBatches(meta, m, files) {
		name := fmt.Sprintf("%s-%d-%d", meta.idx.Name, m.Seq, i)
		t := wire.TableFiles{Schema: meta.idx.Schema, Table: meta.idx.Table, KeyColumns: meta.key, Seq: m.Seq}
		for j, c := range conds {
			if len(c.Keys) == 0 {
				continue
			}
			tbl := sourceOfCols(meta, c.Columns)
			var b []byte
			for _, k := range c.Keys {
				b = wire.EncodeTSV(b, k)
			}
			f := fmt.Sprintf("s-%s-%d.keys.tsv", name, j)
			out[f] = b
			t.SourceKeys = append(t.SourceKeys, wire.SourceKeyFile{Table: tbl, Columns: c.Columns, Keys: f})
		}
		ins, n, err := restrictedRows(ctx, src, meta, conds, func(r, _ []interface{}, out []byte) []byte { return wire.EncodeTSV(out, r) })
		if err != nil {
			return nil, nil, err
		}
		if len(ins) > 0 {
			t.Inserts, t.InsertRows = "d-"+name+".inserts.tsv", n
			out[t.Inserts] = ins
		}
		tables = append(tables, t)
	}
	return tables, out, nil
}

// restrictedRows gives fn each row of the index's query restricted to the keys of conds, once: one
// query per condition (a source table's changed keys), each streamed, all in one read-only
// repeatable-read transaction (one snapshot of the source), a row two conditions reach kept once by
// its key; it returns fn's buffer and the rows kept. Never one UNION of them: its distinct needs a
// temporary table of every row reached, which a joined key reaching many rows (a customer's 24,000
// sales, 30 customers in a checkpoint) took past the source session's max_session_mem_used, then,
// spilled to disk, past its tmpdir (a 256 MB tmpfs): the feed failed on that checkpoint for ever
// (dev3 07/12, error 1290 then 126).
func restrictedRows(ctx context.Context, src *sqlx.DB, meta *indexMeta, conds []dbhelper.KeyCondition, fn func(r, k []interface{}, out []byte) []byte) ([]byte, int64, error) {
	tx, err := src.BeginTxx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return nil, 0, fmt.Errorf("index %s: the snapshot of the restricted queries: %w", meta.idx.Name, err)
	}
	defer tx.Rollback()
	return restrictedRowsTx(ctx, tx, meta, conds, fn)
}

// restrictedRowsTx is restrictedRows in the snapshot tx (the PK-only unpack reads its deletes in it too).
func restrictedRowsTx(ctx context.Context, tx *sqlx.Tx, meta *indexMeta, conds []dbhelper.KeyCondition, fn func(r, k []interface{}, out []byte) []byte) ([]byte, int64, error) {
	seen := map[string]bool{}
	var out []byte
	for _, c := range conds {
		if len(c.Keys) == 0 {
			continue
		}
		query, args, err := dbhelper.RestrictedQuery(meta.idx.SQL, []dbhelper.KeyCondition{c})
		if err != nil {
			return nil, 0, err
		}
		rows, err := tx.QueryContext(ctx, query, args...)
		if err != nil {
			return nil, 0, fmt.Errorf("index %s: the denormalizing query restricted to the packed keys: %w", meta.idx.Name, err)
		}
		out, _, err = scanRowsInto(rows, meta, out, func(r, k []interface{}, out []byte) []byte {
			ks := string(wire.EncodeTSV(nil, k))
			if seen[ks] {
				return out
			}
			seen[ks] = true
			return fn(r, k, out)
		})
		rows.Close()
		if err != nil {
			return nil, 0, fmt.Errorf("index %s: %w", meta.idx.Name, err)
		}
	}
	return out, int64(len(seen)), nil
}

// scanRowsInto is scanRows appending to out.
func scanRowsInto(rows *sql.Rows, meta *indexMeta, out []byte, fn func(r, k []interface{}, out []byte) []byte) ([]byte, int64, error) {
	first := true
	b, n, err := scanRows(rows, meta, func(r, k []interface{}, o []byte) []byte {
		if first {
			o, first = out, false
		}
		return fn(r, k, o)
	}, 0, nil)
	if first {
		b = out // no row
	}
	return b, n, err
}

// sourceOfCols is the source table (schema.table) whose key the result columns cols hold.
func sourceOfCols(meta *indexMeta, cols []string) string {
	for _, t := range meta.tables {
		if strings.Join(t.cols, "\x00") == strings.Join(cols, "\x00") {
			return t.schema + "." + t.table
		}
	}
	return ""
}

// scanRows reads rows, gives each row and its key to fn, which appends to the buffer; every
// flushAt rows (0: never) flush is given the buffer and its row count.
func scanRows(rows *sql.Rows, meta *indexMeta, fn func(r, k []interface{}, out []byte) []byte, flushAt int64, flush func([]byte, int64) error) ([]byte, int64, error) {
	cols, err := rows.Columns()
	if err != nil {
		return nil, 0, err
	}
	vals := make([]sql.RawBytes, len(cols))
	ptrs := make([]interface{}, len(cols))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	var out []byte
	var n int64
	for rows.Next() {
		if err := rows.Scan(ptrs...); err != nil {
			return nil, n, err
		}
		r := make([]interface{}, len(vals))
		for i, v := range vals {
			if v != nil {
				r[i] = append([]byte(nil), v...)
			}
		}
		k := make([]interface{}, len(meta.keyPos))
		for i, p := range meta.keyPos {
			k[i] = r[p]
		}
		if meta.doc != nil {
			if r, err = meta.doc.appendTo(r); err != nil {
				return nil, n, fmt.Errorf("index %s: %w", meta.idx.Name, err)
			}
		}
		out = fn(r, k, out)
		if n++; flushAt > 0 && n%flushAt == 0 {
			if err := flush(out, flushAt); err != nil {
				return nil, n, err
			}
			out = nil
		}
	}
	return out, n, rows.Err()
}

// isMadeByRestore: a destination whose tables the seed's restore makes (ColumnStore) refuses
// Create; its denormalized table stays InnoDB.
func isMadeByRestore(err error) bool {
	return err != nil && strings.Contains(err.Error(), "made by the seed's restore")
}

// isNoSuchTable: MariaDB error 1146.
func isNoSuchTable(err error) bool {
	var me *mysql.MySQLError
	return errors.As(err, &me) && me.Number == 1146
}

// unpackAtCut is the index-mode delta of a checkpoint (seq, its packs and their files) unpacked by
// the publisher: for each index it computes, the rows its query gives for the changed source keys
// (re-read now) and those keys (SourceKeys: the rows they reach are deleted first), the rows split
// per destination partition, every table tagged with its index id.
func (c *capture) unpackAtCut(seq int64, packs []wire.PackTable, files map[string][]byte) ([]wire.TableFiles, map[string][]byte, error) {
	m := wire.Manifest{Seq: seq, Packs: packs}
	var out []wire.TableFiles
	outFiles := map[string][]byte{}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	for _, meta := range c.unpackMetas {
		var tables []wire.TableFiles
		var f map[string][]byte
		var err error
		if meta.pkOnly {
			tables, f, err = unpackOnSource(ctx, c.initSrc, nil, false, meta, m, files)
		} else {
			tables, f, err = unpackBySourceKey(ctx, c.initSrc, meta, m, files)
		}
		if err != nil {
			return nil, nil, err
		}
		id := indexID(meta.idx)
		for _, t := range tables {
			t.Index = id
			split, sf := splitUnpacked(meta, t, f)
			out = append(out, split...)
			for k, v := range sf {
				outFiles[k] = v
			}
		}
	}
	return out, outFiles, nil
}

// splitUnpacked splits an unpacked table's rows per destination partition (its index partitioned):
// its source keys and its deletes by key first, alone (deleted before any row of the checkpoint is written), then one
// table of rows per partition. Not partitioned: the table as it is.
func splitUnpacked(meta *indexMeta, t wire.TableFiles, files map[string][]byte) ([]wire.TableFiles, map[string][]byte) {
	pos := -1
	if meta.part != nil {
		pos = slices.IndexFunc(meta.columns, func(c string) bool { return strings.EqualFold(c, meta.part.column) })
	}
	rows := files[t.Inserts]
	if pos < 0 || len(rows) == 0 {
		return []wire.TableFiles{t}, files
	}
	keysOnly := t
	keysOnly.Inserts, keysOnly.InsertRows = "", 0
	out := []wire.TableFiles{keysOnly}
	outFiles := map[string][]byte{}
	for _, sk := range t.SourceKeys {
		outFiles[sk.Keys] = files[sk.Keys]
	}
	if t.Deletes != "" {
		outFiles[t.Deletes] = files[t.Deletes] // a PK-only index's deletes by key, with its source keys
	}
	pt := &partitionedTable{p: meta.part, pos: pos}
	groups, _ := splitByPartition(rows, nil, pt, time.Time{})
	for _, name := range slices.Sorted(maps.Keys(groups)) {
		g := groups[name]
		p := wire.TableFiles{Schema: t.Schema, Table: t.Table, KeyColumns: t.KeyColumns, Seq: t.Seq, Index: t.Index, Partition: name,
			Inserts: t.Inserts + "." + name, InsertRows: g.n}
		outFiles[p.Inserts] = g.rows
		out = append(out, p)
	}
	return out, outFiles
}
