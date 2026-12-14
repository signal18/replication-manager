// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/signal18/replication-manager/config"
)

// #2542: probeArchive and SizeArchive classify a failed restic run from its exit code and from
// markers anywhere in its standard error, each with its own precedence. The restic here is a
// script: it answers "cat config" / "stats ..." with the given exit code and stderr, records
// every invocation, and "init" only records that it was asked (it creates nothing).

const resticClassifyFiller = 1 << 20 // standard error longer than any diagnostic tail

// resticClassifyBlankStderr is a standard error of white space only, longer than any diagnostic tail.
func resticClassifyBlankStderr(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "stderr")
	if err := os.WriteFile(p, []byte(strings.Repeat(" \n\t", 30000)), 0o644); err != nil { // 90 000 bytes
		t.Fatal(err)
	}
	return p
}

func resticClassifyStderr(t *testing.T, head, tail string) string {
	t.Helper()
	var b strings.Builder
	b.WriteString(head)
	for i := 0; b.Len() < resticClassifyFiller; i++ {
		b.WriteString("Load(<data/0000000000>, 0, 0) returned error, retrying after 1s: synthetic\n")
	}
	b.WriteString(tail)
	p := filepath.Join(t.TempDir(), "stderr")
	if err := os.WriteFile(p, []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// resticClassifyCluster is a cluster whose restic binary is a script answering cmd ("cat config"
// or "stats --mode raw-data --json") with exit code and the stderr file; stdout for exit 0.
func resticClassifyCluster(t *testing.T, cmd string, exit int, stderrFile, stdout string) (*Cluster, string, config.ArchiveConfig) {
	t.Helper()
	dir := t.TempDir()
	argsLog := filepath.Join(dir, "args.log")
	body := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> '" + argsLog + "'\ncase \"$*\" in\n" +
		"  '" + cmd + "')\n"
	if stderrFile != "" {
		body += "    cat '" + stderrFile + "' >&2\n"
	}
	if stdout != "" {
		body += "    printf '%s\\n' '" + stdout + "'\n"
	}
	body += "    exit " + strconv.Itoa(exit) + " ;;\n  init) exit 0 ;;\n  *) echo \"unexpected args: $*\" >&2; exit 97 ;;\nesac\n"
	bin := filepath.Join(dir, "restic")
	if err := os.WriteFile(bin, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	cl := newEventLogTestCluster(t, 1)
	cl.WorkingDir = t.TempDir() // archive-sizes.json of a successful sizing goes there, not into the source tree
	repo := filepath.Join(t.TempDir(), "repo")
	a := config.ArchiveConfig{Name: "a1", Plugin: config.ConstArchivePluginResticLocal,
		Settings: map[string]interface{}{config.ArchiveSettingName("backup-restic-local-repository"): repo}}
	cl.Conf.BackupResticBinaryPath = bin
	cl.Conf.Archives = []config.ArchiveConfig{a}
	return cl, argsLog, a
}

func resticClassifyArgs(t *testing.T, argsLog string) []string {
	b, _ := os.ReadFile(argsLog)
	return strings.Fields(strings.ReplaceAll(strings.TrimSpace(string(b)), " ", "_"))
}

func TestProbeArchiveResticClassification(t *testing.T) {
	type tc struct {
		name       string
		exit       int
		head, tail string
		blank      bool // no stderr at all
		whitespace bool // stderr of white space only, longer than the diagnostic tail
		wantResult string
		wantInit   bool
		wantErr    string // substring
	}
	cases := []tc{
		{name: "opened", exit: 0, wantResult: ArchiveProbeOpened},
		{name: "exit12_wrong_password", exit: 12, head: "Fatal: wrong password or no key found\n", wantErr: "password does not open it"},
		{name: "exit1_wrong_password_first_then_missing_at_end", exit: 1, head: "Fatal: wrong password or no key found\n",
			tail: "Fatal: repository does not exist: unable to open config file\n", wantErr: "password does not open it"},
		{name: "exit1_missing_first_then_wrong_password_at_end", exit: 1, head: "Fatal: repository does not exist\n",
			tail: "Fatal: wrong password or no key found\n", wantErr: "password does not open it"},
		{name: "exit1_is_there_a_repository_at_start", exit: 1, head: "Is there a repository at the following location?\n",
			wantResult: ArchiveProbeInitialised, wantInit: true},
		{name: "exit10_no_marker", exit: 10, wantResult: ArchiveProbeInitialised, wantInit: true},
		{name: "exit12_with_missing_marker", exit: 12, head: "Is there a repository at the following location?\n", wantErr: "password does not open it"},
		{name: "exit1_unknown", exit: 1, tail: "Fatal: something else\n", wantErr: "cannot open the repository: "},
		{name: "exit1_blank", exit: 1, blank: true, wantErr: "cannot open the repository: command execution failed: exit status 1"},
		{name: "exit1_whitespace_only_over_tail", exit: 1, whitespace: true, wantErr: "cannot open the repository: command execution failed: exit status 1"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var se string
			switch {
			case c.whitespace:
				se = resticClassifyBlankStderr(t)
			case c.exit != 0 && !c.blank:
				se = resticClassifyStderr(t, c.head, c.tail)
			}
			cl, argsLog, a := resticClassifyCluster(t, "cat config", c.exit, se, "")
			res, err := cl.probeArchive(&a, false)
			args := resticClassifyArgs(t, argsLog)
			inited := false
			for _, x := range args {
				if x == "init" {
					inited = true
				}
			}
			t.Logf("RESULT case=%s result=%q err_prefix=%q init=%v args=%v", c.name, res, prefix(err), inited, args)
			if inited != c.wantInit {
				t.Fatalf("init invoked=%v, want %v (args %v)", inited, c.wantInit, args)
			}
			if c.whitespace && (err == nil || !strings.HasSuffix(err.Error(), c.wantErr)) {
				t.Fatalf("err %v, want it to end with %q", prefix(err), c.wantErr)
			}
			if c.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), c.wantErr) {
					t.Fatalf("err %v, want %q", prefix(err), c.wantErr)
				}
			} else if err != nil || res != c.wantResult {
				t.Fatalf("result %q err %v, want %q", res, err, c.wantResult)
			}
		})
	}
}

