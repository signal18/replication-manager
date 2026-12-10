// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Authors: Guillaume Lefranc <guillaume@signal18.io>
//          Stephane Varoqui  <svaroqui@gmail.com>
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"context"
	"fmt"
	"strings"

	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/dbhelper"
)

// convertTableToColumnstore puts a ColumnStore table in the place of schema.table, an InnoDB
// table the restore just created, on the restore's connection: the ColumnStore table is
// created as table__mcs, then the InnoDB one dropped and table__mcs renamed. A table that is
// not InnoDB, or that ColumnStore cannot hold, stays as it is with a warning: the restore
// goes on. Only an error after the InnoDB table was dropped is returned.
func (server *ServerMonitor) convertTableToColumnstore(ctx context.Context, conn *sqlx.Conn, schema, table string) error {
	cluster := server.ClusterGroup
	name := schema + "." + table
	logf := func(level, format string, args ...any) {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModBackupStream, level, format, args...)
	}
	keep := func(format string, args ...any) error {
		logf(config.LvlWarn, "ColumnStore conversion of %s on %s skipped, the table stays as it is: %s", name, server.URL, fmt.Sprintf(format, args...))
		return nil
	}
	db, ver := server.Conn, server.DBVersion
	opts, _, err := dbhelper.GetTableOptions(db, ver, schema, table)
	if err != nil {
		return keep("%s", err)
	}
	if !strings.EqualFold(opts.Engine, "InnoDB") {
		logf(config.LvlInfo, "ColumnStore conversion of %s on %s: engine %s, left as it is", name, server.URL, opts.Engine)
		return nil
	}
	conv, queries, dropped, err := dbhelper.ReplaceWithColumnstoreTable(ctx, db, conn, ver, schema, table)
	// each statement run (the failure itself is reported below, with the table kept or not)
	for _, q := range queries {
		cluster.LogSQL(q, nil, server.URL, "ColumnstoreConversion", config.LvlErr, "ColumnStore conversion of %s on %s", name, server.URL)
	}
	if err != nil {
		if dropped {
			return fmt.Errorf("ColumnStore conversion of %s: %w", name, err)
		}
		return keep("%s", err)
	}
	if len(conv.Changes) == 0 {
		logf(config.LvlInfo, "ColumnStore conversion of %s on %s: done, no change to its columns", name, server.URL)
	} else {
		logf(config.LvlInfo, "ColumnStore conversion of %s on %s: done; %s", name, server.URL, strings.Join(conv.Changes, "; "))
	}
	return nil
}

// repmanOwnTables are the tables of replication_manager_schema that replication-manager
// writes itself (heartbeat, pseudo-GTID, checksums, jobs, DDL capture, bench marker…). A
// ColumnStore child keeps them as they are: repman writes them on the child too, and
// ColumnStore takes no row UPDATE. The rest of the schema (the sysbench and TPC-C tables
// of the load tests) is data, converted and carried like any other table (#2015).
var repmanOwnTables = map[string]bool{
	"heartbeat": true, "jobs": true, "bench": true, "ddl_log": true, "log_ddl": true,
	"apply_ddl": true, "table_chunk": true, "table_checksum": true, "pseudo_gtid_hist": true,
	"pseudo_gtid_v": true, "slow_log_buffer": true,
}

// keepsItsEngine: a table a ColumnStore cluster does not convert, the system tables and
// replication-manager's own.
func keepsItsEngine(schema, table string) bool {
	return schema == "mysql" || (schema == "replication_manager_schema" && repmanOwnTables[table])
}
