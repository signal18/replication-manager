// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package dbhelper

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"github.com/jmoiron/sqlx"
)

// The statements of a CDC destination fed partition by partition (CDC_CORE.md "A destination with
// partition work of its own"; the S3 destination): delta tables of the destination's partitioning
// beside it, and per changed partition a work table rebuilt from the partition's own table and its
// delta, then swapped in with RENAME TABLE (one table per partition, schema_cdc_spider.go: no
// partitioned S3 table, no EXCHANGE PARTITION). MariaDB only (the S3 engine, Spider): a
// PostgreSQL server never reaches them; a PostgreSQL destination attaches and detaches its
// partitions its own way.

func quotedTable(schema, table string) (string, error) {
	return QuoteMySQLTableIdentifier(schema + "." + table)
}

// CreateTableLikeIfMissing creates schema.table LIKE likeSchema.likeTable (its columns, keys and
// partitioning) when it does not exist.
func CreateTableLikeIfMissing(ctx context.Context, conn *sqlx.Conn, schema, table, likeSchema, likeTable string) (string, error) {
	t, err := quotedTable(schema, table)
	if err != nil {
		return "", err
	}
	l, err := quotedTable(likeSchema, likeTable)
	if err != nil {
		return "", err
	}
	query := "CREATE TABLE IF NOT EXISTS " + t + " LIKE " + l
	_, err = conn.ExecContext(ctx, query)
	return query, err
}

// DropColumnsExcept drops every column of schema.table but keep (a keys table made LIKE its
// table); nothing when there is none to drop.
func DropColumnsExcept(ctx context.Context, conn *sqlx.Conn, schema, table string, keep []string) (string, error) {
	cols, q, err := GetColumnNamesConn(ctx, conn, schema, table)
	if err != nil {
		return q, err
	}
	t, err := quotedTable(schema, table)
	if err != nil {
		return "", err
	}
	var drops []string
	for _, c := range cols {
		kept := false
		for _, k := range keep {
			kept = kept || strings.EqualFold(c, k)
		}
		if !kept {
			drops = append(drops, "DROP COLUMN "+QuoteMySQLIdentifier(c))
		}
	}
	if len(drops) == 0 {
		return "", nil
	}
	query := "ALTER TABLE " + t + " " + strings.Join(drops, ", ")
	_, err = conn.ExecContext(ctx, query)
	return query, err
}

// GetPrimaryKeyColumnsConn lists the primary key columns of schema.table in their order, on conn.
func GetPrimaryKeyColumnsConn(ctx context.Context, conn *sqlx.Conn, schema, table string) ([]string, string, error) {
	if cols, q, ok, err := spiderPrimaryKey(ctx, conn, schema, table); ok || err != nil {
		return cols, q, err
	}
	query := "SELECT k.COLUMN_NAME FROM information_schema.KEY_COLUMN_USAGE k WHERE k.TABLE_SCHEMA = ? AND k.TABLE_NAME = ? AND k.CONSTRAINT_NAME = 'PRIMARY' ORDER BY k.ORDINAL_POSITION"
	var cols []string
	err := conn.SelectContext(ctx, &cols, query, schema, table)
	return cols, query, err
}

// ReplaceRows is InsertRows with REPLACE: a row of the same key is replaced (a delta table's
// rows to put, the last change wins).
func ReplaceRows(ctx context.Context, conn *sqlx.Conn, schema, table string, rows [][]interface{}) (string, error) {
	return insertRows(ctx, conn, "REPLACE", schema, table, rows)
}

// AlterEngine converts schema.table to engine (S3 for a work table before its exchange, InnoDB to
// write a table that was S3).
func AlterEngine(ctx context.Context, conn *sqlx.Conn, schema, table, engine string) (string, error) {
	t, err := quotedTable(schema, table)
	if err != nil {
		return "", err
	}
	if !partitionName.MatchString(engine) {
		return "", fmt.Errorf("engine %q: invalid", engine)
	}
	query := "ALTER TABLE " + t + " " + EngineClause(engine)
	_, err = conn.ExecContext(ctx, query)
	return query, err
}

