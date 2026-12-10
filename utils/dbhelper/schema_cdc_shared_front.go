// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package dbhelper

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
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

// FrontSlice is one slice of a shared front: its id, and either the table its one partition reads
// with the Spider server it reads it through (a row engine's slice: its table read by name), or
// the partitions of an S3 slice read directly (Parts: each S3 table its own front reads now, by
// period; Spider over Spider is never made), then a catch-all reading Empty when its last period
// partition is bounded (no row of the slice lies above it, but the next slice's partitions would
// take them).
type FrontSlice struct {
	Slice  int
	Table  string
	Server string
	Parts  []FrontSlicePart
	// Empty, EmptyServer: the catch-all of a slice read by Parts (the slice front's empty table),
	// "" when its last part is MAXVALUE
	Empty, EmptyServer string
}

// FrontSlicePart is one period partition of a slice read by partition: its name in the slice's
// own front, its bound there (a RANGE COLUMNS literal or MAXVALUE), the table it reads now.
type FrontSlicePart struct {
	Name, LessThan, Table, Server string
}

// slicePartition is the name of slice's partition in the shared front.
func slicePartition(slice int) string { return "s" + strconv.Itoa(slice) }

// slicePeriodPartition is the name of slice's period partition p in the shared front.
func slicePeriodPartition(slice int, p string) string { return "s" + strconv.Itoa(slice) + "_" + p }

// sliceCatchAll: the name of the catch-all of a slice read by partition
const sliceCatchAll = "cdcmax"

var slicePartitionName = regexp.MustCompile(`^s([0-9]+)(?:_(.+))?$`)
var frontServerRe = regexp.MustCompile(`srv "([^"]+)"`)

// rangeBound: a RANGE COLUMNS bound the CDC writes (a date, a datetime, an integer) or MAXVALUE
var rangeBound = regexp.MustCompile(`^('[0-9: .-]{1,32}'|-?[0-9]{1,20}|MAXVALUE)$`)

// frontBound: a shared front's partition bound, its slice first when it partitions on two columns
var frontBound = regexp.MustCompile(`^([0-9]{1,5},)?('[0-9: .-]{1,32}'|-?[0-9]{1,20}|MAXVALUE)$`)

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
		var table, server string
		if t := frontTableRe.FindStringSubmatch(p.Comment); t != nil {
			table = t[1]
		}
		if v := frontServerRe.FindStringSubmatch(p.Comment); v != nil {
			server = v[1]
		}
		if m[2] == "" { // the slice whole
			out = append(out, FrontSlice{Slice: s, Table: table, Server: server})
			continue
		}
		if len(out) == 0 || out[len(out)-1].Slice != s || out[len(out)-1].Table != "" {
			out = append(out, FrontSlice{Slice: s})
		}
		fs := &out[len(out)-1]
		if m[2] == sliceCatchAll {
			fs.Empty, fs.EmptyServer = table, server
			continue
		}
		bound := p.LessThan
		if _, b, ok := strings.Cut(p.LessThan, ","); ok {
			bound = strings.TrimSpace(b)
		}
		fs.Parts = append(fs.Parts, FrontSlicePart{Name: m[2], LessThan: bound, Table: table, Server: server})
	}
	return out
}

// EqualFrontSlices: a and b read the same tables through the same servers, partition by partition.
func EqualFrontSlices(a, b []FrontSlice) bool {
	return slices.EqualFunc(a, b, func(x, y FrontSlice) bool {
		return x.Slice == y.Slice && x.Table == y.Table && x.Server == y.Server && x.Empty == y.Empty &&
			x.EmptyServer == y.EmptyServer && slices.Equal(x.Parts, y.Parts)
	})
}

