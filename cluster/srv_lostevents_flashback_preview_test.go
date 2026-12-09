// The reverse (flashback) preview of the lost events (issue #2501): when the utility is asked for it, and when its
// output is published. No database and no real binlog utility: the utilities are shell scripts.

package cluster

import (
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/signal18/replication-manager/utils/s18log"
)

// The option lines of the two listings at their real indentation (recorded from mariadb-binlog 11.8.7 and
// mysqlbinlog 8.4.10), with the description line under --flashback and the variables table.
const (
	helpOffersFlashback = "Usage: mariadb-binlog [options] log-files\n" +
		"  -?, --help          Display this help and exit.\n" +
		"  -B, --flashback     Flashback feature can rollback you committed data to a\n" +
		"                      special time point.\n" +
		"  -V, --version       Print version and exit.\n" +
		"\nVariables (--variable-name=value)\nflashback                         FALSE\n"
	helpLacksFlashback = "Usage: mysqlbinlog [options] log-files\n" +
		"  -?, --help          Display this help and exit.\n" +
		"  -d, --database=name List entries for just this database (local log only).\n" +
		"  -V, --version       Print version and exit.\n"
)

// What a decode does, in shell: $MODE is forward or reverse, $ARCHIVE the archive it is given. The output depends on
// the content of the archive, so the decode of a replaced archive is not the decode of the one it replaced.
const (
	decodeOK          = `echo "-- $MODE $(cksum < "$ARCHIVE")"; echo "INSERT INTO t VALUES (1);"`
	decodeReverseFail = `if [ "$MODE" = reverse ]; then echo "-- partial reverse"; echo "ERROR: boom" >&2; exit 1; fi; ` + decodeOK
	decodeReverseNone = `if [ "$MODE" = reverse ]; then exit 0; fi; ` + decodeOK
)

