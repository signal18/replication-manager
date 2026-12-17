// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package dbhelper

import (
	"strings"
	"testing"
)

// The DDL capture a CDC feed installs on a client's PostgreSQL is the log part only: never the
// subscriber's apply trigger, never the SUPERUSER role, never a change of a role's defaults. The
// native install is the capture and the apply, each statement once, not logged itself. PostgreSQL
// only (T23: these objects exist on PostgreSQL alone).
func TestPostgresDDLCaptureSplit(t *testing.T) {
	capture := PostgresDDLCaptureSQL()
	for _, never := range []string{"apply_ddl", "CREATE ROLE", "ALTER ROLE", "ENABLE ALWAYS TRIGGER"} {
		if strings.Contains(capture, never) {
			t.Errorf("the capture holds %q", never)
		}
	}
	for _, must := range []string{"CREATE TABLE IF NOT EXISTS replication_manager_schema.ddl_log", "CREATE EVENT TRIGGER " + PostgresDDLTrigger, "CREATE EVENT TRIGGER " + PostgresDDLTriggerOnDrops, "rolname = 'replication_manager'", "pg_subscription_rel sr WHERE sr.srrelid = to_regclass('replication_manager_schema.ddl_log')"} {
		if !strings.Contains(capture, must) {
			t.Errorf("the capture lacks %q", must)
		}
	}
	if !strings.HasPrefix(capture, "SET replication_manager.applying_ddl = on;") || !strings.HasSuffix(capture, "RESET replication_manager.applying_ddl;\n") {
		t.Error("the capture install is logged as a DDL itself")
	}
	if postgresDDLReplicationInstall != postgresDDLNotLogged+postgresDDLCaptureInstall+postgresDDLApplyInstall+postgresDDLLoggedAgain || strings.Count(postgresDDLReplicationInstall, "\nCREATE EVENT TRIGGER ") != 2 {
		t.Error("the native install is not the capture plus the apply")
	}
	// a setting turned off disables, never drops; only the explicit removal drops
	for _, on := range []bool{true, false} {
		q := PostgresSetDDLCaptureEnabledSQL(on)
		want, never := "ENABLE", "DISABLE"
		if !on {
			want, never = "DISABLE", "ENABLE"
		}
		if !strings.Contains(q, "ALTER EVENT TRIGGER %I "+want) || strings.Contains(q, never+"'") || strings.Contains(q, "DROP") || !strings.Contains(q, PostgresDDLTrigger) || !strings.Contains(q, PostgresDDLTriggerOnDrops) {
			t.Errorf("enabled=%v: %s", on, q)
		}
	}
	if q := PostgresDropDDLCaptureSQL(); len(q) != 5 || !strings.HasSuffix(q[4], "RESTRICT") {
		t.Errorf("removal: %v", q)
	}
}
