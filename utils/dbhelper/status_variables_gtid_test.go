// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package dbhelper

import (
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/utils/version"
)

// The variables read of a monitored database server returns the complete GTID_EXECUTED: the variables table cuts it at its column
// width (varchar(1024)). These tests pin what stays as it was (the statement every other caller runs, byte for byte), what
// changes (the value expression of the one row, for the one caller that chooses it, on the engines that have the variable) and how
// the reader answers; a real database proves the value itself (TestGetServerVariablesCompleteGTIDExecuted).

// The statements GetVariablesCase ran before this change, copied as text.
const (
	legacyVariablesUpper = "SELECT /*replication-manager*/ UPPER(Variable_name) AS variable_name, UPPER(Variable_Value) AS value FROM %s.global_variables"
	legacyVariablesLower = "SELECT /*replication-manager*/ UPPER(Variable_name) AS variable_name, Variable_Value AS value FROM %s.global_variables"
	caseUpper            = "SELECT /*replication-manager*/ UPPER(Variable_name) AS variable_name, UPPER(CASE WHEN UPPER(Variable_name) = 'GTID_EXECUTED' THEN @@GLOBAL.gtid_executed ELSE Variable_Value END) AS value FROM %s.global_variables"
	caseLower            = "SELECT /*replication-manager*/ UPPER(Variable_name) AS variable_name, CASE WHEN UPPER(Variable_name) = 'GTID_EXECUTED' THEN @@GLOBAL.gtid_executed ELSE Variable_Value END AS value FROM %s.global_variables"
)

func gtidTestVersion(flavor string, major, minor, release int) *version.Version {
	return &version.Version{Flavor: flavor, Major: major, Minor: minor, Release: release}
}

func TestVariablesQueryScope(t *testing.T) {
	cases := []struct {
		name   string
		ver    *version.Version
		source string
		server string // statement of the server reader: "legacy" or "case"
	}{
		{"MySQL 5.7", gtidTestVersion("MySQL", 5, 7, 44), "performance_schema", "case"},
		{"MySQL 8.0", gtidTestVersion("MySQL", 8, 0, 46), "performance_schema", "case"},
		{"MySQL 8.4", gtidTestVersion("MySQL", 8, 4, 13), "performance_schema", "case"},
		{"MySQL 9.1", gtidTestVersion("MySQL", 9, 1, 0), "performance_schema", "case"},
		{"Percona 8.0", gtidTestVersion("Percona", 8, 0, 46), "performance_schema", "case"},
		{"Percona 8.4", gtidTestVersion("Percona", 8, 4, 11), "performance_schema", "case"},
		// before 5.7 the variables come from information_schema: unchanged
		{"MySQL 5.6", gtidTestVersion("MySQL", 5, 6, 51), "information_schema", "legacy"},
		// no gtid_executed variable (error 1193): unchanged
		{"MariaDB 10.6", gtidTestVersion("MariaDB", 10, 6, 20), "information_schema", "legacy"},
		{"MariaDB 11.8", gtidTestVersion("MariaDB", 11, 8, 9), "information_schema", "legacy"},
		{"unknown flavor", &version.Version{}, "information_schema", "legacy"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			// the caller that does not choose the server reader gets the legacy statement, whatever the engine
			if got, want := variablesQuery(c.source, c.ver, "UPPER", false), fmt.Sprintf(legacyVariablesUpper, c.source); got != want {
				t.Errorf("GetVariables statement changed:\n got  %s\n want %s", got, want)
			}
			if got, want := variablesQuery(c.source, c.ver, "LOWER", false), fmt.Sprintf(legacyVariablesLower, c.source); got != want {
				t.Errorf("GetVariablesCase LOWER statement changed:\n got  %s\n want %s", got, want)
			}
			wantU, wantL := fmt.Sprintf(legacyVariablesUpper, c.source), fmt.Sprintf(legacyVariablesLower, c.source)
			if c.server == "case" {
				wantU, wantL = fmt.Sprintf(caseUpper, c.source), fmt.Sprintf(caseLower, c.source)
			}
			if got := variablesQuery(c.source, c.ver, "UPPER", true); got != wantU {
				t.Errorf("server reader UPPER:\n got  %s\n want %s", got, wantU)
			}
			if got := variablesQuery(c.source, c.ver, "LOWER", true); got != wantL {
				t.Errorf("server reader LOWER:\n got  %s\n want %s", got, wantL)
			}
		})
	}
}

