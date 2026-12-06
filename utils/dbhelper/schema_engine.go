// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Authors: Guillaume Lefranc <guillaume@signal18.io>
//          Stephane Varoqui  <svaroqui@gmail.com>
// This source code is licensed under the GNU General Public License, version 3.

package dbhelper

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/utils/version"
)

// Storage engine switch (#1999): the tables of one engine, an engine's support on the
// server, and the ALTER TABLE ... ENGINE that moves a table to another engine.

// ErrNoStorageEngine: PostgreSQL has no pluggable storage engine per table.
var ErrNoStorageEngine = errors.New("PostgreSQL has no storage engine per table")

var engineNameRe = regexp.MustCompile(`^[A-Za-z0-9_]+$`)

// EngineTable is a user table and what an engine switch needs to know about it.
type EngineTable struct {
	Schema     string `json:"schema"`
	Table      string `json:"table"`
	Engine     string `json:"engine"`
	Bytes      int64  `json:"bytes"`      // data + indexes, as information_schema reports them
	ForeignKey bool   `json:"foreignKey"` // a foreign key references this table or is declared on it
}

// GetTablesByEngine lists the user tables (system schemas and replication_manager_schema
// excluded) of an engine, "" for any, optionally of one schema and one table;
// replication_manager_schema named as the schema lists its tables.
//
// information_schema opens a table to answer some of its columns, and asking a Spider table its
// status can crash MariaDB 12.3.4 (SIGSEGV in ha_spider::info, 04/12, a reload on a CDC schema
// holding Spider fronts). So no statement here makes the server open a table it does not need:
//   - the list reads only TABLE_SCHEMA, TABLE_NAME, TABLE_TYPE and ENGINE (read from the table's
//     definition, never ha_*::info);
//   - the sizes (DATA_LENGTH, INDEX_LENGTH: ::info) are read with an equality on TABLE_SCHEMA and
//     TABLE_NAME per table (information_schema opens that table only), never for a Spider table:
//     a Spider table's size is the sum of the tables it reads (its definition's comments);
//   - the foreign keys come from InnoDB's dictionary (INNODB_SYS_FOREIGN, MySQL 8
//     INNODB_FOREIGN: no table opened; foreign keys are InnoDB's), else from REFERENTIAL_CONSTRAINTS
//     per non-Spider table with an equality on its schema and name (the keys it declares; the keys
//     referencing it are not seen then). Never a correlated subquery, never a scan of a schema.
//
// PostgreSQL has no storage engine per table: ErrNoStorageEngine. The queries run are returned,
// separated by "; " (F11).
func GetTablesByEngine(db *sqlx.DB, myver *version.Version, engine, schema, table string) ([]EngineTable, string, error) {
	if myver != nil && myver.IsPostgreSQL() {
		return nil, "", ErrNoStorageEngine
	}
	query := "SELECT t.TABLE_SCHEMA, t.TABLE_NAME, COALESCE(t.ENGINE,'') " +
		"FROM information_schema.TABLES t WHERE t.TABLE_TYPE = 'BASE TABLE' " +
		"AND t.TABLE_SCHEMA NOT IN ('mysql','sys','information_schema','performance_schema'"
	if schema != "replication_manager_schema" {
		query += ",'replication_manager_schema'"
	}
	query += ")"
	var args []any
	if engine != "" {
		query += " AND UPPER(t.ENGINE) = UPPER(?)"
		args = append(args, engine)
	}
	if schema != "" {
		query += " AND t.TABLE_SCHEMA = ?"
		args = append(args, schema)
	}
	if table != "" {
		query += " AND t.TABLE_NAME = ?"
		args = append(args, table)
	}
	query += " ORDER BY t.TABLE_SCHEMA, t.TABLE_NAME"
	ran := []string{query}
	ranQ := func() string { return strings.Join(ran, "; ") }
	rows, err := db.Queryx(query, args...)
	if err != nil {
		return nil, ranQ(), err
	}
	var out []EngineTable
	for rows.Next() {
		var t EngineTable
		if err := rows.Scan(&t.Schema, &t.Table, &t.Engine); err != nil {
			rows.Close()
			return out, ranQ(), err
		}
		out = append(out, t)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return out, ranQ(), err
	}
	if len(out) == 0 {
		return out, ranQ(), nil
	}
	idx := map[string]int{}
	for i, t := range out {
		idx[t.Schema+"/"+t.Table] = i
	}
	ctx := context.Background()
	// the sizes: each table named, its statistics read only when it is not Spider; a Spider
	// table's from the tables it reads (tableBytes)
	for i := range out {
		n, r, err := tableBytes(ctx, db, out[i].Schema, out[i].Table, 0)
		ran = append(ran, r...)
		if err != nil {
			return out, ranQ(), err
		}
		out[i].Bytes = n
	}
	// the foreign keys: InnoDB's dictionary (no table opened), else each non-Spider table named
	// (the keys it declares; a Spider table declares none)
	q, err := markForeignKeysFromDictionary(db, out, idx)
	if q != "" {
		ran = append(ran, q)
	}
	if err == nil {
		return out, ranQ(), nil
	}
	for i := range out {
		if isSpiderEngine(out[i].Engine) {
			continue
		}
		q := "SELECT COUNT(*) FROM information_schema.REFERENTIAL_CONSTRAINTS WHERE CONSTRAINT_SCHEMA = ? AND TABLE_NAME = ?"
		ran = append(ran, q)
		var n int
		if err := db.Get(&n, q, out[i].Schema, out[i].Table); err != nil {
			return out, ranQ(), err
		}
		out[i].ForeignKey = out[i].ForeignKey || n > 0
	}
	return out, ranQ(), nil
}

