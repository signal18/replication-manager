// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package dbhelper

import (
	"slices"
	"strings"
	"testing"
)

// The shared front of several slices: made LIKE a slice's table, cdc_source first in its primary
// key, a Spider table partitioned RANGE COLUMNS(cdc_source) whose partition of each slice reads
// that slice's table through its own connection key, swapped in by one RENAME; its definition read
// back gives the same slices (what the maker compares to decide whether to make it again).
func TestSharedFrontStatements(t *testing.T) {
	sl := []FrontSlice{{Slice: 7, Table: "sales_s7", Server: "repman_spider_1_k1"}, {Slice: 2, Table: "sales_s2", Server: "repman_spider_1"}}
	body := "(\n  `cdc_source` smallint(5) unsigned NOT NULL,\n  `id` bigint(20) NOT NULL,\n  PRIMARY KEY (`id`,`doc`)\n)"
	stmts, err := SharedFrontStatements("dwh", "sales", "sales_fnew", "sales_fold", body, []string{"id", "doc"}, "", sl, true)
	if err != nil {
		t.Fatal(err)
	}
	all := strings.Join(stmts, "\n")
	for _, want := range []string{
		"CREATE TABLE `dwh`.`sales_fnew` " + body + " ENGINE=InnoDB",
		"DROP PRIMARY KEY, ADD PRIMARY KEY (`cdc_source`, `id`, `doc`)",
		"PARTITION BY RANGE COLUMNS(`cdc_source`) (PARTITION `s2` VALUES LESS THAN (3) COMMENT='table \"sales_s2\", srv \"repman_spider_1\"', PARTITION `s7` VALUES LESS THAN (8) COMMENT='table \"sales_s7\", srv \"repman_spider_1_k1\"')",
		"RENAME TABLE `dwh`.`sales` TO `dwh`.`sales_fold`, `dwh`.`sales_fnew` TO `dwh`.`sales`",
		"DROP TABLE `dwh`.`sales_fold`",
	} {
		if !strings.Contains(all, want) {
			t.Fatalf("missing %q in\n%s", want, all)
		}
	}
	if strings.Contains(all, " LIKE ") || strings.Contains(all, "REMOVE PARTITIONING") {
		t.Fatal("made LIKE a table (a Spider table's partitioning changed copies its rows):", all)
	}
	// no front yet: renamed in
	stmts, _ = SharedFrontStatements("dwh", "sales", "sales_fnew", "sales_fold", body, []string{"cdc_source", "id"}, "", sl[1:], false)
	if all := strings.Join(stmts, "\n"); !strings.HasSuffix(all, "RENAME TABLE `dwh`.`sales_fnew` TO `dwh`.`sales`") || !strings.Contains(all, "ADD PRIMARY KEY (`cdc_source`, `id`)") {
		t.Fatal(all)
	}
	for _, bad := range [][]FrontSlice{nil, {{Slice: 2, Table: "a", Server: "s"}, {Slice: 2, Table: "b", Server: "s"}}, {{Slice: 0, Table: "a", Server: "s"}}, {{Slice: 1, Table: "a'b", Server: "s"}}} {
		if _, err := SharedFrontStatements("dwh", "sales", "n", "o", body, nil, "", bad, true); err == nil {
			t.Fatalf("%+v accepted", bad)
		}
	}
	// the definition MariaDB gives back: the same slices, in order
	ddl := "CREATE TABLE `sales` (\n  `cdc_source` bigint(20) NOT NULL,\n  `id` bigint(20) NOT NULL,\n  PRIMARY KEY (`cdc_source`,`id`)\n) ENGINE=SPIDER DEFAULT CHARSET=utf8mb4 COMMENT='wrapper \"mysql\", srv \"repman_spider_1\"'\n PARTITION BY RANGE  COLUMNS(`cdc_source`)\n(PARTITION `s2` VALUES LESS THAN (3) COMMENT = 'table \"sales_s2\", srv \"repman_spider_1\"' ENGINE = SPIDER,\n PARTITION `s7` VALUES LESS THAN (8) COMMENT = 'table \"sales_s7\", srv \"repman_spider_1_k1\"' ENGINE = SPIDER)"
	got := SharedFrontSlices(parseSpiderDefinition(ddl))
	want := []FrontSlice{{Slice: 2, Table: "sales_s2", Server: "repman_spider_1"}, {Slice: 7, Table: "sales_s7", Server: "repman_spider_1_k1"}}
	if !EqualFrontSlices(got, want) {
		t.Fatalf("%+v", got)
	}
	if pk := PrimaryKeyOfDefinition(ddl); !slices.Equal(pk, []string{"cdc_source", "id"}) {
		t.Fatal(pk)
	}
	if pk := PrimaryKeyOfDefinition("CREATE TABLE t (\n  a int,\n  PRIMARY KEY (`a`,`b`(10))\n)"); !slices.Equal(pk, []string{"a", "b"}) {
		t.Fatal(pk)
	}
	if n, err := SliceTableName("sales", 65535); err != nil || n != "sales_s65535" {
		t.Fatal(n, err)
	}
	if _, err := SliceTableName(strings.Repeat("x", 60), 12345); err == nil {
		t.Fatal("a name over 64 characters")
	}
	if SpiderLinkKeyName("dwh", 0) != SpiderLinkName("dwh") || SpiderLinkKeyName("dwh", 2) != SpiderLinkName("dwh")+"_k2" {
		t.Fatal("key names")
	}
	if n := SharedFrontLockName("dwh", "sales"); n != "cdc_front:dwh.sales" || len(SharedFrontLockName(strings.Repeat("s", 64), "t")) > 64 {
		t.Fatal(n)
	}
}