// PartitionHasRows says whether the partition of schema.table holds a row; PostgreSQL: its
// partition's table <table>_<partition>.
func PartitionHasRows(ctx context.Context, conn *sqlx.Conn, schema, table, partition string) (bool, string, error) {
	if IsPostgresConn(conn) {
		pt, err := PartitionTableName(table, partition)
		if err != nil {
			return false, "", err
		}
		return TableHasRows(ctx, conn, schema, pt)
	}
	t, err := quotedTable(schema, table)
	if err != nil {
		return false, "", err
	}
	if !partitionName.MatchString(partition) {
		return false, "", fmt.Errorf("partition %q: invalid", partition)
	}
	query := "SELECT 1 FROM " + t + " PARTITION (" + QuoteMySQLIdentifier(partition) + ") LIMIT 1"
	var one []int
	err = conn.SelectContext(ctx, &one, query)
	return len(one) > 0, query, err
}

// CountPartitionRows counts the rows of the partition of schema.table.
func CountPartitionRows(ctx context.Context, conn *sqlx.Conn, schema, table, partition string) (int64, string, error) {
	t, err := quotedTable(schema, table)
	if err != nil {
		return 0, "", err
	}
	if !partitionName.MatchString(partition) {
		return 0, "", fmt.Errorf("partition %q: invalid", partition)
	}
	query := "SELECT COUNT(*) FROM " + t + " PARTITION (" + QuoteMySQLIdentifier(partition) + ")"
	var n int64
	err = conn.QueryRowContext(ctx, query).Scan(&n)
	return n, query, err
}

// RebuildPartitionStatements are the statements that rebuild one partition of a destination from
// its delta (deltaSchema's replaceTable and deleteTable) into a new table, never renaming one (an
// S3 table's RENAME copies its objects): build makes next (beside the partition's table current,
// of no partitioning, made from the delta's structure), copies current into it, replaces the rows
// to put, removes the keys deleted and converts it to engine under its own name; the caller then
// points the partition's reader at next (the Spider front, metadata only); after drops current and
// empties the partition's delta. Run again after a stop anywhere, they give the same partition:
// build drops a next left by a stop first; a stop after the repoint finds next current, and builds
// into the other name.
func RebuildPartitionStatements(schema, current, next, partition, deltaSchema, replaceTable, deleteTable, engine string, key []string) (build, after []string, err error) {
	t, err := quotedTable(schema, current)
	if err != nil {
		return nil, nil, err
	}
	r, err := quotedTable(deltaSchema, replaceTable)
	if err != nil {
		return nil, nil, err
	}
	d, err := quotedTable(deltaSchema, deleteTable)
	if err != nil {
		return nil, nil, err
	}
	w, err := quotedTable(schema, next)
	if err != nil {
		return nil, nil, err
	}
	if !partitionName.MatchString(partition) || !partitionName.MatchString(engine) || len(key) == 0 || current == next {
		return nil, nil, fmt.Errorf("partition %q engine %q key %v tables %s %s: invalid", partition, engine, key, current, next)
	}
	p := QuoteMySQLIdentifier(partition)
	return []string{
			"DROP TABLE IF EXISTS " + w,
			"CREATE TABLE " + w + " LIKE " + r,
			"ALTER TABLE " + w + " REMOVE PARTITIONING",
			"INSERT INTO " + w + " SELECT * FROM " + t,
			"REPLACE INTO " + w + " SELECT * FROM " + r + " PARTITION (" + p + ")",
			"DELETE w FROM " + w + " AS w JOIN " + d + " PARTITION (" + p + ") AS k USING (" + quoteColumns(key) + ")",
			"ALTER TABLE " + w + " " + EngineClause(engine),
		}, []string{
			"DROP TABLE IF EXISTS " + t,
			"ALTER TABLE " + r + " TRUNCATE PARTITION " + p,
			"ALTER TABLE " + d + " TRUNCATE PARTITION " + p,
		}, nil
}

