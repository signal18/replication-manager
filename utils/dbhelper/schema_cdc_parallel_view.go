// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package dbhelper

import (
	"context"
	"database/sql"
	"fmt"
	"hash/crc32"
	"regexp"
	"strconv"
	"strings"

	"github.com/jmoiron/sqlx"
)

// The generated parallel views of an index (CDC_S3_STREAM.md, "Generated parallel views of an
// index"): for a named aggregate query over an index's partitioned table, one GROUP BY per
// partition sent through spider_bg_direct_sql on distinct connection keys into a temporary table,
// the partials merged, the result returned as JSON (the function f_<name>), rows again through
// JSON_TABLE (the view v_<name>), or as a result set (the procedure p_<name>, for a result too
// large for one JSON value). The jobs (a query and a server per partition) live in
// replication_manager_schema.cdc_view_jobs, rewritten by replication-manager when the partitions
// change; the objects are made again only when the definition changes (its checksum in the
// function's comment). MariaDB only (Spider): every function taking a connection returns an error
// for a PostgreSQL one (T23: PostgreSQL scans a partitioned table's partitions in parallel itself).

// ParallelView is one named aggregate query over an index's table: its group items and measures.
type ParallelView struct {
	Name     string
	Group    []ViewItem
	Measures []ViewMeasure
	Where    string
}

// ViewItem is a group item: an expression and the column it gives.
type ViewItem struct{ Expr, Alias string }

// ViewMeasure is a measure: an aggregate (COUNT, SUM, MIN, MAX, AVG) of an expression ("*" for
// COUNT(*)) and the column it gives.
type ViewMeasure struct{ Func, Expr, Alias string }

var (
	viewName      = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]{0,40}$`)
	viewAlias     = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,63}$`)
	viewAs        = regexp.MustCompile(`(?is)^(.+?)\s+AS\s+([A-Za-z_][A-Za-z0-9_]{0,63})$`)
	viewMeasure   = regexp.MustCompile(`(?is)^(COUNT|SUM|MIN|MAX|AVG)\s*\((.+)\)\s+AS\s+([A-Za-z_][A-Za-z0-9_]{0,63})$`)
	viewDistinct  = regexp.MustCompile(`(?i)^\s*DISTINCT\b`)
	viewForbidden = regexp.MustCompile("(;|--|/\\*|\\*/|#)")
)

// viewExpr refuses what an expression of a view may not hold: a statement separator, a comment,
// unbalanced parentheses or quotes. The expressions are the operator's, as an index's query is; the
// jobs run them as the Spider link's accounts (SELECT on the index's schema only).
func viewExpr(e string) error {
	if strings.TrimSpace(e) == "" {
		return fmt.Errorf("an empty expression")
	}
	if viewForbidden.MatchString(e) {
		return fmt.Errorf("%q: no ';' and no comment in an expression", e)
	}
	depth, quote, escaped := 0, rune(0), false
	for _, r := range e {
		switch {
		case escaped:
			escaped = false
		case quote != 0 && r == '\\' && quote != '`':
			escaped = true
		case quote != 0:
			if r == quote {
				quote = 0
			}
		case r == '\'' || r == '"' || r == '`':
			quote = r
		case r == '(':
			depth++
		case r == ')':
			depth--
			if depth < 0 {
				return fmt.Errorf("%q: unbalanced parentheses", e)
			}
		}
	}
	if depth != 0 || quote != 0 {
		return fmt.Errorf("%q: unbalanced parentheses or quotes", e)
	}
	return nil
}

