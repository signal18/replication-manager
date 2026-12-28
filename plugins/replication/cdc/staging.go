// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/plugins/replication/wire"
	"github.com/signal18/replication-manager/utils/dbhelper"
)

// The accumulation (CDC_CORE.md): with a merge interval, each checkpoint goes at once to an
// InnoDB staging on the target, per carried table a rows table (the rows to put, by key: a
// later change of a key replaces the earlier one) and a keys table (every key deleted or
// replaced), in one InnoDB transaction: a checkpoint staged twice gives the same staging.
// Every merge interval the staging is merged into the destination in bulk, per table in one
// destination transaction: the staged keys deleted in batches of explicit keys (a
// cross-engine DELETE ... IN (SELECT ...) of the staging crashed a columnar engine's server),
// the staged rows inserted; only then the staging is purged, in one InnoDB transaction.
// There is no transaction across the two engines: a merge stopped anywhere is run again whole
// and gives the same table (the keys deleted again, the same rows inserted again).

// mergeKeysBatch: the keys of one DELETE of a merge
const mergeKeysBatch = 1000

// merged is the last merge of the staging, <name>.merged.json: the checkpoint and GTID it holds up
// to, when it ended (the next merge is due a merge period after it), how long the last merge that
// had something to merge took, and the moving average of those durations (wire.MergeAvgMs), kept
// here so that a restart of the plugin keeps its self-tuned period.
type merged struct {
	Seq    int64     `json:"seq"`
	GTID   string    `json:"gtid"`
	At     time.Time `json:"at"`
	TookMs int64     `json:"tookMs"`
	AvgMs  int64     `json:"avgMs,omitempty"`
}

// StagingNames are the rows and keys tables of the destination schema.table of index in the
// staging, in wire.CDCSchema: cdc_<index>_<schema>_<table>_stage_rows and _stage_keys (TableName).
func StagingNames(index, schema, table string) (rows, keys string) {
	return TableName(index, schema, table, RoleStageRows), TableName(index, schema, table, RoleStageKeys)
}

// stagingComment is the comment of a staging rows table: its index and the table it stages, read
// back by the merge (stagedTables), the mapping of a name shortened by its checksum.
func stagingComment(index, schema, table string) string {
	return stagingCommentPrefix + index + ": " + schema + "." + table
}

// stagingCommentPrefix starts the comment of a staging rows table: its index, then the table
const stagingCommentPrefix = "replication-manager CDC staging of index "

// parseStagingComment is the index and schema.table of a staging rows table's comment.
func parseStagingComment(c string) (index, table string, ok bool) {
	rest, found := strings.CutPrefix(c, stagingCommentPrefix)
	if !found {
		return "", "", false
	}
	return strings.Cut(rest, ": ")
}