// The index mode of a destination fed partition by partition: a change on a source table is kept
// in <t>_delete as that table's key (the source, its key columns = values) with the checkpoint's
// order, never resolved to the destination's keys (the rows may be in the delta only). The rows
// re-queried after the change go to <t>_replace with the same order (_cdc_seq). At the rebuild of a
// partition, every row the entries reach that is older than the entry is deleted; the re-queried
// ones survive. <t>_applied keeps, per partition, the order its rebuild applied entries up to (an
// entry is applied once to a partition: its rows then lose their order in the S3 table).

// SeqColumn is the order column of the delta tables of the index mode.
const SeqColumn = "_cdc_seq"

// SourceKey is a source table of an index and the destination columns holding its key.
type SourceKey struct {
	Table   string // schema.table of the source
	Columns []string
}

var sourceTableName = regexp.MustCompile(`^[A-Za-z0-9_$]{1,64}\.[A-Za-z0-9_$]{1,64}$`)

func sourceLiteral(t string) (string, error) {
	if !sourceTableName.MatchString(t) {
		return "", fmt.Errorf("source table %q: invalid", t)
	}
	return "'" + t + "'", nil
}

// CreateIndexDeltaTables makes the delta tables of an index-mode destination schema.table, in
// deltaSchema:
// <replace> LIKE it with SeqColumn added, <del> of the source keys (an id, the order, the source,
// the destination's key columns typed as cols and NULL-able), <applied> of the per-partition
// order. Each one when missing.
func CreateIndexDeltaTables(ctx context.Context, conn *sqlx.Conn, schema, table, deltaSchema, replace, del, applied string, cols []ColumnDef) (string, error) {
	t, err := quotedTable(schema, table)
	if err != nil {
		return "", err
	}
	r, err := quotedTable(deltaSchema, replace)
	if err != nil {
		return "", err
	}
	d, err := quotedTable(deltaSchema, del)
	if err != nil {
		return "", err
	}
	a, err := quotedTable(deltaSchema, applied)
	if err != nil {
		return "", err
	}
	defs := []string{"`_cdc_id` BIGINT NOT NULL AUTO_INCREMENT", "`" + SeqColumn + "` BIGINT NOT NULL", "`_cdc_src` VARCHAR(130) NOT NULL"}
	for _, c := range cols {
		if !validColumnType(c.Type) {
			return "", fmt.Errorf("column %s: invalid type %q", c.Name, c.Type)
		}
		defs = append(defs, QuoteMySQLIdentifier(c.Name)+" "+c.Type+" NULL")
	}
	defs = append(defs, "PRIMARY KEY (`_cdc_id`)", "KEY `k_seq` (`"+SeqColumn+"`)")
	queries := []string{
		"CREATE DATABASE IF NOT EXISTS " + QuoteMySQLIdentifier(deltaSchema),
		"CREATE TABLE IF NOT EXISTS " + r + " LIKE " + t,
		"CREATE TABLE IF NOT EXISTS " + d + " (" + strings.Join(defs, ", ") + ") ENGINE=InnoDB",
		"CREATE TABLE IF NOT EXISTS " + a + " (`partition` VARCHAR(64) NOT NULL PRIMARY KEY, `seq` BIGINT NOT NULL, `lo` VARCHAR(32) NULL, `hi` VARCHAR(32) NULL) ENGINE=InnoDB",
	}
	for _, q := range queries {
		if _, err := conn.ExecContext(ctx, q); err != nil {
			return q, err
		}
	}
	// the order column of the rows to put, added once
	cur, q, err := GetColumnNamesConn(ctx, conn, deltaSchema, replace)
	if err != nil {
		return q, err
	}
	for _, c := range cur {
		if c == SeqColumn {
			// a delta made before its order was indexed: the index added (online on InnoDB)
			q, err := EnsureDeltaSeqKey(ctx, conn, deltaSchema, replace)
			if err != nil {
				return q, err
			}
			return strings.Join(append(queries, q), "; "), nil
		}
	}
	// the order column and its index in one ALTER; the primary key stays the destination's (the
	// REPLACE of a row of the same key needs it, and it holds the partition columns)
	q = "ALTER TABLE " + r + " ADD COLUMN `" + SeqColumn + "` BIGINT NOT NULL DEFAULT 0, ADD KEY `k_seq` (`" + SeqColumn + "`)"
	if _, err := conn.ExecContext(ctx, q); err != nil {
		return q, err
	}
	return strings.Join(append(queries, q), "; "), nil
}

