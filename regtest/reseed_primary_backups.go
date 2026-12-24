// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package regtest

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/signal18/replication-manager/cluster"
	"github.com/signal18/replication-manager/utils/backupmgr"
)

// The named reseed tests that take a logical backup of the primary (testReseedExplicitBackupID, testReseedExplicitBackupIDMydumper,
// testReseedSQLJobsMode) share one rule about the backup folder of the primary, because the product has one fixed artifact path per
// tool in it: a new backup of a tool replaces the last one of that tool, whoever made it, and retires its catalogue record.
//
//	start: the run goes on only when nothing of the tool is in the folder and no live catalogue record of it points into it
//	       (eidRefuseOccupied). Otherwise it refuses, before it changes anything, and lists what is there. There is no consent
//	       file, marker or flag: a state whose owner the run cannot establish is not replaced, so it is not touched.
//	end:   the run removes the backups it made, the catalogue records it attributed to its own backup jobs, and nothing else
//	       (eidRemoveOwned), and only when it started from an empty folder and its restores are shown to have ended. What it
//	       cannot remove is reported as a cleanup failure, with the reason, because the next run refuses until it is gone.

// eidReplaced is a thing a backup of the primary with the tool overwrites or retires: an artifact in the primary's backup folder (a file
// or a folder, with its size in bytes) or a live catalogue record of a backup whose file is in that folder. The backup folder and the
// artifact names are the product's: one fixed path per tool.
type eidReplaced struct {
	Kind  string `json:"kind"` // "file", "dir" or "record"
	Path  string `json:"path,omitempty"`
	Bytes int64  `json:"bytes,omitempty"`
	ID    int64  `json:"id,omitempty"`
}

func (a eidReplaced) less(b eidReplaced) bool {
	if a.Kind != b.Kind {
		return a.Kind < b.Kind
	}
	if a.Path != b.Path {
		return a.Path < b.Path
	}
	return a.ID < b.ID
}

// eidRefuseOccupied is nil when a backup of the tool would replace nothing, else why the run is refused: what is there is not the
// run's, and the run has no way to tell whose it is.
func eidRefuseOccupied(inv []eidReplaced, dir, tool string) error {
	if len(inv) == 0 {
		return nil
	}
	var parts []string
	for i, it := range inv {
		if i == 5 {
			parts = append(parts, fmt.Sprintf("and %d more", len(inv)-i))
			break
		}
		switch it.Kind {
		case "record":
			parts = append(parts, fmt.Sprintf("catalogue record %d (%s)", it.ID, it.Path))
		default:
			parts = append(parts, fmt.Sprintf("%s %s (%d bytes)", it.Kind, it.Path, it.Bytes))
		}
	}
	return fmt.Errorf("the backup folder %s of the primary already holds %d thing(s) of %s that the run's first backup would replace or retire, and the run cannot tell whose they are: %s. "+
		"Use a disposable cluster whose primary has no %s backup in that folder, or retire these yourself before the run (the run never replaces what it did not create)",
		dir, len(inv), tool, strings.Join(parts, "; "), tool)
}

// eidOwnedOps are what the end of a run reads and the one thing it writes: the catalogue now, the inventory of the folder now, the
// product's own removal of a backup by ID (cluster.DeleteBackupByID: the artifact, its metadata file and the record, the record only
// for a backup whose artifact is a newer backup's).
type eidOwnedOps struct {
	catalogue func() map[int64]*backupmgr.BackupMetadata
	inventory func() ([]eidReplaced, error)
	remove    func(id int64) error
	// busy is whether err is a refusal that passes (a verification or a discovery of the folder running): the removal is repeated, bounded
	busy func(err error) bool
	// wait is the bound of those repetitions, and step the pause between two of them
	wait, step time.Duration
}

// eidOwnedResult is what eidRemoveOwned did, for the evidence and for the report.
type eidOwnedResult struct {
	Skipped string         `json:"skipped,omitempty"` // why nothing was removed, "" when the removal ran
	Removed []int64        `json:"removed,omitempty"`
	Failed  []string       `json:"failed,omitempty"`
	Left    []eidReplaced  `json:"left,omitempty"` // what the folder still holds after, for whatever reason
	Others  []int64        `json:"records_not_the_runs,omitempty"`
	Seen    map[string]int `json:"seen,omitempty"`
}

// eidRemoveOwned removes the catalogue records of the primary that the run claimed (own: the ids of its own backup jobs, each attributed
// to its job at the time), newest first, through the product's own removal, and reads the folder again. clean is whether the run started
// from a folder it saw empty of the tool: without it nothing is removed, since what a removal reached could not be told from what was
// there before. A record that is not the run's is never removed, whatever its place in the folder. The artifacts go with the records that
// name them; a file no run-owned record accounts for is left and reported, not deleted by its name.
func eidRemoveOwned(clean bool, own map[int64]bool, primary string, ops eidOwnedOps) eidOwnedResult {
	var res eidOwnedResult
	if !clean {
		res.Skipped = "the run did not start from a backup folder it found empty of the tool: what is there now cannot be told from what was there"
		return res
	}
	cat := ops.catalogue()
	var ids []int64
	for id := range own {
		// the run claimed the record from its own backup job: it is the run's whatever server it names (a failover during the run
		// does not make it anyone else's)
		if cat[id] != nil {
			ids = append(ids, id)
		}
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] > ids[j] })
	for id, m := range cat {
		if !own[id] && m != nil && m.Source == primary && !m.Discovered {
			res.Others = append(res.Others, id)
		}
	}
	sort.Slice(res.Others, func(i, j int) bool { return res.Others[i] < res.Others[j] })
	for _, id := range ids {
		deadline := time.Now().Add(ops.wait)
		for {
			err := ops.remove(id)
			if err == nil || errors.Is(err, cluster.ErrBackupNotFound) {
				res.Removed = append(res.Removed, id)
				break
			}
			if ops.busy != nil && ops.busy(err) && time.Now().Before(deadline) {
				time.Sleep(ops.step)
				continue
			}
			res.Failed = append(res.Failed, fmt.Sprintf("record %d: %s", id, err))
			break
		}
	}
	inv, err := ops.inventory()
	if err != nil {
		res.Failed = append(res.Failed, "the backup folder could not be read after the removal: "+err.Error())
	}
	res.Left = inv
	return res
}

// eidOwnedCleanup is what the report says about a removal: the lines that make the end of the run a cleanup failure. Nothing when
// the folder holds nothing of the tool afterwards and no removal failed.
func eidOwnedCleanup(res eidOwnedResult) []string {
	var out []string
	if res.Skipped != "" {
		return []string{"the run's own backups were not removed: " + res.Skipped}
	}
	out = append(out, res.Failed...)
	if len(res.Left) > 0 {
		var left []string
		for _, it := range res.Left {
			if it.Kind == "record" {
				left = append(left, fmt.Sprintf("record %d", it.ID))
			} else {
				left = append(left, it.Path)
			}
		}
		out = append(out, "the primary's backup folder still holds "+strings.Join(left, ", ")+": the next run refuses until it is retired")
	}
	return out
}