// stage applies checkpoint m to the staging on conn: the staging tables created when missing
// (a DDL, before the transaction), then in one transaction each table's keys deleted from its
// rows table and added to its keys table, its rows loaded.
func stage(ctx context.Context, conn *sqlx.Conn, dest Destination, m wire.Manifest, files map[string][]byte, name func(wire.TableFiles) string, savePosition func(*sqlx.Conn) error) error {
	for _, t := range m.Tables {
		index := IndexOfDest(t.Schema, t.Table)
		rows, keys := StagingNames(index, t.Schema, t.Table)
		if q, err := dbhelper.CreateStagingTables(ctx, conn, nil, wire.CDCSchema, rows, keys, t.Schema, t.Table, stagingComment(index, t.Schema, t.Table), t.KeyColumns); err != nil {
			return fmt.Errorf("staging of %s.%s: %w (%s)", t.Schema, t.Table, err, q)
		}
		// set-based (SourceKeys): per source table, the rows table keyed on its columns and the
		// table of its changed keys, made before the transaction (a DDL commits)
		for _, sk := range t.SourceKeys {
			if q, err := dbhelper.EnsureLeadingKey(ctx, conn, wire.CDCSchema, rows, sourceKeyIndexName(sk.Columns), sk.Columns); err != nil {
				return fmt.Errorf("staging of %s.%s, the key of %s: %w (%s)", t.Schema, t.Table, sk.Table, err, q)
			}
			if q, err := dbhelper.CreateKeysTable(ctx, conn, wire.CDCSchema, SourceKeysTable(index, t.Schema, t.Table, sk.Columns), wire.CDCSchema, rows, sk.Columns); err != nil {
				return fmt.Errorf("staging of %s.%s, the keys of %s: %w (%s)", t.Schema, t.Table, sk.Table, err, q)
			}
		}
	}
	if _, err := conn.ExecContext(ctx, "START TRANSACTION"); err != nil {
		return err
	}
	for _, t := range m.Tables {
		index := IndexOfDest(t.Schema, t.Table)
		rows, keys := StagingNames(index, t.Schema, t.Table)
		addKeys := func(batch [][]interface{}) error {
			_, err := dbhelper.InsertIgnoreKeys(ctx, conn, wire.CDCSchema, keys, t.KeyColumns, batch)
			return err
		}
		// the changed source keys accumulate for the merge (its delete, one join per source
		// table); the rows table drops the rows they reach of this checkpoint only (dest.Apply)
		for _, sk := range t.SourceKeys {
			if q, err := dbhelper.InsertIgnoreKeys(ctx, conn, wire.CDCSchema, SourceKeysTable(index, t.Schema, t.Table, sk.Columns), sk.Columns, decodeKeys(files[sk.Keys])); err != nil {
				rollbackFresh(conn)
				return fmt.Errorf("staged keys of %s for %s.%s: %w (%s)", sk.Table, t.Schema, t.Table, err, q)
			}
		}
		if _, err := dest.Apply(ctx, conn, wire.CDCSchema, rows, t, files, name(t), addKeys); err != nil {
			rollbackFresh(conn)
			return err
		}
	}
	// the checkpoint's position in the same transaction (CDC_S3_STREAM.md, crash recovery)
	if savePosition != nil {
		if err := savePosition(conn); err != nil {
			rollbackFresh(conn)
			return fmt.Errorf("the position in the staging: %w", err)
		}
	}
	_, err := conn.ExecContext(ctx, "COMMIT")
	return err
}

// rollbackFresh rolls back with a context of its own: the caller's may be the cancelled one.
func rollbackFresh(conn *sqlx.Conn) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	conn.ExecContext(ctx, "ROLLBACK")
}

// stagedTables are the carried tables and those the staging holds for one of indexes (a rows
// table names its index and table in its comment), each once. The staging of another reader of
// the same target (other indexes) is never merged here.
func stagedTables(ctx context.Context, reader *sqlx.Conn, carried []string, indexes map[string]bool) ([]string, error) {
	seen := map[string]bool{}
	var out []string
	for _, t := range carried {
		if !seen[t] {
			seen[t] = true
			out = append(out, t)
		}
	}
	comments, _, err := dbhelper.GetTableCommentsBySuffix(ctx, reader, wire.CDCSchema, "_"+RoleStageRows)
	if err != nil {
		return nil, err
	}
	for _, cm := range comments {
		if index, t, ok := parseStagingComment(cm); ok && indexes[index] && !seen[t] {
			seen[t] = true
			out = append(out, t)
		}
	}
	return out, nil
}

func readMerged(path string) (*merged, error) {
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var m merged
	return &m, json.Unmarshal(b, &m)
}

func writeMerged(path string, m merged) error {
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0640); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// mergeAll merges the staging of every carried table into the destination: conn the
// destination's session, reader a second connection reading the staged keys.
func mergeAll(ctx context.Context, conn, reader *sqlx.Conn, tables []string) error {
	for _, name := range tables {
		schema, table, ok := strings.Cut(name, ".")
		if !ok {
			continue
		}
		if err := mergeTable(ctx, conn, reader, schema, table); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
	}
	return nil
}