// EnsureDeltaSeqKey adds the index k_seq on the order column of the rows-to-put delta table
// schema.replace when no index starts with it (EnsureLeadingKey): a rebuild round reads
// MAX(order) of the delta (IndexDeltaMaxSeq), a full scan without it (7 min on a 212M-row, 41 GB
// delta, every round). InnoDB adds a secondary key online (in place, no lock): the apply keeps
// writing the delta. MariaDB and MySQL only (PostgreSQL has no CDC delta table).
func EnsureDeltaSeqKey(ctx context.Context, conn *sqlx.Conn, schema, replace string) (string, error) {
	return EnsureLeadingKey(ctx, conn, schema, replace, "k_seq", []string{SeqColumn})
}

// InsertSourceKeys records the changed keys of the source table src (their values in the columns
// cols of the delete table del) with the order seq.
func InsertSourceKeys(ctx context.Context, conn *sqlx.Conn, schema, del string, seq int64, src string, cols []string, keys [][]interface{}) (string, error) {
	if len(keys) == 0 {
		return "", nil
	}
	d, err := quotedTable(schema, del)
	if err != nil {
		return "", err
	}
	if _, err := sourceLiteral(src); err != nil {
		return "", err
	}
	tuple := "(?, ?, " + strings.TrimSuffix(strings.Repeat("?, ", len(cols)), ", ") + ")"
	tuples := make([]string, len(keys))
	var args []interface{}
	for i, k := range keys {
		if len(k) != len(cols) {
			return "", fmt.Errorf("a key of %d values for %d columns", len(k), len(cols))
		}
		tuples[i] = tuple
		args = append(append(args, seq, src), k...)
	}
	query := "INSERT INTO " + d + " (`" + SeqColumn + "`, `_cdc_src`, " + quoteColumns(cols) + ") VALUES " + strings.Join(tuples, ", ")
	_, err = conn.ExecContext(ctx, query, args...)
	return query, err
}

// sourceKeyJoin is the join of the work or destination rows w to the entries k of one source.
func sourceKeyJoin(sk SourceKey) (string, error) {
	lit, err := sourceLiteral(sk.Table)
	if err != nil {
		return "", err
	}
	if len(sk.Columns) == 0 {
		return "", fmt.Errorf("source %s: no key column", sk.Table)
	}
	on := []string{"k.`_cdc_src` = " + lit}
	for _, c := range sk.Columns {
		on = append(on, "w."+QuoteMySQLIdentifier(c)+" = k."+QuoteMySQLIdentifier(c))
	}
	return strings.Join(on, " AND "), nil
}

// IndexPartitionTouchedSQL says whether a row of a partition, held by its table schema.part
// (PartitionTableName), is reached by an entry of del of source sk ordered after from: the
// partition must be rebuilt.
func IndexPartitionTouchedSQL(schema, part, deltaSchema, del string, sk SourceKey, from int64) (string, error) {
	t, err := quotedTable(schema, part)
	if err != nil {
		return "", err
	}
	d, err := quotedTable(deltaSchema, del)
	if err != nil {
		return "", err
	}
	on, err := sourceKeyJoin(sk)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("SELECT 1 FROM %s AS w JOIN %s AS k ON %s WHERE k.`%s` > %d LIMIT 1", t, d, on, SeqColumn, from), nil
}

