// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// What the job reports about the removal of its staging directory is what was observed afterwards:
// removed, still there, or not known. Each combination of what the removal returns and what the
// directory is afterwards is a case of its own. The removal and the stat after it are replaced by the
// seams removeAllStagedWork and lstatStagedWork, so that a combination a host can not be made to produce
// (a stat that fails with another error) is still established; a seam never decides the outcome, it only
// stands for what the filesystem answered.

func TestRemoveJobStagedWork_ReportsRemovalOnlyWhenItIsEstablished(t *testing.T) {
	realRemoval := func(path string) error { return os.RemoveAll(path) }
	statDenied := func(path string) (os.FileInfo, error) {
		return nil, &fs.PathError{Op: "lstat", Path: path, Err: syscall.EACCES}
	}
	cases := []struct {
		name         string
		removal      func(path string) error                // replaces os.RemoveAll
		stat         func(path string) (os.FileInfo, error) // replaces the stat after it; nil: the real one
		absentBefore bool
		reported     string   // the log line that says what happened ("" none)
		logs         []string // also in the log
		notLogged    []string
		gone         bool // the directory is not there at the end
		registered   bool // the directory is still registered in use at the end
		removalCalls int
	}{
		{
			name: "1. removal returns nil and the stat after it says the directory does not exist", removal: realRemoval,
			reported: "Removed the staged copy", notLogged: []string{"could not be removed", "could not be confirmed"},
			gone: true, registered: false, removalCalls: 1,
		},
		{
			name: "2. removal returns nil but the directory is still there", removal: func(string) error { return nil },
			reported: "could not be removed", logs: []string{"the directory is still there"}, notLogged: []string{"Removed the staged copy", "could not be confirmed"},
			gone: false, registered: true, removalCalls: 1,
		},
		{
			name: "3. removal returns nil and the stat after it fails with another error", removal: realRemoval, stat: statDenied,
			reported: "could not be confirmed", logs: []string{"permission denied", "It may still be there"}, notLogged: []string{"Removed the staged copy", "could not be removed"},
			gone: true /* the host removed it; the job can not know */, registered: true, removalCalls: 1,
		},
		{
			name:     "4. removal returns an error matching ErrNotExist and the directory is still there",
			removal:  func(path string) error { return fmt.Errorf("unlinkat %s: %w", path, fs.ErrNotExist) },
			reported: "could not be removed", logs: []string{"file does not exist", "the directory is still there"}, notLogged: []string{"Removed the staged copy", "could not be confirmed"},
			gone: false, registered: true, removalCalls: 1,
		},
		{
			name: "5a. removal returns an error and the directory is still there", removal: func(string) error { return errors.New("device or resource busy") },
			reported: "could not be removed", logs: []string{"device or resource busy"}, notLogged: []string{"Removed the staged copy", "could not be confirmed"},
			gone: false, registered: true, removalCalls: 1,
		},
		{
			name: "5b. removal removes part of the tree and returns an error", removal: func(path string) error {
				os.Remove(filepath.Join(path, "fetched", "deep", "dump.sql.gz"))
				return errors.New("permission denied")
			},
			reported: "could not be removed", logs: []string{"permission denied"}, notLogged: []string{"Removed the staged copy", "could not be confirmed"},
			gone: false, registered: true, removalCalls: 1,
		},
		{
			name: "5c. removal returns an error and the stat after it says the directory does not exist", removal: func(path string) error {
				os.RemoveAll(path)
				return errors.New("late failure")
			},
			reported: "Removed the staged copy", logs: []string{"although the removal reported: late failure"}, notLogged: []string{"could not be removed", "could not be confirmed"},
			gone: true, registered: false, removalCalls: 1,
		},
		{
			name: "6. the directory is already absent before cleanup begins", removal: realRemoval, absentBefore: true,
			reported: "", notLogged: []string{"Removed the staged copy", "could not be removed", "could not be confirmed", "is not removed by the job"},
			gone: true, registered: true /* a registration of this process is not touched for a path that was never found */, removalCalls: 0,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fx := newStageFixture(t)
			logs := capturedLog(t, fx.cluster)
			own := ownedStage(t, fx.dir, nil)
			archiveStagesInUse.Store(filepath.Clean(own), stagePurposeReseed)
			t.Cleanup(func() { archiveStagesInUse.Delete(filepath.Clean(own)) })
			note := filepath.Join(fx.dir, "notes.txt")
			os.WriteFile(note, []byte("keep"), 0o644)
			if c.absentBefore {
				if err := os.RemoveAll(own); err != nil {
					t.Fatal(err)
				}
			}
			calls := 0
			oldRemove, oldStat := removeAllStagedWork, lstatStagedWork
			removeAllStagedWork = func(path string) error { calls++; return c.removal(path) }
			if c.stat != nil {
				lstatStagedWork = c.stat
			}
			t.Cleanup(func() { removeAllStagedWork, lstatStagedWork = oldRemove, oldStat })

			fx.replica.removeJobStagedWork("reseedmysqldump", jobStaged(own))

			out := logs()
			if c.reported != "" && !strings.Contains(out, c.reported) {
				t.Errorf("the log does not say %q: %s", c.reported, out)
			}
			for _, want := range c.logs {
				if !strings.Contains(out, want) {
					t.Errorf("the log lacks %q: %s", want, out)
				}
			}
			for _, not := range c.notLogged {
				if strings.Contains(out, not) {
					t.Errorf("the log says %q although that is not what happened: %s", not, out)
				}
			}
			if c.reported != "" && !strings.Contains(out, own) {
				t.Errorf("the log does not name the directory: %s", out)
			}
			if calls != c.removalCalls {
				t.Errorf("the removal was called %d time(s), want %d", calls, c.removalCalls)
			}
			_, statErr := os.Lstat(own)
			if gone := os.IsNotExist(statErr); gone != c.gone {
				t.Errorf("the directory is gone: %v, want %v (%v)", gone, c.gone, statErr)
			}
			if _, held := archiveStagesInUse.Load(filepath.Clean(own)); held != c.registered {
				t.Errorf("registered in use: %v, want %v", held, c.registered)
			}
			if got, err := os.ReadFile(note); err != nil || string(got) != "keep" {
				t.Errorf("a file beside the staging directory was touched: %q %v", got, err)
			}
		})
	}
}

