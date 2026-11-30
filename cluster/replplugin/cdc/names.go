// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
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

// The roles of an intermediate table, and their names: wire's (repman names them too, for the
// GUI), kept here under their names in this package.
const (
	RoleStageRows = wire.CDCRoleStageRows
	RoleStageKeys = wire.CDCRoleStageKeys
	RoleReplace   = wire.CDCRoleReplace
	RoleDelete    = wire.CDCRoleDelete
	RoleApplied   = wire.CDCRoleApplied
)

// TableName is wire.CDCTableName.
func TableName(index, schema, table, role string) string {
	return wire.CDCTableName(index, schema, table, role)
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
