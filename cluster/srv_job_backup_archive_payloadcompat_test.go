// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"os"
	"strings"
	"testing"
)

// What a job does with the payload text it finds, for jobs that are NOT a request for an archived backup (the
// unstaged jobs: a default reseed, a local backup chosen by id, a job with a backup-load-script, a job with
// no entry) and for payload texts that are deliberately malformed (hand-built: nothing in normal operation
// writes them, the payloads are built by json.Marshal of a map). The same test runs on the published branch
// and on the trees with the payload guard; "guard" in the record says whether the job was refused by it.

const compatGuardText = "staged an archived backup for this job"

type compatCase struct {
	name      string
	payload   string
	noEntry   bool
	malformed bool // deliberately malformed or wrongly typed: not produced by the product
}

func compatPayloads(t *testing.T, r *arFixture) []compatCase {
	legacy, err := buildLogicalReseedPayload("mysqldump", "", false, false, false, false, r.fx.replica.URL, logicalReseedUserRestoreAssessment{})
	if err != nil {
		t.Fatal(err)
	}
	fromPath, err := buildLogicalReseedPayload("mysqldump", r.local.Dest, false, false, false, false, r.fx.replica.URL, logicalReseedUserRestoreAssessment{})
	if err != nil {
		t.Fatal(err)
	}
	return []compatCase{
		{name: "no-entry", noEntry: true},
		{name: "empty-payload", payload: ""},
		{name: "legacy-default-payload", payload: legacy},
		{name: "from-path-payload-local-explicit-id", payload: fromPath},
		{name: "valid-json-value-named-staged-backup", payload: `{"backup_path":"staged_backup_report.sql"}`},
		{name: "MALFORMED-truncated-value-staged-backup-prefix", payload: `{"backup_path":"staged_backup_report.sql"`, malformed: true},
		{name: "MALFORMED-nonstring-field-and-value-staged-backup-prefix", payload: `{"skip_metadata":true,"backup_path":"staged_backup_report.sql"}`, malformed: true},
		{name: "MALFORMED-truncated-no-prefix", payload: `{"backup_path":"/x/report.sql"`, malformed: true},
		{name: "MALFORMED-truncated-staged-key", payload: `{"staged_backup_id":"100","backup_path":"/x/y.sql"`, malformed: true},
		{name: "MALFORMED-staged-key-wrong-type-number", payload: `{"staged_backup_id":100}`, malformed: true},
		{name: "MALFORMED-staged-key-null", payload: `{"staged_backup_id":null,"staged_backup_path":"/x"}`, malformed: true},
		{name: "MALFORMED-truncated-escaped-staged-key", payload: `{"staged\u005fbackup_id":"100"`, malformed: true},
		{name: "valid-escaped-staged-key-is-a-selection", payload: `{"staged\u005fbackup_id":"100","backup_path":"/x/y.sql"}`, malformed: true},
		{name: "MALFORMED-key-space-before-colon-truncated", payload: `{"staged_backup_id" : "100"`, malformed: true},
	}
}

func TestPayloadCompat_UnstagedAndMalformedPayloads(t *testing.T) {
	for _, script := range []bool{false, true} {
		for _, c := range compatPayloads(t, arNew(t, false)) {
			r := arNew(t, false)
			if script {
				r.ran = loadScriptProbe(t, r.fx.cluster)
			}
			cs := compatPayloads(t, r)
			var cc compatCase
			for _, x := range cs {
				if x.name == c.name {
					cc = x
				}
			}
			s := r.fx.replica
			if !cc.noEntry {
				s.JobsUpdatePayloadRuntimeOnly(r.task, cc.payload)
			}
			s.SetInReseedBackup(r.task)
			r.logFrom = len(r.log())
			r.resultFrom = r.entryResult()
			start := len(r.seen.all())
			r.fx.cluster.launchLogicalReseed(s)
			r.fx.cluster.tickWG.Wait()
			e := s.JobResults.Get(r.task)
			result, st, done := "", -1, -1
			if e != nil {
				result, st, done = e.Result, e.State, e.Done
			}
			guard := strings.Contains(result, compatGuardText)
			scriptArgs := 0
			if script && r.scriptRan() {
				// the arguments hold credentials: only their number is read
				b, _ := os.ReadFile(r.ran)
				scriptArgs = len(strings.Fields(string(b)))
			}
			short := result
			if len(short) > 70 {
				short = short[:70]
			}
			if strings.Contains(strings.ToLower(short), "password") || strings.Contains(short, "@") {
				short = "(redacted)"
			}
			t.Logf("COMPAT script=%-5v %-58s | refusedByGuard=%-5v state=%d done=%d scriptRan=%-5v scriptArgs=%d statements=%v chose=%s | result=%q",
				script, c.name, guard, st, done, r.scriptRan(), scriptArgs, r.verbsFrom(start), r.chosen(), short)
			if !cc.malformed && guard {
				t.Errorf("%s: an unstaged job was refused by the staged-selection guard", c.name)
			}
		}
	}
}
