// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package dbhelper

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/jmoiron/sqlx"
)

// The SQL of two shapes of a CDC index on a SQL destination (CDC_CORE.md "Payload and format"),
// both engines (T23): MariaDB (and MySQL) and PostgreSQL, branched on the connection
// (IsPostgresConn), every statement returned for the log (F11).
//
//   - The key-value shape (target_format json, msgpack or avro): <table> holds one row per
//     document, its id the primary key and the encoded row its value (MariaDB JSON or LONGBLOB,
//     PostgreSQL jsonb or bytea); <table>_rm_meta the index's description, <table>_rm_sets the
//     reverse sets of its joined keys (set, member), written by the key-value destination.
//   - The changelog (target_payload event): <table> one row per change, keyed by the checkpoint
//     and its order in it, and <schema>.rm_cdc_store_position the position committed with them.

// CDCStoreDocID is the document id column of both shapes.
const CDCStoreDocID = "replication_manager_doc_id"

// cdcStoreIdent quotes one identifier the connection's way.
func cdcStoreIdent(pg bool, name string) string {
	if pg {
		return QuotePostgreSQLIdentifier(name)
	}
	return QuoteMySQLIdentifier(name)
}

// cdcStoreTable is schema.table quoted the connection's way.
func cdcStoreTable(pg bool, schema, table string) string {
	return cdcStoreIdent(pg, schema) + "." + cdcStoreIdent(pg, table)
}

// cdcStoreEngine is a MariaDB table option ENGINE=..., "" for PostgreSQL or no engine.
func cdcStoreEngine(pg bool, engine string) string {
	if pg || engine == "" {
		return ""
	}
	return " " + EngineClause(engine)
}

func cdcStoreExec(ctx context.Context, conn *sqlx.Conn, qs ...string) (string, error) {
	for _, q := range qs {
		if _, err := conn.ExecContext(ctx, q); err != nil {
			return q, err
		}
	}
	return "", nil
}

// CDCKVCreateTables makes the key-value shape of schema.table again, empty (its former tables
// dropped: an init writes every document): the documents, the description, the reverse sets.
// jsonValue: the value is JSON (MariaDB JSON, PostgreSQL jsonb), else binary.
func CDCKVCreateTables(ctx context.Context, conn *sqlx.Conn, schema, table, engine string, jsonValue bool) (string, error) {
	pg := IsPostgresConn(conn)
	docs, meta, sets := cdcStoreTable(pg, schema, table), cdcStoreTable(pg, schema, table+"_rm_meta"), cdcStoreTable(pg, schema, table+"_rm_sets")
	id, value, blob, key := "BIGINT UNSIGNED", "LONGBLOB", "LONGBLOB", "VARCHAR(255)"
	if pg {
		id, value, blob = "NUMERIC(20,0)", "bytea", "bytea"
	}
	if jsonValue {
		value = "JSON"
		if pg {
			value = "jsonb"
		}
	}
	e := cdcStoreEngine(pg, engine)
	return cdcStoreExec(ctx, conn,
		"DROP TABLE IF EXISTS "+docs, "DROP TABLE IF EXISTS "+meta, "DROP TABLE IF EXISTS "+sets,
		"CREATE TABLE "+docs+" ("+cdcStoreIdent(pg, CDCStoreDocID)+" "+id+" NOT NULL PRIMARY KEY, "+cdcStoreIdent(pg, "value")+" "+value+" NOT NULL)"+e,
		"CREATE TABLE "+meta+" ("+cdcStoreIdent(pg, "k")+" "+key+" NOT NULL PRIMARY KEY, "+cdcStoreIdent(pg, "v")+" "+blob+" NOT NULL)"+e,
		"CREATE TABLE "+sets+" ("+cdcStoreIdent(pg, "set_key")+" "+key+" NOT NULL, "+cdcStoreIdent(pg, "member")+" "+id+" NOT NULL, PRIMARY KEY ("+cdcStoreIdent(pg, "set_key")+", "+cdcStoreIdent(pg, "member")+"))"+e)
}

