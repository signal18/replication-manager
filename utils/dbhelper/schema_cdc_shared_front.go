// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package dbhelper

import (
	"context"
	"fmt"
	"hash/fnv"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/jmoiron/sqlx"
)

// Several streams into one destination table (CDC_S3_STREAM.md, "Several streams into one
// destination table"): each index (stream) fills its slice table <table>_s<slice>, whose rows carry
// cdc_source = slice, with its own versions and switches; the clients read the shared front
// <table>, a Spider table partitioned RANGE COLUMNS(cdc_source) whose partition s<slice> reads the
// slice's table by name. A slice's version switch (a RENAME of <table>_s<slice>) needs no change of
// the front; the front is made again only when a slice is added or removed, under the named lock
// SharedFrontLockName (two makers never rebuild it at once), swapped in by one RENAME. Each slice's
// partition reads through a Spider server of its own connection key (one account each, its
// connections never shared with another slice's: Spider shares one connection per key, partitions
// of one key serialize), at most the server's DBU keys, the slices mapped round robin.
//
// MariaDB only (Spider): a PostgreSQL target is refused before (its own front later, T23); the
// functions taking a connection return an error for a PostgreSQL one.

// SliceColumn is the column of a sliced table that holds its slice (its stream's id).
const SliceColumn = "cdc_source"

// SliceTableName is the table slice fills: <table>_s<slice>, within MariaDB's 64 characters.
func SliceTableName(table string, slice int) (string, error) {
	if slice < 1 || slice > 65535 {
		return "", fmt.Errorf("slice %d: 1 to 65535", slice)
	}
	n := table + "_s" + strconv.Itoa(slice)
	if len(n) > 64 {
		return "", fmt.Errorf("%s: longer than 64 characters", n)
	}
	return n, nil
}

// SharedFrontLockName is the named lock (GET_LOCK) under which the shared front of schema.table is
// made: within the 64 characters of a lock name, a checksum past them.
func SharedFrontLockName(schema, table string) string {
	n := "cdc_front:" + schema + "." + table
	if len(n) <= 64 {
		return n
	}
	h := fnv.New64a()
	h.Write([]byte(schema + "." + table))
	return fmt.Sprintf("cdc_front:%016x", h.Sum64())
}

// GetNamedLock takes the named lock name on conn (GET_LOCK, waiting at most timeout seconds): false
// when another session holds it past the timeout.
func GetNamedLock(ctx context.Context, conn *sqlx.Conn, name string, timeout int) (bool, string, error) {
	if IsPostgresConn(conn) {
		return false, "", fmt.Errorf("GET_LOCK: a MariaDB lock, not on PostgreSQL")
	}
	query := "SELECT COALESCE(GET_LOCK(?, ?), 0)"
	var got int
	err := conn.QueryRowContext(ctx, query, name, timeout).Scan(&got)
	return got == 1, query, err
}

// ReleaseNamedLock releases the named lock name held by conn.
func ReleaseNamedLock(ctx context.Context, conn *sqlx.Conn, name string) (string, error) {
	query := "DO RELEASE_LOCK(?)"
	_, err := conn.ExecContext(ctx, query, name)
	return query, err
}

// FrontSlice is one slice of a shared front: its id, the table its partition reads, the Spider
// server it reads it through.
type FrontSlice struct {
	Slice  int
	Table  string
	Server string
}

// slicePartition is the name of slice's partition in the shared front.
func slicePartition(slice int) string { return "s" + strconv.Itoa(slice) }

var slicePartitionName = regexp.MustCompile(`^s([0-9]+)$`)
var frontServerRe = regexp.MustCompile(`srv "([^"]+)"`)

// SharedFrontSlices are the slices the shared front's definition reads (SHOW CREATE TABLE, never
// information_schema: schema_spider_safe.go), in its partitions' order.
func SharedFrontSlices(d SpiderDefinition) []FrontSlice {
	var out []FrontSlice
	for _, p := range d.Parts {
		m := slicePartitionName.FindStringSubmatch(p.Name)
		if m == nil {
			continue
		}
		s, _ := strconv.Atoi(m[1])
		fs := FrontSlice{Slice: s}
		if t := frontTableRe.FindStringSubmatch(p.Comment); t != nil {
			fs.Table = t[1]
		}
		if v := frontServerRe.FindStringSubmatch(p.Comment); v != nil {
			fs.Server = v[1]
		}
		out = append(out, fs)
	}
	return out
}

var createPrimaryKey = regexp.MustCompile("(?m)^\\s*PRIMARY KEY \\((.*)\\),?\\s*$")

// PrimaryKeyOfDefinition is the primary key's columns of a SHOW CREATE TABLE text, in order; none
// when it has no primary key.
func PrimaryKeyOfDefinition(ddl string) []string {
	m := createPrimaryKey.FindStringSubmatch(ddl)
	if m == nil {
		return nil
	}
	var out []string
	for _, c := range strings.Split(m[1], ",") {
		c = strings.TrimSpace(c)
		if i := strings.Index(c, "("); i > 0 && strings.HasSuffix(c, ")") {
			c = c[:i] // a prefix length
		}
		out = append(out, strings.ReplaceAll(strings.Trim(c, "`"), "``", "`"))
	}
	return out
}

