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
	stmts, err := SharedFrontStatements("dwh", "sales", "sales_fnew", "sales_fold", "sales_s2", true, []string{"id", "doc"}, sl, true)
	if err != nil {
		t.Fatal(err)
	}
	all := strings.Join(stmts, "\n")
	for _, want := range []string{
		"CREATE TABLE `dwh`.`sales_fnew` LIKE `dwh`.`sales_s2`",
		"ALTER TABLE `dwh`.`sales_fnew` REMOVE PARTITIONING",
		"DROP PRIMARY KEY, ADD PRIMARY KEY (`cdc_source`, `id`, `doc`)",
		"PARTITION BY RANGE COLUMNS(`cdc_source`) (PARTITION `s2` VALUES LESS THAN (3) COMMENT='table \"sales_s2\", srv \"repman_spider_1\"', PARTITION `s7` VALUES LESS THAN (8) COMMENT='table \"sales_s7\", srv \"repman_spider_1_k1\"')",
		"RENAME TABLE `dwh`.`sales` TO `dwh`.`sales_fold`, `dwh`.`sales_fnew` TO `dwh`.`sales`",
		"DROP TABLE `dwh`.`sales_fold`",
	} {
		if !strings.Contains(all, want) {
			t.Fatalf("missing %q in\n%s", want, all)
		}
	}
	// no front yet, a slice table not partitioned: renamed in, no REMOVE PARTITIONING
	stmts, _ = SharedFrontStatements("dwh", "sales", "sales_fnew", "sales_fold", "sales_s2", false, []string{"cdc_source", "id"}, sl[1:], false)
	if all := strings.Join(stmts, "\n"); strings.Contains(all, "REMOVE PARTITIONING") || !strings.HasSuffix(all, "RENAME TABLE `dwh`.`sales_fnew` TO `dwh`.`sales`") || !strings.Contains(all, "ADD PRIMARY KEY (`cdc_source`, `id`)") {
		t.Fatal(all)
	}
	for _, bad := range [][]FrontSlice{nil, {{Slice: 2, Table: "a", Server: "s"}, {Slice: 2, Table: "b", Server: "s"}}, {{Slice: 0, Table: "a", Server: "s"}}, {{Slice: 1, Table: "a'b", Server: "s"}}} {
		if _, err := SharedFrontStatements("dwh", "sales", "n", "o", "l", false, nil, bad, true); err == nil {
			t.Fatalf("%+v accepted", bad)
		}
	}
	// the definition MariaDB gives back: the same slices, in order
	ddl := "CREATE TABLE `sales` (\n  `cdc_source` bigint(20) NOT NULL,\n  `id` bigint(20) NOT NULL,\n  PRIMARY KEY (`cdc_source`,`id`)\n) ENGINE=SPIDER DEFAULT CHARSET=utf8mb4 COMMENT='wrapper \"mysql\", srv \"repman_spider_1\"'\n PARTITION BY RANGE  COLUMNS(`cdc_source`)\n(PARTITION `s2` VALUES LESS THAN (3) COMMENT = 'table \"sales_s2\", srv \"repman_spider_1\"' ENGINE = SPIDER,\n PARTITION `s7` VALUES LESS THAN (8) COMMENT = 'table \"sales_s7\", srv \"repman_spider_1_k1\"' ENGINE = SPIDER)"
	got := SharedFrontSlices(parseSpiderDefinition(ddl))
	want := []FrontSlice{{Slice: 2, Table: "sales_s2", Server: "repman_spider_1"}, {Slice: 7, Table: "sales_s7", Server: "repman_spider_1_k1"}}
	if !slices.Equal(got, want) {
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