// uintArgs: the ids as text arguments and their placeholders (PostgreSQL: cast to NUMERIC, so
// the primary key's index is used).
func uintArgs(pg bool, ids []uint64) ([]interface{}, string) {
	args := make([]interface{}, len(ids))
	for i, id := range ids {
		args[i] = strconv.FormatUint(id, 10)
	}
	mark := "?,"
	if pg {
		mark = "CAST(? AS NUMERIC),"
	}
	return args, strings.TrimSuffix(strings.Repeat(mark, len(ids)), ",")
}

// CDCKVGet reads the values of the documents ids of schema.table (an absent id is not in the map).
func CDCKVGet(ctx context.Context, conn *sqlx.Conn, schema, table string, ids []uint64) (map[uint64][]byte, string, error) {
	out := map[uint64][]byte{}
	if len(ids) == 0 {
		return out, "", nil
	}
	pg := IsPostgresConn(conn)
	args, marks := uintArgs(pg, ids)
	val := cdcStoreIdent(pg, "value")
	if pg && pgColumnType(ctx, conn, schema, table, "value") == "jsonb" {
		val += "::text" // jsonb as its text; a bytea is read as bytes
	}
	id := cdcStoreIdent(pg, CDCStoreDocID)
	if pg {
		id += "::text"
	}
	q := conn.Rebind("SELECT " + id + ", " + val + " FROM " + cdcStoreTable(pg, schema, table) + " WHERE " + cdcStoreIdent(pg, CDCStoreDocID) + " IN (" + marks + ")")
	rows, err := conn.QueryxContext(ctx, q, args...)
	if err != nil {
		return nil, q, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var v []byte
		if err := rows.Scan(&id, &v); err != nil {
			return nil, q, err
		}
		n, err := strconv.ParseUint(id, 10, 64)
		if err != nil {
			return nil, q, err
		}
		out[n] = append([]byte(nil), v...)
	}
	return out, q, rows.Err()
}