func mergeTable(ctx context.Context, conn, reader *sqlx.Conn, schema, table string) error {
	index := IndexOfDest(schema, table)
	rows, keys := StagingNames(index, schema, table)
	keyColumns, _, err := dbhelper.GetColumnNamesConn(ctx, reader, wire.CDCSchema, keys)
	if err != nil {
		return err
	}
	if len(keyColumns) == 0 {
		return nil // nothing staged for it yet
	}
	// the source keys tables of a set-based staging, each with its columns; for a column store,
	// their copies in its engine made before the transaction (a DDL commits)
	engine, q, err := dbhelper.TableEngineConn(ctx, reader, nil, schema, table)
	if err != nil {
		return fmt.Errorf("the engine of %s.%s: %w (%s)", schema, table, err, q)
	}
	// DuckDB takes the staged keys as one IN list of tuples: one pass, where an OR list is a
	// recursion as deep as its keys in its optimizer (DeleteRowsByKeyOrMax)
	inList := strings.EqualFold(engine, "DuckDB")
	sourceKeys, err := stagedSourceKeys(ctx, conn, reader, index, schema, table, engine)
	if err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, "START TRANSACTION"); err != nil {
		return err
	}
	rollback := func(err error) error {
		rollbackFresh(conn)
		return err
	}
	if q, err := dbhelper.ForEachKeyBatch(ctx, reader, wire.CDCSchema, keys, keyColumns, mergeKeysBatch, func(batch [][]interface{}) error {
		return deleteStagedKeys(ctx, conn, schema, table, keyColumns, batch, inList)
	}); err != nil {
		return rollback(fmt.Errorf("delete of the staged keys: %w (%s)", err, q))
	}
	for _, sk := range sourceKeys {
		if err := sk.deleteFrom(ctx, conn, reader, schema, table); err != nil {
			return rollback(err)
		}
	}
	// the columns both tables have: the destination changed by hand after a DDL on the source
	// (WARN0341) keeps merging, a column it lacks is left out, one the staging lacks takes its
	// default
	cols, _, err := dbhelper.GetCommonColumnNames(ctx, reader, wire.CDCSchema, rows, schema, table)
	if err != nil {
		return rollback(err)
	}
	if q, err := dbhelper.InsertSelectColumns(ctx, conn, schema, table, wire.CDCSchema, rows, cols); err != nil {
		return rollback(fmt.Errorf("insert of the staged rows: %w (%s)", err, q))
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return err
	}
	// the destination holds the staging: purged in one transaction (a rows table emptied
	// without its keys table would delete those rows at the next merge)
	return purgeStaging(ctx, conn, keys, rows, sourceKeys)
}

// purgeStaging empties the staging of one destination table in one transaction: its keys, its
// rows and its source keys tables.
func purgeStaging(ctx context.Context, conn *sqlx.Conn, keys, rows string, sourceKeys []stagedSourceKey) error {
	if _, err := conn.ExecContext(ctx, "START TRANSACTION"); err != nil {
		return err
	}
	purge := []string{keys, rows}
	for _, sk := range sourceKeys {
		purge = append(purge, sk.table)
	}
	for _, t := range purge {
		if _, err := dbhelper.DeleteAllRows(ctx, conn, wire.CDCSchema, t); err != nil {
			rollbackFresh(conn)
			return err
		}
	}
	_, err := conn.ExecContext(ctx, "COMMIT")
	return err
}

// dropStaged empties what the staging holds for schema.table, never merged: a version switched in
// holds every change staged (the live position it covers), merged it would put older rows back.
func dropStaged(ctx context.Context, conn, reader *sqlx.Conn, schema, table string) error {
	index := IndexOfDest(schema, table)
	rows, keys := StagingNames(index, schema, table)
	keyColumns, _, err := dbhelper.GetColumnNamesConn(ctx, reader, wire.CDCSchema, keys)
	if err != nil || len(keyColumns) == 0 {
		return err // nothing staged for it
	}
	engine, q, err := dbhelper.TableEngineConn(ctx, reader, nil, schema, table)
	if err != nil {
		return fmt.Errorf("the engine of %s.%s: %w (%s)", schema, table, err, q)
	}
	sourceKeys, err := stagedSourceKeys(ctx, conn, reader, index, schema, table, engine)
	if err != nil {
		return err
	}
	return purgeStaging(ctx, conn, keys, rows, sourceKeys)
}

// deleteStagedKeys deletes from schema.table the rows of one batch of staged keys: by an IN list
// of tuples when inList (DuckDB), the keys with a NULL part, which an IN list never matches, by
// DeleteRowsByKey (IS NULL); by DeleteRowsByKey otherwise.
func deleteStagedKeys(ctx context.Context, conn *sqlx.Conn, schema, table string, cols []string, batch [][]interface{}, inList bool) error {
	if !inList {
		_, err := dbhelper.DeleteRowsByKey(ctx, conn, schema, table, cols, batch)
		return err
	}
	var plain, withNull [][]interface{}
	for _, k := range batch {
		if hasNullPart(k) {
			withNull = append(withNull, k)
		} else {
			plain = append(plain, k)
		}
	}
	if len(plain) > 0 {
		if _, err := deleteKeysIn(ctx, conn, schema, table, cols, plain); err != nil {
			return err
		}
	}
	_, err := dbhelper.DeleteRowsByKey(ctx, conn, schema, table, cols, withNull)
	return err
}