// ParseParallelView parses a view's definition (its name, group items "col" or "expr AS alias",
// measures "FUNC(expr) AS alias", an optional condition), refusing with the reason what cannot be
// merged from per-partition partials (COUNT(DISTINCT), another aggregate) or named twice.
func ParseParallelView(name string, group, measures []string, where string) (ParallelView, error) {
	v := ParallelView{Name: name, Where: strings.TrimSpace(where)}
	if !viewName.MatchString(name) {
		return v, fmt.Errorf("view %q: a name of letters, digits and _, starting with a letter, at most 41", name)
	}
	if len(measures) == 0 {
		return v, fmt.Errorf("view %s: at least one measure (COUNT, SUM, MIN, MAX or AVG ... AS alias)", name)
	}
	seen := map[string]bool{}
	alias := func(a string) error {
		k := strings.ToLower(a)
		if seen[k] || k == "part" || k == "rn" {
			return fmt.Errorf("view %s: the column %s twice (part and rn are the view's own)", name, a)
		}
		seen[k] = true
		return nil
	}
	for _, g := range group {
		g = strings.TrimSpace(g)
		it := ViewItem{Expr: g, Alias: g}
		if m := viewAs.FindStringSubmatch(g); m != nil {
			it = ViewItem{Expr: strings.TrimSpace(m[1]), Alias: m[2]}
		} else if !viewAlias.MatchString(g) {
			return v, fmt.Errorf("view %s: group item %q: a column, or an expression AS alias", name, g)
		}
		if err := viewExpr(it.Expr); err != nil {
			return v, fmt.Errorf("view %s: group item %w", name, err)
		}
		if err := alias(it.Alias); err != nil {
			return v, err
		}
		v.Group = append(v.Group, it)
	}
	for _, s := range measures {
		s = strings.TrimSpace(s)
		m := viewMeasure.FindStringSubmatch(s)
		if m == nil {
			return v, fmt.Errorf("view %s: measure %q: COUNT, SUM, MIN, MAX or AVG of an expression, AS alias (another aggregate cannot be merged from partitions)", name, s)
		}
		me := ViewMeasure{Func: strings.ToUpper(m[1]), Expr: strings.TrimSpace(m[2]), Alias: m[3]}
		if viewDistinct.MatchString(me.Expr) {
			return v, fmt.Errorf("view %s: measure %q: a DISTINCT aggregate cannot be merged from partitions", name, s)
		}
		if me.Expr == "*" && me.Func != "COUNT" {
			return v, fmt.Errorf("view %s: measure %q: * is COUNT's only", name, s)
		}
		if me.Expr != "*" {
			if err := viewExpr(me.Expr); err != nil {
				return v, fmt.Errorf("view %s: measure %w", name, err)
			}
		}
		if err := alias(me.Alias); err != nil {
			return v, err
		}
		v.Measures = append(v.Measures, me)
	}
	if v.Where != "" {
		if err := viewExpr(v.Where); err != nil {
			return v, fmt.Errorf("view %s: where %w", name, err)
		}
	}
	return v, nil
}

// partials are the per-partition columns of v's measures: name, expression (an AVG gives a sum and
// a count).
func (v ParallelView) partials() [][2]string {
	var out [][2]string
	for i, m := range v.Measures {
		p := "m" + strconv.Itoa(i)
		switch m.Func {
		case "AVG":
			out = append(out, [2]string{p + "s", "SUM(" + m.Expr + ")"}, [2]string{p + "c", "COUNT(" + m.Expr + ")"})
		default:
			out = append(out, [2]string{p, m.Func + "(" + m.Expr + ")"})
		}
	}
	return out
}

// merges are the final columns of v over the partials: the group aliases, then each measure.
func (v ParallelView) merges() []string {
	var out []string
	for i, g := range v.Group {
		out = append(out, "g"+strconv.Itoa(i)+" AS "+QuoteMySQLIdentifier(g.Alias))
	}
	for i, m := range v.Measures {
		p := "m" + strconv.Itoa(i)
		a := " AS " + QuoteMySQLIdentifier(m.Alias)
		switch m.Func {
		case "COUNT":
			out = append(out, "CAST(SUM("+p+") AS SIGNED)"+a)
		case "SUM":
			out = append(out, "SUM("+p+")"+a)
		case "MIN", "MAX":
			out = append(out, m.Func+"("+p+")"+a)
		case "AVG":
			out = append(out, "SUM("+p+"s) / SUM("+p+"c)"+a)
		}
	}
	return out
}

// groupBy is the merge's GROUP BY (none without group items).
func (v ParallelView) groupBy() string {
	if len(v.Group) == 0 {
		return ""
	}
	g := make([]string, len(v.Group))
	for i := range v.Group {
		g[i] = "g" + strconv.Itoa(i)
	}
	return " GROUP BY " + strings.Join(g, ", ")
}

// Checksum identifies v's definition (the function's comment): a changed definition makes the
// objects again.
func (v ParallelView) Checksum() string {
	var b strings.Builder
	for _, g := range v.Group {
		b.WriteString(g.Expr + "\x00" + g.Alias + "\x01")
	}
	for _, m := range v.Measures {
		b.WriteString(m.Func + "\x00" + m.Expr + "\x00" + m.Alias + "\x01")
	}
	b.WriteString(v.Where)
	return fmt.Sprintf("cdc view %08x", crc32.ChecksumIEEE([]byte(b.String())))
}

