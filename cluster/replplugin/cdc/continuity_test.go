// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"slices"
	"testing"
)

// The reader applies last+1 only: it waits when nothing is above, stops when its next
// checkpoint is gone and later ones are there (CDC_S3_STREAM.md), never jumps.
func TestContinuityCheck(t *testing.T) {
	for _, tc := range []struct {
		what    string
		done    int64
		pending []int64
		run     []int64
		missing int64
	}{
		{"the next ones in order", 5, []int64{6, 7, 8}, []int64{6, 7, 8}, 0},
		{"nothing waiting: wait", 5, nil, nil, 0},
		{"the next one gone, later ones there: stop, needs reseed", 5, []int64{7, 8}, nil, 6},
		{"a gap after the next ones: those applied, the gap met at the next round", 5, []int64{6, 7, 9}, []int64{6, 7}, 0},
		{"a reader that never applied one starts at the stream's first", 0, []int64{3, 4}, []int64{3, 4}, 0},
		{"a first reader meets a gap after its start", 0, []int64{3, 5}, []int64{3}, 0},
	} {
		run, missing := continuous(tc.done, tc.pending, nil)
		if !slices.Equal(run, tc.run) || missing != tc.missing {
			t.Errorf("%s: run %v missing %d, want %v and %d", tc.what, run, missing, tc.run, tc.missing)
		}
	}
	// the gap met at the next round: done 7, 9 waiting
	if run, missing := continuous(7, []int64{9}, nil); run != nil || missing != 8 {
		t.Errorf("the next round: run %v missing %d, want none and 8", run, missing)
	}
	if got := (&MissingCheckpointError{Seq: 8}).Error(); got != "checkpoint 8 missing, needs reseed" {
		t.Errorf("the link's last error: %q", got)
	}
}
