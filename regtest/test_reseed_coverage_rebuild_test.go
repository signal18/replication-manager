// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package regtest

import (
	"os"
	"slices"
	"strings"
	"testing"
)

func TestReseedCoverageAfterRebuildIsNamedOnly(t *testing.T) {
	const name, fn = "testReseedCoverageAfterRebuild", "TestReseedCoverageAfterRebuild"
	server, err := os.ReadFile("../server/regtest.go")
	if err != nil {
		t.Fatal(err)
	}
	list, err := os.ReadFile("regtest.go")
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(new(RegTest).GetTests(), name) {
		t.Errorf("%s must not be listed by GetTests (ALL)", name)
	}
	if _, ok := testTargets[name]; ok {
		t.Errorf("%s must not be in testTargets", name)
	}
	if !strings.Contains(string(server), `test.Name == "`+name+`"`) || !strings.Contains(string(server), "regtest."+fn+"(cl, test.ConfigFile, &test)") {
		t.Errorf("server/regtest.go does not dispatch %s", name)
	}
	if !strings.Contains(string(list), "tests/actions/run/"+name) {
		t.Errorf("regtest.go does not describe %s as run by name", name)
	}
}

func TestReseedCoverageAfterRebuildLegacyOracle(t *testing.T) {
	const backup = "0-59967083-4"
	for _, c := range []struct {
		name, backup, list, state string
		known, want               bool
	}{
		{"observed reset", backup, "", "0-59967083-8", true, true},
		{"ordinary transaction before promotion", backup, "", "0-10859338-7,0-59967083-8", true, true},
		{"new backup", "0-59967083-8", "", "0-59967083-8", true, true},
		{"boundary reached", backup, "0-10859338-4", "0-59967083-8", true, true},
		{"boundary missed", backup, "0-10859338-5", "0-59967083-8", true, false},
		{"missing pair", backup, "", "0-10859338-7", true, false},
		{"backup ahead", backup, "", "0-59967083-3", true, false},
		{"unreadable list", backup, "", "0-59967083-8", false, false},
		{"malformed state", backup, "", "0-59967083-8,1-9", true, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := rebuildLegacyCovers(c.backup, c.list, c.state, c.known); got != c.want {
				t.Fatalf("legacy verdict=%t want %t", got, c.want)
			}
		})
	}
}

func TestReseedCoverageAfterRebuildObservedWrite(t *testing.T) {
	for _, tc := range []struct {
		name, before, after, want string
	}{
		{"only fixture domain changed", "0-7-5,1-8-4", "1-8-4,0-9-6", "0-9-6"},
		{"first write", "", "0-9-6", "0-9-6"},
		{"no change", "0-9-5", "0-9-5", ""},
		{"wrong server", "0-9-5", "0-7-6", ""},
		{"additional write", "0-9-5,1-8-3", "0-9-6,1-8-4", ""},
		{"domain disappeared", "0-9-5,1-8-3", "0-9-6", ""},
		{"malformed observation", "0-9-5", "0-9-", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := rebuildNewGTID(tc.before, tc.after, 9)
			if ok != (tc.want != "") || (ok && got != tc.want) {
				t.Fatalf("%q %t, want %q", got, ok, tc.want)
			}
		})
	}
}

func TestReseedCoverageAfterRebuildSharedReason(t *testing.T) {
	const first, backup, file = "0-22-7", "0-11-4", "bin.000001"
	const variant = "was written by another server"
	good := "the " + rebuildFirstReason + " " + first + " in " + file + " " + variant + " after " + backup
	for _, tc := range []struct {
		name, message string
		want          bool
	}{
		{"shared observation", good, true},
		{"own event mentioned", good + "; " + rebuildOwnReason, false},
		{"replica identity unavailable", good + "; the replica's own server_id could not be read", false},
		{"wrong log", strings.Replace(good, file, "bin.000002", 1), false},
		{"different decision", strings.Replace(good, variant, "what lies between cannot be shown", 1), false},
		{"wrong backup", strings.Replace(good, backup, "0-11-8", 1), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := rebuildSharedReason(tc.message, backup, first, file, variant); got != tc.want {
				t.Fatalf("matched=%t, want %t: %q", got, tc.want, tc.message)
			}
		})
	}
}
