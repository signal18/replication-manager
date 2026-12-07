// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package dbhelper

import (
	"strings"
	"testing"
)

func TestRangePartitionClause(t *testing.T) {
	parts := []RangePartition{{Name: "p20261101", LessThan: "2026-12-01"}, {Name: "p20261201", LessThan: "2027-01-01"}}
	got, err := RangePartitionClause("ts", false, parts)
	if err != nil || got != "PARTITION BY RANGE COLUMNS(`ts`) (PARTITION `p20261101` VALUES LESS THAN ('2026-12-01'), PARTITION `p20261201` VALUES LESS THAN ('2027-01-01'))" {
		t.Fatal(got, err)
	}
	got, err = RangePartitionClause("ts", true, parts[:1])
	if err != nil || got != "PARTITION BY RANGE (UNIX_TIMESTAMP(`ts`)) (PARTITION `p20261101` VALUES LESS THAN (UNIX_TIMESTAMP('2026-12-01')))" {
		t.Fatal(got, err)
	}
	if got, err := RangePartitionClause("id", false, []RangePartition{{Name: "p00000010000000", LessThan: "20000000"}}); err != nil || got != "PARTITION BY RANGE COLUMNS(`id`) (PARTITION `p00000010000000` VALUES LESS THAN (20000000))" {
		t.Fatal(got, err)
	}
	for _, bad := range []RangePartition{{Name: "p1`", LessThan: "2026-12-01"}, {Name: "p1", LessThan: "2026-12-01') OR (1"}} {
		if _, err := RangePartitionClause("ts", false, []RangePartition{bad}); err == nil {
			t.Fatalf("%+v must be refused", bad)
		}
	}
}

func TestCreateTableFromColumnsCharsetAndIndexes(t *testing.T) {
	q, err := CreateTableFromColumnsIndexedSQL("logs_p", "access", []ColumnDef{{Name: "id", Type: "bigint(20) unsigned"}, {Name: "ts", Type: "datetime"}, {Name: "msg", Type: "varchar(200)", Charset: "latin1", Collation: "latin1_swedish_ci", Nullable: true}},
		[]string{"id", "ts"}, [][]string{{"id"}, {"msg"}})
	if err != nil || !strings.Contains(q, "`msg` varchar(200) CHARACTER SET latin1 COLLATE latin1_swedish_ci NULL") || !strings.Contains(q, "PRIMARY KEY (`id`, `ts`), INDEX `k1` (`msg`))") || strings.Contains(q, "k0") {
		t.Fatal(q, err)
	}
	if _, err := CreateTableFromColumnsIndexedSQL("a", "b", []ColumnDef{{Name: "x", Type: "int", Charset: "utf8; DROP"}}, []string{"x"}, nil); err == nil {
		t.Fatal("an invalid charset must be refused")
	}
}

// The row key: PRIMARY, else the first unique key by name whose columns are all NOT NULL and
// whole; none otherwise.
func TestPickRowKey(t *testing.T) {
	for _, c := range []struct {
		keys []RowKeyCandidate
		want string
	}{
		{[]RowKeyCandidate{{Name: "a_uk", Cols: []string{"x"}, Usable: true}, {Name: "PRIMARY", Cols: []string{"id"}}}, "PRIMARY:id"},
		{[]RowKeyCandidate{{Name: "z_uk", Cols: []string{"z"}, Usable: true}, {Name: "b_uk", Cols: []string{"b1", "b2"}, Usable: true}, {Name: "a_uk", Cols: []string{"a"}, Usable: false}}, "b_uk:b1,b2"},
		{[]RowKeyCandidate{{Name: "a_uk", Cols: []string{"a"}, Usable: false}}, ":"},
		{nil, ":"},
	} {
		cols, name := PickRowKey(c.keys)
		if got := name + ":" + strings.Join(cols, ","); got != c.want {
			t.Fatalf("%+v: %s, want %s", c.keys, got, c.want)
		}
	}
}

