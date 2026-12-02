// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"

	"github.com/go-sql-driver/mysql"
	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/cluster/replplugin/wire"
	"github.com/signal18/replication-manager/utils/dbhelper"
)

// Destination is what a destination plugin brings to the CDC core, two things only: making
// its table from the source's table, created on the target as the source describes it (or
// refusing it with the reason), and applying a checkpoint's table to it. The core does the
// capture, the checkpoints, their position, the accumulation and the status.
type Destination interface {
	// Name is the destination of the plugin's TOML (wire.Config.Destination)
	Name() string
	// Refuse says why the destination cannot hold the table described, "" when it can
	Refuse(d TableDesc) string
	// Create turns d's table, as the source describes it on the target, into the destination's
	Create(ctx context.Context, conn *sqlx.Conn, d TableDesc) error
	// Session is what each apply session runs first (a destination written out of the
	// binlog: dbhelper.SessionNoBinlogMixed)
	Session() []string
	// Apply applies one table of a checkpoint to schema.table on conn: its keys deleted, then
	// its rows loaded; a checkpoint applied twice gives the same table. keys, when not nil, is
	// told each batch of keys deleted (the staging records them). ApplyDeleteThenLoad is the
	// apply of a MariaDB destination.
	Apply(ctx context.Context, conn *sqlx.Conn, schema, table string, t wire.TableFiles, files map[string][]byte, name string, keys func([][]interface{}) error) (string, error)
}

// TargetRefuser is a destination that needs something of the target server itself (S3: the S3
// engine loaded, its backend set): RefuseTarget says why the target cannot hold it, "" when it
// can. The core asks it before making or loading any table: at -create every table gets the
// reason, at an index's schema the apply stops with it.
type TargetRefuser interface {
	RefuseTarget(db *sqlx.DB) string
}

// refuseTarget is the destination's TargetRefuser reason, "" without one.
func refuseTarget(dest Destination, db *sqlx.DB) string {
	if r, ok := dest.(TargetRefuser); ok {
		return r.RefuseTarget(db)
	}
	return ""
}

// S3EngineRefusal says why a target cannot hold S3 tables, "" when it can: the S3 storage
// engine (ha_s3) not loaded, or its backend not set (no s3_bucket, no s3_host_name, or MariaDB's
// defaults with no access key). replication-manager sets the backend in engine_s3.cnf from the
// cluster's prov-db-s3-provider; the S3 variables are read at start, so a target configured after
// its start needs a restart. MariaDB only (the S3 destination's targets): PostgreSQL has no S3
// engine and is refused with the reason.
func S3EngineRefusal(db *sqlx.DB) string {
	b, _, err := dbhelper.GetS3EngineBackend(db, nil)
	switch {
	case err != nil:
		return "the S3 engine of the target could not be read: " + err.Error()
	case !b.Loaded():
		return "the target has no S3 storage engine loaded: add the s3 engine fragment to its database configuration and restart it"
	case b.Bucket == "" || b.HostName == "" || b.Unconfigured():
		return "the S3 engine of the target has no backend (s3_bucket, s3_host_name): set prov-db-s3-provider on its cluster to an S3 provider with a bucket and restart it"
	}
	return ""
}

// Truncater is a destination that empties a table its own way (an init of the denormalize
// mode starts from an empty denormalized table); without it, the core deletes every row.
type Truncater interface {
	Truncate(ctx context.Context, conn *sqlx.Conn, schema, table string) error
}

// Positioner is a transactional destination that keeps the last checkpoint applied in its own
// transaction: the core then applies each checkpoint in one transaction ending with
// SavePosition, and at start takes Position when it is past <name>.applied.json (a crash
// between the commit and that file). Without it, applied.json alone holds the position and a
// checkpoint may be applied twice, which gives the same table.
type Positioner interface {
	// Position is the last checkpoint committed, a zero Applied when none
	Position(ctx context.Context, conn *sqlx.Conn, plugin string) (wire.Applied, error)
	// SavePosition records a in the transaction open on conn
	SavePosition(ctx context.Context, conn *sqlx.Conn, plugin string, a wire.Applied) error
}

// TableDesc is a table of the source as the target holds it before the destination makes it
// its own: what a destination checks.
type TableDesc struct {
	Schema, Table string
	Options       dbhelper.TableOptions
	Columns       []dbhelper.TableColumn
	PrimaryKey    bool
}