// hasNullPart: a key with a NULL part.
func hasNullPart(k []interface{}) bool {
	for _, v := range k {
		if v == nil {
			return true
		}
	}
	return false
}

// stagedSourceKey is a source keys table of a staging (SourceKeysTable), its columns, and for a
// column store destination the copy of its keys in that engine (destKeys, "" for a row engine).
type stagedSourceKey struct {
	table    string
	cols     []string
	destKeys string
	// inList: delete by IN lists of the staged keys (DuckDB: a join of its own deletes row by
	// row, an IN list in one pass)
	inList bool
}

// stagedSourceKeys lists the source keys tables of the staging of the destination schema.table of
// index. For a column store destination (ApplyConsolidated) it makes, when missing, each one's copy
// in the destination's engine: a ColumnStore join with an InnoDB table needs its cross-engine
// credentials (CAL0002), a join of two ColumnStore tables does not.
func stagedSourceKeys(ctx context.Context, conn, reader *sqlx.Conn, index, schema, table, engine string) ([]stagedSourceKey, error) {
	names, q, err := dbhelper.ListTablesWithPrefix(ctx, reader, wire.CDCSchema, SourceKeysPrefix(index, schema, table))
	if err != nil {
		return nil, fmt.Errorf("the staged source keys: %w (%s)", err, q)
	}
	if len(names) == 0 {
		return nil, nil
	}
	var out []stagedSourceKey
	for _, n := range names {
		cols, q, err := dbhelper.GetColumnNamesConn(ctx, reader, wire.CDCSchema, n)
		if err != nil {
			return nil, fmt.Errorf("the columns of %s: %w (%s)", n, err, q)
		}
		sk := stagedSourceKey{table: n, cols: cols}
		if strings.EqualFold(engine, "DuckDB") {
			sk.inList = true
		} else if EngineApplyOf(engine) == ApplyConsolidated {
			sk.destKeys = destKeysTable(index, schema, table, cols)
			if q, err := dbhelper.CreateEngineKeysTable(ctx, conn, wire.CDCSchema, sk.destKeys, schema, table, engine, cols); err != nil {
				// no copy: the explicit keys of the fallback
				sk.destKeys = ""
				_ = q
			}
		}
		out = append(out, sk)
	}
	return out, nil
}

// deleteFrom deletes from the destination schema.table the rows the staged keys of sk reach: one
// join with the keys (a row engine), or with their copy in the column store's engine; a join the
// engine refuses falls back to explicit keys, mergeKeysBatch at a time (the halving of an IN list
// the column store refuses, error 1178).
func (sk stagedSourceKey) deleteFrom(ctx context.Context, conn, reader *sqlx.Conn, schema, table string) error {
	if sk.inList {
		if q, err := dbhelper.ForEachKeyBatch(ctx, reader, wire.CDCSchema, sk.table, sk.cols, consolidatedKeysBatch, func(batch [][]interface{}) error {
			_, err := deleteKeysIn(ctx, conn, schema, table, sk.cols, batch)
			return err
		}); err != nil {
			return fmt.Errorf("delete of the staged keys of %s: %w (%s)", sk.table, err, q)
		}
		return nil
	}
	if sk.destKeys == "" {
		if _, err := dbhelper.DeleteRowsJoinTable(ctx, conn, schema, table, wire.CDCSchema, sk.table, sk.cols, false); err == nil {
			return nil
		}
	} else {
		var err error
		var q string
		if q, err = dbhelper.DeleteAllRows(ctx, conn, wire.CDCSchema, sk.destKeys); err == nil {
			if q, err = dbhelper.InsertSelectColumns(ctx, conn, wire.CDCSchema, sk.destKeys, wire.CDCSchema, sk.table, sk.cols); err == nil {
				if _, err = dbhelper.DeleteRowsJoinTable(ctx, conn, schema, table, wire.CDCSchema, sk.destKeys, sk.cols, false); err == nil {
					return nil
				}
			}
		}
		_ = q
	}
	if q, err := dbhelper.ForEachKeyBatch(ctx, reader, wire.CDCSchema, sk.table, sk.cols, consolidatedKeysBatch, func(batch [][]interface{}) error {
		_, err := deleteKeysIn(ctx, conn, schema, table, sk.cols, batch)
		return err
	}); err != nil {
		return fmt.Errorf("delete of the staged keys of %s: %w (%s)", sk.table, err, q)
	}
	return nil
}
