// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package dbhelper

import (
	"strings"
	"testing"
)

// A partition's table: <table>_<partition>, refused past 64 characters.
func TestPartitionTableName(t *testing.T) {
	n, err := PartitionTableName("sales_s3_b4", "p00000000000050")
	if err != nil || n != "sales_s3_b4_p00000000000050" {
		t.Fatalf("%q %v", n, err)
	}
	if _, err := PartitionTableName(strings.Repeat("x", 60), "p0000"); err == nil {
		t.Fatal("a name past 64 characters must be refused")
	}
	if _, err := PartitionTableName("t", "p`0"); err == nil {
		t.Fatal("an invalid partition must be refused")
	}
}

// An empty partition table is made under the work name, its order column dropped, moved to S3,
// then renamed: no table of the partition's name exists half made.
func TestPartitionTableStatements(t *testing.T) {
	q, err := PartitionTableStatements("dwh", "s_p0", "s_w_p0", "rm", "cdc_s_replace", "S3", []string{SeqColumn})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"DROP TABLE IF EXISTS `dwh`.`s_w_p0`",
		"CREATE TABLE `dwh`.`s_w_p0` LIKE `rm`.`cdc_s_replace`",
		"ALTER TABLE `dwh`.`s_w_p0` REMOVE PARTITIONING",
		"ALTER TABLE `dwh`.`s_w_p0` DROP COLUMN `_cdc_seq`",
		"ALTER TABLE `dwh`.`s_w_p0` ENGINE=S3 COMPRESSION_ALGORITHM=zlib",
		"RENAME TABLE `dwh`.`s_w_p0` TO `dwh`.`s_p0`",
	}
	if strings.Join(q, "\n") != strings.Join(want, "\n") {
		t.Fatalf("%s", strings.Join(q, "\n"))
	}
}

// The front: a Spider table of the delta's RANGE layout, each partition reading its table, a new
// one (no comment) the empty table; swapped in by RENAME, the previous front dropped.
func TestSpiderFrontStatements(t *testing.T) {
	l := RangeLayout{Method: "RANGE COLUMNS", Expression: "`ol_w_id`", Parts: []RangePartition{{Name: "p0", LessThan: "25"}, {Name: "p25", LessThan: "50"}}}
	q, err := SpiderFrontStatements("dwh", "s", "s_fnew", "s_fold", "rm", "cdc_s_replace", "repman_spider_1", l, []string{SeqColumn}, true)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"DROP TABLE IF EXISTS `dwh`.`s_fnew`",
		"DROP TABLE IF EXISTS `dwh`.`s_fold`",
		"CREATE TABLE `dwh`.`s_fnew` LIKE `rm`.`cdc_s_replace`",
		"ALTER TABLE `dwh`.`s_fnew` DROP COLUMN `_cdc_seq`",
		"ALTER TABLE `dwh`.`s_fnew` ENGINE=SPIDER COMMENT='wrapper \"mysql\", srv \"repman_spider_1\", table \"s_empty\"' PARTITION BY RANGE COLUMNS (`ol_w_id`) (PARTITION `p0` VALUES LESS THAN (25) COMMENT='table \"s_p0\"', PARTITION `p25` VALUES LESS THAN (50) COMMENT='table \"s_p25\"')",
		"RENAME TABLE `dwh`.`s` TO `dwh`.`s_fold`, `dwh`.`s_fnew` TO `dwh`.`s`",
		"DROP TABLE `dwh`.`s_fold`",
	}
	if strings.Join(q, "\n") != strings.Join(want, "\n") {
		t.Fatalf("%s", strings.Join(q, "\n"))
	}
	// no front yet: renamed into place, nothing dropped
	q, err = SpiderFrontStatements("dwh", "s", "s_fnew", "s_fold", "rm", "cdc_s_replace", "repman_spider_1", l, nil, false)
	if err != nil || q[len(q)-1] != "RENAME TABLE `dwh`.`s_fnew` TO `dwh`.`s`" {
		t.Fatal(q, err)
	}
	// a timestamp period and MAXVALUE are taken
	l = RangeLayout{Method: "RANGE", Expression: "unix_timestamp(`ts`)", Parts: []RangePartition{{Name: "p20261201", LessThan: "1764547200"}, {Name: "pmax", LessThan: "MAXVALUE"}}}
	if _, err := SpiderFrontStatements("dwh", "s", "s_fnew", "s_fold", "rm", "r", "srv", l, nil, false); err != nil {
		t.Fatal(err)
	}
	// another partitioning, an expression or a bound the CDC does not make: refused
	for _, bad := range []RangeLayout{
		{Method: "HASH", Expression: "`id`", Parts: []RangePartition{{Name: "p0", LessThan: "1"}}},
		{Method: "RANGE", Expression: "`id` + 1", Parts: []RangePartition{{Name: "p0", LessThan: "1"}}},
		{Method: "RANGE COLUMNS", Expression: "`id`", Parts: []RangePartition{{Name: "p0", LessThan: "1); DROP TABLE x; --"}}},
		{Method: "RANGE COLUMNS", Expression: "`id`"},
	} {
		if _, err := SpiderFrontStatements("dwh", "s", "s_fnew", "s_fold", "rm", "r", "srv", bad, nil, true); err == nil {
			t.Fatalf("%+v must be refused", bad)
		}
	}
}

// The link's statements: the password in the statements run, never in the ones returned (F10).
func TestSpiderLinkStatementsRedacted(t *testing.T) {
	run, shown := spiderLinkStatements("dwh", "/run/mysqld/mysqld.sock", "s3cr3tvalue")
	n := spiderLinkName("dwh")
	if !strings.HasPrefix(n, "repman_spider_") || n != SpiderLinkName("dwh") || n == spiderLinkName("dwh2") {
		t.Fatalf("link name %q", n)
	}
	all := strings.Join(run, "\n")
	if strings.Count(all, "s3cr3tvalue") != 2 {
		t.Fatalf("the password must be in the user and the server: %s", all)
	}
	if !strings.Contains(all, "GRANT SELECT ON `dwh`.* TO '"+n+"'@'localhost'") || !strings.Contains(all, "SOCKET '/run/mysqld/mysqld.sock'") || !strings.Contains(all, "DATABASE 'dwh'") {
		t.Fatalf("%s", all)
	}
	if s := strings.Join(shown, "\n"); strings.Contains(s, "s3cr3tvalue") || !strings.Contains(s, "<redacted>") {
		t.Fatalf("not redacted: %s", s)
	}
}
