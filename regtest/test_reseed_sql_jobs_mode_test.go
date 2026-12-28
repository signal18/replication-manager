package regtest

import (
	"bufio"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/signal18/replication-manager/config"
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

// A restore is shown ended only when the look is clear three times in a row: a dirty look starts the count again, and a look that is never
// clear enough is reported with the last reason.
func TestSjmShownEnded(t *testing.T) {
	seq := func(answers ...string) func() string {
		i := 0
		return func() string {
			a := answers[min(i, len(answers)-1)]
			i++
			return a
		}
	}
	if why := sjmShownEnded(seq("", "", ""), 3, time.Second, time.Millisecond); why != "" {
		t.Errorf("control: three clear looks: %q", why)
	}
	// one dirty look in the middle starts the count again: two clear, one dirty, then three clear
	n := 0
	look := func() string {
		n++
		if n == 3 {
			return "a restore statement runs"
		}
		return ""
	}
	if why := sjmShownEnded(look, 3, time.Second, time.Millisecond); why != "" || n != 6 {
		t.Errorf("a dirty look must restart the count: %q after %d looks (want clear after 6)", why, n)
	}
	// never clear: reported with the reason, bounded by the window
	start := time.Now()
	why := sjmShownEnded(seq("a reseeding state is set on db2:3306"), 3, 30*time.Millisecond, time.Millisecond)
	if !strings.Contains(why, "not shown to have ended") || !strings.Contains(why, "reseeding state is set on db2") || time.Since(start) > 2*time.Second {
		t.Errorf("a look that is never clear: %q", why)
	}
	// clear twice and then out of time is not clear
	if why := sjmShownEnded(seq("", "", "x"), 3, 20*time.Millisecond, time.Millisecond); why == "" {
		t.Errorf("two clear looks are not enough")
	}
}

// The schema and backup are removed only after the restore check. Failure teardown must not cancel a reservation by task name.
func TestSjmEndOfRunWaitsForTheRestore(t *testing.T) {
	src, err := os.ReadFile("test_reseed_sql_jobs_mode.go")
	if err != nil {
		t.Fatal(err)
	}
	body := string(src)
	i := strings.Index(body, "func (r *sjmRun) endOfRun() {")
	if i < 0 {
		t.Fatal("endOfRun not found")
	}
	j := strings.Index(body[i:], "\n}\n")
	if j < 0 {
		t.Fatal("endOfRun not found")
	}
	end := body[i : i+j]
	look := strings.Index(end, "r.restoreShownEnded()")
	drop := strings.Index(end, "r.dropOwnSchema(")
	backup := strings.Index(end, "r.removeOwnBackup()")
	ret := -1
	if look >= 0 {
		if k := strings.Index(end[look:], "return\n\t}"); k >= 0 {
			ret = look + k
		}
	}
	if look < 0 || ret < 0 || drop < 0 || backup < 0 || !(look < ret && ret < drop && drop < backup) {
		t.Errorf("the look (%d), the return that keeps the fixture (%d), the drop (%d) and the backup removal (%d) are not in that order", look, ret, drop, backup)
	}
	if !strings.Contains(body, "}, 3, 2*time.Minute, time.Second)") {
		t.Error("the look must be clear three times in a row")
	}
	if !strings.Contains(body, "restoreActiveIn(r.cl)") || !strings.Contains(body, "restoreInFlight(r.r)") {
		t.Error("the look must use restoreActiveIn and restoreInFlight")
	}
	if strings.Contains(end, "JobsCancelTasks") {
		t.Error("failure teardown cannot establish reservation ownership from a task name")
	}
}

// The local explicit-ID request (C1, C3) stores the path and the tool of the requested record, and no selected_backup_id. The payloads
// here are synthetic. Anything that does not show both values of that record is refused.
func TestSjmLocalEntry(t *testing.T) {
	const path, tool = "/b/mysqldump.sql.gz", "mysqldump"
	task := func(payload string) *config.Task { return &config.Task{Payload: payload} }
	good := task(`{"backup_path":"/b/mysqldump.sql.gz","backup_type":"mysqldump","server_url":"db2:3306"}`)
	if ok, why := sjmLocalEntry(good, 7, path, tool); !ok {
		t.Errorf("the local payload of the requested record is refused: %s", why)
	}
	for _, c := range []struct {
		name               string
		entry              *config.Task
		wantPath, wantTool string
	}{
		{"missing entry", nil, path, tool},
		{"empty payload", task(""), path, tool},
		{"malformed payload", task(`{"backup_path":"/b/mysqldump.sql.gz","backup_type":"mysqldump"`), path, tool},
		{"unreadable payload", task(`{"backup_path":"/b/mysqldump.sql.gz","backup_type":"mysqldump","split_user":true}`), path, tool},
		{"missing path", task(`{"backup_type":"mysqldump"}`), path, tool},
		{"wrong path", task(`{"backup_path":"/b/other.sql.gz","backup_type":"mysqldump"}`), path, tool},
		{"missing type", task(`{"backup_path":"/b/mysqldump.sql.gz"}`), path, tool},
		{"wrong type", task(`{"backup_path":"/b/mysqldump.sql.gz","backup_type":"mydumper"}`), path, tool},
		{"selected id only", task(`{"selected_backup_id":"7"}`), path, tool},
		{"no requested record", good, "", ""},
		{"record without path", task(`{"backup_type":"mysqldump"}`), "", tool},
		{"record without tool", task(`{"backup_path":"/b/mysqldump.sql.gz"}`), path, ""},
	} {
		if ok, why := sjmLocalEntry(c.entry, 7, c.wantPath, c.wantTool); ok {
			t.Errorf("%s: accepted (%s)", c.name, why)
		}
	}
	// a failure says what was expected and what was found, and not the rest of the payload
	_, why := sjmLocalEntry(task(`{"backup_path":"/b/other","backup_type":"mydumper","server_url":"not-to-print"}`), 7, path, tool)
	for _, want := range []string{"/b/other", "mydumper", path, `"mysqldump"`, "7"} {
		if !strings.Contains(why, want) {
			t.Errorf("the reason does not name %s: %s", want, why)
		}
	}
	if strings.Contains(why, "not-to-print") {
		t.Errorf("the reason prints the payload: %s", why)
	}
}