// fakeBinlogTool writes a utility whose --help prints help and exits helpExit, and whose decode is the shell decode.
// Every call is appended to <its dir>/calls.
func fakeBinlogTool(t *testing.T, help string, helpExit int, decode string) string {
	t.Helper()
	if help != "" && !strings.HasSuffix(help, "\n") {
		help += "\n"
	}
	dir := t.TempDir()
	script := "#!/bin/sh\necho \"$*\" >> '" + dir + "/calls'\n" +
		"if [ \"$1\" = \"--help\" ]; then\ncat <<'EOF'\n" + help + "EOF\nexit " + strconv.Itoa(helpExit) + "\nfi\n" +
		"MODE=forward\nfor a in \"$@\"; do [ \"$a\" = \"--flashback\" ] && MODE=reverse; done\n" +
		"for a in \"$@\"; do ARCHIVE=\"$a\"; done\n" + decode + "\n"
	path := filepath.Join(dir, "binlog-tool")
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func toolCalls(tool string) []string {
	b, _ := os.ReadFile(filepath.Join(filepath.Dir(tool), "calls"))
	return strings.Split(strings.TrimSpace(string(b)), "\n")
}

func readText(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func absent(path string) bool {
	_, err := os.Stat(path)
	return os.IsNotExist(err)
}

func calledWith(tool, sub string) bool {
	for _, c := range toolCalls(tool) {
		if strings.Contains(c, sub) {
			return true
		}
	}
	return false
}

// ---- the probe ----

// The option is matched on its own line of the listing, not on a word of a description or of the variables table.
func TestBinlogHelpFlashbackOptionLine(t *testing.T) {
	for _, c := range []struct {
		line string
		want bool
	}{
		{"  -B, --flashback     Flashback feature can rollback you committed data to a\n", true},
		{"  --flashback         x\n", true},
		{"  --flashback=name    x\n", true},
		{"  -B, --flashback\r\n", true},
		{"                      --flashback is not available here\n", false},
		{"  -d, --database=name List entries, not with --flashback\n", false},
		{"flashback                         FALSE\n", false},
		{"  --flashback-extra   x\n", false},
		{"  --no-flashback      x\n", false},
	} {
		if got := binlogHelpFlashback.MatchString(c.line); got != c.want {
			t.Errorf("%q matched=%t, want %t", c.line, got, c.want)
		}
	}
	if !binlogHelpFlashback.MatchString(helpOffersFlashback) || binlogHelpFlashback.MatchString(helpLacksFlashback) {
		t.Error("the two listings are read the wrong way round")
	}
}

// Only a whole listing without the option establishes that it is absent: everything else is "attempt it".
func TestBinlogLacksFlashback(t *testing.T) {
	// a listing longer than the bound that offers the option on its FIRST line (the part the bound drops), then
	// options without end, and its --help and --version lines last: what is kept looks like a listing without it
	longTool := filepath.Join(t.TempDir(), "long")
	long := `echo "  -B, --flashback     x"; i=0; while [ $i -lt 4000 ]; do echo "  --option$i=name   a description long enough to fill the buffer, number $i"; i=$((i+1)); done; ` +
		`echo "  -?, --help          Display this help and exit."; echo "  -V, --version       Print version and exit."`
	if err := os.WriteFile(longTool, []byte("#!/bin/sh\n"+long+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name string
		tool string
		want bool
	}{
		{"a listing without the option", fakeBinlogTool(t, helpLacksFlashback, 0, decodeOK), true},
		{"a listing with the option", fakeBinlogTool(t, helpOffersFlashback, 0, decodeOK), false},
		{"the option, help exits 1", fakeBinlogTool(t, helpOffersFlashback, 1, decodeOK), false},
		{"no option, help exits 1", fakeBinlogTool(t, helpLacksFlashback, 1, decodeOK), false},
		{"no output", fakeBinlogTool(t, "", 0, decodeOK), false},
		{"not an option listing", fakeBinlogTool(t, "usage: wrapper <command>\n", 0, decodeOK), false},
		{"a listing without --version", fakeBinlogTool(t, "  -?, --help          Display this help and exit.\n", 0, decodeOK), false},
		{"a listing longer than the bound", longTool, false},
		{"not runnable", filepath.Join(t.TempDir(), "missing"), false},
	} {
		if got := binlogLacksFlashback(c.tool, 10*time.Second); got != c.want {
			t.Errorf("%s: lacks=%t, want %t", c.name, got, c.want)
		}
	}
}

// A utility that never answers is not "lacking": it is asked for the reverse preview, as before, within the deadline.
func TestBinlogLacksFlashbackHungProbe(t *testing.T) {
	dir := t.TempDir()
	pidFile := dir + "/pid"
	bin := dir + "/hung"
	if err := os.WriteFile(bin, []byte("#!/bin/sh\necho $$ > "+pidFile+"\nexec sleep 60\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if binlogLacksFlashback(bin, 300*time.Millisecond) {
		t.Fatal("a hung utility does not establish anything")
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("probe took %s, want about the 300ms deadline", d)
	}
	if pid := readPid(t, pidFile); !gone(pid) {
		_ = syscall.Kill(pid, syscall.SIGKILL)
		t.Errorf("process %d still running after the probe returned", pid)
	}
}

// A child that inherited the output pipe must not hold the probe past the deadline plus binlogHelpWaitDelay.
func TestBinlogLacksFlashbackChildHoldsThePipe(t *testing.T) {
	dir := t.TempDir()
	childFile := dir + "/child"
	bin := dir + "/binlog"
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nsleep 60 &\necho $! > "+childFile+"\nwait\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if b, err := os.ReadFile(childFile); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		}
	})
	start := time.Now()
	if binlogLacksFlashback(bin, 300*time.Millisecond) {
		t.Fatal("a hung utility does not establish anything")
	}
	if d := time.Since(start); d > 300*time.Millisecond+binlogHelpWaitDelay+2*time.Second {
		t.Errorf("probe took %s, want at most the deadline plus the wait delay", d)
	}
}

// ---- decodeLostEvents: the reverse preview ----

type previewFixture struct {
	server  *ServerMonitor
	crash   *Crash
	archive string
	log     *s18log.TermLog
}

func newPreviewFixture(t *testing.T, tool string) *previewFixture {
	t.Helper()
	c, server := newStagingTestServer(t)
	c.Conf.Verbose = true
	c.Conf.BackupMysqlbinlogPath = tool
	tl := s18log.NewTermLog(64)
	c.tlog = &tl
	dir := t.TempDir()
	f := &previewFixture{server: server, archive: filepath.Join(dir, "enc-server1-bin.000001"), log: &tl}
	f.replaceArchive(t, "the capture of the first rejoin")
	f.crash = &Crash{URL: server.URL, ArchiveDir: dir, DeltaArchive: f.archive, DeltaAnalyzed: true, DeltaTransactions: 5, DeltaRowEvents: 5, DeltaFlashable: true}
	return f
}

// replaceArchive writes the archive as saveBinlog does: a new capture under the same pathname.
func (f *previewFixture) replaceArchive(t *testing.T, content string) {
	t.Helper()
	if err := os.WriteFile(f.archive+".new", []byte(content), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(f.archive+".new", f.archive); err != nil {
		t.Fatal(err)
	}
}

func (f *previewFixture) lines(level string) (out []string) {
	for _, s := range f.log.Buffer {
		if s != "" && strings.Contains(s, level+" ") {
			out = append(out, s)
		}
	}
	return
}

func (f *previewFixture) leftovers(t *testing.T) []string {
	t.Helper()
	m, _ := filepath.Glob(f.archive + "*.tmp-*")
	return m
}

// The reverse preview is asked of the utility when the delta is reversible and the utility is not known to lack
// the option; the forward preview does not depend on it.
func TestDecodeLostEventsReversePreviewGate(t *testing.T) {
	t.Run("a delta that is not reversible: no reverse decode, no probe", func(t *testing.T) {
		tool := fakeBinlogTool(t, helpOffersFlashback, 0, decodeOK)
		f := newPreviewFixture(t, tool)
		f.crash.DeltaFlashable = false
		f.server.decodeLostEvents(f.crash, f.archive)
		if calls := toolCalls(tool); len(calls) != 1 || !strings.Contains(calls[0], "-vv") {
			t.Errorf("only the forward decode runs: %v", calls)
		}
		if f.crash.DeltaDecoded == "" || f.crash.DeltaFlashbackDecoded != "" || !absent(f.archive+".flashback.sql") {
			t.Errorf("record: forward %q reverse %q", f.crash.DeltaDecoded, f.crash.DeltaFlashbackDecoded)
		}
	})
	t.Run("a utility known to lack --flashback is not invoked with it", func(t *testing.T) {
		tool := fakeBinlogTool(t, helpLacksFlashback, 0, decodeOK)
		f := newPreviewFixture(t, tool)
		f.server.decodeLostEvents(f.crash, f.archive)
		if calledWith(tool, "--flashback") {
			t.Fatalf("--flashback was invoked: %v", toolCalls(tool))
		}
		if got := readText(t, f.archive+".sql"); !strings.HasPrefix(got, "-- forward ") || f.crash.DeltaDecoded != f.archive+".sql" {
			t.Errorf("the forward preview is published as before: %q %q", got, f.crash.DeltaDecoded)
		}
		if f.crash.DeltaFlashbackDecoded != "" || !absent(f.archive+".flashback.sql") || len(f.leftovers(t)) != 0 {
			t.Errorf("no reverse preview: record %q", f.crash.DeltaFlashbackDecoded)
		}
		if !f.crash.DeltaFlashable || f.crash.DeltaTransactions != 5 {
			t.Errorf("the verdict is not this function's to change: %+v", f.crash)
		}
		if info := f.lines("INFO"); len(info) != 1 || !strings.Contains(info[0], "does not offer the --flashback option") {
			t.Errorf("one INFO line says why: %v", info)
		}
		if e := f.lines("ERROR"); len(e) != 0 {
			t.Errorf("not an error: %v", e)
		}
	})
	t.Run("a utility that offers it publishes both previews", func(t *testing.T) {
		tool := fakeBinlogTool(t, helpOffersFlashback, 0, decodeOK)
		f := newPreviewFixture(t, tool)
		f.server.decodeLostEvents(f.crash, f.archive)
		if !strings.HasPrefix(readText(t, f.archive+".sql"), "-- forward ") || !strings.HasPrefix(readText(t, f.archive+".flashback.sql"), "-- reverse ") {
			t.Error("both previews are published")
		}
		if f.crash.DeltaDecoded == "" || f.crash.DeltaFlashbackDecoded != f.archive+".flashback.sql" || len(f.leftovers(t)) != 0 {
			t.Errorf("record: forward %q reverse %q, leftovers %v", f.crash.DeltaDecoded, f.crash.DeltaFlashbackDecoded, f.leftovers(t))
		}
		if st, _ := os.Stat(f.archive + ".flashback.sql"); st.Mode().Perm()&^0o644 != 0 {
			t.Errorf("mode %v is wider than 0644", st.Mode().Perm())
		}
		// the forward decode, the probe and the reverse decode ran the one utility
		if calls := toolCalls(tool); len(calls) != 3 || !strings.Contains(calls[0], "-vv") || calls[1] != "--help" || !strings.HasPrefix(calls[2], "--flashback -v") {
			t.Errorf("calls: %v", calls)
		}
		if e := f.lines("ERROR"); len(e) != 0 {
			t.Errorf("errors: %v", e)
		}
	})
	t.Run("an unknown capability is attempted", func(t *testing.T) {
		for name, tool := range map[string]string{
			"help exits 1":          fakeBinlogTool(t, "", 1, decodeOK),
			"help is not a listing": fakeBinlogTool(t, "usage: wrapper\n", 0, decodeOK),
		} {
			f := newPreviewFixture(t, tool)
			f.server.decodeLostEvents(f.crash, f.archive)
			if !calledWith(tool, "--flashback -v") || f.crash.DeltaFlashbackDecoded == "" || !strings.HasPrefix(readText(t, f.archive+".flashback.sql"), "-- reverse ") {
				t.Errorf("%s: the reverse decode is attempted and published: %v", name, toolCalls(tool))
			}
		}
	})
}

// A reverse decode that fails or writes nothing leaves no reverse preview: no file, no path, no temporary file.
func TestDecodeLostEventsReverseFailureLeavesNoPreview(t *testing.T) {
	for name, c := range map[string]struct{ decode, errHas string }{
		"fails after partial stdout": {decodeReverseFail, "exit status 1"},
		"exit status 0, no output":   {decodeReverseNone, "wrote nothing"},
	} {
		tool := fakeBinlogTool(t, helpOffersFlashback, 0, c.decode)
		f := newPreviewFixture(t, tool)
		f.server.decodeLostEvents(f.crash, f.archive)
		if f.crash.DeltaFlashbackDecoded != "" || !absent(f.archive+".flashback.sql") || len(f.leftovers(t)) != 0 {
			t.Errorf("%s: record %q, file absent %t, leftovers %v", name, f.crash.DeltaFlashbackDecoded, absent(f.archive+".flashback.sql"), f.leftovers(t))
		}
		if f.crash.DeltaDecoded == "" || !strings.HasPrefix(readText(t, f.archive+".sql"), "-- forward ") {
			t.Errorf("%s: the forward preview is not affected", name)
		}
		if e := f.lines("ERROR"); len(e) != 1 || !strings.Contains(e[0], "Could not render flashback") || !strings.Contains(e[0], c.errHas) {
			t.Errorf("%s: one ERROR with the reason: %v", name, e)
		}
		if strings.Contains(strings.Join(f.lines("ERROR"), ""), "partial reverse") || strings.Contains(strings.Join(f.lines("ERROR"), ""), "boom") {
			t.Errorf("%s: the log carries what the utility wrote", name)
		}
	}
}

// The archive was just written over an earlier capture of the same crash, and the re-armed record still carries
// that capture's reverse preview: whatever stops this decode from producing one, that preview does not stay.
func TestDecodeLostEventsReverseOfAReplacedArchive(t *testing.T) {
	prepare := func(t *testing.T) (*previewFixture, Crash) {
		f := newPreviewFixture(t, fakeBinlogTool(t, helpOffersFlashback, 0, decodeOK))
		f.server.decodeLostEvents(f.crash, f.archive) // the first rejoin: both previews of the first capture
		if f.crash.DeltaFlashbackDecoded == "" {
			t.Fatal("setup: no reverse preview")
		}
		re := *f.crash // rearmRejoin: mat := *newest
		f.replaceArchive(t, "the NEW capture of the re-armed rejoin")
		return f, re
	}
	assertGone := func(t *testing.T, f *previewFixture, re *Crash, why string) {
		t.Helper()
		if re.DeltaFlashbackDecoded != "" || !absent(f.archive+".flashback.sql") {
			t.Errorf("%s: the reverse preview of the replaced capture stayed: record %q", why, re.DeltaFlashbackDecoded)
		}
		// the backfill finds nothing to link, on this record and on one that lost its paths
		lost := &Crash{ArchiveDir: re.ArchiveDir}
		lost.backfillDeltaFromArchiveDir()
		if lost.DeltaFlashbackDecoded != "" {
			t.Errorf("%s: the backfill linked %q", why, lost.DeltaFlashbackDecoded)
		}
	}
	t.Run("the utility lacks --flashback", func(t *testing.T) {
		f, re := prepare(t)
		f.server.ClusterGroup.Conf.BackupMysqlbinlogPath = fakeBinlogTool(t, helpLacksFlashback, 0, decodeOK)
		f.server.decodeLostEvents(&re, f.archive)
		assertGone(t, f, &re, "unsupported")
		if re.DeltaDecoded == "" || !strings.HasPrefix(readText(t, re.DeltaDecoded), "-- forward ") {
			t.Error("the forward preview renders the new archive")
		}
	})
	t.Run("the delta is not reversible", func(t *testing.T) {
		f, re := prepare(t)
		re.DeltaFlashable = false
		f.server.decodeLostEvents(&re, f.archive)
		assertGone(t, f, &re, "not reversible")
	})
	t.Run("the reverse decode fails", func(t *testing.T) {
		f, re := prepare(t)
		f.server.ClusterGroup.Conf.BackupMysqlbinlogPath = fakeBinlogTool(t, helpOffersFlashback, 0, decodeReverseFail)
		f.server.decodeLostEvents(&re, f.archive)
		assertGone(t, f, &re, "failed")
	})
	t.Run("the utility does not exist", func(t *testing.T) {
		f, re := prepare(t)
		f.server.ClusterGroup.Conf.BackupMysqlbinlogPath = filepath.Join(t.TempDir(), "missing")
		f.server.decodeLostEvents(&re, f.archive)
		assertGone(t, f, &re, "no utility")
	})
	t.Run("the reverse decode succeeds: it replaces the old one", func(t *testing.T) {
		f, re := prepare(t)
		old := readText(t, f.archive+".flashback.sql")
		f.server.decodeLostEvents(&re, f.archive)
		if got := readText(t, re.DeltaFlashbackDecoded); got == old || !strings.HasPrefix(got, "-- reverse ") {
			t.Errorf("the reverse preview must render the new archive: %q", got)
		}
	})
	t.Run("an old reverse preview that cannot be removed does not stop the decode", func(t *testing.T) {
		f, re := prepare(t)
		os.Remove(f.archive + ".flashback.sql")
		if err := os.MkdirAll(filepath.Join(f.archive+".flashback.sql", "not-empty"), 0o755); err != nil { // os.Remove fails on it
			t.Fatal(err)
		}
		re.DeltaFlashbackDecoded = f.archive + ".flashback.sql"
		f.server.decodeLostEvents(&re, f.archive)
		if re.DeltaFlashbackDecoded != "" {
			t.Errorf("the record must not advertise it: %q", re.DeltaFlashbackDecoded)
		}
		if re.DeltaDecoded == "" || !strings.HasPrefix(readText(t, re.DeltaDecoded), "-- forward ") {
			t.Error("the forward preview is still published")
		}
		if e := f.lines("ERROR"); len(e) == 0 || !strings.Contains(strings.Join(e, "\n"), "Could not remove") {
			t.Errorf("the failed removal is logged: %v", e)
		}
	})
}

// Through saveBinlog, the product's way into decodeLostEvents.
func TestSaveBinlogReversePreview(t *testing.T) {
	setup := func(t *testing.T, tool string) (*ServerMonitor, *Crash, string, string) {
		f := newPreviewFixture(t, tool)
		c := f.server.ClusterGroup
		c.Conf.WorkingDir = t.TempDir()
		c.WorkingDir = c.Conf.WorkingDir
		f.server.ServerID = 1
		crash := &Crash{URL: f.server.URL, FailoverMasterLogFile: "bin.000001", ArchiveDir: filepath.Join(c.Conf.WorkingDir, c.Name, "crash-bin-20261209000000"), DeltaFlashable: true}
		return f.server, crash, filepath.Join(c.Conf.WorkingDir, c.Name+"-server1-bin.000001"), filepath.Join(crash.ArchiveDir, c.Name+"-server1-bin.000001")
	}
	t.Run("no new capture: the previews and their paths stay", func(t *testing.T) {
		server, crash, staging, archive := setup(t, fakeBinlogTool(t, helpOffersFlashback, 0, decodeOK))
		os.WriteFile(staging, []byte("capture of the first rejoin"), 0o640)
		if err := server.saveBinlog(crash); err != nil {
			t.Fatal(err)
		}
		fwd, rev := readText(t, archive+".sql"), readText(t, archive+".flashback.sql")
		re := *crash
		server.ClusterGroup.Conf.BackupMysqlbinlogPath = fakeBinlogTool(t, helpLacksFlashback, 0, decodeOK)
		if err := server.saveBinlog(&re); err != nil { // no staging file, the archive is there: nothing is decoded again
			t.Fatal(err)
		}
		if re.DeltaDecoded != archive+".sql" || re.DeltaFlashbackDecoded != archive+".flashback.sql" ||
			readText(t, archive+".sql") != fwd || readText(t, archive+".flashback.sql") != rev {
			t.Errorf("the previews of an unchanged archive were touched: %q %q", re.DeltaDecoded, re.DeltaFlashbackDecoded)
		}
	})
	t.Run("a new capture and no reverse decode: no reverse preview in the record, on disk or in crash.json", func(t *testing.T) {
		server, crash, staging, archive := setup(t, fakeBinlogTool(t, helpOffersFlashback, 0, decodeOK))
		os.WriteFile(staging, []byte("capture of the first rejoin"), 0o640)
		if err := server.saveBinlog(crash); err != nil {
			t.Fatal(err)
		}
		re := *crash
		os.WriteFile(staging, []byte("the NEW capture"), 0o640)
		server.ClusterGroup.Conf.BackupMysqlbinlogPath = fakeBinlogTool(t, helpLacksFlashback, 0, decodeOK)
		if err := server.saveBinlog(&re); err != nil {
			t.Fatal(err)
		}
		if readText(t, archive) != "the NEW capture" || re.DeltaFlashbackDecoded != "" || !absent(archive+".flashback.sql") {
			t.Errorf("stale reverse preview: record %q", re.DeltaFlashbackDecoded)
		}
		if re.DeltaDecoded == "" || !strings.HasPrefix(readText(t, archive+".sql"), "-- forward ") {
			t.Error("the forward preview renders the new archive")
		}
		if j := readText(t, re.ArchiveDir+"/crash.json"); !strings.Contains(j, `"deltaFlashbackDecoded": ""`) {
			t.Errorf("crash.json carries a reverse preview: %s", j)
		}
	})
}

// While a decode runs, the output is in a temporary file next to the preview that backfill cannot take for one.
func TestPublishFlashbackPreviewTemporaryFile(t *testing.T) {
	dir := t.TempDir()
	archive := filepath.Join(dir, "archive")
	os.WriteFile(archive, []byte("raw"), 0o640)
	out := archive + ".flashback.sql"
	tool := fakeBinlogTool(t, "", 0, `ls "$(dirname "$ARCHIVE")" > "$(dirname "$0")/during"; `+decodeOK)
	if err := publishFlashbackPreview(tool, archive, out); err != nil {
		t.Fatal(err)
	}
	var temps []string
	for _, n := range strings.Fields(readText(t, filepath.Join(filepath.Dir(tool), "during"))) {
		if n != "archive" {
			temps = append(temps, n)
		}
	}
	if len(temps) != 1 || !strings.HasPrefix(temps[0], "archive.flashback.sql.tmp-") {
		t.Fatalf("one temporary file next to the preview while it runs: %v", temps)
	}
	other := t.TempDir()
	os.WriteFile(filepath.Join(other, temps[0]), []byte("PARTIAL"), 0o600)
	crash := &Crash{ArchiveDir: other}
	crash.backfillDeltaFromArchiveDir()
	if crash.DeltaDecoded != "" || crash.DeltaFlashbackDecoded != "" {
		t.Errorf("the temporary file %s was linked as a preview: %+v", temps[0], crash)
	}
	// an existing preview is replaced by the new one only after a successful decode, and a rename that fails leaves no temporary file
	if err := os.MkdirAll(filepath.Join(dir, "b.flashback.sql", "not-empty"), 0o755); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(dir, "b"), []byte("raw"), 0o640)
	if err := publishFlashbackPreview(tool, filepath.Join(dir, "b"), filepath.Join(dir, "b.flashback.sql")); err == nil {
		t.Error("the rename onto a directory must fail the publication")
	}
	if m, _ := filepath.Glob(filepath.Join(dir, "b.flashback.sql.tmp-*")); len(m) != 0 {
		t.Errorf("temporary files left: %v", m)
	}
}

// The temporary files that interrupted decodes of this archive left next to it are removed when the archive is decoded
// again, whatever that decode then does; no other file is touched.
func TestDecodeLostEventsRemovesTheTemporaryFilesOfEarlierDecodes(t *testing.T) {
	// the name a real decode gives its temporary file, seen from inside the utility
	realTemp := func(t *testing.T, base string) string {
		dir := t.TempDir()
		os.WriteFile(filepath.Join(dir, base), []byte("raw"), 0o640)
		tool := fakeBinlogTool(t, "", 0, `ls "$(dirname "$ARCHIVE")" > "$(dirname "$0")/during"; `+decodeOK)
		if err := publishFlashbackPreview(tool, filepath.Join(dir, base), filepath.Join(dir, base+".flashback.sql")); err != nil {
			t.Fatal(err)
		}
		for _, n := range strings.Fields(readText(t, filepath.Join(filepath.Dir(tool), "during"))) {
			if strings.HasPrefix(n, base+".flashback.sql.tmp-") {
				return n
			}
		}
		t.Fatal("no temporary file seen while the utility ran")
		return ""
	}
	// the archive's directory: its own leftovers (own), and what must stay (keep, a directory and a symlink named like them)
	setup := func(t *testing.T, tool string) (f *previewFixture, own []string, keep map[string]string) {
		f = newPreviewFixture(t, tool)
		dir, base := filepath.Dir(f.archive), filepath.Base(f.archive)
		own = []string{base + ".flashback.sql.tmp-1", base + ".flashback.sql.tmp-4294967295", realTemp(t, base)}
		for _, n := range own {
			os.WriteFile(filepath.Join(dir, n), []byte("PARTIAL"), 0o600)
		}
		keep = map[string]string{
			"enc-server2-bin.000001.flashback.sql.tmp-7": "the temporary file of another archive",
			base + ".flashback.sql.tmp-":                 "no digits",
			base + ".flashback.sql.tmp-x7":               "not the name of a temporary file",
			base + ".flashback.sql.tmp-7.bak":            "a copy",
			base + ".sql.tmp-7":                          "not of the reverse preview",
			"crash.json":                                 "{}",
			"notes.txt":                                  "unrelated",
		}
		for n, c := range keep {
			os.WriteFile(filepath.Join(dir, n), []byte(c), 0o600)
		}
		os.MkdirAll(filepath.Join(dir, base+".flashback.sql.tmp-8"), 0o755)
		os.WriteFile(filepath.Join(dir, base+".flashback.sql.tmp-8", "inner"), []byte("inner"), 0o600)
		target := filepath.Join(t.TempDir(), "target")
		os.WriteFile(target, []byte("TARGET"), 0o600)
		if err := os.Symlink(target, filepath.Join(dir, base+".flashback.sql.tmp-9")); err != nil {
			t.Fatal(err)
		}
		return
	}
	listing := func(dir string) string {
		var names []string
		es, _ := os.ReadDir(dir)
		for _, e := range es {
			names = append(names, e.Name())
		}
		return strings.Join(names, "\n")
	}
	checkUntouched := func(t *testing.T, f *previewFixture, keep map[string]string) {
		t.Helper()
		dir, base := filepath.Dir(f.archive), filepath.Base(f.archive)
		for n, c := range keep {
			if got := readText(t, filepath.Join(dir, n)); got != c {
				t.Errorf("%s was touched: %q", n, got)
			}
		}
		link := filepath.Join(dir, base+".flashback.sql.tmp-9")
		if fi, err := os.Lstat(link); err != nil || fi.Mode()&os.ModeSymlink == 0 || readText(t, link) != "TARGET" {
			t.Errorf("the symlink or its target was touched: %v", err)
		}
		if readText(t, filepath.Join(dir, base+".flashback.sql.tmp-8", "inner")) != "inner" {
			t.Error("the directory was touched")
		}
		if readText(t, f.archive) != "the capture of the first rejoin" || readText(t, filepath.Join(dir, "crash.json")) != "{}" {
			t.Error("the raw archive or crash.json was touched")
		}
	}
	offers := func(decode string) func(*testing.T) string {
		return func(t *testing.T) string { return fakeBinlogTool(t, helpOffersFlashback, 0, decode) }
	}
	for _, c := range []struct {
		name               string
		tool               func(*testing.T) string
		reversible         bool
		forward, published bool
	}{
		{"the reverse decode succeeds", offers(decodeOK), true, true, true},
		{"the utility lacks --flashback", func(t *testing.T) string { return fakeBinlogTool(t, helpLacksFlashback, 0, decodeOK) }, true, true, false},
		{"the delta is not reversible", offers(decodeOK), false, true, false},
		{"the utility does not exist", func(t *testing.T) string { return filepath.Join(t.TempDir(), "missing") }, true, false, false},
		{"the reverse decode fails", offers(decodeReverseFail), true, true, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			f, own, keep := setup(t, c.tool(t))
			f.crash.DeltaFlashable = c.reversible
			f.server.decodeLostEvents(f.crash, f.archive)
			dir, base := filepath.Dir(f.archive), filepath.Base(f.archive)
			want := []string{base, base + ".flashback.sql.tmp-8", base + ".flashback.sql.tmp-9"}
			for n := range keep {
				want = append(want, n)
			}
			if c.forward {
				want = append(want, base+".sql")
			}
			if c.published {
				want = append(want, base+".flashback.sql")
			}
			sort.Strings(want)
			if got := listing(dir); got != strings.Join(want, "\n") {
				t.Errorf("the directory holds\n%s\nwant (none of %v, no new temporary file)\n%s", got, own, strings.Join(want, "\n"))
			}
			checkUntouched(t, f, keep)
			if c.published != (f.crash.DeltaFlashbackDecoded == f.archive+".flashback.sql") ||
				c.published && !strings.HasPrefix(readText(t, f.archive+".flashback.sql"), "-- reverse ") {
				t.Errorf("the reverse preview: record %q, want published %t", f.crash.DeltaFlashbackDecoded, c.published)
			}
		})
	}
	t.Run("the leftovers are gone before the next decode starts", func(t *testing.T) {
		f, own, keep := setup(t, "")
		f.server.ClusterGroup.Conf.BackupMysqlbinlogPath = fakeBinlogTool(t, helpOffersFlashback, 0, `ls "$(dirname "$ARCHIVE")" > "$(dirname "$0")/during"; `+decodeOK)
		f.server.decodeLostEvents(f.crash, f.archive)
		base := filepath.Base(f.archive)
		known := map[string]bool{base + ".flashback.sql.tmp-8": true, base + ".flashback.sql.tmp-9": true}
		for n := range keep {
			known[n] = true
		}
		for _, n := range own {
			known[n] = true
		}
		running := 0
		for _, n := range strings.Fields(readText(t, filepath.Join(filepath.Dir(f.server.ClusterGroup.Conf.BackupMysqlbinlogPath), "during"))) {
			switch {
			case slices.Contains(own, n):
				t.Errorf("%s was still there while the reverse decode ran", n)
			case strings.HasPrefix(n, base+".flashback.sql.tmp-") && !known[n]:
				running++
			}
		}
		if running != 1 {
			t.Errorf("%d temporary files of the running decode seen, want 1", running)
		}
	})
	t.Run("a cleanup that fails is logged and does not fail the capture", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root ignores directory permissions")
		}
		for _, c := range []struct {
			name      string
			mode      os.FileMode
			logged    string
			published bool
		}{
			{"the directory cannot be listed", 0o300, "Could not list", true},
			{"a leftover cannot be removed", 0o500, "Could not remove", false},
		} {
			t.Run(c.name, func(t *testing.T) {
				f, own, keep := setup(t, fakeBinlogTool(t, helpOffersFlashback, 0, decodeOK))
				dir := filepath.Dir(f.archive)
				t.Cleanup(func() { os.Chmod(dir, 0o755) })
				os.Chmod(dir, c.mode)
				f.server.decodeLostEvents(f.crash, f.archive)
				os.Chmod(dir, 0o755)
				if e := strings.Join(f.lines("ERROR"), "\n"); !strings.Contains(e, c.logged) {
					t.Errorf("no %q ERROR: %s", c.logged, e)
				}
				if absent(filepath.Join(dir, own[0])) {
					t.Error("the leftover was removed: the fixture does not fail the cleanup")
				}
				checkUntouched(t, f, keep)
				if c.published != (f.crash.DeltaFlashbackDecoded != "") || !f.crash.DeltaAnalyzed || !f.crash.DeltaFlashable || f.crash.DeltaTransactions != 5 {
					t.Errorf("record: reverse %q (published %t), verdict %+v", f.crash.DeltaFlashbackDecoded, c.published, f.crash)
				}
				if c.published && (!strings.HasPrefix(readText(t, f.archive+".sql"), "-- forward ") || !strings.HasPrefix(readText(t, f.archive+".flashback.sql"), "-- reverse ")) {
					t.Error("both previews are published as before")
				}
			})
		}
	})
}
