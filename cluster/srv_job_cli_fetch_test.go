// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Author: Stephane Varoqui  <svaroqui@gmail.com>
// License: GNU General Public License, version 3. Redistribution/Reuse of this code is permitted under the GNU v3 license, as
// an additional term, ALL code must carry the original Author(s) credit in comment form.
// See LICENSE in this directory for the integrity of this file.

package cluster

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spf13/cobra"
)

// The CLI download of the jobs script (dbjobs_new.sh: repman_client_usable, http_body_to,
// download_repman_client, fetch_repman_client, require_repman_client), run by bash on the
// functions taken from the script with sed, against a local replication-manager that serves a
// fake CLI on the static route, with curl, wget or socat alone on the PATH.

const jobsCliScript = "../share/scripts/dbjobs_new.sh"

// jobsCliFuncs takes the functions as they are in the script (see its NOTE above
// repman_client_usable).
const jobsCliFuncs = `/^with_timeout() {/,/^}/p;/^repman_client_usable() {/,/^}/p;/^http_body_to() {/,/^}/p;/^download_repman_client() {/,/^}/p;/^repman_client_sha256() {/,/^}/p;/^fetch_repman_client() {/,/^}/p;/^require_repman_client() {/,/^}/p`

// jobSubcommandUses are the Use lines of the CLI's job subcommands (clients/client_job.go).
func jobSubcommandUses(t *testing.T) []string {
	t.Helper()
	src, err := os.ReadFile("../clients/client_job.go")
	if err != nil {
		t.Fatal(err)
	}
	var uses []string
	for _, m := range regexp.MustCompile(`Use:\s+"([^"]+)"`).FindAllStringSubmatch(string(src), -1) {
		if m[1] != "job" {
			uses = append(uses, m[1])
		}
	}
	return uses
}

// jobHelp is what replication-manager-cli job --help prints with these subcommands, rendered by
// cobra as the CLI renders it.
func jobHelp(t *testing.T, uses []string) string {
	t.Helper()
	job := &cobra.Command{Use: "job", Short: "Jobs script calls to replication-manager (API jobs mode)"}
	for _, use := range uses {
		job.AddCommand(&cobra.Command{Use: use, Short: "a job call", Run: func(*cobra.Command, []string) {}})
	}
	root := &cobra.Command{Use: "replication-manager-cli"}
	root.AddCommand(job)
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&out)
	root.SetArgs([]string{"job", "--help"})
	if err := root.Execute(); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

// fakeCli prints help for job --help and runs version; versionRC is the exit code of version.
func fakeCli(help string, versionRC int) []byte {
	return []byte(fmt.Sprintf("#!/bin/sh\ncase \"$1 $2\" in\n\"job --help\")\ncat <<'HELP'\n%sHELP\n;;\nversion*) echo 'Replication Manager vtest'; exit %d ;;\n*) exit 2 ;;\nesac\n", help, versionRC))
}