// GetTableDefinition is schema.table's SHOW CREATE TABLE text (it opens no handler for statistics:
// safe on a Spider table, schema_spider_safe.go).
func GetTableDefinition(ctx context.Context, q rowQueryer, schema, table string) (string, string, error) {
	qt, err := QuoteMySQLTableIdentifier(schema + "." + table)
	if err != nil {
		return "", "", err
	}
	query := "SHOW CREATE TABLE " + qt
	var name, ddl string
	err = q.QueryRowxContext(ctx, query).Scan(&name, &ddl)
	return ddl, query, err
}

// SharedFrontStatements make the shared front schema.table over slices (sorted by slice, each read
// through its server), as next from like (a slice's table: the columns, their types, the indexes),
// its primary key made (cdc_source, pk...) as the partitioning wants every unique key to hold
// cdc_source, moved to Spider partitioned RANGE COLUMNS(cdc_source), then swapped in by one RENAME
// with the front there (old, dropped after: a Spider table holds no rows, dropping it never touches
// the tables it reads), or renamed to it when there is none (swap false). Metadata only.
func SharedFrontStatements(schema, table, next, old, like string, likePartitioned bool, pk []string, slices_ []FrontSlice, swap bool) ([]string, error) {
	t, err := quotedTable(schema, table)
	if err != nil {
		return nil, err
	}
	n, err := quotedTable(schema, next)
	if err != nil {
		return nil, err
	}
	o, err := quotedTable(schema, old)
	if err != nil {
		return nil, err
	}
	l, err := quotedTable(schema, like)
	if err != nil {
		return nil, err
	}
	if len(slices_) == 0 {
		return nil, fmt.Errorf("%s.%s: no slice for its front", schema, table)
	}
	sorted := slices.Clone(slices_)
	slices.SortFunc(sorted, func(a, b FrontSlice) int { return a.Slice - b.Slice })
	parts := make([]string, len(sorted))
	for i, s := range sorted {
		if i > 0 && s.Slice == sorted[i-1].Slice {
			return nil, fmt.Errorf("slice %d twice", s.Slice)
		}
		if _, err := SliceTableName(table, s.Slice); err != nil {
			return nil, err
		}
		if !partitionName.MatchString(s.Table) || !partitionName.MatchString(s.Server) {
			return nil, fmt.Errorf("slice %d: table %q or server %q invalid", s.Slice, s.Table, s.Server)
		}
		parts[i] = "PARTITION " + QuoteMySQLIdentifier(slicePartition(s.Slice)) + " VALUES LESS THAN (" + strconv.Itoa(s.Slice+1) + ") COMMENT='table \"" + s.Table + "\", srv \"" + s.Server + "\"'"
	}
	key := []string{QuoteMySQLIdentifier(SliceColumn)}
	for _, c := range pk {
		if !strings.EqualFold(c, SliceColumn) {
			key = append(key, QuoteMySQLIdentifier(c))
		}
	}
	out := []string{
		"DROP TABLE IF EXISTS " + n,
		"DROP TABLE IF EXISTS " + o,
		"CREATE TABLE " + n + " LIKE " + l,
	}
	if likePartitioned {
		out = append(out, "ALTER TABLE "+n+" REMOVE PARTITIONING")
	}
	return append(append(out,
		"ALTER TABLE "+n+" DROP PRIMARY KEY, ADD PRIMARY KEY ("+strings.Join(key, ", ")+")",
		"ALTER TABLE "+n+" ENGINE=SPIDER COMMENT='wrapper \"mysql\", srv \""+sorted[0].Server+"\"' PARTITION BY RANGE COLUMNS("+QuoteMySQLIdentifier(SliceColumn)+") ("+strings.Join(parts, ", ")+")",
	), swapStatements(t, n, o, swap)...), nil
}

// swapStatements put next in place of table: one RENAME with the old one moved aside, then
// dropped; next renamed to table when there is none.
func swapStatements(t, n, o string, swap bool) []string {
	if !swap {
		return []string{"RENAME TABLE " + n + " TO " + t}
	}
	return []string{"RENAME TABLE " + t + " TO " + o + ", " + n + " TO " + t, "DROP TABLE " + o}
}

// SpiderLinkKeyName is the Spider server (and its account) of connection key k of schema's fronts:
// the link of EnsureSpiderLink for key 0, a server of its own account for each other key (Spider
// shares one connection between the servers of one key: host, port, socket, user, password).
func SpiderLinkKeyName(schema string, k int) string {
	if k <= 0 {
		return spiderLinkName(schema)
	}
	return spiderLinkName(schema) + "_k" + strconv.Itoa(k)
}

// EnsureSpiderLinkKeys makes keys connection keys of schema's Spider link (EnsureSpiderLink's
// account and server for each, its own name, a password drawn for each, never returned nor logged)
// and returns their servers in key order. The statements returned are redacted (F10).
func EnsureSpiderLinkKeys(ctx context.Context, conn *sqlx.Conn, schema string, keys int) ([]string, string, error) {
	if keys < 1 {
		keys = 1
	}
	var servers, ran []string
	for k := 0; k < keys; k++ {
		q, err := ensureSpiderLinkNamed(ctx, conn, schema, SpiderLinkKeyName(schema, k))
		ran = append(ran, q)
		if err != nil {
			return nil, strings.Join(ran, "; "), err
		}
		servers = append(servers, SpiderLinkKeyName(schema, k))
	}
	return servers, strings.Join(ran, "; "), nil
}