// AssignFrontServers gives each partition of the shared front (in its order: the slices sorted,
// each slice whole, or its parts then its catch-all) the connection key of its position modulo
// keys (decided 10: partition n read through key n mod DBU), so its partitions are scanned at
// once. The maker (replication-manager) and a slice's repoint (the S3 plugin) give the same.
func AssignFrontServers(schema string, sl []FrontSlice, keys int) {
	keys = max(keys, 1)
	slices.SortFunc(sl, func(a, b FrontSlice) int { return a.Slice - b.Slice })
	n := 0
	next := func() string {
		s := SpiderLinkKeyName(schema, n%keys)
		n++
		return s
	}
	for i := range sl {
		if len(sl[i].Parts) == 0 {
			sl[i].Server = next()
			continue
		}
		for j := range sl[i].Parts {
			sl[i].Parts[j].Server = next()
		}
		if sl[i].Empty != "" {
			sl[i].EmptyServer = next()
		}
	}
}

// FrontPartitionCount is the count of partitions of a shared front over sl.
func FrontPartitionCount(sl []FrontSlice) int {
	n := 0
	for _, s := range sl {
		n += max(1, len(s.Parts))
		if s.Empty != "" {
			n++
		}
	}
	return n
}

// FrontSliceOf is how the shared front reads slice, whose table schema.table is: an S3 slice's
// table is a Spider front itself, partitioned RANGE COLUMNS on one column: its partitions are read
// directly (the S3 table each reads now), column returned; any other table (a row engine's, or a
// front on an expression: RANGE (UNIX_TIMESTAMP()), which RANGE COLUMNS cannot take) is read
// whole, by name. Servers are not given (AssignFrontServers). MariaDB only (Spider).
func FrontSliceOf(ctx context.Context, conn *sqlx.Conn, schema, table string, slice int) (FrontSlice, string, string, error) {
	fs := FrontSlice{Slice: slice, Table: table}
	if IsPostgresConn(conn) {
		return fs, "", "", fmt.Errorf("a PostgreSQL target has no Spider front")
	}
	spider, q, err := IsSpiderTable(ctx, conn, schema, table)
	if err != nil || !spider {
		return fs, "", q, err
	}
	d, q, err := GetSpiderDefinition(ctx, conn, schema, table)
	if err != nil {
		return fs, "", q, err
	}
	col := strings.Trim(d.Expression, "`")
	if d.Method != "RANGE COLUMNS" || len(d.Parts) == 0 || !partitionName.MatchString(col) {
		return fs, "", q, nil
	}
	var parts []FrontSlicePart
	for _, p := range d.Parts {
		t := frontTableRe.FindStringSubmatch(p.Comment)
		if t == nil || !rangeBound.MatchString(p.LessThan) {
			return fs, "", q, nil // a partition without its own table: read whole
		}
		parts = append(parts, FrontSlicePart{Name: p.Name, LessThan: p.LessThan, Table: t[1]})
	}
	fs.Table, fs.Parts = "", parts
	if parts[len(parts)-1].LessThan != "MAXVALUE" {
		if fs.Empty = d.Table; fs.Empty == "" {
			if fs.Empty, err = EmptyTableName(table); err != nil {
				return fs, "", q, err
			}
		}
	}
	return fs, col, q, nil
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
	// a Spider table reading a table that does not exist is never opened (ErrSpiderBackingMissing)
	if spider, _, err := IsSpiderTable(ctx, q, schema, table); err == nil && spider {
		if missing, query, err := SpiderBackingMissing(ctx, q, schema, table); err == nil && len(missing) > 0 {
			return "", query, fmt.Errorf("%w: %s.%s reads %s", ErrSpiderBackingMissing, schema, table, strings.Join(missing, ", "))
		}
	}
	qt, err := QuoteMySQLTableIdentifier(schema + "." + table)
	if err != nil {
		return "", "", err
	}
	query := "SHOW CREATE TABLE " + qt
	var name, ddl string
	err = q.QueryRowxContext(ctx, query).Scan(&name, &ddl)
	return ddl, query, err
}