// ViewSource is what one job reads: a partition of the index's table (Partition set: FROM t
// PARTITION (p)), or a table of its own (an S3 partition's table, the table not partitioned).
type ViewSource struct {
	Table, Partition string
}

// JobQuery is the query of job n of v over src in schema: its number, a row number (the temporary
// table's key), the group expressions and the partials, grouped.
func (v ParallelView) JobQuery(schema string, n int, src ViewSource) (string, error) {
	t, err := quotedTable(schema, src.Table)
	if err != nil {
		return "", err
	}
	if src.Partition != "" {
		if !partitionName.MatchString(src.Partition) {
			return "", fmt.Errorf("partition %q invalid", src.Partition)
		}
		t += " PARTITION (" + QuoteMySQLIdentifier(src.Partition) + ")"
	}
	// every column named (two partials may be the same expression: an AVG's sum and a SUM)
	sel := []string{strconv.Itoa(n) + " AS part", "ROW_NUMBER() OVER () AS rn"}
	var grp []string
	for i, g := range v.Group {
		sel, grp = append(sel, g.Expr+" AS g"+strconv.Itoa(i)), append(grp, g.Expr)
	}
	for _, p := range v.partials() {
		sel = append(sel, p[1]+" AS "+p[0])
	}
	q := "SELECT " + strings.Join(sel, ", ") + " FROM " + t
	if v.Where != "" {
		q += " WHERE " + v.Where
	}
	if len(grp) > 0 {
		q += " GROUP BY " + strings.Join(grp, ", ")
	}
	return q, nil
}

// ViewJob is one job of a view: its number, query and Spider server.
type ViewJob struct {
	N      int
	Query  string
	Server string
}

// ViewJobs are v's jobs over srcs, job n read through servers[n mod len(servers)].
func (v ParallelView) ViewJobs(schema string, srcs []ViewSource, servers []string) ([]ViewJob, error) {
	if len(servers) == 0 || len(srcs) == 0 {
		return nil, fmt.Errorf("view %s: no partition or no server", v.Name)
	}
	out := make([]ViewJob, len(srcs))
	for n, s := range srcs {
		q, err := v.JobQuery(schema, n, s)
		if err != nil {
			return nil, err
		}
		if !partitionName.MatchString(servers[n%len(servers)]) {
			return nil, fmt.Errorf("server %q invalid", servers[n%len(servers)])
		}
		out[n] = ViewJob{N: n, Query: q, Server: servers[n%len(servers)]}
	}
	return out, nil
}

// ViewJobsTable is the table of the views' jobs, in the CDC's schema.
const ViewJobsTable = "cdc_view_jobs"

// EnsureViewJobsTable makes the jobs table (replication_manager_schema.cdc_view_jobs) when missing.
func EnsureViewJobsTable(ctx context.Context, conn *sqlx.Conn, cdcSchema string) (string, error) {
	if IsPostgresConn(conn) {
		return "", fmt.Errorf("parallel views: MariaDB's (Spider), PostgreSQL scans partitions in parallel itself")
	}
	t, err := quotedTable(cdcSchema, ViewJobsTable)
	if err != nil {
		return "", err
	}
	q := "CREATE TABLE IF NOT EXISTS " + t + " (view_schema VARCHAR(64) NOT NULL, view_name VARCHAR(64) NOT NULL, n INT NOT NULL, query TEXT NOT NULL, server VARCHAR(64) NOT NULL, PRIMARY KEY (view_schema, view_name, n)) ENGINE=InnoDB"
	_, err = conn.ExecContext(ctx, q)
	return q, err
}

// GetViewJobs are the jobs of the view schema.name as the table holds them, by number.
func GetViewJobs(ctx context.Context, conn *sqlx.Conn, cdcSchema, schema, name string) ([]ViewJob, string, error) {
	t, err := quotedTable(cdcSchema, ViewJobsTable)
	if err != nil {
		return nil, "", err
	}
	q := "SELECT n, query, server FROM " + t + " WHERE view_schema = ? AND view_name = ? ORDER BY n"
	rows, err := conn.QueryContext(ctx, q, schema, name)
	if err != nil {
		return nil, q, err
	}
	defer rows.Close()
	var out []ViewJob
	for rows.Next() {
		var j ViewJob
		if err := rows.Scan(&j.N, &j.Query, &j.Server); err != nil {
			return nil, q, err
		}
		out = append(out, j)
	}
	return out, q, rows.Err()
}