// ReadTableDesc describes schema.table on db (a MariaDB server).
func ReadTableDesc(db *sqlx.DB, schema, table string) (TableDesc, error) {
	d := TableDesc{Schema: schema, Table: table}
	var err error
	if d.Options, _, err = dbhelper.GetTableOptions(db, nil, schema, table); err != nil {
		return d, err
	}
	if d.Columns, _, err = dbhelper.GetTableColumns(db, nil, schema, table); err != nil {
		return d, err
	}
	idx, _, err := dbhelper.GetTableIndexNames(db, nil, schema, table)
	if err != nil {
		return d, err
	}
	for _, i := range idx {
		if i == "PRIMARY" {
			d.PrimaryKey = true
		}
	}
	return d, nil
}

// applyKeysBatch: the keys of one DELETE of a checkpoint's apply
const applyKeysBatch = 200

// ApplyDeleteThenLoad is the apply of a MariaDB destination: the keys deleted in batches, then
// the rows loaded with LOAD DATA LOCAL INFILE from memory.
func ApplyDeleteThenLoad(ctx context.Context, conn *sqlx.Conn, schema, table string, t wire.TableFiles, files map[string][]byte, name string, keys func([][]interface{}) error) (string, error) {
	// explicit keys, never a join: a DELETE joined to another table crashed MariaDB's DuckDB
	// engine (SIGSEGV in ha_duckdb::delete_row, 11.8.9), the column stores' path
	if q, err := applyDeletes(ctx, conn, schema, table, t, files, keys, false); err != nil {
		return q, err
	}
	if t.Inserts != "" {
		q, err := dbhelper.LoadDataLocal(ctx, conn, schema, table, name, files[t.Inserts])
		if err != nil {
			return q, fmt.Errorf("load into %s.%s: %w", schema, table, err)
		}
	}
	return "", nil
}

// applySourceKeyDeletes deletes the rows of schema.table that the changed source keys of an
// index's micro checkpoint reach (t.SourceKeys), one source table at a time: on a row engine in one
// statement, a join with a keyed temporary table of the keys (DeleteRowsByKeyJoin, its key the
// source table's columns, which the destination indexes); on a column store (no join with another
// engine's table) by explicit keys, applyKeysBatch at a time. The rows re-queried after the change
// are loaded after it (the caller).
func applySourceKeyDeletes(ctx context.Context, conn *sqlx.Conn, schema, table string, t wire.TableFiles, files map[string][]byte, consolidated bool) (string, error) {
	for _, sk := range t.SourceKeys {
		keys := decodeKeys(files[sk.Keys])
		if len(keys) == 0 {
			continue
		}
		if !consolidated {
			if q, err := dbhelper.DeleteRowsByKeyJoin(ctx, conn, schema, table, sk.Columns, keys); err != nil {
				return q, fmt.Errorf("delete in %s.%s by the keys of %s: %w", schema, table, sk.Table, err)
			}
			continue
		}
		for start := 0; start < len(keys); start += applyKeysBatch {
			end := start + applyKeysBatch
			if end > len(keys) {
				end = len(keys)
			}
			if q, err := dbhelper.DeleteRowsByKey(ctx, conn, schema, table, sk.Columns, keys[start:end]); err != nil {
				return q, fmt.Errorf("delete in %s.%s by the keys of %s: %w", schema, table, sk.Table, err)
			}
		}
	}
	return "", nil
}

// insertRowsBatch, insertArgsMax, insertBytesMax: the rows of one INSERT of
// ApplyDeleteThenInsert, its placeholders (under MariaDB's 65535) and its values' bytes (well
// under max_allowed_packet, 16 MB by default) at most; a row larger than insertBytesMax goes alone
var (
	insertRowsBatch = 500
	insertArgsMax   = 60000
	insertBytesMax  = 4 << 20
)

