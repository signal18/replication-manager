// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"sync"
)

// The scripted database of the Refresh golden (srv_refresh_golden_test.go): a database/sql driver
// that answers each statement from the first rule whose pattern matches it, and records every
// statement it was sent, so the golden holds what the monitor read and what it wrote. A statement
// no rule matches answers an empty result (a read) or zero rows affected (a write), and is recorded
// as such: the golden shows it too.

type goldenRule struct {
	re   *regexp.Regexp
	cols []string
	rows [][]driver.Value
	err  error
}

type goldenStmt struct {
	Kind    string   `json:"kind"` // read or write
	SQL     string   `json:"sql"`
	Args    []string `json:"args,omitempty"`
	Matched bool     `json:"matched"`
}

type goldenDB struct {
	mu    sync.Mutex
	rules []goldenRule
	log   []goldenStmt
}

// on: a rule answering the statements matching pattern with cols and rows (each row as many values
// as cols); the latest rule added for a pattern is tried first, so a tick can override a rule.
func (g *goldenDB) on(pattern string, cols []string, rows ...[]driver.Value) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.rules = append([]goldenRule{{re: regexp.MustCompile(pattern), cols: cols, rows: rows}}, g.rules...)
}

// fail: the statements matching pattern fail with err.
func (g *goldenDB) fail(pattern string, err error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.rules = append([]goldenRule{{re: regexp.MustCompile(pattern), err: err}}, g.rules...)
}

// kv: the rows of a two-column (name, value) answer.
func kv(pairs map[string]string) [][]driver.Value {
	var rows [][]driver.Value
	for _, k := range sortedKeys(pairs) {
		rows = append(rows, []driver.Value{k, pairs[k]})
	}
	return rows
}


var goldenSpaces = regexp.MustCompile(`\s+`)

func goldenKind(q string) string {
	u := strings.ToUpper(strings.TrimSpace(q))
	for _, p := range []string{"SELECT", "SHOW", "WITH", "EXPLAIN", "(SELECT"} {
		if strings.HasPrefix(u, p) {
			return "read"
		}
	}
	return "write"
}

func (g *goldenDB) answer(query string, args []driver.NamedValue) (*goldenRule, error) {
	q := strings.TrimSpace(goldenSpaces.ReplaceAllString(query, " "))
	st := goldenStmt{Kind: goldenKind(q), SQL: q}
	for _, a := range args {
		st.Args = append(st.Args, fmt.Sprint(a.Value))
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	var hit *goldenRule
	for i := range g.rules {
		if g.rules[i].re.MatchString(q) {
			hit = &g.rules[i]
			break
		}
	}
	st.Matched = hit != nil
	g.log = append(g.log, st)
	if hit != nil && hit.err != nil {
		return nil, hit.err
	}
	return hit, nil
}

func (g *goldenDB) take() []goldenStmt {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := g.log
	g.log = nil
	return out
}

// the driver plumbing

type goldenConnector struct{ db *goldenDB }

func (c goldenConnector) Connect(context.Context) (driver.Conn, error) { return &goldenConn{db: c.db}, nil }
func (c goldenConnector) Driver() driver.Driver                        { return goldenDriver{} }

type goldenDriver struct{}

func (goldenDriver) Open(string) (driver.Conn, error) { return nil, errors.New("open through the connector") }

type goldenConn struct{ db *goldenDB }

func (c *goldenConn) Prepare(query string) (driver.Stmt, error) {
	return &goldenStmtH{c: c, q: query}, nil
}
func (c *goldenConn) Close() error { return nil }
func (c *goldenConn) Begin() (driver.Tx, error) {
	c.db.answer("BEGIN", nil)
	return goldenTx{c}, nil
}
func (c *goldenConn) CheckNamedValue(*driver.NamedValue) error { return nil }

func (c *goldenConn) QueryContext(_ context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	r, err := c.db.answer(query, args)
	if err != nil {
		return nil, err
	}
	if r == nil {
		return &goldenRows{}, nil
	}
	return &goldenRows{cols: r.cols, rows: r.rows}, nil
}

func (c *goldenConn) ExecContext(_ context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if _, err := c.db.answer(query, args); err != nil {
		return nil, err
	}
	return driver.RowsAffected(0), nil
}

type goldenTx struct{ c *goldenConn }

func (t goldenTx) Commit() error   { t.c.db.answer("COMMIT", nil); return nil }
func (t goldenTx) Rollback() error { t.c.db.answer("ROLLBACK", nil); return nil }

type goldenStmtH struct {
	c *goldenConn
	q string
}

func (s *goldenStmtH) Close() error  { return nil }
func (s *goldenStmtH) NumInput() int { return -1 }
func (s *goldenStmtH) Exec(args []driver.Value) (driver.Result, error) {
	return s.c.ExecContext(context.Background(), s.q, named(args))
}
func (s *goldenStmtH) Query(args []driver.Value) (driver.Rows, error) {
	return s.c.QueryContext(context.Background(), s.q, named(args))
}

func named(args []driver.Value) []driver.NamedValue {
	out := make([]driver.NamedValue, len(args))
	for i, a := range args {
		out[i] = driver.NamedValue{Ordinal: i + 1, Value: a}
	}
	return out
}

type goldenRows struct {
	cols []string
	rows [][]driver.Value
	i    int
}

func (r *goldenRows) Columns() []string { return r.cols }
func (r *goldenRows) Close() error      { return nil }
func (r *goldenRows) Next(dest []driver.Value) error {
	if r.i >= len(r.rows) {
		return io.EOF
	}
	copy(dest, r.rows[r.i])
	r.i++
	return nil
}

func openGoldenDB(g *goldenDB) *sql.DB { return sql.OpenDB(goldenConnector{db: g}) }