// SetViewJobs replaces the jobs of the view schema.name by jobs, in one transaction (a call of the
// view reads the old jobs or the new ones, never half of each).
func SetViewJobs(ctx context.Context, conn *sqlx.Conn, cdcSchema, schema, name string, jobs []ViewJob) (string, error) {
	t, err := quotedTable(cdcSchema, ViewJobsTable)
	if err != nil {
		return "", err
	}
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return "BEGIN", err
	}
	del := "DELETE FROM " + t + " WHERE view_schema = ? AND view_name = ?"
	if _, err := tx.ExecContext(ctx, del, schema, name); err != nil {
		tx.Rollback()
		return del, err
	}
	ins := "INSERT INTO " + t + " (view_schema, view_name, n, query, server) VALUES (?, ?, ?, ?, ?)"
	for _, j := range jobs {
		if _, err := tx.ExecContext(ctx, ins, schema, name, j.N, j.Query, j.Server); err != nil {
			tx.Rollback()
			return ins, err
		}
	}
	return del + "; " + ins, tx.Commit()
}

// ViewColumn is a column of a probe: its name and its type as SHOW CREATE TABLE writes it.
type ViewColumn struct{ Name, Type string }

var createColumnLine = regexp.MustCompile("^\\s*`((?:[^`]|``)+)` (.+?)(?: (?:NOT NULL|DEFAULT .*|NULL))*,?$")

// probeColumns are the columns (names, exact types) a query gives, read without running it: a
// temporary table made AS the query with no row (LIMIT 0), its definition read, dropped.
func probeColumns(ctx context.Context, conn *sqlx.Conn, name, query string) ([]ViewColumn, string, error) {
	tmp := QuoteMySQLIdentifier(name)
	// a key column of its own first: sql_require_primary_key may be set
	stmts := []string{"DROP TEMPORARY TABLE IF EXISTS " + tmp, "CREATE TEMPORARY TABLE " + tmp + " (cdc_probe_pk INT NOT NULL AUTO_INCREMENT PRIMARY KEY) AS SELECT * FROM (" + query + ") AS d LIMIT 0"}
	for _, s := range stmts {
		if _, err := conn.ExecContext(ctx, s); err != nil {
			return nil, s, err
		}
	}
	defer conn.ExecContext(context.Background(), "DROP TEMPORARY TABLE IF EXISTS "+tmp)
	var n, ddl string
	q := "SHOW CREATE TABLE " + tmp
	if err := conn.QueryRowContext(ctx, q).Scan(&n, &ddl); err != nil {
		return nil, q, err
	}
	var out []ViewColumn
	for _, line := range strings.Split(ddl, "\n")[1:] {
		if !strings.HasPrefix(strings.TrimSpace(line), "`") {
			continue
		}
		m := createColumnLine.FindStringSubmatch(line)
		if m == nil {
			return nil, q, fmt.Errorf("a column of the probe not read: %q", line)
		}
		if m[1] == "cdc_probe_pk" {
			continue
		}
		out = append(out, ViewColumn{Name: strings.ReplaceAll(m[1], "``", "`"), Type: m[2]})
	}
	return out, q, nil
}

// columnTypeOnly is a column type without its NULL/NOT NULL/DEFAULT words.
func columnTypeOnly(t string) string {
	for _, w := range []string{" NOT NULL", " DEFAULT ", " NULL"} {
		if i := strings.Index(t, w); i > 0 {
			t = t[:i]
		}
	}
	return t
}