// An S3 slice read by partition (never Spider over Spider): the front partitioned RANGE
// COLUMNS(cdc_source, <period column>), the S3 slice's partitions each reading the S3 table its own
// front reads, a catch-all above a bounded last partition reading its empty table, a row slice
// whole (slice, MAXVALUE); the connection keys by position; the definition read back the same.
func TestSharedFrontS3Slices(t *testing.T) {
	sl := []FrontSlice{
		{Slice: 2, Table: "sales_s2"},
		{Slice: 1, Parts: []FrontSlicePart{{Name: "p20261201", LessThan: "'2026-12-02'", Table: "sales_s1_p20261201"}, {Name: "p20261202", LessThan: "'2026-12-03'", Table: "sales_s1_p20261202_g"}}, Empty: "sales_s1_empty"},
	}
	if n := FrontPartitionCount(sl); n != 4 {
		t.Fatal(n)
	}
	AssignFrontServers("dwh", sl, 3)
	body := "(\n  `cdc_source` smallint(5) unsigned NOT NULL,\n  `id` bigint(20) NOT NULL,\n  `d` date NOT NULL,\n  PRIMARY KEY (`id`,`d`)\n)"
	stmts, err := SharedFrontStatements("dwh", "sales", "sales_fnew", "sales_fold", body, []string{"id", "d"}, "d", sl, true)
	if err != nil {
		t.Fatal(err)
	}
	k := func(n int) string { return SpiderLinkKeyName("dwh", n) }
	want := "PARTITION BY RANGE COLUMNS(`cdc_source`, `d`) (" +
		"PARTITION `s1_p20261201` VALUES LESS THAN (1,'2026-12-02') COMMENT='table \"sales_s1_p20261201\", srv \"" + k(0) + "\"', " +
		"PARTITION `s1_p20261202` VALUES LESS THAN (1,'2026-12-03') COMMENT='table \"sales_s1_p20261202_g\", srv \"" + k(1) + "\"', " +
		"PARTITION `s1_cdcmax` VALUES LESS THAN (1,MAXVALUE) COMMENT='table \"sales_s1_empty\", srv \"" + k(2) + "\"', " +
		"PARTITION `s2` VALUES LESS THAN (2,MAXVALUE) COMMENT='table \"sales_s2\", srv \"" + k(0) + "\"')"
	if all := strings.Join(stmts, "\n"); !strings.Contains(all, want) {
		t.Fatalf("missing %s in\n%s", want, all)
	}
	// the definition MariaDB gives back (RANGE  COLUMNS, ' = ' in the comments)
	ddl := "CREATE TABLE `sales` (\n  `cdc_source` smallint(5) unsigned NOT NULL,\n  `id` bigint(20) NOT NULL,\n  `d` date NOT NULL,\n  PRIMARY KEY (`cdc_source`,`id`,`d`)\n) ENGINE=SPIDER DEFAULT CHARSET=utf8mb4 COMMENT='wrapper \"mysql\", srv \"" + k(0) + "\"'\n PARTITION BY RANGE  COLUMNS(`cdc_source`,`d`)\n" +
		"(PARTITION `s1_p20261201` VALUES LESS THAN (1,'2026-12-02') COMMENT = 'table \"sales_s1_p20261201\", srv \"" + k(0) + "\"' ENGINE = SPIDER,\n" +
		" PARTITION `s1_p20261202` VALUES LESS THAN (1,'2026-12-03') COMMENT = 'table \"sales_s1_p20261202_g\", srv \"" + k(1) + "\"' ENGINE = SPIDER,\n" +
		" PARTITION `s1_cdcmax` VALUES LESS THAN (1,MAXVALUE) COMMENT = 'table \"sales_s1_empty\", srv \"" + k(2) + "\"' ENGINE = SPIDER,\n" +
		" PARTITION `s2` VALUES LESS THAN (2,MAXVALUE) COMMENT = 'table \"sales_s2\", srv \"" + k(0) + "\"' ENGINE = SPIDER)"
	got := SharedFrontSlices(parseSpiderDefinition(ddl))
	if !EqualFrontSlices(got, sl) {
		t.Fatalf("read back %+v\nwant %+v", got, sl)
	}
	if b, err := TableBodyOfDefinition(ddl); err != nil || !strings.HasPrefix(b, "(\n  `cdc_source`") || !strings.HasSuffix(b, "`d`)\n)") {
		t.Fatalf("%q %v", b, err)
	}
	// a bounded last partition without an empty table, a bad bound: refused
	bad := []FrontSlice{{Slice: 1, Parts: []FrontSlicePart{{Name: "p1", LessThan: "'2026-12-02'", Table: "t1", Server: "s"}}}}
	if _, err := SharedFrontStatements("dwh", "sales", "n", "o", body, nil, "d", bad, true); err == nil {
		t.Fatal("no catch-all accepted")
	}
	bad[0].Parts[0].LessThan = "1) OR (1"
	bad[0].Empty, bad[0].EmptyServer = "e", "s"
	if _, err := SharedFrontStatements("dwh", "sales", "n", "o", body, nil, "d", bad, true); err == nil {
		t.Fatal("a bad bound accepted")
	}
}

// A PostgreSQL target's shared front: a view UNION ALL of the slices' tables, dropped and made
// again in one transaction, its comment naming the tables it reads.
func TestSharedFrontViewPostgres(t *testing.T) {
	stmts, err := SharedFrontViewStatementsPostgres("dwh", "sales", []string{"sales_s1", "sales_s2"})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		`DROP VIEW IF EXISTS "dwh"."sales"`,
		`CREATE VIEW "dwh"."sales" AS SELECT * FROM "dwh"."sales_s1" UNION ALL SELECT * FROM "dwh"."sales_s2"`,
		`COMMENT ON VIEW "dwh"."sales" IS 'cdc shared front: sales_s1,sales_s2'`,
	}
	if !slices.Equal(stmts, want) {
		t.Fatalf("%q", stmts)
	}
	if _, err := SharedFrontViewStatementsPostgres("dwh", "sales", []string{"a'b"}); err == nil {
		t.Fatal("a bad name accepted")
	}
}
