// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"errors"
	"strings"
	"testing"

	"github.com/go-sql-driver/mysql"
	"github.com/signal18/replication-manager/plugins/monitors/rdbms"
	"github.com/signal18/replication-manager/utils/dbhelper"
)

// ColumnStore's own errors (1815) say it serves no query; another error (a table dropped since the
// dictionary was read, a timeout) is not a down engine.
func TestColumnstoreDownReason(t *testing.T) {
	if why := rdbms.ColumnstoreDownReason(&mysql.MySQLError{Number: 1815, Message: "Internal error: MCS-2033: Error occurred when calling system catalog."}); !strings.Contains(why, "MCS-2033") {
		t.Fatalf("MCS-2033 not seen: %q", why)
	}
	if why := rdbms.ColumnstoreDownReason(&mysql.MySQLError{Number: 1815, Message: "Internal error: InetStreamSocket::readToMagic: Remote is closed"}); why == "" {
		t.Fatal("a closed PrimProc not seen")
	}
	for _, err := range []error{nil, &mysql.MySQLError{Number: 1146, Message: "Table doesn't exist"}, errors.New("context deadline exceeded")} {
		if why := rdbms.ColumnstoreDownReason(err); why != "" {
			t.Fatalf("%v: %q", err, why)
		}
	}
}

// The probe reads a ColumnStore table of the dictionary, the first by name; none known, no probe.
func TestColumnstoreProbeTable(t *testing.T) {
	srv := &ServerMonitor{DictTables: dbhelper.NewTablesMap()}
	if s, tb := srv.columnstoreProbeTable(); s != "" || tb != "" {
		t.Fatalf("no table: %s.%s", s, tb)
	}
	srv.DictTables.Set("dwh.orders", &dbhelper.Table{TableSchema: "dwh", TableName: "orders", Engine: "InnoDB"})
	srv.DictTables.Set("dwh.sales_mcs", &dbhelper.Table{TableSchema: "dwh", TableName: "sales_mcs", Engine: "Columnstore"})
	srv.DictTables.Set("dwh.a_mcs", &dbhelper.Table{TableSchema: "dwh", TableName: "a_mcs", Engine: "ColumnStore"})
	if s, tb := srv.columnstoreProbeTable(); s != "dwh" || tb != "a_mcs" {
		t.Fatalf("probe table %s.%s", s, tb)
	}
}
