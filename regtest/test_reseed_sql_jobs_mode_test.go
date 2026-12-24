package regtest

import (
	"bufio"
	"os"
	"strings"
	"testing"
)

// The pure parts of testReseedSQLJobsMode: the run itself needs a lab cluster and is not run by these tests.

func TestSjmClass(t *testing.T) {
	cases := []struct {
		setup, fail, clean []string
		want               string
	}{
		{nil, nil, nil, "PASS"},
		{[]string{"x"}, []string{"y"}, []string{"z"}, "SETUP_INVALID"},
		{nil, []string{"y"}, []string{"z"}, "ASSERTION_FAILED"},
		{nil, nil, []string{"z"}, "CLEANUP_FAILED"},
	}
	for _, c := range cases {
		if got := sjmClass(c.setup, c.fail, c.clean); got != c.want {
			t.Errorf("sjmClass(%v,%v,%v) = %s, want %s", c.setup, c.fail, c.clean, got, c.want)
		}
	}
}

func TestSjmRowsAndOpen(t *testing.T) {
	rows := sjmRows([]map[string]string{
		{"id": "4", "done": "1", "state": "5", "result": "cancelled by user"},
		{"id": "7", "done": "0", "state": "0", "result": ""},
	})
	if len(rows) != 2 || rows[0].ID != 4 || rows[0].State != 5 || rows[0].Result != "cancelled by user" || rows[1].Done != 0 {
		t.Fatalf("rows: %+v", rows)
	}
	if sjmOpen(rows) != 1 || sjmOpen(rows[:1]) != 0 || sjmOpen(nil) != 0 {
		t.Errorf("open rows counted wrong: %d %d %d", sjmOpen(rows), sjmOpen(rows[:1]), sjmOpen(nil))
	}
}

func TestSjmDumpHoldsJobsSchema(t *testing.T) {
	for _, c := range []struct {
		dump string
		want bool
	}{
		{"CREATE DATABASE `reseedtest`;\nINSERT INTO t VALUES (1);\n", false},
		{"CREATE DATABASE `replication_manager_schema`;\n", true},
	} {
		got, err := sjmReaderHoldsJobsSchema(bufio.NewReader(strings.NewReader(c.dump)))
		if err != nil || got != c.want {
			t.Errorf("%q: %v %v, want %v", c.dump, got, err, c.want)
		}
	}
	if _, err := sjmDumpHoldsJobsSchema("/nonexistent/dump.sql.gz"); err == nil {
		t.Errorf("a missing dump must be an error, not 'does not hold'")
	}
}

// The test is dispatched by name, documented next to the others, and is not in the list that ALL runs.
func TestSjmIsNamedOnly(t *testing.T) {
	srv, err := os.ReadFile("../server/regtest.go")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(srv), `test.Name == "testReseedSQLJobsMode"`) {
		t.Error("testReseedSQLJobsMode is not dispatched by server/regtest.go")
	}
	reg, err := os.ReadFile("regtest.go")
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(reg), `"testReseedSQLJobsMode"`); n != 0 {
		t.Errorf("testReseedSQLJobsMode appears %d time(s) as a quoted name in regtest.go: the list that ALL runs", n)
	}
	if !strings.Contains(string(reg), "testReseedSQLJobsMode (#2398") {
		t.Error("testReseedSQLJobsMode is not documented in regtest.go")
	}
}