// A payload the job can not read. Whatever the exit, no directory is identified from it and nothing is
// removed; a payload that is present and unreadable is reported once (the job used to report it only
// when it got past its refusals); a job with no payload, or with a payload that names no staged backup,
// is an ordinary unstaged job and reports nothing about it.
func TestProcessReseedLogical_UnreadablePayloadIsReportedAndNamesNoDirectory(t *testing.T) {
	staged := func(r *armedArchiveRequest, change func(m map[string]string)) string {
		m := map[string]string{}
		if err := json.Unmarshal([]byte(r.payload), &m); err != nil {
			t.Fatal(err)
		}
		change(m)
		b, _ := json.Marshal(m)
		return string(b)
	}
	cases := []struct {
		name       string
		payload    func(r *armedArchiveRequest) string
		invalid    int      // lines "Invalid payload"
		notRemoved []string // other lines of the log
	}{
		{"a payload that is not JSON", func(*armedArchiveRequest) string { return "{not json" }, 1, nil},
		{"a payload that is a JSON array", func(*armedArchiveRequest) string { return `["a"]` }, 1, nil},
		{"a payload with a value that is not a string", func(*armedArchiveRequest) string { return `{"staged_backup_id": 100}` }, 1, nil},
		{"a payload that was cut", func(r *armedArchiveRequest) string { return r.payload[:len(r.payload)/2] }, 1, nil},
		{"no payload", func(*armedArchiveRequest) string { return "" }, 0, nil},
		{"a payload that names no staged backup", func(r *armedArchiveRequest) string {
			return staged(r, func(m map[string]string) {
				for k := range m {
					if strings.HasPrefix(k, "staged_backup") {
						delete(m, k)
					}
				}
			})
		}, 0, nil},
		{"a readable payload whose staged id is not a number", func(r *armedArchiveRequest) string {
			return staged(r, func(m map[string]string) { m[reseedStagedBackupID] = "abc" })
		}, 0, []string{"does not identify its staged backup"}},
		{"a readable payload whose staged directory is empty", func(r *armedArchiveRequest) string {
			return staged(r, func(m map[string]string) { m[reseedStagedBackupWork] = "" })
		}, 0, []string{"names no staging directory"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := requestArchivedReseed(t)
			logs := capturedLog(t, r.fx.cluster)
			r.fx.replica.JobsUpdatePayloadRuntimeOnly(r.task, c.payload(r))
			r.fx.cluster.master = nil // the job exits at its first refusals, before it parses anything else
			before := treeOf(t, r.fx.cluster.Conf.WorkingDir)

			r.run()

			r.mustHaveFailedWithoutRestoring(t, "No master found")
			sameTree(t, before, treeOf(t, r.fx.cluster.Conf.WorkingDir))
			if _, err := os.Stat(r.work); err != nil {
				t.Errorf("the staging directory (which no payload names now) was removed: %v", err)
			}
			out := logs()
			if got := strings.Count(out, "Invalid payload for reseedmysqldump"); got != c.invalid {
				t.Errorf("%d report(s) of an invalid payload, want %d: %s", got, c.invalid, out)
			}
			if c.invalid > 0 && !strings.Contains(out, "no staged backup can be identified from it") {
				t.Errorf("the report does not say that nothing is identified: %s", out)
			}
			for _, want := range c.notRemoved {
				if !strings.Contains(out, want) {
					t.Errorf("the log lacks %q: %s", want, out)
				}
			}
			if strings.Contains(out, "Removed the staged copy") {
				t.Errorf("a removal is reported: %s", out)
			}
		})
	}
}

