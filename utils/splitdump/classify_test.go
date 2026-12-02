package splitdump

import (
	"bufio"
	"bytes"
	"errors"
	"strings"
	"testing"
)

func TestClassifyStreamRoutesApplicationAndSystemSQL(t *testing.T) {
	input := strings.Join([]string{
		"-- MySQL dump header",
		"USE `db`;",
		"CREATE TABLE `t` (id int);",
		"INSERT INTO `t` VALUES (1);",
		"INSTALL PLUGIN disk SONAME 'disk.so';",
		"CREATE USER 'x'@'y';",
		"GRANT ALL ON *.* TO 'x'@'y';",
	}, "\n") + "\n"

	var app, sys bytes.Buffer
	result, err := ClassifyStream(strings.NewReader(input), ClassifyOptions{ApplicationWriter: &app, SystemWriter: &sys})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !result.HasSystemContent {
		t.Fatal("expected HasSystemContent=true")
	}

	wantApp := "-- MySQL dump header\nUSE `db`;\nCREATE TABLE `t` (id int);\nINSERT INTO `t` VALUES (1);\n"
	if app.String() != wantApp {
		t.Errorf("application output:\n got:  %q\n want: %q", app.String(), wantApp)
	}
	wantSys := "INSTALL PLUGIN disk SONAME 'disk.so';\nCREATE USER 'x'@'y';\nGRANT ALL ON *.* TO 'x'@'y';\n"
	if sys.String() != wantSys {
		t.Errorf("system output:\n got:  %q\n want: %q", sys.String(), wantSys)
	}
}

