// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"context"
	"fmt"
	"strings"

	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/cluster/replplugin/wire"
	"github.com/signal18/replication-manager/utils/dbhelper"
)

// InnoDB is the destination of repl-mariadb-mariadb-cdc (its binary also replplugin-innodb)
// whose target_engine is InnoDB, and of the capture sources that write a MariaDB target: the
// tables stay InnoDB, partitioned when the index says so (each row goes to its partition by
// MariaDB's own routing, the partitions made ahead by the core); each checkpoint is
// applied in one transaction that also records its position on the target (Positioner), so a
// crash never applies a checkpoint twice nor loses one. The apply runs with the binlog on: the
// target's own replicas follow the tables.
type InnoDB struct{}

func (InnoDB) Name() string            { return "innodb" }
func (InnoDB) Refuse(TableDesc) string { return "" }

// Session: the rows the source accepted are written as they are under a strict sql_mode of the
// target (a zero date, a value LOAD DATA took with a warning); NO_AUTO_VALUE_ON_ZERO keeps an id 0
// as 0 in a table that has an AUTO_INCREMENT.
func (InnoDB) Session() []string {
	return []string{"SET SESSION sql_mode = 'NO_AUTO_VALUE_ON_ZERO,NO_ENGINE_SUBSTITUTION'"}
}

// RefuseEngine: the MariaDB destination writes the engines of the target that take row writes
// (InnoDB, Aria, TidesDB, RocksDB...; CheckEngine asks the target): the S3 engine takes none, its
// partitions are rebuilt by the enterprise plugin repl-mariadb-s3-cdc. MyISAM is no destination
// engine (not crash safe; Aria is the non-transactional one).
func (InnoDB) RefuseEngine(engine string) string {
	switch {
	case strings.EqualFold(engine, "S3"):
		return "target_engine S3: S3 partitions need the enterprise plugin repl-mariadb-s3-cdc"
	case strings.EqualFold(engine, "MyISAM"):
		return "target_engine MyISAM: not a destination engine, Aria is the non-transactional one"
	}
	return ""
}

// CheckEngine is EngineChecker: the target supports engine (information_schema.ENGINES), and
// whether it is transactional. InnoDB, or no engine named, needs no question.
func (InnoDB) CheckEngine(ctx context.Context, conn *sqlx.Conn, engine string) (bool, string) {
	if engine == "" || strings.EqualFold(engine, "InnoDB") {
		return true, ""
	}
	ok, tx, q, err := dbhelper.EngineSupportConn(ctx, conn, nil, engine)
	if err != nil {
		return false, fmt.Sprintf("target_engine %s: %s (%s)", engine, err, q)
	}
	if !ok {
		return false, fmt.Sprintf("target_engine %s: engine not loaded on the target", engine)
	}
	return tx, ""
}

// Create: the table the target holds is already InnoDB.
func (InnoDB) Create(context.Context, *sqlx.Conn, TableDesc) error { return nil }

func (InnoDB) Apply(ctx context.Context, conn *sqlx.Conn, schema, table string, t wire.TableFiles, files map[string][]byte, name string, keys func([][]interface{}) error) (string, error) {
	// INSERTs, not LOAD DATA LOCAL: the target's local_infile may be off (hardening)
	return ApplyDeleteThenInsert(ctx, conn, schema, table, t, files, keys)
}

func (InnoDB) Truncate(ctx context.Context, conn *sqlx.Conn, schema, table string) error {
	q, err := dbhelper.TruncateTable(ctx, conn, schema, table)
	if err != nil {
		return fmt.Errorf("%w (%s)", err, q)
	}
	return nil
}

func (InnoDB) Position(ctx context.Context, conn *sqlx.Conn, plugin string) (wire.Applied, error) {
	seq, gtid, q, err := dbhelper.CDCPosition(ctx, conn, wire.CDCSchema, wire.CDCPositionTable, plugin)
	if err != nil {
		return wire.Applied{}, fmt.Errorf("%w (%s)", err, q)
	}
	return wire.Applied{Seq: seq, GTID: gtid}, nil
}

func (InnoDB) SavePosition(ctx context.Context, conn *sqlx.Conn, plugin string, a wire.Applied) error {
	q, err := dbhelper.SaveCDCPosition(ctx, conn, wire.CDCSchema, wire.CDCPositionTable, plugin, a.Seq, a.GTID)
	if err != nil {
		return fmt.Errorf("%w (%s)", err, q)
	}
	return nil
}