// PostgreSQL keeps its own statement, whichever reader asks: the server reader changes nothing there.
func TestServerVariablesPostgreSQLUnchanged(t *testing.T) {
	ver := gtidTestVersion("PostgreSQL", 16, 4, 0)
	for _, vcase := range []string{"UPPER", "LOWER"} {
		var statements [2]string
		for i, server := range []bool{false, true} {
			db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
			if err != nil {
				t.Fatal(err)
			}
			mock.ExpectQuery("pg_catalog.pg_settings").WillReturnRows(sqlmock.NewRows([]string{"variable_name", "value"}).AddRow("SERVER_ID", "1"))
			var q string
			if server {
				_, q, err = GetServerVariablesCase(sqlx.NewDb(db, "mysql"), ver, vcase)
			} else {
				_, q, err = GetVariablesCase(sqlx.NewDb(db, "mysql"), ver, vcase)
			}
			if err != nil {
				t.Fatalf("%s server=%v: %v", vcase, server, err)
			}
			statements[i] = q
			if strings.Contains(q, "gtid_executed") || strings.Contains(q, "@@") {
				t.Errorf("PostgreSQL statement mentions the MySQL variable: %s", q)
			}
			db.Close()
		}
		if statements[0] != statements[1] {
			t.Errorf("%s: PostgreSQL statement differs between the readers:\n %s\n %s", vcase, statements[0], statements[1])
		}
	}
}

// longGTIDSet is a gtid_executed longer than the variables table's column: n UUIDs of contiguous ranges, newline-separated as
// MySQL prints it (n = 40 gives 1,678 characters).
func longGTIDSet(n int, lower bool) string {
	var parts []string
	for i := 1; i <= n; i++ {
		parts = append(parts, fmt.Sprintf("%08x-aaaa-4bbb-8ccc-%012x:1-3", 0x1000+i, i))
	}
	s := strings.Join(parts, ",\n")
	if !lower {
		s = strings.ToUpper(s)
	}
	return s
}

