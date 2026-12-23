// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"sort"
	"strings"

	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/plugins/replication/wire"
	"github.com/signal18/replication-manager/utils/dbhelper"
)

// The PK-only target (CDC_CORE.md "Denormalize", replication-plugin-index-pk-only). A denormalized
// table needs its primary key only when the unpack never looks a row up on the target by another
// source table's key: the publisher resolves on the SOURCE which index rows a changed key reaches.
//
//   - The leading table (the query's first, whose key starts the index's primary key) and any
//     table whose key is a prefix of it: its changed keys are deleted by source key, on the target's
//     primary key prefix. Never resolved on the source: a deleted fact row, or one whose foreign
//     key changed, leaves no trace there of the index row it made.
//   - Every other table (a dimension: a customer, an item): the index keys of the fact rows that
//     reference a changed key, read on the source from the leading table alone (no join with the
//     dimension: a deleted dimension row is found too), sent as deletes by primary key before the
//     rows the query restricted to the same keys gives, in one snapshot.
//
// Accepted for an index whose every index key column is equal, on every row (an inner-join
// equality), to a column of the leading table, and whose leading table has, on the source, an
// index starting with each dimension's foreign key columns. Otherwise refused, with the reason in
// the status: the index keeps its lookup keys (one per source table) and the unpack by target lookup.

// sourceIndexesOf reads the indexes of a source table. A variable for the tests.
var sourceIndexesOf = func(ctx context.Context, src *sqlx.DB, schema, table string) ([]dbhelper.SecondaryIndex, error) {
	idx, q, err := dbhelper.TableIndexes(ctx, src, schema, table)
	if err != nil {
		return nil, fmt.Errorf("%w (%s)", err, q)
	}
	return idx, nil
}

// planPkOnly decides whether meta's target is PK-only (on: the setting), and how each dimension's
// changed keys are resolved on the source; a refusal says why in meta.pkOnlyRefused.
func (m *indexMeta) planPkOnly(ctx context.Context, src *sqlx.DB, on bool) {
	m.pkOnly, m.pkOnlyRefused, m.factKey, m.dimFK = false, "", nil, nil
	if !on {
		return
	}
	if why := m.resolvePkOnly(ctx, src); why != "" {
		m.pkOnlyRefused = why
		fmt.Fprintf(os.Stderr, "index %s: PK-only target refused, its lookup keys kept: %s\n", m.idx.Name, why)
		return
	}
	m.pkOnly = true
}

func (m *indexMeta) resolvePkOnly(ctx context.Context, src *sqlx.DB) string {
	if len(m.tables) == 0 {
		return "no source table"
	}
	f := m.tables[0]
	prefix := strings.ToLower(f.schema + "." + f.table + ".")
	class := equalColumns(joinEqualities(m.idx.SQL))
	// factCol: the column of the leading table equal to ref on every row
	factCol := func(ref colRef) (string, bool) {
		if strings.HasPrefix(string(ref), prefix) {
			return strings.TrimPrefix(string(ref), prefix), true
		}
		rep, ok := class[ref]
		if !ok {
			return "", false
		}
		var cands []string
		for c, r := range class {
			if r == rep && strings.HasPrefix(string(c), prefix) {
				cands = append(cands, strings.TrimPrefix(string(c), prefix))
			}
		}
		if len(cands) == 0 {
			return "", false
		}
		sort.Strings(cands)
		return cands[0], true
	}
	byName := map[string]field{}
	for _, fl := range m.fields {
		byName[fl.name] = fl
	}
	for _, k := range m.key {
		fl, ok := byName[k]
		if !ok || fl.orgTable == "" {
			return fmt.Sprintf("the index key column %s is not a column of a source table", k)
		}
		c, ok := factCol(newColRef(fl.schema, fl.orgTable, fl.orgName))
		if !ok {
			return fmt.Sprintf("the index key column %s (%s.%s.%s) is not equal on every row to a column of the leading table %s.%s (an outer join, or a table joined through another one)", k, fl.schema, fl.orgTable, fl.orgName, f.schema, f.table)
		}
		m.factKey = append(m.factKey, c)
	}
	var indexes []dbhelper.SecondaryIndex
	for i, t := range m.tables {
		if i == 0 || dbhelper.IsKeyPrefix(t.cols, m.key) {
			continue // deleted by source key, on the target's primary key prefix
		}
		var fk []string
		for _, p := range t.pk {
			c, ok := factCol(newColRef(t.schema, t.table, p))
			if !ok {
				return fmt.Sprintf("%s.%s is not joined to the leading table %s.%s by an inner-join equality on its key column %s (an outer join, or a table joined through another one)", t.schema, t.table, f.schema, f.table, p)
			}
			fk = append(fk, c)
		}
		if indexes == nil {
			var err error
			if indexes, err = sourceIndexesOf(ctx, src, f.schema, f.table); err != nil {
				return fmt.Sprintf("the indexes of %s.%s on the source: %v", f.schema, f.table, err)
			}
		}
		if !hasLeadingIndex(indexes, fk) {
			return fmt.Sprintf("the source has no index of %s.%s starting with (%s): each change of a %s.%s row would scan %s.%s", f.schema, f.table, strings.Join(fk, ", "), t.schema, t.table, f.schema, f.table)
		}
		if m.dimFK == nil {
			m.dimFK = map[int][]string{}
		}
		m.dimFK[i] = fk
	}
	return ""
}