// CDCKVUpsert writes the documents of items (id -> value) of schema.table.
func CDCKVUpsert(ctx context.Context, conn *sqlx.Conn, schema, table string, items map[uint64][]byte) (string, error) {
	if len(items) == 0 {
		return "", nil
	}
	pg := IsPostgresConn(conn)
	ids := make([]uint64, 0, len(items))
	for id := range items {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	args := make([]interface{}, 0, 2*len(ids))
	tuple := "(?,?)"
	if pg {
		tuple = "(CAST(? AS NUMERIC),?)"
		if t := pgColumnType(ctx, conn, schema, table, "value"); t == "jsonb" {
			tuple = "(CAST(? AS NUMERIC),CAST(? AS jsonb))"
		}
	}
	for _, id := range ids {
		v := items[id]
		if pg && strings.Contains(tuple, "jsonb") {
			args = append(args, strconv.FormatUint(id, 10), string(v))
		} else {
			args = append(args, strconv.FormatUint(id, 10), v)
		}
	}
	tuples := strings.TrimSuffix(strings.Repeat(tuple+",", len(ids)), ",")
	docID, val := cdcStoreIdent(pg, CDCStoreDocID), cdcStoreIdent(pg, "value")
	q := "INSERT INTO " + cdcStoreTable(pg, schema, table) + " (" + docID + ", " + val + ") VALUES " + tuples
	if pg {
		q += " ON CONFLICT (" + docID + ") DO UPDATE SET " + val + " = EXCLUDED." + val
	} else {
		q += " ON DUPLICATE KEY UPDATE " + val + " = VALUES(" + val + ")"
	}
	q = conn.Rebind(q)
	_, err := conn.ExecContext(ctx, q, args...)
	return q, err
}

func pgColumnType(ctx context.Context, conn *sqlx.Conn, schema, table, column string) string {
	var t string
	conn.QueryRowxContext(ctx, "SELECT data_type FROM information_schema.columns WHERE table_schema = $1 AND table_name = $2 AND column_name = $3", schema, table, column).Scan(&t)
	return t
}

// CDCKVDelete deletes the documents ids of schema.table.
func CDCKVDelete(ctx context.Context, conn *sqlx.Conn, schema, table string, ids []uint64) (string, error) {
	if len(ids) == 0 {
		return "", nil
	}
	pg := IsPostgresConn(conn)
	args, marks := uintArgs(pg, ids)
	q := conn.Rebind("DELETE FROM " + cdcStoreTable(pg, schema, table) + " WHERE " + cdcStoreIdent(pg, CDCStoreDocID) + " IN (" + marks + ")")
	_, err := conn.ExecContext(ctx, q, args...)
	return q, err
}

// CDCKVMetaGet reads keys of schema.table's description table (<table>_rm_meta).
func CDCKVMetaGet(ctx context.Context, conn *sqlx.Conn, schema, table string, keys []string) (map[string][]byte, string, error) {
	out := map[string][]byte{}
	if len(keys) == 0 {
		return out, "", nil
	}
	pg := IsPostgresConn(conn)
	args := make([]interface{}, len(keys))
	for i, k := range keys {
		args[i] = k
	}
	q := conn.Rebind("SELECT " + cdcStoreIdent(pg, "k") + ", " + cdcStoreIdent(pg, "v") + " FROM " + cdcStoreTable(pg, schema, table+"_rm_meta") + " WHERE " + cdcStoreIdent(pg, "k") + " IN (" + strings.TrimSuffix(strings.Repeat("?,", len(keys)), ",") + ")")
	rows, err := conn.QueryxContext(ctx, q, args...)
	if err != nil {
		return nil, q, err
	}
	defer rows.Close()
	for rows.Next() {
		var k string
		var v []byte
		if err := rows.Scan(&k, &v); err != nil {
			return nil, q, err
		}
		out[k] = append([]byte(nil), v...)
	}
	return out, q, rows.Err()
}

// CDCKVMetaSet writes keys of schema.table's description table.
func CDCKVMetaSet(ctx context.Context, conn *sqlx.Conn, schema, table string, items map[string][]byte) (string, error) {
	pg := IsPostgresConn(conn)
	k, v := cdcStoreIdent(pg, "k"), cdcStoreIdent(pg, "v")
	for key, val := range items {
		q := "INSERT INTO " + cdcStoreTable(pg, schema, table+"_rm_meta") + " (" + k + ", " + v + ") VALUES (?, ?)"
		if pg {
			q += " ON CONFLICT (" + k + ") DO UPDATE SET " + v + " = EXCLUDED." + v
		} else {
			q += " ON DUPLICATE KEY UPDATE " + v + " = VALUES(" + v + ")"
		}
		q = conn.Rebind(q)
		if _, err := conn.ExecContext(ctx, q, key, val); err != nil {
			return q, err
		}
	}
	return "", nil
}

// CDCKVSetAdd adds members to the reverse sets of schema.table (an existing pair kept), one
// INSERT per cdcKVPairsBatch pairs.
func CDCKVSetAdd(ctx context.Context, conn *sqlx.Conn, schema, table string, sets map[string][]uint64) (string, error) {
	pg := IsPostgresConn(conn)
	tuple := "(?,?)"
	if pg {
		tuple = "(?,CAST(? AS NUMERIC))"
	}
	verb, tail := "INSERT IGNORE INTO ", ""
	if pg {
		verb, tail = "INSERT INTO ", " ON CONFLICT DO NOTHING"
	}
	head := verb + cdcStoreTable(pg, schema, table+"_rm_sets") + " (" + cdcStoreIdent(pg, "set_key") + ", " + cdcStoreIdent(pg, "member") + ") VALUES "
	var args []interface{}
	flush := func() (string, error) {
		if len(args) == 0 {
			return "", nil
		}
		q := conn.Rebind(head + strings.TrimSuffix(strings.Repeat(tuple+",", len(args)/2), ",") + tail)
		_, err := conn.ExecContext(ctx, q, args...)
		args = args[:0]
		return q, err
	}
	for set, members := range sets {
		for _, m := range members {
			args = append(args, set, strconv.FormatUint(m, 10))
			if len(args) >= 2*cdcKVPairsBatch {
				if q, err := flush(); err != nil {
					return q, err
				}
			}
		}
	}
	return flush()
}

// CDCKVSetRemove removes members from the reverse sets of schema.table: one DELETE of (set,
// member) pairs per cdcKVPairsBatch (a statement per set made a category of 50000 documents
// 100000 statements on a stream's mirror).
func CDCKVSetRemove(ctx context.Context, conn *sqlx.Conn, schema, table string, sets map[string][]uint64) (string, error) {
	pg := IsPostgresConn(conn)
	tuple := "(?,?)"
	if pg {
		tuple = "(?,CAST(? AS NUMERIC))"
	}
	head := "DELETE FROM " + cdcStoreTable(pg, schema, table+"_rm_sets") + " WHERE (" + cdcStoreIdent(pg, "set_key") + ", " + cdcStoreIdent(pg, "member") + ") IN ("
	var args []interface{}
	flush := func() (string, error) {
		if len(args) == 0 {
			return "", nil
		}
		q := conn.Rebind(head + strings.TrimSuffix(strings.Repeat(tuple+",", len(args)/2), ",") + ")")
		_, err := conn.ExecContext(ctx, q, args...)
		args = args[:0]
		return q, err
	}
	for set, members := range sets {
		for _, m := range members {
			args = append(args, set, strconv.FormatUint(m, 10))
			if len(args) >= 2*cdcKVPairsBatch {
				if q, err := flush(); err != nil {
					return q, err
				}
			}
		}
	}
	return flush()
}

// cdcKVPairsBatch: the (set, member) pairs of one statement.
const cdcKVPairsBatch = 1000

// CDCKVSetMembers lists a reverse set of schema.table, an error past max members.
func CDCKVSetMembers(ctx context.Context, conn *sqlx.Conn, schema, table, set string, max int) ([]uint64, string, error) {
	pg := IsPostgresConn(conn)
	col := cdcStoreIdent(pg, "member")
	if pg {
		col += "::text"
	}
	q := conn.Rebind("SELECT " + col + " FROM " + cdcStoreTable(pg, schema, table+"_rm_sets") + " WHERE " + cdcStoreIdent(pg, "set_key") + " = ? LIMIT " + strconv.Itoa(max+1))
	rows, err := conn.QueryxContext(ctx, q, set)
	if err != nil {
		return nil, q, err
	}
	defer rows.Close()
	var out []uint64
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, q, err
		}
		n, err := strconv.ParseUint(s, 10, 64)
		if err != nil {
			return nil, q, err
		}
		out = append(out, n)
	}
	if len(out) > max {
		return nil, q, fmt.Errorf("set %s of %s.%s reaches more than %d documents", set, schema, table, max)
	}
	return out, q, rows.Err()
}