// The rebuild of one partition from its delta into a new table (its next generation): copy from
// the partition's current table, delta applied, converted under its own name; after the caller's
// repoint the current table dropped, the delta emptied last. Never a RENAME, never an EXCHANGE.
func TestRebuildPartitionStatements(t *testing.T) {
	build, after, err := RebuildPartitionStatements("a", "ev_p20261101", "ev_p20261101_g", "p20261101", "c", "ev_replace", "ev_delete", "S3", []string{"id", "ts"})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"DROP TABLE IF EXISTS `a`.`ev_p20261101_g`",
		"CREATE TABLE `a`.`ev_p20261101_g` LIKE `c`.`ev_replace`",
		"ALTER TABLE `a`.`ev_p20261101_g` REMOVE PARTITIONING",
		"INSERT INTO `a`.`ev_p20261101_g` SELECT * FROM `a`.`ev_p20261101`",
		"REPLACE INTO `a`.`ev_p20261101_g` SELECT * FROM `c`.`ev_replace` PARTITION (`p20261101`)",
		"DELETE w FROM `a`.`ev_p20261101_g` AS w JOIN `c`.`ev_delete` PARTITION (`p20261101`) AS k USING (`id`, `ts`)",
		"ALTER TABLE `a`.`ev_p20261101_g` ENGINE=S3 COMPRESSION_ALGORITHM=zlib",
		"--",
		"DROP TABLE IF EXISTS `a`.`ev_p20261101`",
		"ALTER TABLE `c`.`ev_replace` TRUNCATE PARTITION `p20261101`",
		"ALTER TABLE `c`.`ev_delete` TRUNCATE PARTITION `p20261101`",
	}
	q := append(append(append([]string{}, build...), "--"), after...)
	if strings.Join(q, "\n") != strings.Join(want, "\n") {
		t.Fatalf("%s", strings.Join(q, "\n"))
	}
	for _, s := range q {
		if strings.Contains(s, "EXCHANGE") || strings.Contains(s, "RENAME") {
			t.Fatalf("no EXCHANGE PARTITION nor RENAME: %s", s)
		}
	}
	if _, _, err := RebuildPartitionStatements("a", "ev_p1", "ev_p1_g", "p1`", "c", "r", "d", "S3", []string{"id"}); err == nil {
		t.Fatal("an invalid partition must be refused")
	}
	if _, _, err := RebuildPartitionStatements("a", "ev_p1", "ev_p1", "p1", "c", "r", "d", "S3", []string{"id"}); err == nil {
		t.Fatal("a rebuild into the table it reads must be refused")
	}
}

// The index mode's rebuild: the new table's rows ordered (the partition's at 0, the rows to put at
// theirs), each source's entries in (from, upTo] delete the older rows they reach, the order
// column dropped before the pack; after the repoint, the applied order set before the delta is
// emptied.
func TestRebuildIndexPartitionStatements(t *testing.T) {
	build, after, err := RebuildIndexPartitionStatements("a", "ol_p20261101", "ol_p20261101_g", "p20261101", "c", "ol_replace", "ol_delete", "ol_applied", "S3",
		[]SourceKey{{Table: "tpcc.item", Columns: []string{"i_id"}}, {Table: "tpcc.order_line", Columns: []string{"ol_o_id", "ol_number"}}}, 4, 9, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Join(build, "\n") + "\n--\n" + strings.Join(after, "\n")
	for _, want := range []string{
		"INSERT INTO `a`.`ol_p20261101_g` SELECT t.*, 0 FROM `a`.`ol_p20261101` AS t",
		"REPLACE INTO `a`.`ol_p20261101_g` SELECT * FROM `c`.`ol_replace` PARTITION (`p20261101`)",
		"DELETE w FROM `a`.`ol_p20261101_g` AS w JOIN `c`.`ol_delete` AS k ON k.`_cdc_src` = 'tpcc.item' AND w.`i_id` = k.`i_id` AND w.`_cdc_seq` < k.`_cdc_seq` WHERE k.`_cdc_seq` > 4 AND k.`_cdc_seq` <= 9",
		"ON k.`_cdc_src` = 'tpcc.order_line' AND w.`ol_o_id` = k.`ol_o_id` AND w.`ol_number` = k.`ol_number` AND",
		"ALTER TABLE `a`.`ol_p20261101_g` DROP COLUMN `_cdc_seq`\nALTER TABLE `a`.`ol_p20261101_g` ENGINE=S3 COMPRESSION_ALGORITHM=zlib\n--\nDROP TABLE IF EXISTS `a`.`ol_p20261101`\nINSERT INTO `c`.`ol_applied` (`partition`, `seq`) VALUES ('p20261101', 9) ON DUPLICATE KEY UPDATE `seq` = VALUES(`seq`)\nALTER TABLE `c`.`ol_replace` TRUNCATE PARTITION `p20261101`",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q in\n%s", want, got)
		}
	}
	if strings.Contains(got, "RENAME") {
		t.Fatal("never a RENAME:\n" + got)
	}
	if _, _, err := RebuildIndexPartitionStatements("a", "ol_p1", "ol_p1_g", "p1", "c", "r", "d", "x", "S3", []SourceKey{{Table: "tpcc.item'; DROP", Columns: []string{"i_id"}}}, 0, 1, false, nil); err == nil {
		t.Fatal("an invalid source table must be refused")
	}
}

