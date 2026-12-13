// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"database/sql"
	"encoding/json"
	"strings"
	"testing"

	"github.com/signal18/replication-manager/utils/dbhelper"
)

// A capture file keeps no password literal (law F10): the replica error quoting a CREATE USER,
// the processlist and the InnoDB status are masked before the file is written.
func TestServerCaptureMaskSecrets(t *testing.T) {
	secrets := []string{"Xq7kIn9ZpL", "S3cr3tAS", "Pw0ld99", "RunPw42", "InnoPw77"}
	c := serverCapture{
		SlaveSatus: []dbhelper.SlaveStatus{{
			LastSQLError: sql.NullString{Valid: true, String: "Error 'Operation CREATE USER failed for 'app'@'%'' on query. Default database: ''. Query: 'CREATE USER 'app'@'%' IDENTIFIED BY 'Xq7kIn9ZpL''"},
			LastIOError:  sql.NullString{Valid: true, String: "Query: 'CREATE USER 'u2'@'%' IDENTIFIED WITH 'mysql_native_password' AS 'S3cr3tAS''; SET PASSWORD FOR 'u3' = PASSWORD('Pw0ld99')"},
		}},
		ProcessList:  []dbhelper.Processlist{{Info: sql.NullString{Valid: true, String: "ALTER USER 'u4'@'%' IDENTIFIED BY 'RunPw42'"}}},
		InnoDBStatus: "---TRANSACTION 1, ACTIVE 0 sec\nMySQL thread id 9, query id 3 localhost root\nGRANT ALL ON *.* TO 'u5'@'%' IDENTIFIED BY 'InnoPw77'\n",
	}
	c.maskSecrets()
	out, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range secrets {
		if strings.Contains(string(out), s) {
			t.Fatalf("capture file keeps %q: %s", s, out)
		}
	}
	if !strings.Contains(c.SlaveSatus[0].LastSQLError.String, "CREATE USER 'app'@'%' IDENTIFIED BY '*****'") {
		t.Fatalf("the statement is kept, its password masked: %q", c.SlaveSatus[0].LastSQLError.String)
	}
}