// jobsCliBin is a PATH directory holding the tools the functions call and one downloader.
func jobsCliBin(t *testing.T, downloader string) string {
	t.Helper()
	dir := t.TempDir()
	for _, tool := range []string{"timeout", "grep", "tail", "wc", "tr", "cat", "rm", "date", "df", "awk", "chmod", "mv", sha256Tool(t), downloader} {
		p, err := exec.LookPath(tool)
		if err != nil {
			t.Skipf("no %s on this host", tool)
		}
		if err := os.Symlink(p, filepath.Join(dir, tool)); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// sha256Tool is the first of sha256sum, openssl and shasum this host has, the order of
// repman_client_sha256.
func sha256Tool(t *testing.T) string {
	t.Helper()
	for _, tool := range []string{"sha256sum", "openssl", "shasum"} {
		if _, err := exec.LookPath(tool); err == nil {
			return tool
		}
	}
	t.Skip("no sha256sum, openssl or shasum on this host")
	return ""
}

// sha256Hex is the digest replication-manager writes in the script for the CLI it serves.
func sha256Hex(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// anyDownloader is the first of curl, wget and socat this host has.
func anyDownloader(t *testing.T) string {
	t.Helper()
	for _, tool := range []string{"curl", "wget", "socat"} {
		if _, err := exec.LookPath(tool); err == nil {
			return tool
		}
	}
	t.Skip("no curl, wget or socat on this host")
	return ""
}

type jobsCliRun struct {
	t       *testing.T
	bin     string
	vars    map[string]string
	scripts string // the script's directory
	jobs    string // the jobs directory
}

// newJobsCliRun runs the functions against the replication-manager at url, whose CLI has the
// digest served (what replication-manager writes in the script, JOBS_CLI_SHA256).
func newJobsCliRun(t *testing.T, downloader string, url string, served []byte) *jobsCliRun {
	t.Helper()
	sub, err := exec.Command("sed", "-n", `s/^readonly JOBS_CLI_SUBCOMMANDS="\(.*\)"$/\1/p`, jobsCliScript).Output()
	if err != nil || len(bytes.TrimSpace(sub)) == 0 {
		t.Fatalf("JOBS_CLI_SUBCOMMANDS not found in %s: %v", jobsCliScript, err)
	}
	host, port := "127.0.0.1", url[strings.LastIndex(url, ":")+1:]
	r := &jobsCliRun{t: t, bin: jobsCliBin(t, downloader), scripts: t.TempDir(), jobs: t.TempDir()}
	r.vars = map[string]string{
		"JOBS_CLI_SUBCOMMANDS":       strings.TrimSpace(string(sub)),
		"JOBS_CLI_FETCH":             "true",
		"JOBS_CLI_SHA256":            sha256Hex(served),
		"JOBS_SCRIPT_FILE":           filepath.Join(r.scripts, "dbjobs_new"),
		"JOBS_CLI_PATH":              "/static/configurator/bin/replication-manager-cli",
		"JOBS_CLI_FETCH_RETRY":       "600",
		"JOBS_CLI_FETCH_TIMEOUT":     "30",
		"JOBS_CLI_FETCH_MIN_FREE_KB": "1",
		"JOBS_API_URL":               url,
		"REPLICATION_MANAGER_HOST":   host,
		"REPLICATION_MANAGER_PORT":   port,
		"SCRIPT_DIR":                 r.scripts,
		"TMP_DIR":                    r.jobs,
		"LVL_INFO":                   "INFO",
	}
	return r
}

// require runs require_repman_client and returns its exit code, REPMAN_CLIENT, the job log lines
// it sent and the other output.
func (r *jobsCliRun) require() (rc string, client string, out string) {
	r.t.Helper()
	funcs, err := exec.Command("sed", "-n", jobsCliFuncs, jobsCliScript).Output()
	if err != nil || !bytes.Contains(funcs, []byte("require_repman_client() {")) || !bytes.Contains(funcs, []byte("http_body_to() {")) {
		r.t.Fatalf("the CLI download functions were not found in %s: %v", jobsCliScript, err)
	}
	var b strings.Builder
	for k, v := range r.vars {
		fmt.Fprintf(&b, "%s=%s\n", k, shellQuote(v)) // srv_volume_snapshot.go
	}
	b.WriteString("send_lines_to_api() { echo \"api[$3] $1\"; }\n")
	b.Write(funcs)
	b.WriteString("\nrequire_repman_client; echo \"rc=$?\"; echo \"client=$REPMAN_CLIENT\"\n")
	bash, err := exec.LookPath("bash")
	if err != nil {
		r.t.Skip("no bash on this host")
	}
	cmd := exec.Command(bash, "-c", b.String())
	cmd.Env = []string{"PATH=" + r.bin, "HOME=" + r.t.TempDir()}
	o, _ := cmd.CombinedOutput()
	sc := bufio.NewScanner(bytes.NewReader(o))
	for sc.Scan() {
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, "rc="):
			rc = strings.TrimPrefix(line, "rc=")
		case strings.HasPrefix(line, "client="):
			client = strings.TrimPrefix(line, "client=")
		default:
			out += line + "\n"
		}
	}
	return rc, client, out
}

func (r *jobsCliRun) status() string {
	b, _ := os.ReadFile(filepath.Join(r.jobs, "jobs-status"))
	return string(b)
}

func (r *jobsCliRun) put(dir string, cli []byte) string {
	r.t.Helper()
	p := filepath.Join(dir, "replication-manager-cli")
	if err := os.WriteFile(p, cli, 0755); err != nil {
		r.t.Fatal(err)
	}
	return p
}

// leftovers are the temporary files a download may leave: none.
func (r *jobsCliRun) leftovers() []string {
	var left []string
	for _, d := range []string{r.scripts, r.jobs} {
		m, _ := filepath.Glob(filepath.Join(d, "replication-manager-cli.download*"))
		left = append(left, m...)
	}
	return left
}

// cliServer serves cli on the static route (404 elsewhere, or for every path when cli is nil),
// over TLS or not, counting the requests.
func cliServer(t *testing.T, tls bool, cli []byte, hits *atomic.Int32) *httptest.Server {
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if cli == nil || r.URL.Path != "/static/configurator/bin/replication-manager-cli" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		http.ServeContent(w, r, "replication-manager-cli", time.Time{}, bytes.NewReader(cli))
	})
	var s *httptest.Server
	if tls {
		s = httptest.NewTLSServer(h)
	} else {
		s = httptest.NewServer(h)
	}
	t.Cleanup(s.Close)
	return s
}