// A fresh partition (a version's first pack): next made empty in the pack engine, then one INSERT of
// the rows to put, the destination's columns only; no REPLACE, no copy of the empty table, no
// delete pass, no conversion of a filled table.
func TestRebuildIndexPartitionStatementsFresh(t *testing.T) {
	build, after, err := RebuildIndexPartitionStatements("a", "ol_p1", "ol_p1_g", "p1", "c", "ol_replace", "ol_delete", "ol_applied", EngineAriaPacked,
		[]SourceKey{{Table: "tpcc.item", Columns: []string{"i_id"}}}, 4, 9, true, []string{"ol_w_id", "i_id"})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"DROP TABLE IF EXISTS `a`.`ol_p1_g`",
		"CREATE TABLE `a`.`ol_p1_g` LIKE `c`.`ol_replace`",
		"ALTER TABLE `a`.`ol_p1_g` REMOVE PARTITIONING",
		"ALTER TABLE `a`.`ol_p1_g` DROP COLUMN `_cdc_seq`",
		"ALTER TABLE `a`.`ol_p1_g` ENGINE=Aria TRANSACTIONAL=0 PAGE_CHECKSUM=0 ROW_FORMAT=PAGE",
		"INSERT INTO `a`.`ol_p1_g` (`ol_w_id`, `i_id`) SELECT `ol_w_id`, `i_id` FROM `c`.`ol_replace` PARTITION (`p1`)",
	}
	if strings.Join(build, "\n") != strings.Join(want, "\n") {
		t.Fatalf("build:\n%s\nwant:\n%s", strings.Join(build, "\n"), strings.Join(want, "\n"))
	}
	if len(after) != 3 || !strings.HasPrefix(after[0], "DROP TABLE IF EXISTS `a`.`ol_p1`") {
		t.Fatalf("after: %v", after)
	}
	if _, _, err := RebuildIndexPartitionStatements("a", "ol_p1", "ol_p1_g", "p1", "c", "r", "d", "x", EngineAriaPacked, nil, 0, 1, true, nil); err == nil {
		t.Fatal("a fresh rebuild without the columns must be refused")
	}
}

// The live view: the destination's rows not replaced nor deleted by the delta, then the rows to
// put; in index mode, an entry hides the rows it reaches that are older (a destination row: older
// than the entry when the entry is newer than its partition's applied order).
func TestLiveViewSQL(t *testing.T) {
	v := LiveView{Schema: "a", Table: "ev", View: "ev_live", DeltaSchema: "c", Replace: "ev_replace", Delete: "ev_delete", Columns: []string{"id", "ts", "msg"}, Key: []string{"id", "ts"}}
	q, err := v.SQL()
	if err != nil {
		t.Fatal(err)
	}
	want := "CREATE OR REPLACE VIEW `a`.`ev_live` AS SELECT t.* FROM `a`.`ev` AS t WHERE NOT EXISTS (SELECT 1 FROM `c`.`ev_replace` AS r WHERE r.`id` = t.`id` AND r.`ts` = t.`ts`) AND NOT EXISTS (SELECT 1 FROM `c`.`ev_delete` AS k WHERE k.`id` = t.`id` AND k.`ts` = t.`ts`) UNION ALL SELECT r.`id`, r.`ts`, r.`msg` FROM `c`.`ev_replace` AS r"
	if q != want {
		t.Fatalf("table mode:\n%s", q)
	}
	v = LiveView{Schema: "a", Table: "ol", View: "ol_live", DeltaSchema: "c", Replace: "ol_replace", Delete: "ol_delete", Applied: "ol_applied", Columns: []string{"ol_o_id", "i_id", "o_entry_d"}, Key: []string{"ol_o_id", "i_id", "o_entry_d"},
		Sources: []SourceKey{{Table: "tpcc.order_line", Columns: []string{"ol_o_id"}}, {Table: "tpcc.item", Columns: []string{"i_id"}}}, PartitionColumn: "o_entry_d"}
	q, err = v.SQL()
	if err != nil {
		t.Fatal(err)
	}
	for _, part := range []string{
		"NOT EXISTS (SELECT 1 FROM `c`.`ol_delete` AS k WHERE ((k.`_cdc_src` = 'tpcc.order_line' AND k.`ol_o_id` = t.`ol_o_id`) OR (k.`_cdc_src` = 'tpcc.item' AND k.`i_id` = t.`i_id`)) AND k.`_cdc_seq` > IFNULL((SELECT a.`seq` FROM `c`.`ol_applied` AS a WHERE (a.`lo` IS NULL OR t.`o_entry_d` >= a.`lo`) AND t.`o_entry_d` < a.`hi` LIMIT 1), 0))",
		"UNION ALL SELECT r.`ol_o_id`, r.`i_id`, r.`o_entry_d` FROM `c`.`ol_replace` AS r WHERE NOT EXISTS (SELECT 1 FROM `c`.`ol_delete` AS k WHERE ((k.`_cdc_src` = 'tpcc.order_line' AND k.`ol_o_id` = r.`ol_o_id`) OR (k.`_cdc_src` = 'tpcc.item' AND k.`i_id` = r.`i_id`)) AND k.`_cdc_seq` > r.`_cdc_seq`)",
	} {
		if !strings.Contains(q, part) {
			t.Fatalf("index mode: missing\n%s\nin\n%s", part, q)
		}
	}
	v.Sources[0].Table = "x'; DROP"
	if _, err := v.SQL(); err == nil {
		t.Fatal("an invalid source must be refused")
	}
}