// CDCChangelogColumn is a column of a changelog table: its name and its type on the target.
type CDCChangelogColumn struct{ Name, Type string }

// The columns every changelog row starts with.
var cdcChangelogHead = []string{"rm_seq", "rm_n", "op", CDCStoreDocID, "gtid", "ts"}

// CDCChangelogCreate makes schema.table the changelog of an index again, empty: rm_seq (the
// checkpoint), rm_n (the change's order in it) its primary key, op, the document id, gtid, ts, then
// cols (the row's columns, or one value column).
func CDCChangelogCreate(ctx context.Context, conn *sqlx.Conn, schema, table, engine string, cols []CDCChangelogColumn) (string, error) {
	pg := IsPostgresConn(conn)
	id := "BIGINT UNSIGNED"
	if pg {
		id = "NUMERIC(20,0)"
	}
	defs := []string{
		cdcStoreIdent(pg, "rm_seq") + " BIGINT NOT NULL", cdcStoreIdent(pg, "rm_n") + " INTEGER NOT NULL",
		cdcStoreIdent(pg, "op") + " VARCHAR(8) NOT NULL", cdcStoreIdent(pg, CDCStoreDocID) + " " + id + " NOT NULL",
		cdcStoreIdent(pg, "gtid") + " VARCHAR(255) NOT NULL", cdcStoreIdent(pg, "ts") + " BIGINT NOT NULL",
	}
	for _, c := range cols {
		defs = append(defs, cdcStoreIdent(pg, c.Name)+" "+c.Type+" NULL")
	}
	defs = append(defs, "PRIMARY KEY ("+cdcStoreIdent(pg, "rm_seq")+", "+cdcStoreIdent(pg, "rm_n")+")")
	t := cdcStoreTable(pg, schema, table)
	return cdcStoreExec(ctx, conn, "DROP TABLE IF EXISTS "+t, "CREATE TABLE "+t+" ("+strings.Join(defs, ", ")+")"+cdcStoreEngine(pg, engine))
}