// hasLeadingIndex: an index whose first len(cols) columns are cols, in any order.
func hasLeadingIndex(indexes []dbhelper.SecondaryIndex, cols []string) bool {
	for _, ix := range indexes {
		if len(ix.Columns) < len(cols) {
			continue
		}
		ok := true
		for _, c := range ix.Columns[:len(cols)] {
			found := false
			for _, want := range cols {
				if strings.EqualFold(c, want) {
					found = true
					break
				}
			}
			if !found {
				ok = false
				break
			}
		}
		if ok {
			return true
		}
	}
	return false
}

// dimFKOf: the leading table's columns that hold the key of the dimension whose key the result
// columns cols hold; nil when cols are no dimension's.
func (m *indexMeta) dimFKOf(cols []string) []string {
	for i, t := range m.tables {
		if fk, ok := m.dimFK[i]; ok && strings.Join(t.cols, "\x00") == strings.Join(cols, "\x00") {
			return fk
		}
	}
	return nil
}

// unpackOnSource is the unpack of a PK-only index: for each batch of keys, in one read-only
// repeatable-read snapshot of the source,
//   - the keys of the leading table (and of a table whose key is a prefix of the index's): sent as
//     they are (SourceKeys), deleted on the target's primary key prefix; for a destination that
//     takes no source keys (target set), the rows they reach looked up on that prefix instead
//     (and in the staging rows table when staging), as deletes by key;
//   - the keys of a dimension: the index keys of the leading table's rows that hold them, read on
//     the source, sent as deletes by primary key;
//   - the query restricted to every key of the batch: the rows to write.
//
// The destination deletes (source keys, then keys) before it writes the rows: applied twice, the
// micro checkpoint gives the same table. No read of the target but by its primary key prefix.
func unpackOnSource(ctx context.Context, src *sqlx.DB, target *sqlx.Conn, staging bool, meta *indexMeta, m wire.Manifest, files map[string][]byte) ([]wire.TableFiles, map[string][]byte, error) {
	var tables []wire.TableFiles
	out := map[string][]byte{}
	lead := meta.tables[0]
	for i, conds := range keyBatches(meta, m, files) {
		name := fmt.Sprintf("%s-%d-%d", meta.idx.Name, m.Seq, i)
		t := wire.TableFiles{Schema: meta.idx.Schema, Table: meta.idx.Table, KeyColumns: meta.key, Seq: m.Seq}
		tx, err := src.BeginTxx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
		if err != nil {
			return nil, nil, fmt.Errorf("index %s: the snapshot of the unpack: %w", meta.idx.Name, err)
		}
		seen := map[string]bool{}
		var dels []byte
		addKey := func(k []interface{}) {
			s := string(wire.EncodeTSV(nil, k))
			if !seen[s] {
				seen[s] = true
				dels = wire.EncodeTSV(dels, k)
			}
		}
		for j, c := range conds {
			if len(c.Keys) == 0 {
				continue
			}
			fk := meta.dimFKOf(c.Columns)
			if fk == nil && target != nil {
				// the leading table's keys, for a destination that takes no source keys: the rows
				// they reach looked up on the target's primary key prefix
				if err := meta.lookupTouched(ctx, target, c, staging, addKey); err != nil {
					tx.Rollback()
					return nil, nil, err
				}
				continue
			}
			if fk == nil {
				// the leading table's keys: deleted by source key on the primary key prefix
				var b []byte
				for _, k := range c.Keys {
					b = wire.EncodeTSV(b, k)
				}
				f := fmt.Sprintf("s-%s-%d.keys.tsv", name, j)
				out[f] = b
				t.SourceKeys = append(t.SourceKeys, wire.SourceKeyFile{Table: sourceOfCols(meta, c.Columns), Columns: c.Columns, Keys: f})
				continue
			}
			keys, q, err := dbhelper.SelectKeysWhere(ctx, tx, lead.schema, lead.table, meta.factKey, dbhelper.KeyCondition{Columns: fk, Keys: c.Keys})
			if err != nil {
				tx.Rollback()
				return nil, nil, fmt.Errorf("index %s: the index keys the changed keys of %s reach, on the source: %w (%s)", meta.idx.Name, sourceOfCols(meta, c.Columns), err, q)
			}
			for _, k := range keys {
				addKey(k)
			}
		}
		ins, n, err := restrictedRowsTx(ctx, tx, meta, conds, func(r, _ []interface{}, out []byte) []byte { return wire.EncodeTSV(out, r) })
		tx.Rollback()
		if err != nil {
			return nil, nil, err
		}
		if len(dels) > 0 {
			t.Deletes, t.DeleteRows = "d-"+name+".deletes.tsv", int64(len(seen))
			out[t.Deletes] = dels
		}
		if len(ins) > 0 {
			t.Inserts, t.InsertRows = "d-"+name+".inserts.tsv", n
			out[t.Inserts] = ins
		}
		tables = append(tables, t)
	}
	return tables, out, nil
}

// pkOnlyRefusals: the indexes whose PK-only target was refused, and why (the status).
func pkOnlyRefusals(metas []*indexMeta) map[string]string {
	var out map[string]string
	for _, m := range metas {
		if m.pkOnlyRefused == "" {
			continue
		}
		if out == nil {
			out = map[string]string{}
		}
		out[m.idx.Name] = m.pkOnlyRefused
	}
	return out
}
