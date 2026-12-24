// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package script

import (
	"go/ast"
	"go/parser"
	"go/token"
	"slices"
	"strconv"
	"testing"
)

// hostActions is the const block of the contract's host actions, value for value: a refused
// executable opens ERR00149 for the actions of that list only, so a host action added to the
// contract and not to the list would be refused without a state.
func TestHostActionsListed(t *testing.T) {
	f, err := parser.ParseFile(token.NewFileSet(), "script.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var declared []string
	for _, d := range f.Decls {
		g, ok := d.(*ast.GenDecl)
		if !ok || g.Tok != token.CONST {
			continue
		}
		var values []string
		block := false
		for _, spec := range g.Specs {
			v := spec.(*ast.ValueSpec)
			for i, name := range v.Names {
				block = block || name.Name == "ActionProvisionHost"
				if i < len(v.Values) {
					if lit, ok := v.Values[i].(*ast.BasicLit); ok && lit.Kind == token.STRING {
						value, _ := strconv.Unquote(lit.Value)
						values = append(values, value)
					}
				}
			}
		}
		if block {
			declared = values
		}
	}
	listed := slices.Clone(hostActions)
	slices.Sort(declared)
	slices.Sort(listed)
	if len(declared) == 0 || !slices.Equal(declared, listed) {
		t.Fatalf("host actions declared %v, hostActions %v", declared, listed)
	}
}
