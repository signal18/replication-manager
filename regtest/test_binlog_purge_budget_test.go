// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package regtest

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/signal18/replication-manager/utils/version"
)

// testBinlogPurgeBudget purges the primary's binary logs: it runs by name only. Out of the list ALL runs
// (GetTests) and out of testTargets, dispatched by name by the server, described as run by name in the
// list's comment.
func TestBinlogPurgeBudgetIsNamedOnly(t *testing.T) {
	const name, fn = "testBinlogPurgeBudget", "TestBinlogPurgeBudget"
	server, err := os.ReadFile("../server/regtest.go")
	if err != nil {
		t.Fatal(err)
	}
	list, err := os.ReadFile("regtest.go")
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(new(RegTest).GetTests(), name) {
		t.Errorf("%s must be named-only, GetTests (what ALL runs) returns it", name)
	}
	if _, ok := testTargets[name]; ok {
		t.Errorf("%s must not be in testTargets: a named-only test checks its own applicability", name)
	}
	if !strings.Contains(string(server), `test.Name == "`+name+`"`) || !strings.Contains(string(server), "regtest."+fn+"(cl, test.ConfigFile, &test)") {
		t.Errorf("server/regtest.go does not dispatch %s", name)
	}
	if !strings.Contains(string(list), "tests/actions/run/"+name) {
		t.Errorf("regtest.go does not describe %s as run by name", name)
	}
}

func binlogFiles(sizes ...uint64) []binlogFile {
	out := make([]binlogFile, len(sizes))
	for i, s := range sizes {
		out[i] = binlogFile{Name: fmt.Sprintf("bin.%06d", i+1), Size: s}
	}
	return out
}