// ApplyDeleteThenInsert is ApplyDeleteThenLoad with the rows written by multi-row INSERTs: a
// destination that never needs local_infile on its target (replication-manager's hardening
// turns it off). A batch the server refuses as larger than its max_allowed_packet (error 1153)
// is split in halves and tried again, down to one row; when the server closed the connection
// with that error, the checkpoint fails and is applied again (each batch under 4 MB, only a row
// larger than max_allowed_packet can then fail, with its error).
func ApplyDeleteThenInsert(ctx context.Context, conn *sqlx.Conn, schema, table string, t wire.TableFiles, files map[string][]byte, keys func([][]interface{}) error) (string, error) {
	if q, err := applyDeletes(ctx, conn, schema, table, t, files, keys, true); err != nil {
		return q, err
	}
	if t.Inserts == "" {
		return "", nil
	}
	var batch [][]interface{}
	args, size := 0, 0
	flush := func() (string, error) {
		q, err := insertHalving(ctx, conn, schema, table, batch)
		batch, args, size = nil, 0, 0
		if err != nil {
			return q, fmt.Errorf("insert into %s.%s: %w", schema, table, err)
		}
		return "", nil
	}
	sc := bufio.NewScanner(bytes.NewReader(files[t.Inserts]))
	sc.Buffer(make([]byte, 64*1024), 64*1024*1024)
	for sc.Scan() {
		fields := wire.DecodeTSV(sc.Bytes())
		r := make([]interface{}, len(fields))
		n := 0
		for i, f := range fields {
			if f != nil {
				r[i] = f
				n += len(f)
			}
		}
		if len(batch) > 0 && (len(batch) >= insertRowsBatch || args+len(r) > insertArgsMax || size+n > insertBytesMax) {
			if q, err := flush(); err != nil {
				return q, err
			}
		}
		batch = append(batch, r)
		args += len(r)
		size += n
	}
	if err := sc.Err(); err != nil {
		return "", fmt.Errorf("rows of %s.%s in the checkpoint: %w", schema, table, err)
	}
	if len(batch) > 0 {
		return flush()
	}
	return "", nil
}

// insertHalving inserts rows, split in halves and tried again on error 1153 (a packet larger
// than the server's max_allowed_packet), down to one row.
func insertHalving(ctx context.Context, conn *sqlx.Conn, schema, table string, rows [][]interface{}) (string, error) {
	q, err := dbhelper.InsertRows(ctx, conn, schema, table, rows)
	var me *mysql.MySQLError
	if err == nil || len(rows) < 2 || !errors.As(err, &me) || me.Number != 1153 {
		return q, err
	}
	half := len(rows) / 2
	if q, err := insertHalving(ctx, conn, schema, table, rows[:half]); err != nil {
		return q, err
	}
	return insertHalving(ctx, conn, schema, table, rows[half:])
}

// applyDeletes deletes a checkpoint table's keys in batches; keys, when not nil, is told each
// batch.
// applyDeletes deletes the keys of t in batches: through a join with a temporary table of the keys
// (join, the row stores: one primary-key lookup each, whatever the statistics), or by explicit keys.
func applyDeletes(ctx context.Context, conn *sqlx.Conn, schema, table string, t wire.TableFiles, files map[string][]byte, keys func([][]interface{}) error, join bool) (string, error) {
	if t.Deletes == "" {
		return "", nil
	}
	var batch [][]interface{}
	flush := func() (string, error) {
		del := dbhelper.DeleteRowsByKey
		if join {
			del = dbhelper.DeleteRowsByKeyJoin
		}
		q, err := del(ctx, conn, schema, table, t.KeyColumns, batch)
		if err == nil && keys != nil {
			err = keys(batch)
		}
		batch = batch[:0]
		return q, err
	}
	sc := bufio.NewScanner(bytes.NewReader(files[t.Deletes]))
	sc.Buffer(make([]byte, 64*1024), 64*1024*1024)
	for sc.Scan() {
		fields := wire.DecodeTSV(sc.Bytes())
		key := make([]interface{}, len(fields))
		for i, f := range fields {
			if f != nil {
				key[i] = f
			}
		}
		batch = append(batch, key)
		if len(batch) >= applyKeysBatch {
			if q, err := flush(); err != nil {
				return q, fmt.Errorf("delete in %s.%s: %w", schema, table, err)
			}
		}
	}
	if err := sc.Err(); err != nil {
		return "", fmt.Errorf("keys of %s.%s in the checkpoint: %w", schema, table, err)
	}
	if len(batch) > 0 {
		if q, err := flush(); err != nil {
			return q, fmt.Errorf("delete in %s.%s: %w", schema, table, err)
		}
	}
	return "", nil
}