// ParallelViewObjects are the statements that make v's objects in schema (the function, the view,
// the procedure: every one dropped first), the jobs read from cdcSchema's jobs table. partial are
// the columns of a job's result (probed: their exact types), final those of the merge.
func ParallelViewObjects(schema, cdcSchema string, v ParallelView, partial, final []ViewColumn) ([]string, error) {
	fn, err := quotedTable(schema, "f_"+v.Name)
	if err != nil {
		return nil, err
	}
	vw, _ := quotedTable(schema, "v_"+v.Name)
	pr, _ := quotedTable(schema, "p_"+v.Name)
	jobs, err := quotedTable(cdcSchema, ViewJobsTable)
	if err != nil {
		return nil, err
	}
	if len(partial) != 2+len(v.Group)+len(v.partials()) || len(final) != len(v.Group)+len(v.Measures) {
		return nil, fmt.Errorf("view %s: the probes gave %d and %d columns", v.Name, len(partial), len(final))
	}
	tmp := "cdc_view_" + v.Name
	// the temporary table of the partials: part, rn (its key), the group columns g<i>, the partials
	cols := []string{"part INT NOT NULL", "rn BIGINT NOT NULL"}
	for i := range v.Group {
		cols = append(cols, "g"+strconv.Itoa(i)+" "+columnTypeOnly(partial[2+i].Type)+" NULL")
	}
	for i, p := range v.partials() {
		cols = append(cols, p[0]+" "+columnTypeOnly(partial[2+len(v.Group)+i].Type)+" NULL")
	}
	create := "CREATE TEMPORARY TABLE " + tmp + " (" + strings.Join(cols, ", ") + ", PRIMARY KEY (part, rn)) ENGINE=InnoDB"
	run := "SELECT spider_bg_direct_sql(query, '" + tmp + "', CONCAT('srv \"', server, '\"')) INTO @cdc_view_" + v.Name + " FROM " + jobs +
		" WHERE view_schema = " + QuoteMySQLString(schema) + " AND view_name = " + QuoteMySQLString(v.Name)
	merge := "SELECT " + strings.Join(v.merges(), ", ") + " FROM " + tmp + v.groupBy()
	// the JSON of the merge's rows, and the view's columns typed as the merge's
	var obj, jt []string
	for _, c := range final {
		k := QuoteMySQLString(c.Name)
		obj = append(obj, k+", "+QuoteMySQLIdentifier(c.Name))
		jt = append(jt, QuoteMySQLIdentifier(c.Name)+" "+columnTypeOnly(c.Type)+" PATH "+QuoteMySQLString("$."+jsonKey(c.Name)))
	}
	body := "BEGIN\n" +
		"  DECLARE r LONGTEXT;\n" +
		"  SET SESSION group_concat_max_len = 4294967295;\n" +
		"  DROP TEMPORARY TABLE IF EXISTS " + tmp + ";\n" +
		"  " + create + ";\n" +
		"  " + run + ";\n"
	fbody := body +
		"  SELECT JSON_ARRAYAGG(JSON_OBJECT(" + strings.Join(obj, ", ") + ")) INTO r FROM (" + merge + ") x;\n" +
		"  DROP TEMPORARY TABLE " + tmp + ";\n" +
		"  RETURN COALESCE(r, '[]');\nEND"
	pbody := body +
		"  " + merge + ";\n" +
		"  DROP TEMPORARY TABLE " + tmp + ";\nEND"
	return []string{
		"DROP VIEW IF EXISTS " + vw,
		"DROP FUNCTION IF EXISTS " + fn,
		"DROP PROCEDURE IF EXISTS " + pr,
		"CREATE FUNCTION " + fn + "() RETURNS LONGTEXT NOT DETERMINISTIC READS SQL DATA COMMENT " + QuoteMySQLString(v.Checksum()) + "\n" + fbody,
		"CREATE PROCEDURE " + pr + "() READS SQL DATA COMMENT " + QuoteMySQLString(v.Checksum()) + "\n" + pbody,
		// the LIMIT 1 derived table: an ORDER BY on the view would call the function twice without it
		"CREATE SQL SECURITY DEFINER VIEW " + vw + " AS SELECT jt.* FROM (SELECT " + fn + "() AS js LIMIT 1) d, JSON_TABLE(d.js, '$[*]' COLUMNS (" + strings.Join(jt, ", ") + ")) jt",
	}, nil
}

// jsonKey is a column's key in the JSON object: its name, a JSON path member (quoted when not a
// plain identifier).
func jsonKey(n string) string {
	if viewAlias.MatchString(n) {
		return n
	}
	return `"` + strings.ReplaceAll(n, `"`, `\"`) + `"`
}

