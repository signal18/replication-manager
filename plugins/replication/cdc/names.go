// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"fmt"
	"hash/crc32"
	"regexp"
	"strings"
	"sync"

	"github.com/signal18/replication-manager/plugins/replication/wire"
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

// RoleSourceKeys and RoleDestKeys: the source keys a staging accumulates per source table of an
// index (the set-based apply: the merge deletes the rows they reach with one join), and their copy
// in a column store destination's own engine at the merge. Their name ends with the checksum of
// the columns (one table per source table of the index).
const (
	RoleSourceKeys = wire.CDCRoleSourceKeys
	RoleDestKeys   = wire.CDCRoleDestKeys
)

// colsSum is the checksum of a source table's key columns in a work table's name.
func colsSum(cols []string) string {
	return fmt.Sprintf("%08x", crc32.ChecksumIEEE([]byte(strings.Join(cols, "\x00"))))
}

// SourceKeysTable is the staging table of the changed keys of the source table whose key the
// destination's cols hold.
func SourceKeysTable(index, schema, table string, cols []string) string {
	return TableName(index, schema, table, RoleSourceKeys+"_"+colsSum(cols))
}

// SourceKeysPrefix starts the name of every SourceKeysTable of the destination schema.table (a
// shortened name keeps the same head for every checksum: the role and the checksum fit the same).
func SourceKeysPrefix(index, schema, table string) string {
	return wire.CDCSummedTablePrefix(index, schema, table, RoleSourceKeys)
}

// destKeysTable is the copy of a SourceKeysTable in the destination's engine (a column store).
func destKeysTable(index, schema, table string, cols []string) string {
	return TableName(index, schema, table, RoleDestKeys+"_"+colsSum(cols))
}

// sourceKeyIndexName is the key of the staging rows table on a source table's columns.
func sourceKeyIndexName(cols []string) string {
	return "replication_manager_sk_" + colsSum(cols)
}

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

// sharedFronts: the shared front and slice id of each destination table that is a slice (schema.table
// in lower case), set with destIndexes
var sharedFronts = map[string]sharedSlice{}

type sharedSlice struct {
	table string
	slice int
}

// SharedFrontOf is the shared front (in the same schema) and the slice id of the destination
// schema.table when it is one slice of a table several indexes fill; "" and 0 otherwise (a
// version's own table included: the shared front reads the live slice table only).
func SharedFrontOf(schema, table string) (string, int) {
	destIndexMu.Lock()
	defer destIndexMu.Unlock()
	s := sharedFronts[strings.ToLower(schema+"."+table)]
	return s.table, s.slice
}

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
	shared := map[string]sharedSlice{}
	for _, idx := range cfg.Indexes {
		if idx.SharedTable != "" && idx.Slice > 0 && idx.Schema != "" && idx.Table != "" {
			shared[strings.ToLower(idx.Schema+"."+idx.Table)] = sharedSlice{table: idx.SharedTable, slice: idx.Slice}
		}
	}
	destIndexMu.Lock()
	destIndexes, sharedFronts = m, shared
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
	// a version's own table (<t>_<uuid>, a VersionKeeper's objects named after it): its index
	if m := versionSuffix.FindStringSubmatch(strings.ToLower(table)); m != nil {
		if n, ok := versionIndexes[m[1]]; ok {
			return n
		}
	}
	return wire.StreamAll
}

// versionSuffix: the UUID that ends a version's table name
var versionSuffix = regexp.MustCompile(`_([0-9a-f]{32})$`)

// versionIndexes: the index of each version by UUID (IndexOfDest of a version's table), the
// versions of the applied state (setVersionIndexes) and the ones started since
var versionIndexes = map[string]string{}

// setVersionIndexes records the index of every version of the state, replacing the former
// record: bounded by the versions the state holds.
func setVersionIndexes(vss map[string]*wire.IndexVersions) {
	m := map[string]string{}
	for _, vs := range vss {
		for _, v := range []*wire.IndexVersion{vs.Current, vs.Building} {
			if v != nil && v.UUID != "" {
				m[v.UUID] = indexName(v.Index)
			}
		}
		if mm := versionSuffix.FindStringSubmatch(strings.ToLower(vs.Old)); mm != nil && vs.Current != nil {
			m[mm[1]] = indexName(vs.Current.Index)
		}
	}
	destIndexMu.Lock()
	versionIndexes = m
	destIndexMu.Unlock()
}

// addVersionIndex records the index of a version started.
func addVersionIndex(uuid, index string) {
	destIndexMu.Lock()
	versionIndexes[uuid] = indexName(index)
	destIndexMu.Unlock()
}

// indexName is the name of an index from its id (name@...).
func indexName(id string) string {
	n, _, _ := strings.Cut(id, "@")
	return n
}