// The script's job subcommands are all in the CLI: a list naming one the CLI lacks would make
// every container download its CLI again and again.
func TestJobsCliSubcommandsInTheCli(t *testing.T) {
	sub, err := exec.Command("sed", "-n", `s/^readonly JOBS_CLI_SUBCOMMANDS="\(.*\)"$/\1/p`, jobsCliScript).Output()
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	for _, use := range jobSubcommandUses(t) {
		names[strings.Fields(use)[0]] = true
	}
	words := strings.Fields(string(sub))
	if len(words) < 5 {
		t.Fatalf("JOBS_CLI_SUBCOMMANDS: %q", sub)
	}
	for _, w := range words {
		if !names[w] {
			t.Fatalf("the script needs job %s, which replication-manager-cli does not have (%v)", w, names)
		}
	}
	src, _ := os.ReadFile(jobsCliScript)
	for _, w := range words {
		if !bytes.Contains(src, []byte("job_cli "+w+" ")) {
			t.Fatalf("JOBS_CLI_SUBCOMMANDS lists %s, which the script never calls", w)
		}
	}
}

// A CLI that runs the script is taken as it is, nothing is downloaded; a missing one or one too
// old (a container started before the CLI jobs, its script upgraded live) is downloaded with curl,
// wget or socat (HTTP/1.0, the headers read off the stream, over TLS without a certificate
// check), written beside the script under a temporary name and renamed once it runs, and the job
// log says so.
func TestJobsCliFetch(t *testing.T) {
	uses := jobSubcommandUses(t)
	current := fakeCli(jobHelp(t, uses), 0)
	// the CLI a v3.1.50 or v3.1.51 init brought: job needs, receiver, state, usage and config only
	old := fakeCli(jobHelp(t, []string{"needs TASK", "receiver TASK [NAME]", "state TASK STATE", "usage", "config FILE"}), 0)

	var hits atomic.Int32
	r := newJobsCliRun(t, anyDownloader(t), cliServer(t, false, current, &hits).URL, current)
	beside := r.put(r.scripts, current)
	if rc, client, out := r.require(); rc != "0" || client != beside || hits.Load() != 0 || out != "" {
		t.Fatalf("a usable CLI is taken without a download: rc %q, client %q, %d requests, %s", rc, client, hits.Load(), out)
	}
	os.WriteFile(filepath.Join(r.jobs, "jobs-status"), []byte("1 failed no CLI\n"), 0644)
	r.require()
	if r.status() != "" {
		t.Fatalf("a usable CLI clears jobs-status: %q", r.status())
	}

	for _, c := range []struct {
		tool string
		tls  bool
		old  bool
	}{{"curl", false, false}, {"curl", true, true}, {"wget", false, true}, {"socat", false, false}, {"socat", true, true}} {
		t.Run(fmt.Sprintf("%s tls=%v old=%v", c.tool, c.tls, c.old), func(t *testing.T) {
			if _, err := exec.LookPath(c.tool); err != nil {
				t.Skipf("no %s on this host", c.tool)
			}
			if c.tool == "socat" && c.tls {
				if v, _ := exec.Command("socat", "-V").CombinedOutput(); !bytes.Contains(v, []byte("WITH_OPENSSL 1")) {
					t.Skip("socat without OpenSSL on this host")
				}
			}
			var hits atomic.Int32
			r := newJobsCliRun(t, c.tool, cliServer(t, c.tls, current, &hits).URL, current)
			if c.old {
				r.put(r.scripts, old)
			}
			rc, client, out := r.require()
			got, _ := os.ReadFile(filepath.Join(r.scripts, "replication-manager-cli"))
			if rc != "0" || client != filepath.Join(r.scripts, "replication-manager-cli") || !bytes.Equal(got, current) {
				t.Fatalf("downloaded beside the script: rc %q, client %q, same bytes %v, output %s", rc, client, bytes.Equal(got, current), out)
			}
			if fi, err := os.Stat(client); err != nil || fi.Mode()&0111 == 0 {
				t.Fatalf("the CLI must be executable: %v", err)
			}
			if !strings.Contains(out, "api[INFO] replication-manager-cli downloaded from "+r.vars["JOBS_API_URL"]) || (c.old && !strings.Contains(out, "too old")) {
				t.Fatalf("the job log says it was downloaded, and why: %s", out)
			}
			if left := r.leftovers(); len(left) != 0 || r.status() != "" {
				t.Fatalf("no temporary file left %v, no jobs-status %q", left, r.status())
			}
		})
	}
}

