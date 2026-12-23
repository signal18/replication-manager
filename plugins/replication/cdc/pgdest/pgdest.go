// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

// Package pgdest is the PostgreSQL destination of the CDC core (repl-mariadb-postgresql-cdc,
// CDC_POSTGRESQL_DESTINATION.md), a package of its own so that only its plugin links the pgx
// driver.
package pgdest

import (
	"bytes"
	"context"
	"fmt"
	"hash/crc32"
	"strconv"
	"strings"
	"sync"

	"github.com/jackc/pgx/v5/stdlib"
	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/plugins/replication/cdc"
	"github.com/signal18/replication-manager/plugins/replication/wire"
	"github.com/signal18/replication-manager/utils/dbhelper"
)

// PostgreSQL is the PostgreSQL destination of the CDC core (repl-mariadb-postgresql-cdc,
// CDC_POSTGRESQL_DESTINATION.md): a MariaDB source's tables into tables of a PostgreSQL server,
// partitioned by RANGE when the index says so. The core makes the tables (the dbhelper target
// functions answer for PostgreSQL: the MariaDB types mapped one to one, declarative partitions);
// this destination applies a checkpoint's table in PostgreSQL's way: the keys copied into a
// temporary table and deleted with one DELETE ... USING, the rows copied in with COPY FROM STDIN.
// Transactional: each checkpoint and its position in one PostgreSQL transaction (Positioner,
// replication_manager_schema.cdc_position of the target's database).
//
// This is the public edition: table mode only (the tables copied as they are). The index mode
// (the set-based apply of an index's micro checkpoints by source key) is the enterprise edition's,
// built from the same plugin with its own destination around this one; RefuseMode says so.
type PostgreSQL struct{}

// PostgreSQLName is the plugin's name, the destination of its TOML.
const PostgreSQLName = "repl-mariadb-postgresql-cdc"

func (PostgreSQL) Name() string { return PostgreSQLName }

// Refuse: every table the core can describe is made by the core with the mapped types (a type
// without a PostgreSQL equivalent is refused there, at its CREATE, with the column).
func (PostgreSQL) Refuse(d cdc.TableDesc) string { return "" }

// Create: the table the core made is already the destination's (no engine to convert); its
// column types are read again at its next apply.
func (PostgreSQL) Create(ctx context.Context, conn *sqlx.Conn, d cdc.TableDesc) error {
	forgetPostgresColumns(d.Schema, d.Table)
	return nil
}

// Session: UTC (a MariaDB TIMESTAMP is a timestamp with time zone, its values in UTC), ISO dates.
func (PostgreSQL) Session() []string {
	return []string{"SET TIME ZONE 'UTC'", "SET datestyle = 'ISO, YMD'", "SET intervalstyle = 'postgres'"}
}

// RefuseMode: the public edition copies tables; an index is the enterprise edition's.
func (PostgreSQL) RefuseMode(mode string) string {
	if strings.EqualFold(mode, wire.IndexModeTable) {
		return ""
	}
	return "the index mode into PostgreSQL is in the enterprise edition of " + PostgreSQLName + ": this edition copies tables only"
}

// RefuseEngine: PostgreSQL has no storage engine per table.
func (PostgreSQL) RefuseEngine(engine string) string {
	if e := strings.TrimSpace(engine); e == "" || strings.EqualFold(e, "postgresql") {
		return ""
	}
	return fmt.Sprintf("target engine %s: a PostgreSQL destination has no storage engine to choose", engine)
}

func (PostgreSQL) Truncate(ctx context.Context, conn *sqlx.Conn, schema, table string) error {
	forgetPostgresColumns(schema, table)
	return cdc.InnoDB{}.Truncate(ctx, conn, schema, table)
}

func (PostgreSQL) Position(ctx context.Context, conn *sqlx.Conn, plugin string) (wire.Applied, error) {
	return cdc.InnoDB{}.Position(ctx, conn, plugin)
}

func (PostgreSQL) SavePosition(ctx context.Context, conn *sqlx.Conn, plugin string, a wire.Applied) error {
	return cdc.InnoDB{}.SavePosition(ctx, conn, plugin, a)
}

// Apply deletes the checkpoint's keys of schema.table, then copies its rows in.
func (PostgreSQL) Apply(ctx context.Context, conn *sqlx.Conn, schema, table string, t wire.TableFiles, files map[string][]byte, name string, keys func([][]interface{}) error) (string, error) {
	if keys != nil {
		return "", fmt.Errorf("%s.%s: the accumulation into PostgreSQL is not built yet: set the merge interval to 0", schema, table)
	}
	if t.Deletes != "" && len(files[t.Deletes]) > 0 {
		if q, err := PostgresDeleteKeys(ctx, conn, schema, table, t.KeyColumns, files[t.Deletes]); err != nil {
			return q, err
		}
	}
	if t.Inserts != "" && len(files[t.Inserts]) > 0 {
		if q, err := PostgresCopyRows(ctx, conn, schema, table, nil, files[t.Inserts]); err != nil {
			return q, err
		}
	}
	return "", nil
}

// postgresColumns caches each destination table's columns and their PostgreSQL types (what a
// value is encoded for), forgotten when the core makes or empties the table.
var postgresColumns sync.Map // "schema.table" -> pgCols

type pgCols struct{ names, types []string }