// TableBodyOfDefinition is the columns and keys of a SHOW CREATE TABLE text, "(...)" as written:
// what a front is made from without CREATE TABLE ... LIKE (LIKE a Spider table, then a change of
// its partitioning, would copy every row it reads).
func TableBodyOfDefinition(ddl string) (string, error) {
	start := strings.Index(ddl, " (\n")
	end := strings.LastIndex(ddl, "\n) ENGINE=")
	if start < 0 || end < start {
		return "", fmt.Errorf("no column list in the definition")
	}
	return ddl[start+1 : end+2], nil
}

// SharedFrontStatements make the shared front schema.table over slices (sorted by slice), as next
// from body (TableBodyOfDefinition of a slice's table or of the front: the columns, their types,
// the indexes) made InnoDB and empty, its primary key made (cdc_source, pk...) as the partitioning
// wants every unique key to hold cdc_source, moved to Spider partitioned RANGE COLUMNS(cdc_source)
// (each slice whole) or RANGE COLUMNS(cdc_source, column) when a slice is read by partition (an S3
// slice: one partition per slice and period), then swapped in by one RENAME with the front there
// (old, dropped after: a Spider table holds no rows, dropping it never touches the tables it
// reads), or renamed to it when there is none (swap false). Metadata only: no row is copied.
func SharedFrontStatements(schema, table, next, old, body string, pk []string, column string, slices_ []FrontSlice, swap bool) ([]string, error) {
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
	if !strings.HasPrefix(body, "(") || !strings.HasSuffix(body, ")") {
		return nil, fmt.Errorf("%s.%s: no column list for its front", schema, table)
	}
	if len(slices_) == 0 {
		return nil, fmt.Errorf("%s.%s: no slice for its front", schema, table)
	}
	byParts := false
	for _, s := range slices_ {
		byParts = byParts || len(s.Parts) > 0
	}
	if byParts && !partitionName.MatchString(column) {
		return nil, fmt.Errorf("%s.%s: the partition column %q of its S3 slices is invalid", schema, table, column)
	}
	sorted := slices.Clone(slices_)
	slices.SortFunc(sorted, func(a, b FrontSlice) int { return a.Slice - b.Slice })
	part := func(name, bound, table, server string) (string, error) {
		if !partitionName.MatchString(name) || !partitionName.MatchString(table) || !partitionName.MatchString(server) || !frontBound.MatchString(bound) {
			return "", fmt.Errorf("partition %q: table %q, server %q or bound %q invalid", name, table, server, bound)
		}
		return "PARTITION " + QuoteMySQLIdentifier(name) + " VALUES LESS THAN (" + bound + ") COMMENT='table \"" + table + "\", srv \"" + server + "\"'", nil
	}
	var parts []string
	for i, s := range sorted {
		if i > 0 && s.Slice == sorted[i-1].Slice {
			return nil, fmt.Errorf("slice %d twice", s.Slice)
		}
		if _, err := SliceTableName(table, s.Slice); err != nil {
			return nil, err
		}
		id := strconv.Itoa(s.Slice)
		add := func(name, bound, table, server string) error {
			p, err := part(name, bound, table, server)
			parts = append(parts, p)
			return err
		}
		switch {
		case !byParts:
			err = add(slicePartition(s.Slice), strconv.Itoa(s.Slice+1), s.Table, s.Server)
		case len(s.Parts) == 0:
			err = add(slicePartition(s.Slice), id+",MAXVALUE", s.Table, s.Server)
		default:
			for _, p := range s.Parts {
				if err == nil {
					err = add(slicePeriodPartition(s.Slice, p.Name), id+","+p.LessThan, p.Table, p.Server)
				}
			}
			if err == nil && s.Parts[len(s.Parts)-1].LessThan != "MAXVALUE" {
				if s.Empty == "" {
					err = fmt.Errorf("slice %d: its last partition is bounded and it has no empty table to read above it", s.Slice)
				} else {
					err = add(slicePeriodPartition(s.Slice, sliceCatchAll), id+",MAXVALUE", s.Empty, s.EmptyServer)
				}
			}
		}
		if err != nil {
			return nil, fmt.Errorf("slice %d: %w", s.Slice, err)
		}
	}
	key := []string{QuoteMySQLIdentifier(SliceColumn)}
	for _, c := range pk {
		if !strings.EqualFold(c, SliceColumn) {
			key = append(key, QuoteMySQLIdentifier(c))
		}
	}
	cols := QuoteMySQLIdentifier(SliceColumn)
	if byParts {
		cols += ", " + QuoteMySQLIdentifier(column)
	}
	first := frontServerRe.FindStringSubmatch(parts[0])[1]
	return append([]string{
		"DROP TABLE IF EXISTS " + n,
		"DROP TABLE IF EXISTS " + o,
		"CREATE TABLE " + n + " " + body + " ENGINE=InnoDB",
		"ALTER TABLE " + n + " DROP PRIMARY KEY, ADD PRIMARY KEY (" + strings.Join(key, ", ") + ")",
		"ALTER TABLE " + n + " ENGINE=SPIDER COMMENT='wrapper \"mysql\", srv \"" + first + "\"' PARTITION BY RANGE COLUMNS(" + cols + ") (" + strings.Join(parts, ", ") + ")",
	}, swapStatements(t, n, o, swap)...), nil
}