// isSpiderEngine: the Spider engine, whose status information_schema must never ask.
func isSpiderEngine(engine string) bool { return strings.EqualFold(engine, "SPIDER") }

// markForeignKeysFromDictionary sets ForeignKey on the tables of out (idx: "schema/table" to its
// index) that declare a foreign key or that one references, from InnoDB's dictionary: no table is
// opened. MariaDB and MySQL 5.7 name it INNODB_SYS_FOREIGN, MySQL 8 INNODB_FOREIGN; an error when
// neither can be read (the PROCESS privilege missing, the table gone).
func markForeignKeysFromDictionary(db *sqlx.DB, out []EngineTable, idx map[string]int) (string, error) {
	var lastErr error
	for _, dict := range []string{"INNODB_SYS_FOREIGN", "INNODB_FOREIGN"} {
		q := "SELECT FOR_NAME, REF_NAME FROM information_schema." + dict
		rows, err := db.Queryx(q)
		if err != nil {
			lastErr = err
			continue
		}
		for rows.Next() {
			var child, parent string
			if err := rows.Scan(&child, &parent); err != nil {
				rows.Close()
				return q, err
			}
			for _, name := range []string{child, parent} {
				if i, ok := idx[dictTableName(name)]; ok {
					out[i].ForeignKey = true
				}
			}
		}
		rows.Close()
		return q, rows.Err()
	}
	return "", lastErr
}

// dictTableName is InnoDB's "schema/table" name with its @XXXX escapes (a character outside
// [0-9A-Za-z_], as its code point in 4 hex digits) decoded, matching information_schema's names.
func dictTableName(name string) string {
	if !strings.Contains(name, "@") {
		return name
	}
	var b strings.Builder
	for i := 0; i < len(name); i++ {
		if name[i] == '@' && i+4 < len(name) {
			if r, err := strconv.ParseUint(name[i+1:i+5], 16, 32); err == nil {
				b.WriteRune(rune(r))
				i += 4
				continue
			}
		}
		b.WriteByte(name[i])
	}
	return b.String()
}

// GetEngineSupport returns the SUPPORT column of information_schema.ENGINES for an
// engine (YES, DEFAULT, NO, DISABLED), "" when the server does not know the engine.
func GetEngineSupport(db *sqlx.DB, myver *version.Version, engine string) (string, string, error) {
	if myver != nil && myver.IsPostgreSQL() {
		return "", "", ErrNoStorageEngine
	}
	query := "SELECT SUPPORT FROM information_schema.ENGINES WHERE UPPER(ENGINE) = UPPER(?)"
	var support string
	err := db.QueryRowx(query, engine).Scan(&support)
	if err != nil && errors.Is(err, sql.ErrNoRows) {
		return "", query, nil
	}
	return support, query, err
}

// AlterTableEngine moves schema.table to an engine: ALTER TABLE ... ENGINE=..., a copy
// of the table that blocks its writes for the duration. The engine name is checked
// (it cannot be a bound parameter).
func AlterTableEngine(db *sqlx.DB, myver *version.Version, schema, table, engine string) (string, error) {
	if myver != nil && myver.IsPostgreSQL() {
		return "", ErrNoStorageEngine
	}
	if !engineNameRe.MatchString(engine) {
		return "", fmt.Errorf("invalid engine name %q", engine)
	}
	quoted, err := QuoteMySQLTableIdentifier(schema + "." + table)
	if err != nil {
		return "", err
	}
	query := "ALTER TABLE " + quoted + " " + EngineClause(engine)
	_, err = db.Exec(query)
	return query, err
}

// S3EngineBackend is what a server says of its S3 storage engine (MariaDB ha_s3): whether the
// engine is there (SUPPORT of information_schema.ENGINES, "" when unknown) and its bucket and
// host, and whether it has an access key: the key itself is never kept (the server shows a set
// key as *****, an unset one empty).
type S3EngineBackend struct {
	Support   string
	Bucket    string
	HostName  string
	AccessKey bool
}

// Unconfigured says the engine runs on MariaDB's defaults (bucket MariaDB on s3.amazonaws.com,
// no access key): nobody set its backend.
func (b S3EngineBackend) Unconfigured() bool {
	return b.Bucket == "MariaDB" && b.HostName == "s3.amazonaws.com" && !b.AccessKey
}

// Loaded says the S3 engine answers (SUPPORT YES or DEFAULT).
func (b S3EngineBackend) Loaded() bool {
	return b.Support == "YES" || b.Support == "DEFAULT"
}

// GetS3EngineBackend reads the S3 engine of a server: its support, then s3_bucket,
// s3_host_name and whether s3_access_key is set, with SHOW GLOBAL VARIABLES (a server without the engine has none: empty). MariaDB
// only: MySQL has no S3 engine and answers "" with empty variables; PostgreSQL has no storage
// engine per table and gets ErrNoStorageEngine, as GetEngineSupport.
func GetS3EngineBackend(db *sqlx.DB, myver *version.Version) (S3EngineBackend, string, error) {
	var b S3EngineBackend
	support, query, err := GetEngineSupport(db, myver, "S3")
	if err != nil {
		return b, query, err
	}
	b.Support = support
	query = "SHOW GLOBAL VARIABLES WHERE Variable_name IN ('s3_bucket','s3_host_name','s3_access_key')"
	rows, err := db.Queryx(query)
	if err != nil {
		return b, query, err
	}
	defer rows.Close()
	for rows.Next() {
		var name, value sql.NullString
		if err := rows.Scan(&name, &value); err != nil {
			return b, query, err
		}
		switch name.String {
		case "s3_bucket":
			b.Bucket = value.String
		case "s3_host_name":
			b.HostName = value.String
		case "s3_access_key":
			b.AccessKey = value.String != ""
		}
	}
	return b, query, rows.Err()
}