func TestGetServerVariablesCaseReader(t *testing.T) {
	ver := gtidTestVersion("MySQL", 8, 4, 13)
	long := longGTIDSet(40, false)
	if len(long) <= 1024 {
		t.Fatalf("fixture is not longer than the column: %d", len(long))
	}
	rows := func(gtid string) *sqlmock.Rows {
		return sqlmock.NewRows([]string{"variable_name", "value"}).AddRow("SERVER_ID", "1").AddRow("GTID_EXECUTED", gtid).AddRow("GTID_MODE", "ON")
	}
	for _, c := range []struct{ name, vcase, stmt, gtid string }{
		{"long UPPER", "UPPER", caseUpper, long},
		{"long LOWER", "LOWER", caseLower, strings.ToLower(long)},
		{"short UPPER", "UPPER", caseUpper, longGTIDSet(3, false)},
		{"short LOWER", "LOWER", caseLower, longGTIDSet(3, true)},
		{"empty", "UPPER", caseUpper, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			// exactly one statement: the value comes with the variables, not from a second read
			mock.ExpectQuery(fmt.Sprintf(c.stmt, "performance_schema")).WillReturnRows(rows(c.gtid))
			vars, q, err := GetServerVariablesCase(sqlx.NewDb(db, "mysql"), ver, c.vcase)
			if err != nil {
				t.Fatal(err)
			}
			if q != fmt.Sprintf(c.stmt, "performance_schema") {
				t.Errorf("statement returned for the log: %s", q)
			}
			if got := vars["GTID_EXECUTED"]; got != c.gtid {
				t.Errorf("GTID_EXECUTED: got %d chars, want %d", len(got), len(c.gtid))
			}
			if vars["SERVER_ID"] != "1" || vars["GTID_MODE"] != "ON" {
				t.Errorf("an unrelated variable changed: %v", vars)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Error(err)
			}
		})
	}
	t.Run("GetServerVariables is the UPPER form", func(t *testing.T) {
		db, mock, _ := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
		defer db.Close()
		mock.ExpectQuery(fmt.Sprintf(caseUpper, "performance_schema")).WillReturnRows(rows(long))
		vars, _, err := GetServerVariables(sqlx.NewDb(db, "mysql"), ver)
		if err != nil || vars["GTID_EXECUTED"] != long {
			t.Fatalf("err=%v len=%d", err, len(vars["GTID_EXECUTED"]))
		}
	})
	t.Run("the other readers still run the legacy statement", func(t *testing.T) {
		for _, vcase := range []string{"UPPER", "LOWER"} {
			db, mock, _ := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
			legacy := legacyVariablesUpper
			if vcase == "LOWER" {
				legacy = legacyVariablesLower
			}
			mock.ExpectQuery(fmt.Sprintf(legacy, "performance_schema")).WillReturnRows(rows(long[:1024]))
			if _, _, err := GetVariablesCase(sqlx.NewDb(db, "mysql"), ver, vcase); err != nil {
				t.Errorf("%s: %v", vcase, err)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Errorf("%s: %v", vcase, err)
			}
			db.Close()
		}
	})
}

