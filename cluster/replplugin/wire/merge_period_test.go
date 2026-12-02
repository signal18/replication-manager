// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package wire

import "testing"

// The self-tuned merge period: the merge interval while the merges are fast, twice their average
// duration when they are slow, clamped at the maximum (behind), the maximum defaulted, capped and
// never below the minimum; a maximum equal to the minimum turns it off.
func TestMergePeriodMs(t *testing.T) {
	for _, c := range []struct {
		what     string
		min, max int
		avg      int64
		want     int64
		behind   bool
	}{
		{"fast merges: the minimum", 60000, 3600000, 1000, 60000, false},
		{"exactly half the minimum: the minimum", 60000, 3600000, 30000, 60000, false},
		{"slow merges: twice their average", 60000, 3600000, 90000, 180000, false},
		{"too slow: clamped at the maximum, behind", 60000, 600000, 400000, 600000, true},
		{"maximum unset: the default", 60000, 0, 2000000, MergeIntervalMaxDefault * 1000, true},
		{"maximum over a day: a day", 60000, 200000000, 50000000, MergeIntervalMaxCap * 1000, true},
		{"off-switch: maximum = minimum", 60000, 60000, 400000, 60000, false},
		{"maximum below the minimum: the minimum", 60000, 1000, 400000, 60000, false},
		{"merge interval 0: every round", 0, 3600000, 400000, 0, false},
	} {
		got, behind := MergePeriodMs(c.min, c.max, c.avg)
		if got != c.want || behind != c.behind {
			t.Errorf("%s: %d ms behind=%v, want %d ms behind=%v", c.what, got, behind, c.want, c.behind)
		}
	}
}

// The moving average: the first merge is its own average, the next ones move it by a quarter.
func TestMergeAvgMs(t *testing.T) {
	avg := MergeAvgMs(0, 1000)
	if avg != 1000 {
		t.Fatalf("first: %d", avg)
	}
	if avg = MergeAvgMs(avg, 5000); avg != 2000 {
		t.Fatalf("second: %d", avg)
	}
	if avg = MergeAvgMs(avg, 2000); avg != 2000 {
		t.Fatalf("steady: %d", avg)
	}
	for i := 0; i < 40; i++ {
		avg = MergeAvgMs(avg, 100)
	}
	if avg > 110 {
		t.Fatalf("converges to the recent durations: %d", avg)
	}
}