func forgetPostgresColumns(schema, table string) { postgresColumns.Delete(schema + "." + table) }

func postgresColumnsOf(ctx context.Context, conn *sqlx.Conn, schema, table string) (pgCols, error) {
	if c, ok := postgresColumns.Load(schema + "." + table); ok {
		return c.(pgCols), nil
	}
	names, types, q, err := dbhelper.PostgresColumnTypes(ctx, conn, schema, table)
	if err != nil {
		return pgCols{}, fmt.Errorf("the columns of %s.%s: %w (%s)", schema, table, err, q)
	}
	if len(names) == 0 {
		return pgCols{}, fmt.Errorf("%s.%s has no column on the target", schema, table)
	}
	c := pgCols{names: names, types: types}
	postgresColumns.Store(schema+"."+table, c)
	return c, nil
}

// PostgresCopyRows copies rows (the checkpoint's TSV, the columns of the destination in its
// order, or of cols when given) into schema.table with COPY FROM STDIN, each value encoded for
// its column's PostgreSQL type; a value PostgreSQL cannot hold stops it with the column.
func PostgresCopyRows(ctx context.Context, conn *sqlx.Conn, schema, table string, cols []string, rows []byte) (string, error) {
	all, err := postgresColumnsOf(ctx, conn, schema, table)
	if err != nil {
		return "", err
	}
	names, types := all.names, all.types
	if len(cols) > 0 {
		names, types = make([]string, len(cols)), make([]string, len(cols))
		for i, c := range cols {
			j := indexFold(all.names, c)
			if j < 0 {
				return "", fmt.Errorf("%s.%s has no column %s", schema, table, c)
			}
			names[i], types[i] = all.names[j], all.types[j]
		}
	}
	quoted := dbhelper.QuotePostgresIdentifier(schema) + "." + dbhelper.QuotePostgresIdentifier(table)
	return postgresCopy(ctx, conn, quoted, names, types, rows, schema+"."+table)
}

// PostgresDeleteKeys deletes the rows of schema.table whose cols hold one of keys (a TSV of their
// values): the keys copied into a temporary table of those columns' types, then one DELETE ...
// USING joined on them (the destination indexes them: its key, or an index of the source table's
// key columns).
func PostgresDeleteKeys(ctx context.Context, conn *sqlx.Conn, schema, table string, cols []string, keys []byte) (string, error) {
	if len(cols) == 0 {
		return "", fmt.Errorf("%s.%s: no key column to delete by", schema, table)
	}
	all, err := postgresColumnsOf(ctx, conn, schema, table)
	if err != nil {
		return "", err
	}
	types := make([]string, len(cols))
	qcols := make([]string, len(cols))
	on := make([]string, len(cols))
	for i, c := range cols {
		j := indexFold(all.names, c)
		if j < 0 {
			return "", fmt.Errorf("%s.%s has no key column %s", schema, table, c)
		}
		types[i] = all.types[j]
		qcols[i] = dbhelper.QuotePostgresIdentifier(all.names[j])
		on[i] = "d." + qcols[i] + " = k." + qcols[i]
	}
	quoted := dbhelper.QuotePostgresIdentifier(schema) + "." + dbhelper.QuotePostgresIdentifier(table)
	tmp := "cdc_keys_" + strconv.FormatUint(uint64(crc32.ChecksumIEEE([]byte(schema+"."+table+"|"+strings.Join(cols, ",")))), 16)
	for _, q := range []string{
		"CREATE TEMP TABLE IF NOT EXISTS " + tmp + " AS SELECT " + strings.Join(qcols, ", ") + " FROM " + quoted + " WITH NO DATA",
		"TRUNCATE " + tmp,
	} {
		if _, err := conn.ExecContext(ctx, q); err != nil {
			return q, err
		}
	}
	if q, err := postgresCopy(ctx, conn, tmp, cols, types, keys, schema+"."+table+" keys"); err != nil {
		return q, err
	}
	q := "DELETE FROM " + quoted + " d USING " + tmp + " k WHERE " + strings.Join(on, " AND ")
	_, err = conn.ExecContext(ctx, q)
	return q, err
}

func indexFold(list []string, s string) int {
	for i, v := range list {
		if strings.EqualFold(v, s) {
			return i
		}
	}
	return -1
}

// postgresCopy runs COPY target (cols) FROM STDIN with the TSV rows encoded in PostgreSQL's text
// format for types.
func postgresCopy(ctx context.Context, conn *sqlx.Conn, target string, cols, types []string, rows []byte, what string) (string, error) {
	data, err := cdc.EncodePostgresCopy(rows, cols, types)
	if err != nil {
		return "", fmt.Errorf("%s: %w", what, err)
	}
	qcols := make([]string, len(cols))
	for i, c := range cols {
		qcols[i] = dbhelper.QuotePostgresIdentifier(c)
	}
	q := "COPY " + target + " (" + strings.Join(qcols, ", ") + ") FROM STDIN"
	err = conn.Raw(func(dc any) error {
		c, ok := dc.(*stdlib.Conn)
		if !ok {
			return fmt.Errorf("COPY needs the pgx driver, the connection is a %T", dc)
		}
		_, err := c.Conn().PgConn().CopyFrom(ctx, bytes.NewReader(data), q)
		return err
	})
	if err != nil {
		return q, fmt.Errorf("%s: %w", what, err)
	}
	return q, nil
}