// A CLI that takes seconds to come through socat (about 150 MB over a real link) is received
// whole: the end of the request no longer gives the answer socat's default half second (-t), nor
// closes the TLS session under it (shut-none).
func TestJobsCliFetchSlowSocat(t *testing.T) {
	if _, err := exec.LookPath("socat"); err != nil {
		t.Skip("no socat on this host")
	}
	// the fake CLI followed by 4 MiB of shell comments, sent in 5 parts 700 ms apart: longer than
	// socat's default half second, which loses the whole download (checked: 0 bytes)
	cli := fakeCli(jobHelp(t, jobSubcommandUses(t)), 0)
	cli = append(cli, bytes.Repeat([]byte(strings.Repeat("#", 1023)+"\n"), 4096)...)
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Length", fmt.Sprint(len(cli)))
		w.WriteHeader(http.StatusOK)
		part := len(cli)/5 + 1
		for i := 0; i < len(cli); i += part {
			end := i + part
			if end > len(cli) {
				end = len(cli)
			}
			w.Write(cli[i:end])
			w.(http.Flusher).Flush()
			time.Sleep(700 * time.Millisecond)
		}
	})
	for _, tls := range []bool{false, true} {
		t.Run(fmt.Sprintf("tls=%v", tls), func(t *testing.T) {
			if v, _ := exec.Command("socat", "-V").CombinedOutput(); tls && !bytes.Contains(v, []byte("WITH_OPENSSL 1")) {
				t.Skip("socat without OpenSSL on this host")
			}
			s := httptest.NewServer(h)
			if tls {
				s.Close()
				s = httptest.NewTLSServer(h)
			}
			defer s.Close()
			r := newJobsCliRun(t, "socat", s.URL, cli)
			start := time.Now()
			rc, client, out := r.require()
			got, _ := os.ReadFile(filepath.Join(r.scripts, "replication-manager-cli"))
			if rc != "0" || client == "" || !bytes.Equal(got, cli) || time.Since(start) < 2*time.Second {
				t.Fatalf("rc %q, client %q, %d of %d bytes in %s, jobs-status %q, %s", rc, client, len(got), len(cli), time.Since(start), r.status(), out)
			}
		})
	}
}