// CDCChangelogInsert appends rows (the head's six values, then cols') to the changelog
// schema.table, one multi-row INSERT.
func CDCChangelogInsert(ctx context.Context, conn *sqlx.Conn, schema, table string, cols []string, rows [][]interface{}) (string, error) {
	if len(rows) == 0 {
		return "", nil
	}
	pg := IsPostgresConn(conn)
	names := make([]string, 0, len(cdcChangelogHead)+len(cols))
	for _, c := range append(append([]string(nil), cdcChangelogHead...), cols...) {
		names = append(names, cdcStoreIdent(pg, c))
	}
	marks := make([]string, len(names))
	for i := range marks {
		marks[i] = "?"
	}
	if pg {
		marks[3] = "CAST(? AS NUMERIC)"
	}
	tuple := "(" + strings.Join(marks, ",") + ")"
	args := make([]interface{}, 0, len(rows)*len(names))
	for _, r := range rows {
		if len(r) != len(names) {
			return "", fmt.Errorf("a changelog row of %d values for %d columns", len(r), len(names))
		}
		args = append(args, r...)
	}
	q := conn.Rebind("INSERT INTO " + cdcStoreTable(pg, schema, table) + " (" + strings.Join(names, ", ") + ") VALUES " + strings.TrimSuffix(strings.Repeat(tuple+",", len(rows)), ","))
	_, err := conn.ExecContext(ctx, q, args...)
	return q, err
}

// cdcPositionTable is the table of the positions committed with a store's rows.
const cdcPositionTable = "rm_cdc_store_position"

// CDCStorePositionEnsure makes schema.rm_cdc_store_position when missing (plugin, position).
func CDCStorePositionEnsure(ctx context.Context, conn *sqlx.Conn, schema string) (string, error) {
	pg := IsPostgresConn(conn)
	text, e := "LONGTEXT", " ENGINE=InnoDB"
	if pg {
		text, e = "text", ""
	}
	return cdcStoreExec(ctx, conn, "CREATE TABLE IF NOT EXISTS "+cdcStoreTable(pg, schema, cdcPositionTable)+" ("+cdcStoreIdent(pg, "plugin")+" VARCHAR(255) NOT NULL PRIMARY KEY, "+cdcStoreIdent(pg, "position")+" "+text+" NOT NULL)"+e)
}

// CDCStorePositionGet reads plugin's position in schema ("" none).
func CDCStorePositionGet(ctx context.Context, conn *sqlx.Conn, schema, plugin string) (string, string, error) {
	pg := IsPostgresConn(conn)
	q := conn.Rebind("SELECT " + cdcStoreIdent(pg, "position") + " FROM " + cdcStoreTable(pg, schema, cdcPositionTable) + " WHERE " + cdcStoreIdent(pg, "plugin") + " = ?")
	var p string
	err := conn.QueryRowxContext(ctx, q, plugin).Scan(&p)
	if err != nil && strings.Contains(err.Error(), "no rows") {
		return "", q, nil
	}
	return p, q, err
}