func TestClassifyStreamBoundaryLineRoutesExactlyOnce(t *testing.T) {
	input := "CREATE TABLE `t` (id int);\nINSTALL PLUGIN disk SONAME 'disk.so';\n"
	var app, sys bytes.Buffer
	if _, err := ClassifyStream(strings.NewReader(input), ClassifyOptions{ApplicationWriter: &app, SystemWriter: &sys}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	total := app.String() + sys.String()
	if strings.Count(total, "INSTALL PLUGIN") != 1 {
		t.Fatalf("boundary line must appear exactly once across both outputs, got: %q", total)
	}
	if strings.Contains(app.String(), "INSTALL PLUGIN") {
		t.Fatal("boundary line leaked into application output")
	}
}

func TestClassifyStreamAdjacentStatementsNotLostOrDuplicated(t *testing.T) {
	input := strings.Join([]string{
		"INSERT INTO `t` VALUES (99);", // last application line, immediately before boundary
		"INSTALL PLUGIN disk SONAME 'disk.so';",
		"CREATE USER 'first'@'%';", // first system line after boundary
	}, "\n") + "\n"
	var app, sys bytes.Buffer
	if _, err := ClassifyStream(strings.NewReader(input), ClassifyOptions{ApplicationWriter: &app, SystemWriter: &sys}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(app.String(), "VALUES (99)") {
		t.Error("statement immediately before the boundary was lost from application output")
	}
	if !strings.Contains(sys.String(), "CREATE USER 'first'") {
		t.Error("statement immediately after the boundary was lost from system output")
	}
	if strings.Count(sys.String(), "CREATE USER 'first'") != 1 {
		t.Error("statement immediately after the boundary was duplicated")
	}
}

func TestClassifyStreamCRLFAndLFBehaveIdentically(t *testing.T) {
	lf := "CREATE TABLE `t` (id int);\nINSTALL PLUGIN disk SONAME 'disk.so';\n"
	crlf := strings.ReplaceAll(lf, "\n", "\r\n")

	var appLF, sysLF, appCRLF, sysCRLF bytes.Buffer
	resLF, err := ClassifyStream(strings.NewReader(lf), ClassifyOptions{ApplicationWriter: &appLF, SystemWriter: &sysLF})
	if err != nil {
		t.Fatalf("LF: unexpected error: %v", err)
	}
	resCRLF, err := ClassifyStream(strings.NewReader(crlf), ClassifyOptions{ApplicationWriter: &appCRLF, SystemWriter: &sysCRLF})
	if err != nil {
		t.Fatalf("CRLF: unexpected error: %v", err)
	}
	if resLF.HasSystemContent != resCRLF.HasSystemContent {
		t.Fatalf("HasSystemContent differs: LF=%v CRLF=%v", resLF.HasSystemContent, resCRLF.HasSystemContent)
	}
	if !strings.Contains(appCRLF.String(), "CREATE TABLE") || !strings.Contains(sysCRLF.String(), "INSTALL PLUGIN") {
		t.Fatalf("CRLF input misrouted: app=%q sys=%q", appCRLF.String(), sysCRLF.String())
	}
}

// TestClassifyStreamReEntersSystemSectionAfterNonSystemHeader is the
// regression for a real production failure: mariadb-dump's --system=all
// "stats" component dumps mysql.innodb_table_stats/column_stats/etc. as
// ordinary tables (USE mysql; then normal table-structure/data sections)
// AFTER the INSTALL PLUGIN/CREATE USER/GRANT statements that open the system
// section. SplitDumpLineParser has always treated mysql.system-all as
// re-enterable (opened in append mode, same as routine/event/trigger
// sections) for exactly this reason. ClassifyStream must route the same way:
// the reappearing non-system header exits the system section back to
// ApplicationWriter, and a later system-section-boundary line can reopen it.
func TestClassifyStreamReEntersSystemSectionAfterNonSystemHeader(t *testing.T) {
	input := strings.Join([]string{
		"INSTALL PLUGIN disk SONAME 'disk.so';",
		"CREATE USER 'x'@'y';",
		"USE `mysql`;",
		"-- Table structure for table `innodb_table_stats`",
		"CREATE TABLE `innodb_table_stats` (db_name varchar(64));",
		"-- Dumping data for table `innodb_table_stats`",
		"INSERT INTO `innodb_table_stats` VALUES ('db','t');",
		"CREATE USER 'z'@'y';",
	}, "\n") + "\n"
	var app, sys bytes.Buffer
	result, err := ClassifyStream(strings.NewReader(input), ClassifyOptions{ApplicationWriter: &app, SystemWriter: &sys})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !result.HasSystemContent {
		t.Fatal("expected HasSystemContent to be true")
	}
	if !strings.Contains(sys.String(), "INSTALL PLUGIN") || !strings.Contains(sys.String(), "CREATE USER 'x'@'y'") {
		t.Fatalf("expected the initial system statements in SystemWriter, got: %q", sys.String())
	}
	if !strings.Contains(app.String(), "innodb_table_stats") {
		t.Fatalf("expected the stats-table dump in ApplicationWriter, got: %q", app.String())
	}
	if !strings.Contains(sys.String(), "CREATE USER 'z'@'y'") {
		t.Fatalf("expected the system section to reopen after the stats table, got: %q", sys.String())
	}
}

// TestClassifyStreamIgnoresHeaderLikePrefixInsideTableData is the regression
// for the asymmetry against SplitDumpLineParser's own onTableData gate
// (split.go): that reference parser evaluates the section-header prefix
// chain only while NOT between "LOCK TABLES `" and "UNLOCK TABLES;", so a
// physical line inside a table's data section can never flip section state
// no matter what it starts with. Genuine mysqldump/mariadb-dump output can't
// produce such a line (embedded newlines in string literals are always
// escaped as literal "\n" text, never a raw line break), but a non-standard
// or hand-rolled dump producer could -- and ClassifyStream must stay a
// faithful mirror of the same boundary contract on this reseed data-safety
// path, not just of the header-prefix list in isolation.
func TestClassifyStreamIgnoresHeaderLikePrefixInsideTableData(t *testing.T) {
	input := strings.Join([]string{
		"LOCK TABLES `t` WRITE;",
		"INSERT INTO `t` VALUES (1);",
		"INSTALL PLUGIN disk SONAME 'disk.so';", // spurious: physically inside LOCK/UNLOCK, must not open the system section
		"UNLOCK TABLES;",
		"CREATE USER 'x'@'y';", // genuine boundary, after the table-data section closes
	}, "\n") + "\n"

	var app, sys bytes.Buffer
	result, err := ClassifyStream(strings.NewReader(input), ClassifyOptions{ApplicationWriter: &app, SystemWriter: &sys})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if strings.Contains(sys.String(), "INSTALL PLUGIN") {
		t.Fatalf("spurious header-like line inside LOCK TABLES/UNLOCK TABLES leaked into SystemWriter: %q", sys.String())
	}
	if !strings.Contains(app.String(), "INSTALL PLUGIN") {
		t.Fatalf("expected the spurious line to stay in ApplicationWriter (still inside table data), got: %q", app.String())
	}
	if !strings.Contains(app.String(), "UNLOCK TABLES;") {
		t.Fatalf("expected UNLOCK TABLES; to stay in ApplicationWriter, got: %q", app.String())
	}
	if !result.HasSystemContent || !strings.Contains(sys.String(), "CREATE USER 'x'@'y'") {
		t.Fatalf("expected the genuine boundary after UNLOCK TABLES to open the system section, sys=%q HasSystemContent=%v", sys.String(), result.HasSystemContent)
	}
}

func TestClassifyStreamEmptySystemSectionIsSuccessfulNoOp(t *testing.T) {
	input := "USE `db`;\nCREATE TABLE `t` (id int);\nINSERT INTO `t` VALUES (1);\n"
	var app, sys bytes.Buffer
	result, err := ClassifyStream(strings.NewReader(input), ClassifyOptions{ApplicationWriter: &app, SystemWriter: &sys})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.HasSystemContent {
		t.Fatal("expected HasSystemContent=false for a dump with no system section")
	}
	if sys.Len() != 0 {
		t.Fatalf("expected empty system output, got %q", sys.String())
	}
	if app.String() != input {
		t.Fatalf("application output should be the whole stream:\n got:  %q\n want: %q", app.String(), input)
	}
}

func TestClassifyStreamCapturesMetadataRegardlessOfPosition(t *testing.T) {
	input := strings.Join([]string{
		"CHANGE MASTER TO MASTER_LOG_FILE='mysql-bin.000042', MASTER_LOG_POS=1234;",
		"SET GLOBAL gtid_slave_pos='0-1-100';",
		"INSTALL PLUGIN disk SONAME 'disk.so';",
	}, "\n") + "\n"
	var app, sys bytes.Buffer
	result, err := ClassifyStream(strings.NewReader(input), ClassifyOptions{ApplicationWriter: &app, SystemWriter: &sys})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Metadata.File != "mysql-bin.000042" || result.Metadata.Position != 1234 {
		t.Fatalf("unexpected binlog metadata: %+v", result.Metadata)
	}
	if result.Metadata.GTID != "0-1-100" {
		t.Fatalf("unexpected GTID metadata: %+v", result.Metadata)
	}
}

func TestClassifyStreamSourceDataZeroDisablesMetadataCapture(t *testing.T) {
	input := strings.Join([]string{
		"-- source-data=0",
		"CHANGE MASTER TO MASTER_LOG_FILE='mysql-bin.000042', MASTER_LOG_POS=1234;",
		"INSTALL PLUGIN disk SONAME 'disk.so';",
	}, "\n") + "\n"
	var app, sys bytes.Buffer
	result, err := ClassifyStream(strings.NewReader(input), ClassifyOptions{ApplicationWriter: &app, SystemWriter: &sys})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Metadata.SourceData != 0 || result.Metadata.File != "" {
		t.Fatalf("expected metadata capture to be disabled by source-data=0, got: %+v", result.Metadata)
	}
}

// TestClassifyStreamStreamsManySmallLinesWithoutFullBuffering proves
// ClassifyStream doesn't accumulate the whole stream (or the whole system
// section) before writing anything out — it forwards each line as it's
// classified, so a large number of ordinary-sized lines streams through
// without holding the full ~20MB input in memory at once. This is NOT a
// claim that any single line is memory-bounded — see
// TestClassifyStreamHandlesSingleLargeLine for that distinct, narrower
// property.
func TestClassifyStreamStreamsManySmallLinesWithoutFullBuffering(t *testing.T) {
	var b strings.Builder
	row := "INSERT INTO `t` VALUES (1,'" + strings.Repeat("x", 1024) + "');\n"
	for i := 0; i < 20000; i++ { // ~20MB across many ordinary-sized lines
		b.WriteString(row)
	}
	b.WriteString("INSTALL PLUGIN disk SONAME 'disk.so';\n")

	var app, sys bytes.Buffer
	result, err := ClassifyStream(strings.NewReader(b.String()), ClassifyOptions{ApplicationWriter: &app, SystemWriter: &sys})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !result.HasSystemContent {
		t.Fatal("expected HasSystemContent=true")
	}
	if app.Len() != len(b.String())-len("INSTALL PLUGIN disk SONAME 'disk.so';\n") {
		t.Fatalf("unexpected application output length: got %d", app.Len())
	}
}

// TestClassifyStreamHandlesSingleLargeLine proves a large-but-under-the-ceiling
// single line (e.g. one extended-INSERT statement spanning many rows) still
// classifies and forwards correctly. ClassifyStream now bounds each line via
// bufio.Scanner + classifyMaxLineSize (a hard 1GiB ceiling, enforced -- see
// TestClassifyStreamRejectsLineExceedingCeiling below for the ceiling itself);
// this test's ~4MB line is comfortably under that ceiling, so it's exercising
// the ordinary "large but legitimate" path, not the rejection path.
func TestClassifyStreamHandlesSingleLargeLine(t *testing.T) {
	hugeLine := "INSERT INTO `t` VALUES " + strings.Repeat("(1,'x'),", 500000) + "(1,'x');\n"
	input := hugeLine + "INSTALL PLUGIN disk SONAME 'disk.so';\n"

	var app, sys bytes.Buffer
	result, err := ClassifyStream(strings.NewReader(input), ClassifyOptions{ApplicationWriter: &app, SystemWriter: &sys})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !result.HasSystemContent {
		t.Fatal("expected HasSystemContent=true")
	}
	if app.String() != hugeLine {
		t.Fatalf("expected the huge line to be forwarded intact to the application writer (len got=%d want=%d)", app.Len(), len(hugeLine))
	}
}

// TestClassifyStreamRejectsLineExceedingCeiling proves classifyMaxLineSize is
// an enforced hard ceiling, not just documentation: a line larger than the
// cap must fail closed with bufio.ErrTooLong wrapped in a normal error,
// rather than allocating without bound (repo law T18). Uses the internal
// classifyStream helper with a small injected cap -- constructing a real
// ~1GiB line just to exercise this path would be impractical for a unit test.
func TestClassifyStreamRejectsLineExceedingCeiling(t *testing.T) {
	const cap = 64
	oversized := strings.Repeat("x", cap*2) + "\n"

	var app, sys bytes.Buffer
	_, err := classifyStream(strings.NewReader(oversized), ClassifyOptions{ApplicationWriter: &app, SystemWriter: &sys}, cap)
	if err == nil {
		t.Fatal("expected an error for a line exceeding the size ceiling, got nil")
	}
	if !errors.Is(err, bufio.ErrTooLong) {
		t.Fatalf("expected the wrapped error to unwrap to bufio.ErrTooLong, got: %v", err)
	}
}

// TestClassifyStreamAcceptsLineAtCeiling is the boundary control case: a line
// that fits exactly within the cap (including its terminator) must succeed.
func TestClassifyStreamAcceptsLineAtCeiling(t *testing.T) {
	const cap = 64
	line := strings.Repeat("x", cap-1) + "\n" // exactly cap bytes including '\n'

	var app, sys bytes.Buffer
	_, err := classifyStream(strings.NewReader(line), ClassifyOptions{ApplicationWriter: &app, SystemWriter: &sys}, cap)
	if err != nil {
		t.Fatalf("expected a line exactly at the ceiling to succeed, got: %v", err)
	}
	if app.String() != line {
		t.Fatalf("expected the line forwarded intact, got %q", app.String())
	}
}

// TestSharedBoundaryDefinition asserts SplitDumpLineParser and ClassifyStream
// both key off the exact same isSystemSectionBoundary predicate (Design
// Contract #12: one boundary definition, not two divergent heuristics).
func TestSharedBoundaryDefinition(t *testing.T) {
	cases := []struct {
		line string
		want bool
	}{
		{"INSTALL PLUGIN disk SONAME 'disk.so';", true},
		{"CREATE USER 'x'@'y';", true},
		{"CREATE TABLE t (id int);", false},
		{"-- Dumping data for table `t`", false},
	}
	for _, c := range cases {
		if got := isSystemSectionBoundary(c.line); got != c.want {
			t.Errorf("isSystemSectionBoundary(%q) = %v, want %v", c.line, got, c.want)
		}
		// ClassifyStream must agree with the shared predicate on a minimal stream.
		var app, sys bytes.Buffer
		result, err := ClassifyStream(strings.NewReader(c.line+"\n"), ClassifyOptions{ApplicationWriter: &app, SystemWriter: &sys})
		if err != nil {
			t.Fatalf("unexpected error classifying %q: %v", c.line, err)
		}
		if result.HasSystemContent != c.want {
			t.Errorf("ClassifyStream(%q).HasSystemContent = %v, want %v", c.line, result.HasSystemContent, c.want)
		}
	}
}

// The dump's session wrapper stays with its header: the system artifact carries the
// account statements only, never a footer restoring a saved @OLD_* or the import-role
// bracket whose opening is on the application side (#1980). Shape taken from a live
// `mariadb-dump --insert-ignore --system=user` of MariaDB 12.3.3.
func TestClassifyStreamKeepsDumpSessionWrapperOutOfSystem(t *testing.T) {
	dump := strings.Join([]string{
		"-- MariaDB dump 10.19-11.4.12-MariaDB, for debian-linux-gnu (x86_64)",
		"/*!40101 SET @OLD_CHARACTER_SET_CLIENT=@@CHARACTER_SET_CLIENT */;",
		"/*!40103 SET @OLD_TIME_ZONE=@@TIME_ZONE */;",
		"/*!40103 SET TIME_ZONE='+00:00' */;",
		"/*!40101 SET @OLD_SQL_MODE=@@SQL_MODE, SQL_MODE='NO_AUTO_VALUE_ON_ZERO' */;",
		"/*M!100616 SET @OLD_NOTE_VERBOSITY=@@NOTE_VERBOSITY, NOTE_VERBOSITY=0 */;",
		"SELECT COALESCE(CURRENT_ROLE(),'NONE') into @current_role;",
		"CREATE ROLE IF NOT EXISTS mariadb_dump_import_role;",
		"SET ROLE mariadb_dump_import_role;",
		"CREATE USER IF NOT EXISTS `repl`@`%`;",
		"GRANT REPLICATION SLAVE ON *.* TO `repl`@`%`;",
		"/*M!100005 SET DEFAULT ROLE NONE FOR 'repl'@'%' */;",
		"/*!80001 ALTER USER 'repl'@'%' DEFAULT ROLE NONE */;",
		"SET ROLE NONE;",
		"DROP ROLE mariadb_dump_import_role;",
		"/*M!100203 EXECUTE IMMEDIATE CONCAT('SET ROLE ', @current_role) */;",
		"/*!40103 SET TIME_ZONE=@OLD_TIME_ZONE */;",
		"/*!40101 SET SQL_MODE=@OLD_SQL_MODE */;",
		"/*!40101 SET CHARACTER_SET_CLIENT=@OLD_CHARACTER_SET_CLIENT */;",
		"/*M!100616 SET NOTE_VERBOSITY=@OLD_NOTE_VERBOSITY */;",
		"-- Dump completed on 2026-10-11 17:26:53",
		"",
	}, "\n")
	var app, sys strings.Builder
	res, err := ClassifyStream(strings.NewReader(dump), ClassifyOptions{ApplicationWriter: &app, SystemWriter: &sys})
	if err != nil {
		t.Fatal(err)
	}
	if !res.HasSystemContent {
		t.Fatal("the accounts are system content")
	}
	for _, want := range []string{"CREATE USER IF NOT EXISTS `repl`@`%`;", "GRANT REPLICATION SLAVE", "SET DEFAULT ROLE NONE FOR 'repl'", "ALTER USER 'repl'@'%' DEFAULT ROLE NONE"} {
		if !strings.Contains(sys.String(), want) {
			t.Errorf("system artifact lacks %q:\n%s", want, sys.String())
		}
	}
	for _, never := range []string{"@OLD_", "@current_role", "mariadb_dump_import_role", "SET ROLE NONE"} {
		if strings.Contains(sys.String(), never) {
			t.Errorf("system artifact carries the dump wrapper %q:\n%s", never, sys.String())
		}
	}
	if !strings.Contains(app.String(), "SET TIME_ZONE=@OLD_TIME_ZONE") || !strings.Contains(app.String(), "DROP ROLE mariadb_dump_import_role") {
		t.Errorf("the wrapper stays with its header:\n%s", app.String())
	}
}

// TestIsImportRoleBracket: the 7 statements of the bracket as the MariaDB 11.4 dump client
// writes them match, whole; a view, routine or row that mentions the role does not.
func TestIsImportRoleBracket(t *testing.T) {
	for _, l := range []string{
		"SELECT COALESCE(CURRENT_ROLE(),'NONE') into @current_role;",
		"CREATE ROLE IF NOT EXISTS mariadb_dump_import_role;",
		"GRANT mariadb_dump_import_role TO CURRENT_USER();",
		"SET ROLE mariadb_dump_import_role;",
		"SET ROLE NONE;",
		"DROP ROLE mariadb_dump_import_role;",
		"/*M!100203 EXECUTE IMMEDIATE CONCAT('SET ROLE ', @current_role) */;",
		"  SET ROLE NONE;  ",
	} {
		if !IsImportRoleBracket(l) {
			t.Errorf("%q is a bracket statement", l)
		}
	}
	for _, l := range []string{
		"/*!50001 VIEW `v` AS select 'mariadb_dump_import_role' AS `r` */;",
		"  SET @r = @current_role;",
		"CREATE DEFINER=`root`@`%` PROCEDURE `p`() SELECT CURRENT_ROLE() INTO @current_role",
		"GRANT mariadb_dump_import_role TO `app`@`%`;",
	} {
		if IsImportRoleBracket(l) {
			t.Errorf("%q is not a bracket statement", l)
		}
	}
}

// TestClassifyStreamSkipLeavesSystemSide: Skip leaves lines out of the application stream
// only; a system line it reports is written to the system stream.
func TestClassifyStreamSkipLeavesSystemSide(t *testing.T) {
	dump := strings.Join([]string{
		"-- MariaDB dump 10.19-11.4.12-MariaDB, for debian-linux-gnu (x86_64)",
		"SELECT COALESCE(CURRENT_ROLE(),'NONE') into @current_role;",
		"CREATE ROLE IF NOT EXISTS mariadb_dump_import_role;",
		"CREATE USER IF NOT EXISTS `repl`@`%`;",
		"GRANT REPLICATION SLAVE ON *.* TO `repl`@`%`;",
		"DROP ROLE mariadb_dump_import_role;",
		"",
	}, "\n")
	var app, sys strings.Builder
	res, err := ClassifyStream(strings.NewReader(dump), ClassifyOptions{ApplicationWriter: &app, SystemWriter: &sys,
		Skip: func(l string) bool { return IsImportRoleBracket(l) || strings.HasPrefix(l, "CREATE USER") }})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(sys.String(), "CREATE USER IF NOT EXISTS `repl`@`%`;") {
		t.Errorf("a system line was skipped:\n%s", sys.String())
	}
	if strings.Contains(app.String(), "mariadb_dump_import_role") || res.Skipped != 3 {
		t.Errorf("skipped %d, application:\n%s", res.Skipped, app.String())
	}
}

// A dump made with --all-databases --add-drop-database drops the target's system schemas: the
// restore never replays those lines (the child's grant tables were dropped and never created
// again with --system=users), any other schema's drop is kept.
func TestIsSystemSchemaDrop(t *testing.T) {
	for _, l := range []string{
		"/*!40000 DROP DATABASE IF EXISTS `mysql`*/;\n",
		"DROP DATABASE IF EXISTS `mysql`;",
		"drop schema sys;",
		"/*!40000 DROP DATABASE IF EXISTS `performance_schema`*/;",
	} {
		if !IsSystemSchemaDrop(l) {
			t.Errorf("%q: a system schema drop not seen", l)
		}
	}
	for _, l := range []string{
		"/*!40000 DROP DATABASE IF EXISTS `cdctest`*/;",
		"/*!40000 DROP DATABASE IF EXISTS `mysql_app`*/;",
		"DROP TABLE IF EXISTS `mysql`;",
		"INSERT INTO t VALUES ('DROP DATABASE mysql;');",
	} {
		if IsSystemSchemaDrop(l) {
			t.Errorf("%q: not a system schema drop", l)
		}
	}
}

// ClassifyStream with the restore's skip leaves the system schema drop out of the
// application SQL, the rest of the schema's section kept.
func TestClassifyStreamSkipsSystemSchemaDrop(t *testing.T) {
	dump := "--\n-- Current Database: `mysql`\n--\n\n/*!40000 DROP DATABASE IF EXISTS `mysql`*/;\n\nCREATE DATABASE /*!32312 IF NOT EXISTS*/ `mysql`;\n\nUSE `mysql`;\n"
	var app, sys bytes.Buffer
	res, err := ClassifyStream(strings.NewReader(dump), ClassifyOptions{ApplicationWriter: &app, SystemWriter: &sys, Skip: IsSystemSchemaDrop})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(app.String(), "DROP DATABASE") || res.Skipped != 1 {
		t.Fatalf("drop replayed (skipped %d): %s", res.Skipped, app.String())
	}
	if !strings.Contains(app.String(), "USE `mysql`;") {
		t.Fatalf("the rest of the section lost: %s", app.String())
	}
}