// RebuildIndexPartitionStatements rebuilds one partition of an index-mode destination into a new
// table (RebuildPartitionStatements: never a RENAME): build fills next from the partition's table
// current (order 0, older than any change) and from its rows to put, deletes every row an entry of
// order in (from, upTo] reaches when older than it, drops the order column and converts next; the
// caller points the partition's reader at next; after drops current, sets the partition's applied
// order to upTo, then empties its rows to put. Run again after a stop anywhere, they give the same
// partition: before the applied order is set, the rows to put still hold their rows with their order.
//
// fresh (IndexPartitionFresh): current holds no row and no entry of (from, upTo] exists, so next is
// the partition's rows to put alone: made empty in engine, then filled by one INSERT ... SELECT of
// cols (the destination's columns, the order column left out). MariaDB only, as the whole
// per-partition destination (repl-mariadb-s3-cdc refuses another target).
func RebuildIndexPartitionStatements(schema, current, next, partition, deltaSchema, replace, del, applied, engine string, sources []SourceKey, from, upTo int64, fresh bool, cols []string) (build, after []string, err error) {
	t, err := quotedTable(schema, current)
	if err != nil {
		return nil, nil, err
	}
	r, err := quotedTable(deltaSchema, replace)
	if err != nil {
		return nil, nil, err
	}
	d, err := quotedTable(deltaSchema, del)
	if err != nil {
		return nil, nil, err
	}
	a, err := quotedTable(deltaSchema, applied)
	if err != nil {
		return nil, nil, err
	}
	w, err := quotedTable(schema, next)
	if err != nil {
		return nil, nil, err
	}
	if !partitionName.MatchString(partition) || !partitionName.MatchString(engine) || current == next {
		return nil, nil, fmt.Errorf("partition %q engine %q tables %s %s: invalid", partition, engine, current, next)
	}
	p := QuoteMySQLIdentifier(partition)
	build = []string{
		"DROP TABLE IF EXISTS " + w,
		"CREATE TABLE " + w + " LIKE " + r,
		"ALTER TABLE " + w + " REMOVE PARTITIONING",
		"INSERT INTO " + w + " SELECT t.*, 0 FROM " + t + " AS t",
		"REPLACE INTO " + w + " SELECT * FROM " + r + " PARTITION (" + p + ")",
	}
	if fresh {
		// the partition holds nothing yet and no entry reaches its rows to put: next is made empty
		// in the pack engine (its order column dropped, its engine changed: no row to copy), then
		// filled from the rows to put with one INSERT (a key is unique in them: no REPLACE, no key
		// lookup), never through an InnoDB copy converted after (two full writes, the conversion
		// one at a time: 21k rows/s on a test host, 07/12)
		if len(cols) == 0 {
			return nil, nil, fmt.Errorf("partition %q: a fresh rebuild needs the destination's columns", partition)
		}
		// an S3 table takes no row: the rows go into an Aria table (S3's own format), moved to S3
		// once filled (one copy of Aria pages, no InnoDB table converted)
		fill := engine
		if strings.EqualFold(engine, "S3") {
			fill = EngineAriaPacked
		}
		build = []string{
			"DROP TABLE IF EXISTS " + w,
			"CREATE TABLE " + w + " LIKE " + r,
			"ALTER TABLE " + w + " REMOVE PARTITIONING",
			"ALTER TABLE " + w + " DROP COLUMN `" + SeqColumn + "`",
			"ALTER TABLE " + w + " " + EngineClause(fill),
			"INSERT INTO " + w + " (" + quoteColumns(cols) + ") SELECT " + quoteColumns(cols) + " FROM " + r + " PARTITION (" + p + ")",
		}
		if fill != engine {
			build = append(build, "ALTER TABLE "+w+" "+EngineClause(engine))
		}
		sources = nil
	}
	for _, sk := range sources {
		on, err := sourceKeyJoin(sk)
		if err != nil {
			return nil, nil, err
		}
		build = append(build, fmt.Sprintf("DELETE w FROM %s AS w JOIN %s AS k ON %s AND w.`%s` < k.`%s` WHERE k.`%s` > %d AND k.`%s` <= %d", w, d, on, SeqColumn, SeqColumn, SeqColumn, from, SeqColumn, upTo))
	}
	if !fresh {
		build = append(build,
			"ALTER TABLE "+w+" DROP COLUMN `"+SeqColumn+"`",
			"ALTER TABLE "+w+" "+EngineClause(engine),
		)
	}
	after = []string{
		"DROP TABLE IF EXISTS " + t,
		// the applied order before the rows to put are emptied: a stop between the two keeps
		// their order for the run again (an entry is never applied twice to rows that lost it)
		fmt.Sprintf("INSERT INTO %s (`partition`, `seq`) VALUES ('%s', %d) ON DUPLICATE KEY UPDATE `seq` = VALUES(`seq`)", a, partition, upTo),
		"ALTER TABLE " + r + " TRUNCATE PARTITION " + p,
	}
	return build, after, nil
}