// CDCStorePositionSet writes plugin's position in schema (in the transaction open on conn).
func CDCStorePositionSet(ctx context.Context, conn *sqlx.Conn, schema, plugin, position string) (string, error) {
	pg := IsPostgresConn(conn)
	p, pos := cdcStoreIdent(pg, "plugin"), cdcStoreIdent(pg, "position")
	q := "INSERT INTO " + cdcStoreTable(pg, schema, cdcPositionTable) + " (" + p + ", " + pos + ") VALUES (?, ?)"
	if pg {
		q += " ON CONFLICT (" + p + ") DO UPDATE SET " + pos + " = EXCLUDED." + pos
	} else {
		q += " ON DUPLICATE KEY UPDATE " + pos + " = VALUES(" + pos + ")"
	}
	q = conn.Rebind(q)
	_, err := conn.ExecContext(ctx, q, plugin, position)
	return q, err
}

// CDCStoreEnsureSchema makes the database (MariaDB) or schema (PostgreSQL) of a store's tables
// when missing.
func CDCStoreEnsureSchema(ctx context.Context, conn *sqlx.Conn, schema string) (string, error) {
	pg := IsPostgresConn(conn)
	if pg {
		return cdcStoreExec(ctx, conn, "CREATE SCHEMA IF NOT EXISTS "+cdcStoreIdent(pg, schema))
	}
	return cdcStoreExec(ctx, conn, "CREATE DATABASE IF NOT EXISTS "+cdcStoreIdent(pg, schema))
}

// The outbox of a stream destination's mirror (CDC_CORE.md "Stream destinations"): the messages
// of the checkpoint being applied, one per document (its last change wins), written in the
// mirror's transaction and read back to publish: <table>_rm_outbox (document id, n, op, value).

// CDCOutboxCreate makes the outbox of table again, empty.
func CDCOutboxCreate(ctx context.Context, conn *sqlx.Conn, schema, table, engine string) (string, error) {
	pg := IsPostgresConn(conn)
	id, blob := "BIGINT UNSIGNED", "LONGBLOB"
	if pg {
		id, blob = "NUMERIC(20,0)", "bytea"
	}
	t := cdcStoreTable(pg, schema, table+"_rm_outbox")
	return cdcStoreExec(ctx, conn, "DROP TABLE IF EXISTS "+t,
		"CREATE TABLE "+t+" ("+cdcStoreIdent(pg, CDCStoreDocID)+" "+id+" NOT NULL PRIMARY KEY, "+cdcStoreIdent(pg, "n")+" BIGINT NOT NULL, "+
			cdcStoreIdent(pg, "op")+" VARCHAR(8) NOT NULL, "+cdcStoreIdent(pg, "value")+" "+blob+" NULL)"+cdcStoreEngine(pg, engine))
}

// CDCOutboxMsg is one message of an outbox.
type CDCOutboxMsg struct {
	ID    uint64
	N     int64
	Op    string
	Value []byte
}