// When no CLI can be downloaded the run goes on with a CLI too old (as before) or stops without
// any, one line in jobs-status saying why, and the next download waits JOBS_CLI_FETCH_RETRY; a
// download cut short, a CLI that does not run, too little space, the setting off and the jobs
// over SSH write no CLI.
func TestJobsCliFetchRefusals(t *testing.T) {
	uses := jobSubcommandUses(t)
	current := fakeCli(jobHelp(t, uses), 0)
	old := fakeCli(jobHelp(t, []string{"needs TASK", "receiver TASK [NAME]", "state TASK STATE", "usage", "config FILE"}), 0)
	downloader := anyDownloader(t)
	statusRe := regexp.MustCompile(`^[0-9]+ failed `)

	t.Run("404 keeps the old CLI, then waits", func(t *testing.T) {
		var hits atomic.Int32
		r := newJobsCliRun(t, downloader, cliServer(t, false, nil, &hits).URL, current)
		oldPath := r.put(r.scripts, old)
		rc, client, out := r.require()
		if rc != "0" || client != oldPath || !statusRe.MatchString(r.status()) || !strings.Contains(r.status(), "too old") || hits.Load() != 1 {
			t.Fatalf("rc %q, client %q, %d requests, jobs-status %q, %s", rc, client, hits.Load(), r.status(), out)
		}
		if mark, _ := os.ReadFile(filepath.Join(r.jobs, ".cli_fetch_failed")); !regexp.MustCompile(`^[0-9]+ .*404`).Match(mark) {
			t.Fatalf("the failed attempt is recorded: %q", mark)
		}
		if _, _, _ = r.require(); hits.Load() != 1 || !strings.Contains(r.status(), "the next one in") {
			t.Fatalf("within JOBS_CLI_FETCH_RETRY no new download: %d requests, %q", hits.Load(), r.status())
		}
	})

	t.Run("404 without any CLI stops the run", func(t *testing.T) {
		var hits atomic.Int32
		r := newJobsCliRun(t, downloader, cliServer(t, false, nil, &hits).URL, current)
		rc, _, _ := r.require()
		if rc != "1" || !statusRe.MatchString(r.status()) || !strings.Contains(r.status(), "the jobs reach replication-manager only through it") {
			t.Fatalf("rc %q, jobs-status %q", rc, r.status())
		}
	})

	t.Run("cut short", func(t *testing.T) {
		var hits atomic.Int32
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			conn, buf, err := w.(http.Hijacker).Hijack()
			if err != nil {
				return
			}
			buf.WriteString("HTTP/1.0 200 OK\r\nContent-Type: application/octet-stream\r\nContent-Length: 100000\r\n\r\n#!/bin/sh\n")
			buf.Flush()
			conn.Close()
		}))
		defer s.Close()
		r := newJobsCliRun(t, downloader, s.URL, current)
		if rc, _, _ := r.require(); rc != "1" || hits.Load() != 1 || len(r.leftovers()) != 0 {
			t.Fatalf("rc %q, %d requests, left %v, jobs-status %q", rc, hits.Load(), r.leftovers(), r.status())
		}
		if _, err := os.Stat(filepath.Join(r.scripts, "replication-manager-cli")); err == nil {
			t.Fatal("a download cut short is never installed")
		}
	})

	t.Run("does not run", func(t *testing.T) {
		var hits atomic.Int32
		broken := fakeCli(jobHelp(t, uses), 1)
		r := newJobsCliRun(t, downloader, cliServer(t, false, broken, &hits).URL, broken)
		if rc, _, _ := r.require(); rc != "1" || !strings.Contains(r.status(), "does not run") || len(r.leftovers()) != 0 {
			t.Fatalf("rc %q, left %v, jobs-status %q", rc, r.leftovers(), r.status())
		}
	})

	t.Run("not the CLI replication-manager serves", func(t *testing.T) {
		// what the link delivered differs from the digest written in the script: never run
		var hits atomic.Int32
		r := newJobsCliRun(t, downloader, cliServer(t, false, current, &hits).URL, old)
		rc, _, _ := r.require()
		if rc != "1" || hits.Load() != 1 || !strings.Contains(r.status(), "is not the CLI replication-manager serves") || len(r.leftovers()) != 0 {
			t.Fatalf("rc %q, %d requests, left %v, jobs-status %q", rc, hits.Load(), r.leftovers(), r.status())
		}
		if _, err := os.Stat(filepath.Join(r.scripts, "replication-manager-cli")); err == nil {
			t.Fatal("a download with another digest is never installed")
		}
	})

	for name, set := range map[string]func(r *jobsCliRun){
		"no digest":        func(r *jobsCliRun) { r.vars["JOBS_CLI_SHA256"] = "" },
		"too little space": func(r *jobsCliRun) { r.vars["JOBS_CLI_FETCH_MIN_FREE_KB"] = "9000000000000000" },
		"setting off":      func(r *jobsCliRun) { r.vars["JOBS_CLI_FETCH"] = "false" },
		"over SSH":         func(r *jobsCliRun) { r.vars["JOBS_SCRIPT_FILE"] = "" },
	} {
		t.Run(name, func(t *testing.T) {
			var hits atomic.Int32
			r := newJobsCliRun(t, downloader, cliServer(t, false, current, &hits).URL, current)
			set(r)
			if rc, _, _ := r.require(); rc != "1" || hits.Load() != 0 || !statusRe.MatchString(r.status()) {
				t.Fatalf("rc %q, %d requests, jobs-status %q", rc, hits.Load(), r.status())
			}
		})
	}
}