// The outcomes of the server read, which the monitor tells apart: a set (non-empty, or legitimately empty: the variable exists with an
// empty value when no GTID was ever executed), a missing row without error, and an error. An error carries no GTID_EXECUTED, whatever the
// stream had delivered before it: the set of a read that did not complete was not acquired. The rows before the failure are returned, as
// the reader always did.
func TestGetServerVariablesCaseAcquisition(t *testing.T) {
	ver := gtidTestVersion("MySQL", 8, 4, 13)
	long := longGTIDSet(40, false)
	boom := errors.New("read failed")
	// SERVER_ID, SERVER_UUID, GTID_EXECUTED, GTID_MODE, in this order; fail picks where the read breaks
	build := func(gtid *string, fail string) *sqlmock.Rows {
		r := sqlmock.NewRows([]string{"variable_name", "value"}).AddRow("SERVER_ID", "1").AddRow("SERVER_UUID", "U")
		if gtid != nil {
			r.AddRow("GTID_EXECUTED", *gtid)
		}
		if fail == "scan-after" {
			r.AddRow("GTID_MODE", nil) // NULL into a string: the Scan fails after the GTID row
		} else {
			r.AddRow("GTID_MODE", "ON")
		}
		switch fail {
		case "stream-before":
			r.RowError(1, boom) // after SERVER_ID, before the GTID row
		case "stream-after":
			r.RowError(3, boom) // after the GTID row
		case "scan-before":
			r = sqlmock.NewRows([]string{"variable_name", "value"}).AddRow("SERVER_ID", nil).AddRow("GTID_EXECUTED", long)
		}
		return r
	}
	empty := ""
	for _, c := range []struct {
		name    string
		gtid    *string
		fail    string
		want    string // "" = the key must be absent
		present bool
		err     bool
	}{
		{"non-empty set", &long, "", long, true, false},
		{"legitimately empty set", &empty, "", "", true, false},
		{"missing row, no error", nil, "", "", false, false},
		{"stream fails before the GTID row", &long, "stream-before", "", false, true},
		{"stream fails after the GTID row", &long, "stream-after", "", false, true},
		{"scan fails before the GTID row", &long, "scan-before", "", false, true},
		{"scan fails after the GTID row", &long, "scan-after", "", false, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			db, mock, _ := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
			defer db.Close()
			mock.ExpectQuery(fmt.Sprintf(caseUpper, "performance_schema")).WillReturnRows(build(c.gtid, c.fail))
			vars, _, err := GetServerVariables(sqlx.NewDb(db, "mysql"), ver)
			if (err != nil) != c.err {
				t.Fatalf("err = %v, want error %v", err, c.err)
			}
			got, ok := vars["GTID_EXECUTED"]
			if ok != c.present || got != c.want {
				t.Errorf("GTID_EXECUTED present=%v (%d chars), want present=%v (%d chars)", ok, len(got), c.present, len(c.want))
			}
			if c.fail == "stream-before" || c.fail == "stream-after" || c.fail == "scan-after" {
				if vars["SERVER_ID"] != "1" {
					t.Errorf("the rows read before the failure were dropped: %v", vars)
				}
			}
		})
	}
	t.Run("query fails", func(t *testing.T) {
		db, mock, _ := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
		defer db.Close()
		mock.ExpectQuery(fmt.Sprintf(caseUpper, "performance_schema")).WillReturnError(boom)
		vars, _, err := GetServerVariables(sqlx.NewDb(db, "mysql"), ver)
		if !errors.Is(err, boom) || len(vars) != 0 {
			t.Fatalf("err = %v, %d variables", err, len(vars))
		}
	})

	// Everything but the checked server path reads as it always did: a stream that breaks after rows is not reported (rows.Err() was
	// never looked at) and the rows read are returned, the GTID_EXECUTED row included; a Scan failure returns the rows read before it.
	t.Run("the legacy reader is unchanged", func(t *testing.T) {
		db, mock, _ := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
		defer db.Close()
		mock.ExpectQuery(fmt.Sprintf(legacyVariablesUpper, "performance_schema")).WillReturnRows(build(&long, "stream-after"))
		vars, _, err := GetVariablesCase(sqlx.NewDb(db, "mysql"), ver, "UPPER")
		if err != nil || vars["GTID_EXECUTED"] != long {
			t.Errorf("stream failure through the legacy reader: err=%v, GTID_EXECUTED %d chars", err, len(vars["GTID_EXECUTED"]))
		}
		mock.ExpectQuery(fmt.Sprintf(legacyVariablesUpper, "performance_schema")).WillReturnRows(build(&long, "scan-after"))
		vars, _, err = GetVariablesCase(sqlx.NewDb(db, "mysql"), ver, "UPPER")
		if err == nil || vars["GTID_EXECUTED"] != long {
			t.Errorf("scan failure through the legacy reader: err=%v, GTID_EXECUTED %d chars", err, len(vars["GTID_EXECUTED"]))
		}
	})
	for _, c := range []struct {
		name string
		ver  *version.Version
		src  string
	}{{"MariaDB", gtidTestVersion("MariaDB", 11, 8, 9), "information_schema"}, {"MySQL 5.6", gtidTestVersion("MySQL", 5, 6, 51), "information_schema"}} {
		t.Run("the server reader is unchanged on "+c.name, func(t *testing.T) {
			db, mock, _ := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
			defer db.Close()
			mock.ExpectQuery(fmt.Sprintf(legacyVariablesUpper, c.src)).WillReturnRows(build(&long, "stream-after"))
			vars, _, err := GetServerVariables(sqlx.NewDb(db, "mysql"), c.ver)
			if err != nil || vars["GTID_EXECUTED"] != long {
				t.Errorf("err=%v, GTID_EXECUTED %d chars: the reader of an engine without the checked path changed", err, len(vars["GTID_EXECUTED"]))
			}
		})
	}
}

