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

// The partitioned destination of a CDC index (CDC_CORE.md "Partitioning"): a table
// partitioned by RANGE on a time column, its partitions named and bounded by the CDC core
// (one per period), the next ones added ahead of time. RANGE COLUMNS on a DATE, DATETIME or
// integer column; RANGE (UNIX_TIMESTAMP(col)) on a TIMESTAMP column, which RANGE COLUMNS does not take.
// Each function answers for a PostgreSQL target too (T23, schema_cdc_postgres.go): declarative
// RANGE partitions, one table per partition (<table>_<partition>), chosen by the connection.

// RangePartition is one partition: its name and the value it holds less than, a date or a
// datetime literal ('2026-12-01', '2026-12-01 00:00:00'), or an integer (an id range).
type RangePartition struct {
	Name     string
	LessThan string
}

var (
	partitionName    = regexp.MustCompile(`^[A-Za-z0-9_]{1,64}$`)
	partitionLiteral = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}( [0-9]{2}:[0-9]{2}:[0-9]{2})?$`)
	partitionInteger = regexp.MustCompile(`^-?[0-9]{1,20}$`)
)

func rangePartitionsSQL(unixTimestamp bool, parts []RangePartition) (string, error) {
	if len(parts) == 0 {
		return "", fmt.Errorf("no partition")
	}
	out := make([]string, len(parts))
	for i, p := range parts {
		if !partitionName.MatchString(p.Name) {
			return "", fmt.Errorf("partition %q: invalid name", p.Name)
		}
		var bound string
		switch {
		case partitionInteger.MatchString(p.LessThan):
			bound = p.LessThan // an integer column (an id range)
		case partitionLiteral.MatchString(p.LessThan):
			bound = "'" + p.LessThan + "'"
			if unixTimestamp {
				bound = "UNIX_TIMESTAMP(" + bound + ")"
			}
		default:
			return "", fmt.Errorf("partition %q less than %q: invalid", p.Name, p.LessThan)
		}
		out[i] = "PARTITION " + QuoteMySQLIdentifier(p.Name) + " VALUES LESS THAN (" + bound + ")"
	}
	return strings.Join(out, ", "), nil
}

// RangePartitionClause is the PARTITION BY clause of column with parts.
func RangePartitionClause(column string, unixTimestamp bool, parts []RangePartition) (string, error) {
	list, err := rangePartitionsSQL(unixTimestamp, parts)
	if err != nil {
		return "", err
	}
	if unixTimestamp {
		return "PARTITION BY RANGE (UNIX_TIMESTAMP(" + QuoteMySQLIdentifier(column) + ")) (" + list + ")", nil
	}
	return "PARTITION BY RANGE COLUMNS(" + QuoteMySQLIdentifier(column) + ") (" + list + ")", nil
}

// PartitionTable partitions schema.table on conn by clause (RangePartitionClause): the
// destination is made, still empty, then partitioned.
func PartitionTable(ctx context.Context, conn *sqlx.Conn, schema, table, clause string) (string, error) {
	quoted, err := QuoteMySQLTableIdentifier(schema + "." + table)
	if err != nil {
		return "", err
	}
	query := "ALTER TABLE " + quoted + " " + clause
	_, err = conn.ExecContext(ctx, query)
	return query, err
}

// AddRangePartitions adds parts after the last partition of schema.table.
func AddRangePartitions(ctx context.Context, conn *sqlx.Conn, schema, table string, unixTimestamp bool, parts []RangePartition) (string, error) {
	if IsPostgresConn(conn) {
		return addRangePartitionsPostgres(ctx, conn, schema, table, unixTimestamp, parts)
	}
	quoted, err := QuoteMySQLTableIdentifier(schema + "." + table)
	if err != nil {
		return "", err
	}
	list, err := rangePartitionsSQL(unixTimestamp, parts)
	if err != nil {
		return "", err
	}
	query := "ALTER TABLE " + quoted + " ADD PARTITION (" + list + ")"
	_, err = conn.ExecContext(ctx, query)
	return query, err
}

// SplitFirstRangePartition gives schema.table, partitioned by RANGE, the partitions lower lying
// below its first partition first (whose range holds every lower value until then), first keeping
// its own bound: an init's rows routed below the period the destination was made from (its earliest
// value no longer read before the load, 09/12). MariaDB and MySQL: ALTER TABLE ... REORGANIZE
// PARTITION first INTO (lower..., first): the rows of first, if any, go to their partition.
// PostgreSQL (its first partition FROM MINVALUE): in one transaction first is detached and renamed,
// lower made from MINVALUE, first made again from the last of them, its rows put back through the
// parent, the old one dropped. It returns the statements run.
func SplitFirstRangePartition(ctx context.Context, conn *sqlx.Conn, schema, table string, unixTimestamp bool, first RangePartition, lower []RangePartition) (string, error) {
	if len(lower) == 0 {
		return "", fmt.Errorf("no partition to split %s off", first.Name)
	}
	if !partitionName.MatchString(first.Name) {
		return "", fmt.Errorf("partition %q: invalid name", first.Name)
	}
	if IsPostgresConn(conn) {
		parent, err := pgTable(schema, table)
		if err != nil {
			return "", err
		}
		child, err := pgTable(schema, table+"_"+first.Name)
		if err != nil {
			return "", err
		}
		old := table + "_" + first.Name + "__split"
		oldQuoted, err := pgTable(schema, old)
		if err != nil {
			return "", err
		}
		queries := []string{"ALTER TABLE " + parent + " DETACH PARTITION " + child, "ALTER TABLE " + child + " RENAME TO " + QuotePostgresIdentifier(old)}
		bound := "MINVALUE"
		for _, p := range append(append([]RangePartition(nil), lower...), first) {
			q, err := pgPartitionSQL(schema, table, bound, unixTimestamp, p)
			if err != nil {
				return "", err
			}
			queries = append(queries, q)
			if bound, err = pgPartitionBound(unixTimestamp, p.LessThan); err != nil {
				return "", err
			}
		}
		queries = append(queries, "INSERT INTO "+parent+" SELECT * FROM "+oldQuoted, "DROP TABLE "+oldQuoted)
		return runPostgresTx(ctx, conn, queries)
	}
	quoted, err := QuoteMySQLTableIdentifier(schema + "." + table)
	if err != nil {
		return "", err
	}
	list, err := rangePartitionsSQL(unixTimestamp, append(append([]RangePartition(nil), lower...), first))
	if err != nil {
		return "", err
	}
	query := "ALTER TABLE " + quoted + " REORGANIZE PARTITION " + QuoteMySQLIdentifier(first.Name) + " INTO (" + list + ")"
	_, err = conn.ExecContext(ctx, query)
	return query, err
}

// GetPartitionNames lists the partitions of schema.table in their order; none for a table
// that is not partitioned.
func GetPartitionNames(ctx context.Context, conn *sqlx.Conn, schema, table string) ([]string, string, error) {
	if IsPostgresConn(conn) {
		return getPartitionNamesPostgres(ctx, conn, schema, table)
	}
	var out []string
	// a Spider table's partitions from its definition (schema_spider_safe.go)
	if d, ok, q, err := spiderDefinitionIf(ctx, conn, schema, table); err != nil || ok {
		for _, p := range d.Parts {
			out = append(out, p.Name)
		}
		return out, q, err
	}
	query := "SELECT PARTITION_NAME FROM information_schema.PARTITIONS WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ? AND PARTITION_NAME IS NOT NULL ORDER BY PARTITION_ORDINAL_POSITION"
	err := conn.SelectContext(ctx, &out, query, schema, table)
	return out, query, err
}

// GetColumnDataType is the DATA_TYPE of schema.table.column (date, datetime, timestamp...),
// "" when there is no such column.
func GetColumnDataType(ctx context.Context, conn *sqlx.Conn, schema, table, column string) (string, string, error) {
	if IsPostgresConn(conn) {
		return getColumnDataTypePostgres(ctx, conn, schema, table, column)
	}
	query := "SELECT DATA_TYPE FROM information_schema.COLUMNS WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ? AND COLUMN_NAME = ?"
	var out []string
	if err := conn.SelectContext(ctx, &out, query, schema, table, column); err != nil {
		return "", query, err
	}
	if len(out) == 0 {
		return "", query, nil
	}
	return strings.ToLower(out[0]), query, nil
}

// CreateTableFromColumnsIndexed creates schema.table on conn as CreateTableFromColumns, with a
// secondary index on each of indexes; the schema created when missing.
func CreateTableFromColumnsIndexed(ctx context.Context, conn *sqlx.Conn, schema, table string, cols []ColumnDef, key []string, indexes [][]string) (string, error) {
	if IsPostgresConn(conn) {
		return createTableFromColumnsIndexedPostgres(ctx, conn, schema, table, cols, key, indexes)
	}
	q, err := CreateTableFromColumnsIndexedSQL(schema, table, cols, key, indexes)
	if err != nil {
		return q, err
	}
	queries := []string{"CREATE DATABASE IF NOT EXISTS " + QuoteMySQLIdentifier(schema), q}
	for _, s := range queries {
		if _, err := conn.ExecContext(ctx, s); err != nil {
			return s, err
		}
	}
	return strings.Join(queries, "; "), nil
}

// DropPartitions drops the partitions names of schema.table, their rows with them: the purge
// of a CDC destination's oldest periods. PostgreSQL: DROP TABLE of each partition's table.
func DropPartitions(ctx context.Context, conn *sqlx.Conn, schema, table string, names []string) (string, error) {
	if IsPostgresConn(conn) {
		return dropPartitionsPostgres(ctx, conn, schema, table, names)
	}
	quoted, err := QuoteMySQLTableIdentifier(schema + "." + table)
	if err != nil {
		return "", err
	}
	if len(names) == 0 {
		return "", fmt.Errorf("no partition to drop")
	}
	q := make([]string, len(names))
	for i, n := range names {
		if !partitionName.MatchString(n) {
			return "", fmt.Errorf("partition %q: invalid", n)
		}
		q[i] = QuoteMySQLIdentifier(n)
	}
	query := "ALTER TABLE " + quoted + " DROP PARTITION " + strings.Join(q, ", ")
	_, err = conn.ExecContext(ctx, query)
	return query, err
}
