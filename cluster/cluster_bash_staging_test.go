// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"testing"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/plugins/monitors/rdbms"
	"github.com/signal18/replication-manager/utils/version"
)

// #2544: the staging switch of the state-change hook sets read_only on the old staging server and
// read_write on the new one on the active only; outside split brain a standby writes nothing. Both
// monitors record the new staging server.
func TestStagingSwitchWritesOnTheActiveOnly(t *testing.T) {
	for _, status := range []string{ConstMonitorActif, ConstMonitorStandby} {
		t.Run(status, func(t *testing.T) {
			c := &Cluster{Name: "lab", Status: status, Conf: &config.Config{}, IsRefreshStaging: true, IsNeedStagingChange: true}
			mariadb := &version.Version{Flavor: "MariaDB", Major: 11, Minor: 4, Release: 5}
			oldDB, oldMock, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			defer oldDB.Close()
			newDB, newMock, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			defer newDB.Close()
			oldStaging := &ServerMonitor{Observation: rdbms.Observation{DBVersion: mariadb}, URL: "db1:3306", ClusterGroup: c, Conn: sqlx.NewDb(oldDB, "sqlmock")}
			newStaging := &ServerMonitor{Observation: rdbms.Observation{DBVersion: mariadb}, URL: "db2:3306", ClusterGroup: c, Conn: sqlx.NewDb(newDB, "sqlmock"), HaveReadOnly: true}
			c.StagingServer = oldStaging
			oldMock.ExpectExec("SET GLOBAL read_only=1").WillReturnResult(sqlmock.NewResult(0, 0))
			newMock.ExpectExec("SET GLOBAL read_only=0").WillReturnResult(sqlmock.NewResult(0, 0))

			c.BashScriptDbServersChangeState(newStaging, stateUnconn, stateSlave)

			if c.StagingServer != newStaging || c.IsNeedStagingChange {
				t.Fatalf("both monitors record the new staging server: staging %v, change still needed %t", c.StagingServer.URL, c.IsNeedStagingChange)
			}
			oldErr, newErr := oldMock.ExpectationsWereMet(), newMock.ExpectationsWereMet()
			if status == ConstMonitorActif && (oldErr != nil || newErr != nil) {
				t.Fatalf("the active sets read_only on the old staging server and read_write on the new one: %v / %v", oldErr, newErr)
			}
			if status == ConstMonitorStandby && (oldErr == nil || newErr == nil) {
				t.Fatalf("a standby writes nothing: the old staging server got read_only %t, the new one read_write %t", oldErr == nil, newErr == nil)
			}
		})
	}
}