// IndexPartitionFresh: the partition table part (in schema) holds no row and the index-mode delete
// table del (in deltaSchema) holds no entry ordered in (from, upTo]: its rebuild is its rows to put
// alone (RebuildIndexPartitionStatements' fresh). A missing part counts as empty. MariaDB only (the
// per-partition destination's).
func IndexPartitionFresh(ctx context.Context, conn *sqlx.Conn, schema, part, deltaSchema, del string, from, upTo int64) (bool, string, error) {
	if has, q, err := TableExists(ctx, conn, schema, part); err != nil {
		return false, q, err
	} else if has {
		if rows, q, err := TableHasRows(ctx, conn, schema, part); err != nil || rows {
			return false, q, err
		}
	}
	d, err := quotedTable(deltaSchema, del)
	if err != nil {
		return false, "", err
	}
	query := fmt.Sprintf("SELECT 1 FROM %s WHERE `%s` > ? AND `%s` <= ? LIMIT 1", d, SeqColumn, SeqColumn)
	var one []int
	if err := conn.SelectContext(ctx, &one, query, from, upTo); err != nil {
		return false, query, err
	}
	return len(one) == 0, query, nil
}

// IndexDeltaMaxSeq is the highest order the delta tables of an index-mode destination hold.
func IndexDeltaMaxSeq(ctx context.Context, conn *sqlx.Conn, schema, replace, del string) (int64, string, error) {
	r, err := quotedTable(schema, replace)
	if err != nil {
		return 0, "", err
	}
	d, err := quotedTable(schema, del)
	if err != nil {
		return 0, "", err
	}
	query := "SELECT GREATEST(IFNULL((SELECT MAX(`" + SeqColumn + "`) FROM " + r + "), 0), IFNULL((SELECT MAX(`" + SeqColumn + "`) FROM " + d + "), 0))"
	var n int64
	err = conn.QueryRowContext(ctx, query).Scan(&n)
	return n, query, err
}

// PartitionAppliedSeqs is the order each partition's rebuild applied entries up to (none: 0).
func PartitionAppliedSeqs(ctx context.Context, conn *sqlx.Conn, schema, applied string) (map[string]int64, string, error) {
	a, err := quotedTable(schema, applied)
	if err != nil {
		return nil, "", err
	}
	query := "SELECT `partition`, `seq` FROM " + a
	rows, err := conn.QueryContext(ctx, query)
	if err != nil {
		return nil, query, err
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var p string
		var s int64
		if err := rows.Scan(&p, &s); err != nil {
			return nil, query, err
		}
		out[p] = s
	}
	return out, query, rows.Err()
}

// SetPartitionApplied records that partition holds every entry up to seq (a rebuild, or no row
// it holds is reached).
func SetPartitionApplied(ctx context.Context, conn *sqlx.Conn, schema, applied, partition string, seq int64) (string, error) {
	a, err := quotedTable(schema, applied)
	if err != nil {
		return "", err
	}
	// its range (lo, hi) kept: the live view finds a row's partition by it
	query := "INSERT INTO " + a + " (`partition`, `seq`) VALUES (?, ?) ON DUPLICATE KEY UPDATE `seq` = VALUES(`seq`)"
	_, err = conn.ExecContext(ctx, query, partition, seq)
	return query, err
}

// PurgeSourceKeys removes the entries every partition applied (order up to seq).
func PurgeSourceKeys(ctx context.Context, conn *sqlx.Conn, schema, del string, seq int64) (string, error) {
	d, err := quotedTable(schema, del)
	if err != nil {
		return "", err
	}
	query := "DELETE FROM " + d + " WHERE `" + SeqColumn + "` <= ?"
	_, err = conn.ExecContext(ctx, query, seq)
	return query, err
}

