// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"fmt"
	"hash/crc32"
	"strings"
	"sync"

	"github.com/signal18/replication-manager/cluster/replplugin/wire"
)

// The CDC's own tables on a target (CDC_CORE.md, the tables of the CDC): in wire.CDCSchema, the
// position of each reader (wire.CDCPositionTable) and the intermediate tables of each index,
// cdc_<index>_<destination schema>_<destination table>_<role>. The index is in the name: one source
// table feeds several indexes of one child, each with its own tables. The destination table is in
// the name, not the source one: at the staging the rows are already routed to it, and two indexes
// never share a destination (copyDests).

// The roles of an intermediate table.
const (
	// RoleStageRows and RoleStageKeys: the InnoDB staging of a merge (a merge interval, or a
	// non-transactional engine): the rows to put, the keys deleted or replaced
	RoleStageRows = "stage_rows"
	RoleStageKeys = "stage_keys"
	// RoleReplace, RoleDelete and RoleApplied: the delta of a read-only destination rebuilt by
	// partition (Rebuilder): the rows to put, the keys deleted, the per-partition applied order
	RoleReplace = "replace"
	RoleDelete  = "delete"
	RoleApplied = "applied"
)

// maxTableName is MariaDB's longest table name.
const maxTableName = 64

// TableName is the CDC table of role for the destination schema.table of index:
// cdc_<index>_<schema>_<table>_<role>. A name past 64 characters keeps its head and ends with the
// CRC32 of index, schema and table before the role: cdc_<head>_<crc32>_<role>; the table it stands
// for is in the table's comment (a staging table's: stagingComment).
func TableName(index, schema, table, role string) string {
	n := wire.CDCTablePrefix + index + "_" + schema + "_" + table + "_" + role
	if len(n) <= maxTableName {
		return n
	}
	sum := fmt.Sprintf("_%08x", crc32.ChecksumIEEE([]byte(index+"\x00"+schema+"."+table)))
	head := wire.CDCTablePrefix + index + "_" + schema + "_" + table
	return head[:maxTableName-len(sum)-len("_"+role)] + sum + "_" + role
}

// destIndexes: the index of each destination table of this process's reader (schema.table in lower
// case), set when the reader reads its configuration (setDestIndexes). A plugin process runs one
// reader, so the destination plugins name their tables from it (DeltaNames) without being given
// the index.
var (
	destIndexMu sync.Mutex
	destIndexes = map[string]string{}
)

// setDestIndexes records the index of each destination of cfg: the table-mode copies, the
// index-mode indexes. Any other table (the whole table pattern) is the default stream's, all.
func setDestIndexes(cfg wire.Config, copies []copyDest) {
	m := map[string]string{}
	for _, d := range copies {
		m[strings.ToLower(d.destSchema+"."+d.destTable)] = d.idx.Name
	}
	for _, idx := range cfg.Indexes {
		if !idx.TableMode() && idx.Schema != "" && idx.Table != "" {
			m[strings.ToLower(idx.Schema+"."+idx.Table)] = idx.Name
		}
	}
	destIndexMu.Lock()
	destIndexes = m
	destIndexMu.Unlock()
}

// IndexOfDest is the index whose destination schema.table is, wire.StreamAll for a table of
// the whole table pattern.
func IndexOfDest(schema, table string) string {
	destIndexMu.Lock()
	defer destIndexMu.Unlock()
	if n, ok := destIndexes[strings.ToLower(schema+"."+table)]; ok {
		return n
	}
	return wire.StreamAll
}
