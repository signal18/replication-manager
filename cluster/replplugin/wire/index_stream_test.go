// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package wire

import (
	"strings"
	"testing"
)

// An index is a stream, written out of the target's binary log; a copy (the rules, an index in
// table mode, a PostgreSQL source copied into MariaDB) keeps the binary log on; a link mixing
// them is refused, with the reason.
func TestIndexStreamAndCheckModes(t *testing.T) {
	index := Index{Name: "orders_by_day", Mode: IndexModeIndex}
	noMode := Index{Name: "legacy"} // an index without mode is index mode
	table := Index{Name: "copy", Mode: IndexModeTable, Schema: "dst", Tables: []string{"src.t"}}
	rules := []Rule{{Schema: "shop", Tables: []string{"orders"}}}
	for _, c := range []struct {
		what   string
		cfg    Config
		stream bool
		mixed  string
	}{
		{what: "one index", cfg: Config{Indexes: []Index{index}}, stream: true},
		{what: "an index without mode", cfg: Config{Indexes: []Index{noMode}}, stream: true},
		{what: "two indexes", cfg: Config{Indexes: []Index{index, noMode}}, stream: true},
		{what: "the rules' copy", cfg: Config{Rules: rules}},
		{what: "a PostgreSQL source copied", cfg: Config{SourceKind: "postgresql", Rules: rules}},
		{what: "an index in table mode", cfg: Config{Indexes: []Index{table}}},
		{what: "rules and a table-mode index", cfg: Config{Rules: rules, Indexes: []Index{table}}},
		{what: "nothing", cfg: Config{}},
		{what: "rules and an index", cfg: Config{Rules: rules, Indexes: []Index{index}}, mixed: "the rules' copy and index orders_by_day in one link"},
		{what: "a table-mode index and an index", cfg: Config{Indexes: []Index{table, index}}, mixed: "index copy (table mode) and index orders_by_day in one link"},
	} {
		if got := c.cfg.IndexStream(); got != c.stream {
			t.Errorf("%s: IndexStream %v, want %v", c.what, got, c.stream)
		}
		err := c.cfg.CheckModes()
		switch {
		case c.mixed == "" && err != nil:
			t.Errorf("%s: refused: %v", c.what, err)
		case c.mixed != "" && (err == nil || !strings.Contains(err.Error(), c.mixed)):
			t.Errorf("%s: %v, want a refusal saying %q", c.what, err, c.mixed)
		}
		if c.mixed != "" && c.cfg.IndexStream() {
			t.Errorf("%s: a mixed link is no index stream", c.what)
		}
	}
}

// An index's sessions write out of the binary log only on a server that has one: never on an app
// written over the MySQL protocol (Manticore refuses SET sql_log_bin).
func TestTargetNoBinlog(t *testing.T) {
	for _, c := range []struct {
		engine string
		want   bool
	}{{"", true}, {"InnoDB", true}, {"aria-packed", true}, {"manticore", false}, {"clickhouse", false}, {"elasticsearch", false}} {
		cfg := Config{Indexes: []Index{{Name: "i", TargetEngine: c.engine}}}
		if got := cfg.TargetNoBinlog(); got != c.want {
			t.Errorf("%q: %v", c.engine, got)
		}
	}
	if (&Config{Indexes: []Index{{Name: "i", Mode: IndexModeTable}}}).TargetNoBinlog() {
		t.Error("a table copy keeps the binary log")
	}
}
