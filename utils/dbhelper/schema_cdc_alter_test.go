// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package dbhelper

import "testing"

// Each change is rendered once, and is "" when already made (an element applied again after a
// restart). MariaDB/MySQL only (T23: a PostgreSQL server is never this destination).
func TestAlterTableColumnSQL(t *testing.T) {
	def := "7"
	cols := []string{"id", "a", "b"}
	cases := []struct {
		a    ColumnAlter
		want string
		err  bool
	}{
		{ColumnAlter{Op: AlterColumnAdd, Def: ColumnDef{Name: "c", Type: "INT", Nullable: false}, Default: &def}, "ALTER TABLE `s`.`t` ADD COLUMN `c` INT NOT NULL DEFAULT '7'", false},
		{ColumnAlter{Op: AlterColumnAdd, Def: ColumnDef{Name: "a", Type: "INT"}}, "", false},
		{ColumnAlter{Op: AlterColumnDrop, Def: ColumnDef{Name: "b"}}, "ALTER TABLE `s`.`t` DROP COLUMN `b`", false},
		{ColumnAlter{Op: AlterColumnDrop, Def: ColumnDef{Name: "zz"}}, "", false},
		{ColumnAlter{Op: AlterColumnRename, Def: ColumnDef{Name: "a"}, NewName: "a2"}, "ALTER TABLE `s`.`t` RENAME COLUMN `a` TO `a2`", false},
		{ColumnAlter{Op: AlterColumnRename, Def: ColumnDef{Name: "x"}, NewName: "b"}, "", false},
		{ColumnAlter{Op: AlterColumnRename, Def: ColumnDef{Name: "x"}, NewName: "y"}, "", true},
		{ColumnAlter{Op: AlterColumnModify, Def: ColumnDef{Name: "a", Type: "BIGINT", Nullable: true}}, "ALTER TABLE `s`.`t` MODIFY COLUMN `a` BIGINT NULL", false},
		{ColumnAlter{Op: AlterColumnModify, Def: ColumnDef{Name: "a", Type: "INT; DROP TABLE x"}}, "", true},
		{ColumnAlter{Op: AlterColumnAdd, Def: ColumnDef{Name: "q", Type: "VARCHAR(10)", Nullable: true}, Default: strPtr("it's\\")}, "ALTER TABLE `s`.`t` ADD COLUMN `q` VARCHAR(10) NULL DEFAULT 'it''s\\\\'", false},
	}
	for i, c := range cases {
		got, err := AlterTableColumnSQL("s", "t", cols, c.a)
		if (err != nil) != c.err || got != c.want {
			t.Errorf("case %d: got %q, %v; want %q, error %v", i, got, err, c.want, c.err)
		}
	}
}

func strPtr(s string) *string { return &s }