func TestBinlogPurgeListProblem(t *testing.T) {
	if why := binlogPurgeListProblem(binlogFiles(1, 2, 3)); why != "" {
		t.Errorf("good list refused: %s", why)
	}
	named := func(names ...string) []binlogFile {
		out := make([]binlogFile, len(names))
		for i, n := range names {
			out[i] = binlogFile{Name: n, Size: 1}
		}
		return out
	}
	for name, files := range map[string][]binlogFile{
		"empty":                    nil,
		"too many files":           binlogFiles(make([]uint64, binlogPurgeMaxFiles+1)...),
		"too many bytes":           binlogFiles(binlogPurgeMaxTotal, 1),
		"a sum that would wrap":    binlogFiles(1, ^uint64(0)),
		"no number":                named("bin.index"),
		"a path":                   named("../bin.000001"),
		"not six digits":           named("bin.1"),
		"two basenames":            named("bin.000001", "log.000002"),
		"numbers not increasing":   named("bin.000002", "bin.000001"),
		"name order not by number": named("bin.999999", "bin.1000000"),
	} {
		if binlogPurgeListProblem(files) == "" {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestBinlogPurgeBoundaryExactLimitIsKept(t *testing.T) {
	// files 3..5 add up to the limit: they are kept, 1 and 2 are beyond it
	if idx, _ := binlogPurgeBoundary(binlogFiles(10, 10, 40, 30, 30), 100, 0, 1); idx != 2 {
		t.Errorf("boundary %d, want 2", idx)
	}
	// one byte more and the oldest of them goes
	if idx, _ := binlogPurgeBoundary(binlogFiles(10, 10, 40, 30, 31), 100, 0, 1); idx != 3 {
		t.Errorf("boundary %d, want 3", idx)
	}
}

func TestBinlogPurgeBoundaryUsable(t *testing.T) {
	cases := []struct {
		name   string
		files  []binlogFile
		idx    int
		usable bool
	}{
		{"three removed, both margins", binlogFiles(30, 30, 30, 40, 45), 3, true},
		{"two removed only", binlogFiles(30, 30, 40, 45), 2, false},
		{"kept sum within the margin under the limit", binlogFiles(30, 30, 30, 50, 46), 3, false},
		{"one more file within the margin over the limit", binlogFiles(30, 30, 16, 40, 45), 3, false},
		{"all fits", binlogFiles(10, 10, 10, 10), 0, false},
		{"the newest alone is over", binlogFiles(10, 10, 10, 101), 4, false},
		{"empty", nil, 0, false},
	}
	for _, c := range cases {
		idx, ok := binlogPurgeBoundary(c.files, 100, 5, binlogPurgeMinRemoved)
		if idx != c.idx || ok != c.usable {
			t.Errorf("%s: boundary %d usable %t, want %d %t", c.name, idx, ok, c.idx, c.usable)
		}
	}
}

func TestBinlogPurgeListState(t *testing.T) {
	before := []string{"a", "b", "c", "d", "e"}
	for _, c := range []struct {
		name string
		now  []string
		want binlogListState
	}{
		{"nothing removed", before, binlogListPending},
		{"one short", before[1:], binlogListPending},
		{"exact", before[2:], binlogListExact},
		{"one too many", before[3:], binlogListOver},
		{"rotated", []string{"c", "d", "e", "f"}, binlogListChanged},
		{"a gap", []string{"c", "e"}, binlogListChanged},
		{"empty", nil, binlogListChanged},
	} {
		if got := binlogPurgeListState(before, c.now, 2); got != c.want {
			t.Errorf("%s: state %d, want %d", c.name, got, c.want)
		}
	}
}

// A refused write says whether the run was disturbed (not a finding) or only unhealthy.
func TestBinlogPurgeRefusal(t *testing.T) {
	for _, c := range []struct {
		disturbance, health string
		refused, disturbed  bool
	}{
		{"", "", false, false},
		{"a failover ran", "", true, true},
		{"", "a replica is down", true, false},
		{"a failover ran", "a replica is down", true, true},
	} {
		err := binlogPurgeRefusal(c.disturbance, c.health)
		if (err != nil) != c.refused || errors.Is(err, errBinlogPurgeDisturbed) != c.disturbed {
			t.Errorf("disturbance %q, health %q: %v", c.disturbance, c.health, err)
		}
	}
}

func TestBinlogRetained(t *testing.T) {
	before := []string{"a", "b", "c", "d"}
	for file, want := range map[string]bool{"b": false, "c": true, "d": true, "z": false, "": false} {
		if got := binlogRetained(before, 2, file); got != want {
			t.Errorf("binlogRetained(%q) = %t, want %t", file, got, want)
		}
	}
}

func TestBinlogPurgeVersionApplies(t *testing.T) {
	for _, c := range []struct {
		flavor, version string
		want            bool
	}{
		{"MariaDB", "10.11.8", true},
		{"MariaDB", "11.3.2", true},
		{"MariaDB", "11.4.0", false},
		{"MariaDB", "12.0.1", false},
		{"MySQL", "8.4.3", true},
		{"Percona", "8.4.0", true},
		{"MySQL", "8.0.39", false},
		{"MySQL", "9.0.1", false},
		{"PostgreSQL", "16.2", false},
	} {
		v, _ := version.NewVersionFromString(c.flavor, c.version)
		if got := binlogPurgeVersionApplies(v); got != c.want {
			t.Errorf("%s %s: %t, want %t", c.flavor, c.version, got, c.want)
		}
	}
	if binlogPurgeVersionApplies(nil) {
		t.Error("an unknown version must not apply")
	}
}

func TestBinlogPurgeVariablesSkip(t *testing.T) {
	good := map[string]string{"log_bin": "ON", "expire_logs_days": "0.000000", "max_binlog_size": "1073741824", "max_allowed_packet": "16777216"}
	if why := binlogPurgeVariablesSkip(good); why != "" {
		t.Errorf("good settings refused: %s", why)
	}
	for k, v := range map[string]string{
		"log_bin":                    "OFF",
		"expire_logs_days":           "0.500000",
		"binlog_expire_logs_seconds": "3600",
		"binlog_space_limit":         "1073741824",
		"max_binlog_size":            "104857600",
		"max_allowed_packet":         "1048576",
	} {
		vars := maps.Clone(good)
		vars[k] = v
		if binlogPurgeVariablesSkip(vars) == "" {
			t.Errorf("%s=%s accepted", k, v)
		}
	}
}
