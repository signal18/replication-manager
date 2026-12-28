// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"strings"
	"testing"

	"github.com/go-sql-driver/mysql"
	"github.com/signal18/replication-manager/plugins/replication/wire"
	"github.com/signal18/replication-manager/utils/dbhelper"
)

// The target of an index's link: every connection opens with sql_log_bin=0 (the driver runs it at
// connect, so every path of the link is covered: apply, create, stores, a stream's mirror). The
// target of a copy and the source keep the binary log.
func TestTargetBinlogByMode(t *testing.T) {
	if dbhelper.SessionNoBinlog != "SET SESSION sql_log_bin=0" {
		t.Fatalf("SessionNoBinlog %q", dbhelper.SessionNoBinlog)
	}
	target := wire.Endpoint{Host: "child-db1", Port: 3306, User: "repman"}
	index := wire.Config{Target: target, Indexes: []wire.Index{{Name: "ix", Mode: wire.IndexModeIndex}}}
	table := wire.Config{Target: target, Indexes: []wire.Index{{Name: "cp", Mode: wire.IndexModeTable}}}
	rules := wire.Config{Target: target, Rules: []wire.Rule{{Schema: "shop"}}}
	for _, c := range []struct {
		what     string
		noBinlog bool
	}{
		{"index", index.IndexStream()},
		{"table", table.IndexStream()},
		{"rules", rules.IndexStream()},
	} {
		dsn := mysqlConfig(target, "secret", c.noBinlog).FormatDSN()
		parsed, err := mysql.ParseDSN(dsn)
		if err != nil {
			t.Fatalf("%s: %v", c.what, err)
		}
		v, set := parsed.Params[dbhelper.SessionNoBinlogVariable]
		want := c.what == "index"
		if set != want || (set && v != dbhelper.SessionNoBinlogValue) {
			t.Errorf("%s: sql_log_bin param %q (set %v), want set %v in %s", c.what, v, set, want, strings.Replace(dsn, "secret", "***", 1))
		}
	}
	// the source never: the denormalize queries read it, the binary log is not ours to change there
	if p := mysqlConfig(target, "", false).Params; len(p) != 0 {
		t.Errorf("source params %v", p)
	}
}