// CDCOutboxPut records msgs in the outbox of table, a document's former message replaced.
func CDCOutboxPut(ctx context.Context, conn *sqlx.Conn, schema, table string, msgs []CDCOutboxMsg) (string, error) {
	if len(msgs) == 0 {
		return "", nil
	}
	pg := IsPostgresConn(conn)
	tuple := "(?,?,?,?)"
	if pg {
		tuple = "(CAST(? AS NUMERIC),?,?,?)"
	}
	args := make([]interface{}, 0, 4*len(msgs))
	seen := map[uint64]int{}
	var rows []CDCOutboxMsg
	for _, m := range msgs {
		if i, ok := seen[m.ID]; ok {
			rows[i] = m // one statement cannot touch a key twice (PostgreSQL ON CONFLICT)
			continue
		}
		seen[m.ID] = len(rows)
		rows = append(rows, m)
	}
	for _, m := range rows {
		args = append(args, strconv.FormatUint(m.ID, 10), m.N, m.Op, m.Value)
	}
	id, n, op, v := cdcStoreIdent(pg, CDCStoreDocID), cdcStoreIdent(pg, "n"), cdcStoreIdent(pg, "op"), cdcStoreIdent(pg, "value")
	q := "INSERT INTO " + cdcStoreTable(pg, schema, table+"_rm_outbox") + " (" + id + ", " + n + ", " + op + ", " + v + ") VALUES " + strings.TrimSuffix(strings.Repeat(tuple+",", len(rows)), ",")
	if pg {
		q += " ON CONFLICT (" + id + ") DO UPDATE SET " + n + " = EXCLUDED." + n + ", " + op + " = EXCLUDED." + op + ", " + v + " = EXCLUDED." + v
	} else {
		q += " ON DUPLICATE KEY UPDATE " + n + " = VALUES(" + n + "), " + op + " = VALUES(" + op + "), " + v + " = VALUES(" + v + ")"
	}
	q = conn.Rebind(q)
	_, err := conn.ExecContext(ctx, q, args...)
	return q, err
}

// CDCOutboxRead reads up to limit messages of the outbox of table after n (their order).
func CDCOutboxRead(ctx context.Context, conn *sqlx.Conn, schema, table string, after int64, limit int) ([]CDCOutboxMsg, string, error) {
	pg := IsPostgresConn(conn)
	id := cdcStoreIdent(pg, CDCStoreDocID)
	if pg {
		id += "::text"
	}
	q := conn.Rebind("SELECT " + id + ", " + cdcStoreIdent(pg, "n") + ", " + cdcStoreIdent(pg, "op") + ", " + cdcStoreIdent(pg, "value") + " FROM " + cdcStoreTable(pg, schema, table+"_rm_outbox") +
		" WHERE " + cdcStoreIdent(pg, "n") + " > ? ORDER BY " + cdcStoreIdent(pg, "n") + " LIMIT " + strconv.Itoa(limit))
	rows, err := conn.QueryxContext(ctx, q, after)
	if err != nil {
		return nil, q, err
	}
	defer rows.Close()
	var out []CDCOutboxMsg
	for rows.Next() {
		var m CDCOutboxMsg
		var s string
		if err := rows.Scan(&s, &m.N, &m.Op, &m.Value); err != nil {
			return nil, q, err
		}
		if m.ID, err = strconv.ParseUint(s, 10, 64); err != nil {
			return nil, q, err
		}
		out = append(out, m)
	}
	return out, q, rows.Err()
}

// CDCOutboxClear empties the outbox of table.
func CDCOutboxClear(ctx context.Context, conn *sqlx.Conn, schema, table string) (string, error) {
	pg := IsPostgresConn(conn)
	return cdcStoreExec(ctx, conn, "DELETE FROM "+cdcStoreTable(pg, schema, table+"_rm_outbox"))
}

// CDCOutboxDelete removes the messages of documents ids from the outbox of table (a document
// written back to the value it had before the checkpoint: no message).
func CDCOutboxDelete(ctx context.Context, conn *sqlx.Conn, schema, table string, ids []uint64) (string, error) {
	if len(ids) == 0 {
		return "", nil
	}
	pg := IsPostgresConn(conn)
	args, marks := uintArgs(pg, ids)
	q := conn.Rebind("DELETE FROM " + cdcStoreTable(pg, schema, table+"_rm_outbox") + " WHERE " + cdcStoreIdent(pg, CDCStoreDocID) + " IN (" + marks + ")")
	_, err := conn.ExecContext(ctx, q, args...)
	return q, err
}
