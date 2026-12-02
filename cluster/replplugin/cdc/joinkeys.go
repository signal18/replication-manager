// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"strings"

	"github.com/pingcap/tidb/pkg/parser"
	"github.com/pingcap/tidb/pkg/parser/ast"
	"github.com/pingcap/tidb/pkg/parser/opcode"
	_ "github.com/pingcap/tidb/pkg/parser/test_driver" // the literal values of the parsed query
)

// Deduplicated keys. A denormalizing query that joins order_line to orders on
// o.o_w_id = ol.ol_w_id need not return o_w_id as well as ol_w_id: on every row it returns, the
// two hold the same value. The equalities the query guarantees are read from its text: a = b
// between two columns of named tables, in the ON of an inner join or in the WHERE, as a term of
// an AND. A primary key column of a source table that the query does not return is then held by
// a returned column it is equal to (directly or through other equalities). Not used:
//   - the ON of an outer join, and any join under its NULL-extended side: a row without a match
//     has NULL where the other side has a value;
//   - USING and NATURAL joins, an unqualified column, a derived table's column, an OR: the
//     column's table, or the equality on every row, is not known for sure.
// A query that does not parse gives no equality: its primary key columns must all be returned,
// as before.

// colRef is a column of a named table: schema.table.column, in lower case.
type colRef string

func newColRef(schema, table, column string) colRef {
	return colRef(strings.ToLower(schema + "." + table + "." + column))
}

// joinEqualities lists the column equalities sql guarantees on every row it returns.
func joinEqualities(sql string) [][2]colRef {
	stmt, err := parser.New().ParseOneStmt(sql, "", "")
	if err != nil {
		return nil
	}
	sel, ok := stmt.(*ast.SelectStmt)
	if !ok || sel.From == nil || sel.From.TableRefs == nil {
		return nil
	}
	tables := map[string]string{} // alias or schema.table -> schema.table
	var conds []ast.ExprNode
	walkJoin(sel.From.TableRefs, false, tables, &conds)
	if sel.Where != nil {
		conds = append(conds, sel.Where)
	}
	var out [][2]colRef
	for _, c := range conds {
		for _, term := range andTerms(c) {
			b, ok := term.(*ast.BinaryOperationExpr)
			if !ok || b.Op != opcode.EQ {
				continue
			}
			l, lok := resolveColumn(b.L, tables)
			r, rok := resolveColumn(b.R, tables)
			if lok && rok && l != r {
				out = append(out, [2]colRef{l, r})
			}
		}
	}
	return out
}

// walkJoin records the named tables of a FROM clause and the ON conditions of its inner joins
// that hold on every row: none under the NULL-extended side of an outer join (nullable).
func walkJoin(n ast.ResultSetNode, nullable bool, tables map[string]string, conds *[]ast.ExprNode) {
	switch x := n.(type) {
	case *ast.TableSource:
		tn, ok := x.Source.(*ast.TableName)
		if !ok || tn.Schema.L == "" {
			return // a derived table, or a table without its schema: its columns are not resolved
		}
		name := tn.Schema.L + "." + tn.Name.L
		tables[name] = name
		if x.AsName.L != "" {
			tables[x.AsName.L] = name
		} else {
			tables[tn.Name.L] = name
		}
	case *ast.Join:
		if x.Left != nil {
			walkJoin(x.Left, nullable || x.Tp == ast.RightJoin, tables, conds)
		}
		if x.Right != nil {
			walkJoin(x.Right, nullable || x.Tp == ast.LeftJoin, tables, conds)
		}
		if !nullable && x.Tp != ast.LeftJoin && x.Tp != ast.RightJoin && x.On != nil && !x.NaturalJoin {
			*conds = append(*conds, x.On.Expr)
		}
	}
}

// andTerms splits e on AND, parentheses removed.
func andTerms(e ast.ExprNode) []ast.ExprNode {
	switch x := e.(type) {
	case *ast.ParenthesesExpr:
		return andTerms(x.Expr)
	case *ast.BinaryOperationExpr:
		if x.Op == opcode.LogicAnd {
			return append(andTerms(x.L), andTerms(x.R)...)
		}
	}
	return []ast.ExprNode{e}
}

// resolveColumn: e as a column of a named table, its qualifier resolved through tables.
func resolveColumn(e ast.ExprNode, tables map[string]string) (colRef, bool) {
	for {
		p, ok := e.(*ast.ParenthesesExpr)
		if !ok {
			break
		}
		e = p.Expr
	}
	c, ok := e.(*ast.ColumnNameExpr)
	if !ok || c.Name == nil || c.Name.Table.L == "" {
		return "", false
	}
	q := c.Name.Table.L
	if c.Name.Schema.L != "" {
		q = c.Name.Schema.L + "." + q
	}
	name, ok := tables[q]
	if !ok {
		return "", false
	}
	return colRef(name + "." + c.Name.Name.L), true
}

// equalColumns groups the columns of the equalities into classes of equal columns: class maps
// each column to its class's representative.
func equalColumns(eqs [][2]colRef) map[colRef]colRef {
	parent := map[colRef]colRef{}
	var find func(colRef) colRef
	find = func(c colRef) colRef {
		p, ok := parent[c]
		if !ok || p == c {
			parent[c] = c
			return c
		}
		r := find(p)
		parent[c] = r
		return r
	}
	for _, e := range eqs {
		a, b := find(e[0]), find(e[1])
		if a != b {
			parent[a] = b
		}
	}
	class := map[colRef]colRef{}
	for c := range parent {
		class[c] = find(c)
	}
	return class
}