// A real server: the legacy reader returns the first 1,024 characters, the server reader the complete set, and nothing else
// changes. It adds GTIDs to the server it runs on (a UUID per group, explicit GTID_NEXT), so it runs only on a disposable
// database: TEST_DB_DSN and TEST_DB_GTID_HISTORY=1. Skipped otherwise, like the other database tests.
func TestGetServerVariablesCompleteGTIDExecuted(t *testing.T) {
	if os.Getenv("TEST_DB_GTID_HISTORY") != "1" {
		t.Skip("set TEST_DB_GTID_HISTORY=1 with TEST_DB_DSN on a disposable MySQL/Percona server: the test adds GTIDs to it")
	}
	db := setupTestDB(t)
	defer db.Close()
	ver, _, err := GetDBVersion(db)
	if err != nil || !ver.IsMySQLOrPerconaGreater57() {
		t.Skipf("MySQL/Percona 5.7+ only (version %v, err %v)", ver, err)
	}
	conn, err := db.Connx(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	// a history longer than the column: contiguous ranges of many UUIDs, then one UUID of fragmented intervals
	for i := 1; i <= 45; i++ {
		for n := 1; n <= 3; n++ {
			for _, s := range []string{fmt.Sprintf("SET @@SESSION.GTID_NEXT='%08x-dddd-4ddd-8ddd-%012x:%d'", 0x2000+i, i, n), "BEGIN", "COMMIT"} {
				if _, err := conn.ExecContext(t.Context(), s); err != nil {
					t.Skipf("cannot build a GTID history (gtid_mode OFF or no privilege): %v", err)
				}
			}
		}
	}
	for k := 1; k <= 30; k++ {
		for _, s := range []string{fmt.Sprintf("SET @@SESSION.GTID_NEXT='%08x-dddd-4ddd-8ddd-%012x:%d'", 0x2fff, 0x2fff, 2*k), "BEGIN", "COMMIT"} {
			if _, err := conn.ExecContext(t.Context(), s); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := conn.ExecContext(t.Context(), "SET @@SESSION.GTID_NEXT='AUTOMATIC'"); err != nil {
		t.Fatal(err)
	}

	var complete string
	if err := db.QueryRowx("SELECT @@GLOBAL.gtid_executed").Scan(&complete); err != nil {
		t.Fatal(err)
	}
	if len(complete) <= 1024 {
		t.Fatalf("the history is not longer than the column: %d", len(complete))
	}
	legacy, _, err := GetVariables(db, ver)
	if err != nil {
		t.Fatal(err)
	}
	if got := legacy["GTID_EXECUTED"]; len(got) != 1024 || !strings.HasPrefix(strings.ToUpper(complete), got) {
		t.Errorf("the legacy reader was expected to return the first 1,024 characters: %d", len(got))
	}
	server, _, err := GetServerVariables(db, ver)
	if err != nil {
		t.Fatal(err)
	}
	if server["GTID_EXECUTED"] != strings.ToUpper(complete) {
		t.Errorf("server reader UPPER: %d chars, want %d", len(server["GTID_EXECUTED"]), len(complete))
	}
	lower, _, err := GetServerVariablesCase(db, ver, "LOWER")
	if err != nil {
		t.Fatal(err)
	}
	if lower["GTID_EXECUTED"] != complete {
		t.Errorf("server reader, case kept: %d chars, want %d", len(lower["GTID_EXECUTED"]), len(complete))
	}
	// every other variable is what the legacy reader returns, same rows
	legacyLower, _, _ := GetVariablesCase(db, ver, "LOWER")
	if len(server) != len(legacy) || len(lower) != len(legacyLower) {
		t.Errorf("row count changed: %d/%d vs %d/%d", len(server), len(lower), len(legacy), len(legacyLower))
	}
	volatile := regexp.MustCompile(`^(GTID_EXECUTED|TIMESTAMP|PSEUDO_THREAD_ID|LAST_INSERT_ID|INSERT_ID|IDENTITY|RAND_SEED[12]|GTID_PURGED)$`)
	for k, v := range legacy {
		if !volatile.MatchString(k) && server[k] != v {
			t.Errorf("variable %s differs: %q vs %q", k, server[k], v)
		}
	}
}