// ProbeParallelView reads the columns of a job's result (over src) and of the merge, on conn: the
// exact types the temporary table and the view's JSON_TABLE are made with.
func ProbeParallelView(ctx context.Context, conn *sqlx.Conn, schema string, v ParallelView, src ViewSource) ([]ViewColumn, []ViewColumn, string, error) {
	if IsPostgresConn(conn) {
		return nil, nil, "", fmt.Errorf("parallel views: MariaDB's (Spider)")
	}
	q, err := v.JobQuery(schema, 0, src)
	if err != nil {
		return nil, nil, "", err
	}
	// the probes' temporary tables are made in the index's schema (as the function's are)
	use := "USE " + QuoteMySQLIdentifier(schema)
	if _, err := conn.ExecContext(ctx, use); err != nil {
		return nil, nil, use, err
	}
	partial, qq, err := probeColumns(ctx, conn, "cdc_view_probe_p", q)
	if err != nil {
		return nil, nil, qq, err
	}
	// the merge over a table of the partials' types
	var cols []string
	for i, c := range partial {
		name := "c" + strconv.Itoa(i)
		switch {
		case i == 0:
			name = "part"
		case i == 1:
			name = "rn"
		case i < 2+len(v.Group):
			name = "g" + strconv.Itoa(i-2)
		default:
			name = v.partials()[i-2-len(v.Group)][0]
		}
		cols = append(cols, name+" "+columnTypeOnly(c.Type))
	}
	tmp := "cdc_view_" + v.Name
	stmts := []string{"DROP TEMPORARY TABLE IF EXISTS " + tmp, "CREATE TEMPORARY TABLE " + tmp + " (" + strings.Join(cols, ", ") + ", PRIMARY KEY (part, rn))"}
	for _, s := range stmts {
		if _, err := conn.ExecContext(ctx, s); err != nil {
			return nil, nil, s, err
		}
	}
	defer conn.ExecContext(context.Background(), "DROP TEMPORARY TABLE IF EXISTS "+tmp)
	final, qq, err := probeColumns(ctx, conn, "cdc_view_probe_f", "SELECT "+strings.Join(v.merges(), ", ")+" FROM "+tmp+v.groupBy())
	return partial, final, qq, err
}

// ParallelViewChecksum is the comment of the function f_<name> in schema ("" when there is none):
// the definition it was made from.
func ParallelViewChecksum(ctx context.Context, conn *sqlx.Conn, schema, name string) (string, string, error) {
	q := "SELECT ROUTINE_COMMENT FROM information_schema.ROUTINES WHERE ROUTINE_SCHEMA = ? AND ROUTINE_NAME = ? AND ROUTINE_TYPE = 'FUNCTION'"
	var c string
	err := conn.QueryRowContext(ctx, q, schema, "f_"+name).Scan(&c)
	if err == sql.ErrNoRows {
		return "", q, nil
	}
	return c, q, err
}

// DropParallelView drops the objects and the jobs of the view schema.name.
func DropParallelView(ctx context.Context, conn *sqlx.Conn, cdcSchema, schema, name string) (string, error) {
	fn, err := quotedTable(schema, "f_"+name)
	if err != nil {
		return "", err
	}
	vw, _ := quotedTable(schema, "v_"+name)
	pr, _ := quotedTable(schema, "p_"+name)
	for _, s := range []string{"DROP VIEW IF EXISTS " + vw, "DROP FUNCTION IF EXISTS " + fn, "DROP PROCEDURE IF EXISTS " + pr} {
		if _, err := conn.ExecContext(ctx, s); err != nil {
			return s, err
		}
	}
	return SetViewJobs(ctx, conn, cdcSchema, schema, name, nil)
}

// EnsureSpiderBgDirectSQL: Spider's UDF spider_bg_direct_sql declared on conn's server (CREATE
// FUNCTION ... SONAME 'ha_spider.so' when mysql.func lacks it), the statement run returned.
func EnsureSpiderBgDirectSQL(ctx context.Context, conn *sqlx.Conn) (string, error) {
	q := "SELECT COUNT(*) FROM mysql.func WHERE name = 'spider_bg_direct_sql'"
	var n int
	if err := conn.QueryRowContext(ctx, q).Scan(&n); err != nil {
		return q, fmt.Errorf("%w (%s)", err, q)
	}
	if n > 0 {
		return "", nil
	}
	q = "CREATE FUNCTION spider_bg_direct_sql RETURNS INT SONAME 'ha_spider.so'"
	if _, err := conn.ExecContext(ctx, q); err != nil {
		return q, fmt.Errorf("%w (%s)", err, q)
	}
	return q, nil
}