func prefix(err error) string {
	if err == nil {
		return ""
	}
	s := err.Error()
	if len(s) > 160 {
		s = s[:160] + "..."
	}
	return s
}

func TestSizeArchiveResticClassification(t *testing.T) {
	type tc struct {
		name       string
		exit       int
		head, tail string
		blank      bool   // no stderr at all
		whitespace bool   // stderr of white space only, longer than the diagnostic tail
		want       string // archive op status after the run: "" success, else prefix
	}
	cases := []tc{
		{name: "ok", exit: 0, want: ""},
		{name: "exit1_missing_first_then_wrong_password", exit: 1, head: "Is there a repository at the following location?\n",
			tail: "Fatal: wrong password or no key found\n", want: "size failed: no repository at "},
		{name: "exit1_wrong_password_first_then_missing", exit: 1, head: "Fatal: wrong password or no key found\n",
			tail: "Is there a repository at the following location?\n", want: "size failed: no repository at "},
		{name: "exit12_with_missing_marker", exit: 12, head: "Is there a repository at the following location?\n", want: "size failed: no repository at "},
		{name: "exit1_wrong_password_only", exit: 1, head: "Fatal: wrong password or no key found\n", want: "size failed: the password does not open the repository"},
		{name: "exit10", exit: 10, want: "size failed: no repository at "},
		{name: "exit1_blank", exit: 1, blank: true, want: "size failed: command execution failed: exit status 1"},
		{name: "exit1_whitespace_only_over_tail", exit: 1, whitespace: true, want: "size failed: command execution failed: exit status 1"},
		{name: "exit1_unknown", exit: 1, tail: "Fatal: something else\n", want: "size failed: "},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var se string
			switch {
			case c.whitespace:
				se = resticClassifyBlankStderr(t)
			case c.exit != 0 && !c.blank:
				se = resticClassifyStderr(t, c.head, c.tail)
			}
			stdout := ""
			if c.exit == 0 {
				stdout = `{"total_size":42,"total_file_count":3}`
			}
			cl, argsLog, a := resticClassifyCluster(t, "stats --mode raw-data --json", c.exit, se, stdout)
			if err := cl.SizeArchive(a.Name); err != nil {
				t.Fatal(err)
			}
			deadline := time.Now().Add(30 * time.Second)
			for cl.archiveOp(a.Name) == ArchiveOpSizing {
				if time.Now().After(deadline) {
					t.Fatal("sizing did not finish")
				}
				time.Sleep(10 * time.Millisecond)
			}
			st := cl.archiveOp(a.Name)
			show := st
			if len(show) > 160 {
				show = show[:160] + "..."
			}
			t.Logf("RESULT case=%s status_len=%d status=%q args=%v", c.name, len(st), show, resticClassifyArgs(t, argsLog))
			if c.want == "" {
				if st != "" {
					t.Fatalf("status %q, want success", show)
				}
				return
			}
			if c.whitespace && st != c.want {
				t.Fatalf("status %q, want exactly %q", show, c.want)
			}
			if !strings.HasPrefix(st, c.want) {
				t.Fatalf("status %q, want prefix %q", show, c.want)
			}
		})
	}
}