// ReplaceRowsWithSeq puts rows (the destination's columns) into an index-mode rows-to-put table,
// each with the order seq.
func ReplaceRowsWithSeq(ctx context.Context, conn *sqlx.Conn, schema, replace string, seq int64, rows [][]interface{}) (string, error) {
	return putRowsWithSeq(ctx, conn, "REPLACE", schema, replace, seq, rows)
}

// InsertRowsWithSeq is ReplaceRowsWithSeq with a plain INSERT: rows new to the table (an init part
// of a version's build), no key looked up per row. A key already there is an error, never replaced.
func InsertRowsWithSeq(ctx context.Context, conn *sqlx.Conn, schema, replace string, seq int64, rows [][]interface{}) (string, error) {
	return putRowsWithSeq(ctx, conn, "INSERT", schema, replace, seq, rows)
}

func putRowsWithSeq(ctx context.Context, conn *sqlx.Conn, verb, schema, replace string, seq int64, rows [][]interface{}) (string, error) {
	with := make([][]interface{}, len(rows))
	for i, r := range rows {
		with[i] = append(append([]interface{}(nil), r...), seq)
	}
	return insertRows(ctx, conn, verb, schema, replace, with)
}

// SetTableComment sets the comment of schema.table (at most 2048 characters: a delta table keeps
// the sources it was made for in it).
func SetTableComment(ctx context.Context, conn *sqlx.Conn, schema, table, comment string) (string, error) {
	t, err := quotedTable(schema, table)
	if err != nil {
		return "", err
	}
	if len(comment) > 2048 {
		return "", fmt.Errorf("a comment of %d characters, 2048 at most", len(comment))
	}
	// a DDL takes no placeholder: the comment is quoted here
	query := "ALTER TABLE " + t + " COMMENT = '" + strings.ReplaceAll(strings.ReplaceAll(comment, `\`, `\\`), "'", "''") + "'"
	_, err = conn.ExecContext(ctx, query)
	return query, err
}

// GetTableComment is the comment of schema.table, "" when none or no such table.
func GetTableComment(ctx context.Context, conn *sqlx.Conn, schema, table string) (string, string, error) {
	query := "SELECT TABLE_COMMENT FROM information_schema.TABLES WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ?"
	var out []string
	if err := conn.SelectContext(ctx, &out, query, schema, table); err != nil {
		return "", query, err
	}
	if len(out) == 0 {
		return "", query, nil
	}
	return out[0], query, nil
}

// SetPartitionRange records a partition's range (literals of its column, lo "" none: the first
// partition) in <applied>, its applied order kept (0 for a new one): the live view finds a row's
// partition by it.
func SetPartitionRange(ctx context.Context, conn *sqlx.Conn, schema, applied, partition, lo, hi string) (string, error) {
	a, err := quotedTable(schema, applied)
	if err != nil {
		return "", err
	}
	var l interface{}
	if lo != "" {
		l = lo
	}
	query := "INSERT INTO " + a + " (`partition`, `seq`, `lo`, `hi`) VALUES (?, 0, ?, ?) ON DUPLICATE KEY UPDATE `lo` = VALUES(`lo`), `hi` = VALUES(`hi`)"
	_, err = conn.ExecContext(ctx, query, partition, l, hi)
	return query, err
}

// LiveView is the view over a destination fed partition by partition and its delta (the S3
// destination): what the partitions hold, the rows waiting in the delta applied, each row once
// in its newest version.
type LiveView struct {
	Schema, Table, View string
	// the delta tables, in DeltaSchema
	DeltaSchema     string
	Replace, Delete string
	Applied         string // index mode: the per-partition applied order and range
	Columns, Key    []string
	Sources         []SourceKey // index mode; none: table mode
	PartitionColumn string      // index mode
}

// SQL is the view's CREATE OR REPLACE VIEW.
//
// Table mode: the destination's rows whose key is neither in the rows to put nor in the keys
// deleted, then every row to put.
//
// Index mode: the destination's rows whose key is not in the rows to put and that no entry of
// <delete> newer than their partition's applied order reaches (a row's partition found by its
// range in <applied>, none: order 0), then the rows to put that no newer entry reaches.
func (v LiveView) SQL() (string, error) {
	t, err := quotedTable(v.Schema, v.Table)
	if err != nil {
		return "", err
	}
	view, err := quotedTable(v.Schema, v.View)
	if err != nil {
		return "", err
	}
	r, err := quotedTable(v.DeltaSchema, v.Replace)
	if err != nil {
		return "", err
	}
	d, err := quotedTable(v.DeltaSchema, v.Delete)
	if err != nil {
		return "", err
	}
	if len(v.Columns) == 0 || len(v.Key) == 0 {
		return "", fmt.Errorf("view %s: no column or no key", v.View)
	}
	same := func(a, b string, cols []string) string {
		out := make([]string, len(cols))
		for i, c := range cols {
			q := QuoteMySQLIdentifier(c)
			out[i] = a + "." + q + " = " + b + "." + q
		}
		return strings.Join(out, " AND ")
	}
	cols := make([]string, len(v.Columns))
	for i, c := range v.Columns {
		cols[i] = "r." + QuoteMySQLIdentifier(c)
	}
	notPut := "NOT EXISTS (SELECT 1 FROM " + r + " AS r WHERE " + same("r", "t", v.Key) + ")"
	if len(v.Sources) == 0 {
		return "CREATE OR REPLACE VIEW " + view + " AS SELECT t.* FROM " + t + " AS t WHERE " + notPut +
			" AND NOT EXISTS (SELECT 1 FROM " + d + " AS k WHERE " + same("k", "t", v.Key) + ")" +
			" UNION ALL SELECT " + strings.Join(cols, ", ") + " FROM " + r + " AS r", nil
	}
	a, err := quotedTable(v.DeltaSchema, v.Applied)
	if err != nil {
		return "", err
	}
	if v.PartitionColumn == "" {
		return "", fmt.Errorf("view %s: index mode without its partition column", v.View)
	}
	reach := func(alias string) (string, error) {
		var ors []string
		for _, sk := range v.Sources {
			lit, err := sourceLiteral(sk.Table)
			if err != nil {
				return "", err
			}
			ors = append(ors, "(k.`_cdc_src` = "+lit+" AND "+same("k", alias, sk.Columns)+")")
		}
		return "(" + strings.Join(ors, " OR ") + ")", nil
	}
	rt, err := reach("t")
	if err != nil {
		return "", err
	}
	rr, err := reach("r")
	if err != nil {
		return "", err
	}
	pc := "t." + QuoteMySQLIdentifier(v.PartitionColumn)
	applied := "IFNULL((SELECT a.`seq` FROM " + a + " AS a WHERE (a.`lo` IS NULL OR " + pc + " >= a.`lo`) AND " + pc + " < a.`hi` LIMIT 1), 0)"
	return "CREATE OR REPLACE VIEW " + view + " AS SELECT t.* FROM " + t + " AS t WHERE " + notPut +
		" AND NOT EXISTS (SELECT 1 FROM " + d + " AS k WHERE " + rt + " AND k.`" + SeqColumn + "` > " + applied + ")" +
		" UNION ALL SELECT " + strings.Join(cols, ", ") + " FROM " + r + " AS r WHERE NOT EXISTS (SELECT 1 FROM " + d + " AS k WHERE " + rr + " AND k.`" + SeqColumn + "` > r.`" + SeqColumn + "`)", nil
}

// CreateLiveView creates or replaces the view v.
func CreateLiveView(ctx context.Context, conn *sqlx.Conn, v LiveView) (string, error) {
	q, err := v.SQL()
	if err != nil {
		return q, err
	}
	_, err = conn.ExecContext(ctx, q)
	return q, err
}

// DropViewIfExists drops the view schema.view (the live view turned off).
func DropViewIfExists(ctx context.Context, conn *sqlx.Conn, schema, view string) (string, error) {
	t, err := quotedTable(schema, view)
	if err != nil {
		return "", err
	}
	query := "DROP VIEW IF EXISTS " + t
	_, err = conn.ExecContext(ctx, query)
	return query, err
}
