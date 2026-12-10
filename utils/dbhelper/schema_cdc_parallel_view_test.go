// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package dbhelper

import (
	"strings"
	"testing"
)

// A view's definition parsed: group items (a column or expr AS alias), mergeable measures; what
// cannot be merged from partitions, or is named twice, refused.
func TestParseParallelView(t *testing.T) {
	v, err := ParseParallelView("by_wd", []string{"w_id", "DATE(entry_d) AS dy"}, []string{"COUNT(*) AS cnt", "SUM(amount) AS amt", "AVG(quantity) AS q", "MAX(entry_d) AS last"}, "w_id < 10")
	if err != nil {
		t.Fatal(err)
	}
	if len(v.Group) != 2 || v.Group[1].Expr != "DATE(entry_d)" || v.Group[1].Alias != "dy" || v.Measures[2].Func != "AVG" {
		t.Fatalf("%+v", v)
	}
	for _, bad := range []struct{ g, m []string }{
		{nil, nil},
		{nil, []string{"COUNT(DISTINCT c_id) AS n"}},
		{nil, []string{"GROUP_CONCAT(x) AS n"}},
		{nil, []string{"SUM(*) AS n"}},
		{[]string{"a", "b AS a"}, []string{"COUNT(*) AS n"}},
		{[]string{"a; DROP TABLE t AS x"}, []string{"COUNT(*) AS n"}},
		{[]string{"(a AS x"}, []string{"COUNT(*) AS n"}},
		{nil, []string{"COUNT(*) AS part"}},
	} {
		if _, err := ParseParallelView("v", bad.g, bad.m, ""); err == nil {
			t.Fatalf("%v %v accepted", bad.g, bad.m)
		}
	}
	if _, err := ParseParallelView("1v", nil, []string{"COUNT(*) AS n"}, ""); err == nil {
		t.Fatal("a name starting with a digit accepted")
	}
}

// One job per partition (PARTITION (p), or a table of its own), each through key n mod keys; the
// function's temporary table keyed (part, rn), the merge re-aggregating the partials (a count cast
// back, an AVG as SUM/SUM), the view over a LIMIT 1 derived table, the procedure for large results.
func TestParallelViewStatements(t *testing.T) {
	v, err := ParseParallelView("by_wd", []string{"w_id", "DATE(entry_d) AS dy"}, []string{"COUNT(*) AS cnt", "SUM(amount) AS amt", "AVG(quantity) AS q"}, "")
	if err != nil {
		t.Fatal(err)
	}
	jobs, err := v.ViewJobs("dwh", []ViewSource{{Table: "sales", Partition: "p1"}, {Table: "sales", Partition: "p2"}, {Table: "sales_p3_g"}}, []string{"k0", "k1"})
	if err != nil {
		t.Fatal(err)
	}
	if jobs[0].Query != "SELECT 0 AS part, ROW_NUMBER() OVER () AS rn, w_id AS g0, DATE(entry_d) AS g1, COUNT(*) AS m0, SUM(amount) AS m1, SUM(quantity) AS m2s, COUNT(quantity) AS m2c FROM `dwh`.`sales` PARTITION (`p1`) GROUP BY w_id, DATE(entry_d)" {
		t.Fatal(jobs[0].Query)
	}
	if jobs[1].Server != "k1" || jobs[2].Server != "k0" || !strings.Contains(jobs[2].Query, "FROM `dwh`.`sales_p3_g` GROUP BY") {
		t.Fatalf("%+v", jobs)
	}
	partial := []ViewColumn{{"0", "int(1)"}, {"r", "bigint(21) unsigned"}, {"w_id", "int(11)"}, {"d", "date"}, {"c", "bigint(21)"}, {"s", "decimal(34,2)"}, {"qs", "decimal(32,0)"}, {"qc", "bigint(21)"}}
	final := []ViewColumn{{"w_id", "int(11)"}, {"dy", "date"}, {"cnt", "bigint(21)"}, {"amt", "decimal(56,2)"}, {"q", "decimal(36,4)"}}
	stmts, err := ParallelViewObjects("dwh", "replication_manager_schema", v, partial, final)
	if err != nil {
		t.Fatal(err)
	}
	all := strings.Join(stmts, "\n")
	for _, want := range []string{
		"CREATE TEMPORARY TABLE cdc_view_by_wd (part INT NOT NULL, rn BIGINT NOT NULL, g0 int(11) NULL, g1 date NULL, m0 bigint(21) NULL, m1 decimal(34,2) NULL, m2s decimal(32,0) NULL, m2c bigint(21) NULL, PRIMARY KEY (part, rn)) ENGINE=InnoDB",
		"spider_bg_direct_sql(query, 'cdc_view_by_wd', CONCAT('srv \"', server, '\"'))",
		"WHERE view_schema = 'dwh' AND view_name = 'by_wd'",
		"SELECT g0 AS `w_id`, g1 AS `dy`, CAST(SUM(m0) AS SIGNED) AS `cnt`, SUM(m1) AS `amt`, SUM(m2s) / SUM(m2c) AS `q` FROM cdc_view_by_wd GROUP BY g0, g1",
		"JSON_ARRAYAGG(JSON_OBJECT('w_id', `w_id`, 'dy', `dy`, 'cnt', `cnt`, 'amt', `amt`, 'q', `q`))",
		"FROM (SELECT `dwh`.`f_by_wd`() AS js LIMIT 1) d, JSON_TABLE(d.js, '$[*]' COLUMNS (`w_id` int(11) PATH '$.w_id', `dy` date PATH '$.dy', `cnt` bigint(21) PATH '$.cnt', `amt` decimal(56,2) PATH '$.amt', `q` decimal(36,4) PATH '$.q')) jt",
		"CREATE PROCEDURE `dwh`.`p_by_wd`() READS SQL DATA COMMENT '" + v.Checksum() + "'",
	} {
		if !strings.Contains(all, want) {
			t.Fatalf("missing %s in\n%s", want, all)
		}
	}
	if m := createColumnLine.FindStringSubmatch("  `amt` decimal(56,2) DEFAULT NULL,"); m == nil || m[2] != "decimal(56,2)" {
		t.Fatalf("%q", m)
	}
	if m := createColumnLine.FindStringSubmatch("  `n` varchar(24) CHARACTER SET utf8mb4 COLLATE utf8mb4_uca1400_ai_ci DEFAULT NULL,"); m == nil || m[2] != "varchar(24) CHARACTER SET utf8mb4 COLLATE utf8mb4_uca1400_ai_ci" {
		t.Fatalf("%q", m)
	}
}