// A job that gets past its refusals with an unreadable payload reports it once, as before.
func TestProcessReseedLogical_UnreadablePayloadIsReportedOnceByAJobThatGoesOn(t *testing.T) {
	r := requestArchivedReseed(t)
	logs := capturedLog(t, r.fx.cluster)
	r.fx.replica.JobsUpdatePayloadRuntimeOnly(r.task, "{not json")
	loadScriptProbe(t, r.fx.cluster) // the job ends at the script, which is a probe

	_ = r.fx.replica.ProcessReseedLogical(r.task)

	if got := strings.Count(logs(), "Invalid payload for reseedmysqldump"); got != 1 {
		t.Errorf("%d report(s) of an invalid payload, want 1: %s", got, logs())
	}
}

// The owner record names the backup, the snapshot and the source of the staging (the backup's source
// server, not the replica being reseeded) and when it was made. It holds no replica, no task, no job,
// no process and no random token: what it shows is consistency with a payload, not which job the
// directory was made for.
func TestStageOwnerRecord_NamesTheSourceAndBackupNotTheReplicaOrTheJob(t *testing.T) {
	r := requestArchivedReseed(t)
	raw, err := os.ReadFile(filepath.Join(r.work, archiveStageOwnerFile))
	if err != nil {
		t.Fatal(err)
	}
	fields := map[string]any{}
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	keys := make([]string, 0, len(fields))
	for k := range fields {
		keys = append(keys, k)
	}
	want := map[string]bool{"schema": true, "purpose": true, "backupId": true, "snapshot": true, "server": true, "started": true}
	for _, k := range keys {
		if !want[k] {
			t.Errorf("the owner record holds %q, which this test does not expect: %s", k, raw)
		}
		delete(want, k)
	}
	if len(want) != 0 {
		t.Errorf("the owner record lacks %v: %s", want, raw)
	}
	if fields["server"] != r.fx.primary.URL {
		t.Errorf("the record's server is %v, the backup's source is %s", fields["server"], r.fx.primary.URL)
	}
	if strings.Contains(string(raw), r.fx.replica.URL) || strings.Contains(string(raw), r.task) {
		t.Errorf("the owner record names the replica or the task: %s", raw)
	}
}

// Characterization of that limit, not a behaviour to rely on: a payload of another server's job that
// names this job's staging directory, with its backup, snapshot and source, passes every check, because
// nothing in the record says which replica the directory is for. The job whose directory it was is not
// hurt beyond the loss of its copy: it refuses at its own recheck, restores nothing and takes no other
// backup. (Reaching it takes a payload that is not the job's own: the jobs table of a replica in SQL jobs
// mode, a state file; and the path, which is random.)
func TestRemoveJobStagedWork_OwnerRecordDoesNotIdentifyTheReplica_KnownLimit(t *testing.T) {
	r := requestArchivedReseed(t)
	payloadMap, err := parseJobPayload(r.payload)
	if err != nil {
		t.Fatal(err)
	}
	selection := stagedSelectionFromPayload(payloadMap)

	// another server's job carries the payload of the job armed on the replica
	r.fx.primary.removeJobStagedWork("reseedmysqldump", selection)

	if _, err := os.Lstat(r.work); !os.IsNotExist(err) {
		t.Fatalf("the directory of the job armed on the replica remains (the limit no longer holds, update this test and the review): %v", err)
	}
	// the job armed on the replica: refused at its recheck, nothing restored, nothing else taken
	r.run()
	r.mustHaveFailedWithoutRestoring(t, "gone")
}