// RepointSharedFrontSlice makes the shared front schema.shared read slice as its table
// schema.sliceTable reads it now (FrontSliceOf: an S3 slice's current S3 tables), every other
// slice's partitions kept as the front's definition has them, under the front's named lock (the
// maker, replication-manager, takes it too), waiting at most lockWait seconds. Called by a
// destination that changes what its slice's table reads (an S3 rebuild's repoint, a version
// switch, partitions added or dropped) before it drops a table the front may read. Nothing when the
// front does not exist or is not a Spider table (replication-manager makes it), or reads the slice
// that way already. The statements run are returned.
func RepointSharedFrontSlice(ctx context.Context, conn *sqlx.Conn, schema, shared string, slice int, sliceTable string, lockWait int) ([]string, error) {
	if IsPostgresConn(conn) {
		return nil, fmt.Errorf("a PostgreSQL target has no Spider front")
	}
	if spider, q, err := IsSpiderTable(ctx, conn, schema, shared); err != nil || !spider {
		if err != nil {
			err = fmt.Errorf("%w (%s)", err, q)
		}
		return nil, err
	}
	lock := SharedFrontLockName(schema, shared)
	got, q, err := GetNamedLock(ctx, conn, lock, lockWait)
	if err != nil {
		return nil, fmt.Errorf("%w (%s)", err, q)
	}
	if !got {
		return nil, fmt.Errorf("the named lock %s of the shared front %s.%s is held by another session past %d s", lock, schema, shared, lockWait)
	}
	defer ReleaseNamedLock(context.Background(), conn, lock)
	ddl, q, err := GetTableDefinition(ctx, conn, schema, shared)
	if err != nil {
		return nil, fmt.Errorf("%w (%s)", err, q)
	}
	d := parseSpiderDefinition(ddl)
	cur := SharedFrontSlices(d)
	fs, col, q, err := FrontSliceOf(ctx, conn, schema, sliceTable, slice)
	if err != nil {
		return nil, fmt.Errorf("%w (%s)", err, q)
	}
	servers := map[string]bool{}
	column := ""
	if cols := strings.Split(d.Expression, ","); len(cols) == 2 {
		column = strings.Trim(strings.TrimSpace(cols[1]), "`")
	}
	next := slices.Clone(cur)
	found := false
	for i, s := range next {
		next[i].Parts = slices.Clone(s.Parts) // AssignFrontServers writes into them: cur kept as read
		for _, v := range append([]string{s.Server, s.EmptyServer}, func() []string {
			var o []string
			for _, p := range s.Parts {
				o = append(o, p.Server)
			}
			return o
		}()...) {
			if v != "" {
				servers[v] = true
			}
		}
		if s.Slice == slice {
			next[i], found = fs, true
		}
	}
	if !found {
		return nil, nil // not a slice of this front (yet): replication-manager adds it
	}
	if len(fs.Parts) > 0 {
		if column != "" && !strings.EqualFold(column, col) {
			return nil, fmt.Errorf("slice %d is partitioned on %s, the shared front %s.%s on %s", slice, col, schema, shared, column)
		}
		column = col
	}
	AssignFrontServers(schema, next, len(servers))
	if EqualFrontSlices(cur, next) {
		return nil, nil
	}
	body, err := TableBodyOfDefinition(ddl)
	if err != nil {
		return nil, err
	}
	stmts, err := SharedFrontStatements(schema, shared, shared+"_fnew", shared+"_fold", body, PrimaryKeyOfDefinition(ddl), column, next, true)
	if err != nil {
		return nil, err
	}
	for i, s := range stmts {
		if _, err := conn.ExecContext(ctx, s); err != nil {
			return stmts[:i+1], fmt.Errorf("%w (%s)", err, s)
		}
	}
	return stmts, nil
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

// EnsureSpiderLinkKeys makes the connection keys of schema's Spider link that are missing (a server
// of that name absent from mysql.servers: EnsureSpiderLink's account and server, its own name, a
// password drawn for it, never returned nor logged) and returns the servers of all keys in key
// order. A key that exists is left as it is: drawing its password again would break the Spider
// tables reading through it until they are opened again. The statements returned are redacted (F10).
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

// The shared front of a PostgreSQL target (CDC_S3_STREAM.md, "Several streams into one destination
// table", PostgreSQL): a view UNION ALL of the slices' tables, never a declarative partitioned
// table with the slices attached. PostgreSQL flattens a UNION ALL view into an Append of its
// tables (no materialization, unlike MariaDB): each branch gets the query's conditions, scanned
// in parallel (Parallel Append), each slice's own range partitions pruned in its branch. ATTACH
// PARTITION would need the parent's key to hold cdc_source and each slice table's unique index to
// match it (an index built on each slice), and takes a lock on the slice's table, which its own
// plugin is writing, at each attach; a view is replaced in one transaction, metadata only, its
// slice tables untouched. Its comment names the tables it reads (sharedFrontViewComment): what the
// maker compares to decide whether to make it again.

// sharedFrontViewComment is the comment of a shared front view over tables.
func sharedFrontViewComment(tables []string) string {
	return "cdc shared front: " + strings.Join(tables, ",")
}

// SharedFrontViewStatementsPostgres make the view schema.table over tables (the slices' tables, in
// slice order), dropped and made again (one transaction: its readers see the old or the new one).
func SharedFrontViewStatementsPostgres(schema, table string, tables []string) ([]string, error) {
	v, err := pgTable(schema, table)
	if err != nil {
		return nil, err
	}
	if len(tables) == 0 {
		return nil, fmt.Errorf("%s.%s: no slice for its front", schema, table)
	}
	sel := make([]string, len(tables))
	for i, t := range tables {
		qt, err := pgTable(schema, t)
		if err != nil {
			return nil, err
		}
		if !partitionName.MatchString(t) {
			return nil, fmt.Errorf("slice table %q invalid", t)
		}
		sel[i] = "SELECT * FROM " + qt
	}
	return []string{
		"DROP VIEW IF EXISTS " + v,
		"CREATE VIEW " + v + " AS " + strings.Join(sel, " UNION ALL "),
		"COMMENT ON VIEW " + v + " IS '" + sharedFrontViewComment(tables) + "'",
	}, nil
}

// pgViewTables are the tables of schema the view schema.table reads (its rewrite rule's
// dependencies), sorted.
func pgViewTables(ctx context.Context, conn RebindExecConn, schema, table string) ([]string, string, error) {
	query := "SELECT DISTINCT t.relname::text FROM pg_class v JOIN pg_namespace vn ON vn.oid = v.relnamespace " +
		"JOIN pg_rewrite r ON r.ev_class = v.oid JOIN pg_depend d ON d.objid = r.oid AND d.classid = 'pg_rewrite'::regclass " +
		"JOIN pg_class t ON t.oid = d.refobjid AND t.oid <> v.oid JOIN pg_namespace tn ON tn.oid = t.relnamespace " +
		"WHERE vn.nspname = $1 AND v.relname = $2 AND tn.nspname = $1 AND t.relkind IN ('r', 'p') ORDER BY 1"
	out, err := pgStrings(ctx, conn, query, schema, table)
	return out, query, err
}

// sameNames: a and b hold the same names, whatever their order.
func sameNames(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	x, y := slices.Clone(a), slices.Clone(b)
	slices.Sort(x)
	slices.Sort(y)
	return slices.Equal(x, y)
}

// SyncSharedFrontViewPostgres makes the shared front view schema.table over tables when it does not
// read them already (its comment); a table of that name that is not a view is never dropped (an
// index that filled it alone): an error saying so. It returns whether it made it, and the
// statements run. PostgreSQL only: a MariaDB target has the Spider front (SharedFrontStatements).
func SyncSharedFrontViewPostgres(ctx context.Context, conn RebindExecConn, schema, table string, tables []string) (bool, string, error) {
	if !IsPostgresConn(conn) {
		return false, "", fmt.Errorf("a view front is a PostgreSQL target's: MariaDB has the Spider front")
	}
	query := "SELECT c.relkind::text, COALESCE(obj_description(c.oid, 'pg_class'), '') FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE n.nspname = $1 AND c.relname = $2"
	var kind, comment string
	err := conn.QueryRowContext(ctx, query, schema, table).Scan(&kind, &comment)
	switch {
	case err == sql.ErrNoRows:
	case err != nil:
		return false, query, err
	case kind != "v":
		return false, query, fmt.Errorf("%s.%s exists and is not a shared front (a table an index filled alone before the slices): it is never dropped, rename or drop it and the front is made", schema, table)
	case comment == sharedFrontViewComment(tables):
		// the comment names the tables it was made over; PostgreSQL binds a view to its tables
		// themselves, not to their names: a slice's version switch renames its table, and the view
		// read the version switched out (whose drop it then blocked, a test child 09/12). Made again
		// when the tables it reads are not those of the names
		reads, q, err := pgViewTables(ctx, conn, schema, table)
		if err != nil {
			return false, q, err
		}
		if sameNames(reads, tables) {
			return false, query, nil
		}
	}
	stmts, err := SharedFrontViewStatementsPostgres(schema, table, tables)
	if err != nil {
		return false, "", err
	}
	q, err := runPostgresTx(ctx, conn, stmts)
	return err == nil, q, err
}

// SpiderFrontGlobals sets, on conn's server, what every Spider front of the CDC needs:
// spider_direct_aggregate off for exact results (a wrong SUM on constant primary key lookups, wrong
// group keys on large GROUP BYs, MariaDB 12.3.4): 0 where it is a number (12.x), OFF where it is a
// boolean (11.x). spider_quick_mode stays 3 (its default: a large remote result spooled into a
// temporary table past its buffer): mode 1 held a 24M-row full read in memory and the server was
// OOM-killed (16.7 GB in a 16 GB container, a test child 04/12); the spool needs a tmpdir on the
// data volume, never a small tmpfs (it filled one and MariaDB 11.8.9 crashed on the ENOSPC).
func SpiderFrontGlobals(ctx context.Context, conn *sqlx.Conn) (string, error) {
	q, err := SetGlobalVariable(ctx, conn, "spider_direct_aggregate", "0")
	if err != nil {
		q, err = SetGlobalVariable(ctx, conn, "spider_direct_aggregate", "OFF")
	}
	return q, err
}

// SpiderFrontGlobalsSet says whether conn's server runs with SpiderFrontGlobals' values (they are
// lost at a restart unless its configuration sets them).
func SpiderFrontGlobalsSet(ctx context.Context, conn *sqlx.Conn) (bool, string, error) {
	q := "SELECT CAST(@@spider_direct_aggregate AS CHAR)"
	var agg string
	if err := conn.QueryRowContext(ctx, q).Scan(&agg); err != nil {
		return false, q, err
	}
	return agg == "0" || strings.EqualFold(agg, "OFF"), q, nil
}

// RotateSpiderLink gives connection key k of schema's Spider link a new password (CDC_S3_STREAM.md,
// "Spider link passwords"): under the named lock of every Spider table of schema that reads
// through it (lockWait seconds each, released at the end), its account and its server are made
// again with the new password, then those tables are flushed (FLUSH TABLES), in that order, so
// that no front keeps a connection setting with the old one ("Access denied" every pass on a test
// child, then a crash). Nothing when the key does not exist. The statements run, redacted (F10).
func RotateSpiderLink(ctx context.Context, conn *sqlx.Conn, schema string, k, lockWait int) ([]string, error) {
	if IsPostgresConn(conn) {
		return nil, fmt.Errorf("a PostgreSQL target has no Spider link")
	}
	n := SpiderLinkKeyName(schema, k)
	var exists int
	q := "SELECT COUNT(*) FROM mysql.servers WHERE Server_name = ?"
	if err := conn.QueryRowContext(ctx, q, n).Scan(&exists); err != nil || exists == 0 {
		return nil, err
	}
	fronts, q, err := spiderTablesUsing(ctx, conn, schema, n)
	if err != nil {
		return nil, fmt.Errorf("%w (%s)", err, q)
	}
	var ran []string
	for _, t := range fronts {
		lock := SharedFrontLockName(schema, t)
		got, q, err := GetNamedLock(ctx, conn, lock, lockWait)
		if err != nil {
			return ran, fmt.Errorf("%w (%s)", err, q)
		}
		if !got {
			return ran, fmt.Errorf("the named lock %s of %s.%s is held by another session past %d s: nothing rotated", lock, schema, t, lockWait)
		}
		defer ReleaseNamedLock(context.Background(), conn, lock)
	}
	var socket string
	if err := conn.QueryRowContext(ctx, "SELECT @@socket").Scan(&socket); err != nil {
		return ran, err
	}
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return ran, err
	}
	stmts, redacted := spiderLinkStatementsNamed(schema, n, socket, hex.EncodeToString(b))
	for i, s := range stmts {
		if _, err := conn.ExecContext(ctx, s); err != nil {
			return append(ran, redacted[i]), err
		}
		ran = append(ran, redacted[i])
	}
	if s, err := FlushNamedTables(ctx, conn, schema, fronts); err != nil {
		return append(ran, s), err
	} else if s != "" {
		ran = append(ran, s)
	}
	return ran, nil
}

// spiderTablesUsing are the Spider tables of schema whose definition reads through server (its own
// comment or a partition's), their engine read from the definition only (no handler opened).
func spiderTablesUsing(ctx context.Context, conn *sqlx.Conn, schema, server string) ([]string, string, error) {
	q := "SELECT TABLE_NAME FROM information_schema.TABLES WHERE TABLE_SCHEMA = ? AND ENGINE = 'SPIDER'"
	var tables []string
	if err := conn.SelectContext(ctx, &tables, q, schema); err != nil {
		return nil, q, err
	}
	var out []string
	for _, t := range tables {
		ddl, q, err := GetTableDefinition(ctx, conn, schema, t)
		if err != nil {
			return nil, q, err
		}
		if strings.Contains(ddl, `srv "`+server+`"`) || strings.Contains(ddl, `srv \"`+server+`\"`) {
			out = append(out, t)
		}
	}
	return out, q, nil
}
