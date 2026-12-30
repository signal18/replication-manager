// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/plugins/monitors/rdbms"
	"github.com/signal18/replication-manager/utils/backupmgr"
	"github.com/signal18/replication-manager/utils/dbhelper"
	"github.com/signal18/replication-manager/utils/gtid"
	"github.com/signal18/replication-manager/utils/s18log"
	"github.com/signal18/replication-manager/utils/state"
	"github.com/signal18/replication-manager/utils/version"
	"github.com/sirupsen/logrus"
)

// fakeProbe is the primary as the coverage check reads it.
type fakeProbe struct {
	oldest      string
	oldestErr   error
	start       string
	startKnown  bool
	startErr    error
	state       string
	stateErr    error
	subset      bool
	subsetErr   error
	subsetCalls []string
	executed    bool // the backup's set is in the primary's gtid_executed
	executedErr error
	files       []dbhelper.BinaryLogFile
	filesErr    error
	onRead      func() // called at the start of every read of the primary: a test's interleaving point
	reads       int
	starts      map[string]reseedStartRead
	first       map[string]reseedFirstGTIDRead
	boundReads  []string
}

func (f *fakeProbe) read() {
	f.reads++
	if f.onRead != nil {
		f.onRead()
	}
}

func (f *fakeProbe) oldestLog() (string, error) { f.read(); return f.oldest, f.oldestErr }
func (f *fakeProbe) oldestStart(file string) (string, bool, error) {
	f.read()
	if f.starts != nil {
		f.boundReads = append(f.boundReads, "start "+file)
		read := f.starts[file]
		return read.pos, read.known, read.err
	}
	return f.start, f.startKnown, f.startErr
}
func (f *fakeProbe) firstBinlogGTIDs(file string, limit int) (gtid.List, error) {
	f.read()
	f.boundReads = append(f.boundReads, fmt.Sprintf("events %s %d", file, limit))
	read := f.first[file]
	return read.gtids, read.err
}
func (f *fakeProbe) binlogState() (string, error)     { f.read(); return f.state, f.stateErr }
func (f *fakeProbe) executedHas(string) (bool, error) { f.read(); return f.executed, f.executedErr }
func (f *fakeProbe) binlogFiles() ([]dbhelper.BinaryLogFile, error) {
	f.read()
	return f.files, f.filesErr
}
func (f *fakeProbe) purgedSubsetOf(g string) (bool, error) {
	f.read()
	f.subsetCalls = append(f.subsetCalls, g)
	return f.subset, f.subsetErr
}

// the primary of #2398 after the purge: its binary logs start at 0-10141662-4, it holds events
// of the former primary (server_id 15733912, last 7) and its own (10141662, last 8)
func issue2398Primary() *fakeProbe {
	return &fakeProbe{oldest: "binlog.000002", start: "0-10141662-4", startKnown: true, state: "0-15733912-7,0-10141662-8"}
}

func TestMariadbReseedCoverage(t *testing.T) {
	cases := []struct {
		name    string
		backup  string
		start   string
		known   bool
		state   string
		want    coverageVerdict
		reasonH string // a word the reason must hold
	}{
		{"#2398 old backup, its position purged", "0-10141662-1", "0-10141662-4", true, "0-15733912-7,0-10141662-8", coverageNotCovered, "purged"},
		{"#2398 newer backup, the primary holds it", "0-15733912-6", "0-10141662-4", true, "0-15733912-7,0-10141662-8", coverageCovered, ""},
		{"equal to the start of the oldest log", "0-10141662-4", "0-10141662-4", true, "0-10141662-8", coverageCovered, ""},
		{"nothing purged: the oldest log starts empty", "0-10141662-1", "", true, "0-10141662-8", coverageCovered, ""},
		{"NULL start is not an empty start", "0-10141662-5", "", false, "0-10141662-8", coverageUnknown, "oldest binary log"},
		{"missing domain counts as purged when the log starts past 0", "1-1-9", "0-1-5", true, "0-1-8,1-1-9", coverageNotCovered, "domain 0"},
		{"empty backup position", "", "0-1-5", true, "0-1-8", coverageUnknown, "no GTID"},
		{"malformed backup position", "0-1", "0-1-5", true, "0-1-8", coverageUnknown, "not readable"},
		{"malformed start is not skipped", "0-1-9", "0-1-x", true, "0-1-12", coverageUnknown, "not readable"},
		{"malformed state", "0-1-9", "0-1-5", true, "garbage", coverageUnknown, "not readable"},
		{"empty binlog state", "0-1-9", "0-1-5", true, "", coverageUnknown, "empty"},
		{"backup ahead of the primary", "0-10141662-20", "0-10141662-4", true, "0-10141662-8", coverageNotCovered, "ahead"},
		{"backup not on the primary's history (server_id unknown to it)", "0-77-6", "0-10141662-4", true, "0-10141662-8", coverageNotCovered, "no event of server_id 77"},
		{"domain absent from the primary's state", "5-1-9", "", true, "0-1-8", coverageUnknown, "domain 5"},
		{"a backup domain the primary's log starts past is purged, not unknown", "5-1-9", "0-1-5", true, "0-1-8", coverageNotCovered, "domain 0"},
		{"two domains, one purged", "0-1-9,1-1-2", "0-1-5,1-1-4", true, "0-1-9,1-1-9", coverageNotCovered, "domain 1"},
		{"two domains, both held", "0-1-9,1-1-5", "0-1-5,1-1-4", true, "0-1-9,1-1-9", coverageCovered, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := mariadbReseedCoverage(c.backup, c.start, c.known, c.state)
			if got.Verdict != c.want {
				t.Fatalf("verdict %v (%s), want %v", got.Verdict, got.Reason, c.want)
			}
			if c.reasonH != "" && !strings.Contains(got.Reason, c.reasonH) {
				t.Fatalf("reason %q does not mention %q", got.Reason, c.reasonH)
			}
			if got.Verdict == coverageCovered && got.Reason != "" {
				t.Fatalf("covered with a reason: %q", got.Reason)
			}
		})
	}
}

func files(names ...string) []dbhelper.BinaryLogFile {
	out := make([]dbhelper.BinaryLogFile, len(names))
	for i, n := range names {
		out[i] = dbhelper.BinaryLogFile{Name: n, Size: 1000}
	}
	return out
}

func TestReseedCoverageFirstRetainedGTID(t *testing.T) {
	for _, tc := range []struct {
		name, backup, state string
		server, seq         uint64
		want                coverageVerdict
	}{
		{"same earlier", "0-1-5", "0-1-8", 1, 4, coverageCovered},
		{"same equal", "0-1-5", "0-1-8", 1, 5, coverageCovered},
		{"same adjacent", "0-1-5", "0-1-8", 1, 6, coverageUnknown},
		{"same later after rebuild", "0-59967083-4", "0-59967083-8", 59967083, 7, coverageUnknown},
		{"new backup after rebuild", "0-59967083-8", "0-59967083-8", 59967083, 7, coverageCovered},
		{"different earlier", "0-1-5", "0-1-8,0-2-4", 2, 4, coverageCovered},
		{"different equal", "0-1-5", "0-1-8,0-2-5", 2, 5, coverageUnknown},
		{"different later after rebuild with ordinary transaction", "0-59967083-4", "0-10859338-7,0-59967083-8", 10859338, 7, coverageNotCovered},
		{"complete log despite same state", "0-59967083-4", "0-10859338-7,0-59967083-8", 59967083, 1, coverageCovered},
		{"highest backup sequence decides", "0-1-8,0-2-5", "0-1-8,0-2-5", 1, 7, coverageCovered},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &fakeProbe{oldest: "b.1", startKnown: true, state: tc.state, files: files("b.1"),
				first: map[string]reseedFirstGTIDRead{"b.1": {gtids: gtid.List{{ServerID: tc.server, SeqNo: tc.seq}}}}}
			if base := mariadbReseedCoverage(tc.backup, "", true, tc.state); base != covered() {
				t.Fatalf("old verdict must be covered: %+v", base)
			}
			got := evaluateReseedCoverage(p, "primary", false, true, reseedPosition{GTID: tc.backup})
			if got.Verdict != tc.want || !slices.Equal(p.boundReads, []string{"events b.1 10"}) {
				t.Fatalf("%+v, want %v; bounded reads %v", got, tc.want, p.boundReads)
			}
			if got.Verdict != coverageCovered {
				for _, text := range []string{"first transaction the primary still holds", tc.backup, fmt.Sprintf("0-%d-%d", tc.server, tc.seq), "b.1"} {
					if !strings.Contains(got.Reason, text) {
						t.Errorf("%q does not name %q", got.Reason, text)
					}
				}
			}
		})
	}
}

func TestReseedCoverageMissingDomainBoundedReads(t *testing.T) {
	readErr := errors.New("unavailable")
	for _, tc := range []struct {
		name        string
		second      reseedStartRead
		first, next reseedFirstGTIDRead
		want        coverageVerdict
		reads       []string
	}{
		{"following list reached", reseedStartRead{pos: "1-7-5,1-5-3", known: true}, reseedFirstGTIDRead{}, reseedFirstGTIDRead{}, coverageCovered,
			[]string{"start b.1", "events b.1 60", "start b.2"}},
		{"following list not reached", reseedStartRead{pos: "1-7-6,1-5-3", known: true}, reseedFirstGTIDRead{}, reseedFirstGTIDRead{}, coverageUnknown,
			[]string{"start b.1", "events b.1 60", "start b.2"}},
		{"empty log then transaction", reseedStartRead{known: true}, reseedFirstGTIDRead{}, reseedFirstGTIDRead{gtids: gtid.List{{DomainID: 1, ServerID: 5, SeqNo: 5}}}, coverageCovered,
			[]string{"start b.1", "events b.1 60", "start b.2", "events b.2 60"}},
		{"domain not found within three logs", reseedStartRead{known: true}, reseedFirstGTIDRead{}, reseedFirstGTIDRead{}, coverageUnknown,
			[]string{"start b.1", "events b.1 60", "start b.2", "events b.2 60", "start b.3", "events b.3 60"}},
		{"NULL list stops reads", reseedStartRead{}, reseedFirstGTIDRead{}, reseedFirstGTIDRead{}, coverageUnknown,
			[]string{"start b.1", "events b.1 60", "start b.2"}},
		{"malformed list stops reads", reseedStartRead{pos: "1-7", known: true}, reseedFirstGTIDRead{}, reseedFirstGTIDRead{}, coverageUnknown,
			[]string{"start b.1", "events b.1 60", "start b.2"}},
		{"list error stops reads", reseedStartRead{err: readErr}, reseedFirstGTIDRead{}, reseedFirstGTIDRead{}, coverageUnknown,
			[]string{"start b.1", "events b.1 60", "start b.2"}},
		{"event error stops reads", reseedStartRead{}, reseedFirstGTIDRead{err: readErr}, reseedFirstGTIDRead{}, coverageUnknown,
			[]string{"start b.1", "events b.1 60"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &fakeProbe{oldest: "b.1", state: "0-1-8,1-5-9", files: files("b.1", "b.2", "b.3", "b.4"),
				starts: map[string]reseedStartRead{"b.1": {pos: "0-1-5", known: true}, "b.2": tc.second, "b.3": {known: true}},
				first:  map[string]reseedFirstGTIDRead{"b.1": tc.first, "b.2": tc.next, "b.4": {gtids: gtid.List{{DomainID: 1, ServerID: 5, SeqNo: 5}}}}}
			got := evaluateReseedCoverage(p, "primary", false, true, reseedPosition{GTID: "0-1-5,1-5-5"})
			if got.Verdict != tc.want || !slices.Equal(p.boundReads, tc.reads) {
				t.Fatalf("%+v, want %v; reads %v, want %v", got, tc.want, p.boundReads, tc.reads)
			}
		})
	}
}

func TestReseedCoverageConfirmedRefusalTakesPrecedence(t *testing.T) {
	uncertain := gtid.Gtid{DomainID: 0, ServerID: 1, SeqNo: 6}
	refused := gtid.Gtid{DomainID: 1, ServerID: 2, SeqNo: 6}
	for _, first := range []gtid.List{{uncertain, refused}, {refused, uncertain}} {
		p := &fakeProbe{oldest: "b.1", startKnown: true, state: "0-1-8,1-1-8,1-2-6", files: files("b.1"),
			first: map[string]reseedFirstGTIDRead{"b.1": {gtids: first}}}
		if got := evaluateReseedCoverage(p, "primary", false, true, reseedPosition{GTID: "0-1-5,1-1-5"}); got.Verdict != coverageNotCovered || !strings.Contains(got.Reason, "1-2-6") {
			t.Fatalf("%v: %+v", first, got)
		}
	}
}

func TestReseedCoverageNoSupplementaryReads(t *testing.T) {
	for _, tc := range []struct {
		name         string
		mysql, maria bool
		pos          reseedPosition
		probe        *fakeProbe
		want         reseedCoverage
		reads        int
	}{
		{"complete list", false, true, reseedPosition{GTID: "0-1-5"}, &fakeProbe{oldest: "b.1", start: "0-1-5", startKnown: true, state: "0-1-8"}, covered(), 3},
		{"old refusal unchanged", false, true, reseedPosition{GTID: "0-1-5"}, &fakeProbe{oldest: "b.1", startKnown: true, state: "0-1-4"}, mariadbReseedCoverage("0-1-5", "", true, "0-1-4"), 3},
		{"MySQL and Percona", true, false, reseedPosition{GTID: "u:1-5"}, &fakeProbe{subset: true, executed: true}, covered(), 2},
		{"file position", false, false, reseedPosition{Source: "primary", File: "b.1", Pos: 4}, &fakeProbe{files: files("b.1")}, covered(), 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := evaluateReseedCoverage(tc.probe, "primary", tc.mysql, tc.maria, tc.pos)
			if got != tc.want || tc.probe.reads != tc.reads || len(tc.probe.boundReads) != 0 {
				t.Fatalf("got %+v, want %+v; %d reads, want %d (additional %v)", got, tc.want, tc.probe.reads, tc.reads, tc.probe.boundReads)
			}
		})
	}
}

func TestReseedCoverageProbeCachesSupplementaryReads(t *testing.T) {
	for _, tc := range []string{"cached success", "cached events error", "cached list error"} {
		t.Run(tc, func(t *testing.T) {
			cl, db1, _ := newReseedCoverageCluster(t)
			logger := logrus.New()
			logger.SetOutput(io.Discard)
			cl.SqlErrorLog, cl.SqlGeneralLog = logger, logger
			cl.SQLErrorLog, cl.SQLGeneralLog = s18log.NewHttpLog(20), s18log.NewHttpLog(20)
			d, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
			if err != nil {
				t.Fatal(err)
			}
			defer d.Close()
			db1.Conn = sqlx.NewDb(d, "mysql")
			mock.ExpectQuery("SHOW BINARY LOGS").WillReturnRows(sqlmock.NewRows([]string{"Log_name", "File_size"}).AddRow("b.1", 100).AddRow("b.2", 100))
			mock.ExpectQuery("SELECT BINLOG_GTID_POS(?, 4)").WithArgs("b.1").WillReturnRows(sqlmock.NewRows([]string{"pos"}).AddRow(""))
			mock.ExpectQuery("SELECT @@GLOBAL.gtid_binlog_state").WillReturnRows(sqlmock.NewRows([]string{"state"}).AddRow("0-1-8"))
			readErr := errors.New("binlog unavailable")
			q := mock.ExpectQuery("SHOW BINLOG EVENTS IN 'b.1' LIMIT 10")
			want := coverageCovered
			if tc == "cached events error" {
				q.WillReturnError(readErr)
				want = coverageUnknown
			} else {
				q.WillReturnRows(sqlmock.NewRows([]string{"Log_name", "Pos", "Event_type", "Server_id", "End_log_pos", "Info"}))
				q := mock.ExpectQuery("SELECT BINLOG_GTID_POS(?, 4)").WithArgs("b.2")
				if tc == "cached list error" {
					q.WillReturnError(readErr)
					want = coverageUnknown
				} else {
					q.WillReturnRows(sqlmock.NewRows([]string{"pos"}).AddRow("0-1-5"))
				}
			}
			p := newServerReseedProbe(db1)
			for _, pos := range []string{"0-1-5", "0-1-6"} {
				got := evaluateReseedCoverage(p, db1.URL, false, true, reseedPosition{GTID: pos})
				if got.Verdict != want || (want == coverageUnknown && !strings.Contains(got.Reason, readErr.Error())) {
					t.Fatalf("at %s: %+v, want %v", pos, got, want)
				}
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// A file and position is comparable with the primary's binary logs only when the backup was
// taken from the primary itself: the same name on two servers is two unrelated files.
func TestPositionalCoverage(t *testing.T) {
	const primary = "db1:3306"
	list := files("binlog.000002", "binlog.000003", "binlog.000004")
	pos := func(file string, p uint64, source string) reseedPosition {
		return reseedPosition{File: file, Pos: p, Source: source}
	}
	cases := []struct {
		name string
		pos  reseedPosition
		list []dbhelper.BinaryLogFile
		want coverageVerdict
		word string
	}{
		{"the primary's own backup, file held", pos("binlog.000003", 442, primary), list, coverageCovered, ""},
		{"the oldest file itself", pos("binlog.000002", 4, primary), list, coverageCovered, ""},
		{"the end of the file", pos("binlog.000004", 1000, primary), list, coverageCovered, ""},
		{"past the end of the file", pos("binlog.000004", 1001, primary), list, coverageNotCovered, "past the end"},
		{"the primary's own backup, file purged", pos("binlog.000001", 442, primary), list, coverageNotCovered, "purged"},
		{"after the newest file", pos("binlog.000009", 4, primary), list, coverageNotCovered, "after the primary's newest"},
		{"a name base the primary does not use", pos("mysql-bin.000003", 4, primary), list, coverageUnknown, "not a binary log"},
		{"a gap in the list", pos("binlog.000003", 4, primary), files("binlog.000002", "binlog.000004"), coverageUnknown, "not in the primary's list"},
		// another server's file whose name compares favourably with the primary's: not accepted
		{"another server's backup, same base, file name after the oldest", pos("binlog.000003", 442, "db2:3306"), list, coverageUnknown, "cannot be compared"},
		{"another server's backup, file name in the list", pos("binlog.000004", 4, "db2:3306"), list, coverageUnknown, "cannot be compared"},
		{"no source recorded", pos("binlog.000003", 442, ""), list, coverageUnknown, "cannot be compared"},
		// DOCUMENTED LIMIT, not a wanted answer: a binary log name the primary reuses after RESET MASTER, or
		// after the server was rebuilt under the same name, is the same name for other content. The record
		// holds no server uuid and no log creation time, so nothing here can tell the two apart: accepted.
		{"same server, name reused after a reset (cannot be established)", pos("binlog.000003", 442, primary), files("binlog.000001", "binlog.000002", "binlog.000003"), coverageCovered, ""},
		{"no position in the file", pos("binlog.000003", 0, primary), list, coverageUnknown, "no position"},
		{"the primary lists nothing", pos("binlog.000003", 442, primary), nil, coverageUnknown, "lists no binary log"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := positionalCoverage(c.pos, primary, c.list)
			if got.Verdict != c.want || (c.word != "" && !strings.Contains(got.Reason, c.word)) {
				t.Fatalf("%v %q, want %v %q", got.Verdict, got.Reason, c.want, c.word)
			}
		})
	}
}

func TestEvaluateReseedCoverage(t *testing.T) {
	const primary = "db1:3306"
	gtidPos := func(g string) reseedPosition {
		return reseedPosition{GTID: g, File: "binlog.000001", Pos: 442, Source: primary}
	}
	t.Run("MySQL GTID set the primary purged past", func(t *testing.T) {
		p := &fakeProbe{subset: false, executed: true}
		if got := evaluateReseedCoverage(p, primary, true, false, gtidPos("uuid:1-5")); got.Verdict != coverageNotCovered {
			t.Fatalf("%+v", got)
		}
		if len(p.subsetCalls) != 1 || p.subsetCalls[0] != "uuid:1-5" {
			t.Fatalf("the backup's set is what is compared: %v", p.subsetCalls)
		}
	})
	t.Run("MySQL GTID set held and on the primary's history", func(t *testing.T) {
		if got := evaluateReseedCoverage(&fakeProbe{subset: true, executed: true}, primary, true, false, gtidPos("uuid:1-5")); got.Verdict != coverageCovered {
			t.Fatalf("%+v", got)
		}
	})
	t.Run("MySQL: purge is covered but the backup holds GTIDs the primary never executed", func(t *testing.T) {
		got := evaluateReseedCoverage(&fakeProbe{subset: true, executed: false}, primary, true, false, gtidPos("uuid:1-5,other:1-3"))
		if got.Verdict != coverageNotCovered || !strings.Contains(got.Reason, "never executed") {
			t.Fatalf("a purge-only check accepts a backup on another history: %+v", got)
		}
	})
	t.Run("MySQL reads that fail are unknown, never covered", func(t *testing.T) {
		for name, p := range map[string]*fakeProbe{
			"purged":   {subsetErr: errors.New("boom"), executed: true},
			"executed": {subset: true, executedErr: errors.New("boom")},
		} {
			if got := evaluateReseedCoverage(p, primary, true, false, gtidPos("uuid:1-5")); got.Verdict != coverageUnknown {
				t.Fatalf("%s: %+v", name, got)
			}
		}
	})
	t.Run("MySQL with no set recorded", func(t *testing.T) {
		if got := evaluateReseedCoverage(&fakeProbe{subset: true, executed: true}, primary, true, false, reseedPosition{GTID: " ", File: "binlog.000001", Pos: 4, Source: primary}); got.Verdict != coverageUnknown {
			t.Fatalf("%+v", got)
		}
	})
	t.Run("MariaDB #2398", func(t *testing.T) {
		if got := evaluateReseedCoverage(issue2398Primary(), primary, false, true, gtidPos("0-10141662-1")); got.Verdict != coverageNotCovered {
			t.Fatalf("old backup: %+v", got)
		}
		if got := evaluateReseedCoverage(issue2398Primary(), primary, false, true, gtidPos("0-15733912-6")); got.Verdict != coverageCovered {
			t.Fatalf("newer backup: %+v", got)
		}
	})
	t.Run("MariaDB reads that fail are unknown", func(t *testing.T) {
		for name, p := range map[string]*fakeProbe{
			"binary logs": {oldestErr: errors.New("no binlog")},
			"position":    {oldest: "b.1", startErr: errors.New("boom")},
			"state":       {oldest: "b.1", start: "0-1-1", startKnown: true, stateErr: errors.New("boom")},
			"NULL start":  {oldest: "b.1", startKnown: false, state: "0-1-9"},
		} {
			if got := evaluateReseedCoverage(p, primary, false, true, gtidPos("0-1-9")); got.Verdict != coverageUnknown {
				t.Fatalf("%s: %+v", name, got)
			}
		}
	})
	t.Run("positional: the primary's own file is covered, another server's is unknown", func(t *testing.T) {
		p := &fakeProbe{files: files("binlog.000002", "binlog.000003")}
		own := reseedPosition{File: "binlog.000003", Pos: 100, Source: primary}
		if got := evaluateReseedCoverage(p, primary, false, false, own); got.Verdict != coverageCovered {
			t.Fatalf("%+v", got)
		}
		other := own
		other.Source = "db2:3306"
		if got := evaluateReseedCoverage(p, primary, false, false, other); got.Verdict != coverageUnknown {
			t.Fatalf("%+v", got)
		}
		if got := evaluateReseedCoverage(&fakeProbe{filesErr: errors.New("boom")}, primary, false, false, own); got.Verdict != coverageUnknown {
			t.Fatalf("%+v", got)
		}
	})
	t.Run("a MariaDB replica pointed by file takes the positional rule", func(t *testing.T) {
		p := &fakeProbe{files: files("binlog.000002")}
		got := evaluateReseedCoverage(p, primary, false, true, reseedPosition{File: "binlog.000001", Pos: 4, Source: primary})
		if got.Verdict != coverageNotCovered {
			t.Fatalf("%+v", got)
		}
	})
	t.Run("no position at all", func(t *testing.T) {
		if got := evaluateReseedCoverage(&fakeProbe{}, primary, false, true, reseedPosition{}); got.Verdict != coverageUnknown {
			t.Fatalf("%+v", got)
		}
	})
}

func cand(id int64, end time.Time, rejected string) *reseedCandidate {
	return &reseedCandidate{
		Server:   &ServerMonitor{URL: "srv:3306"},
		Meta:     &backupmgr.BackupMetadata{Id: id, EndTime: end},
		Rejected: rejected,
	}
}

func TestPickReseedCandidate(t *testing.T) {
	t0 := time.Date(2026, 12, 17, 14, 0, 0, 0, time.UTC)
	newest := cand(3, t0.Add(30*time.Minute), "")
	middle := cand(2, t0.Add(20*time.Minute), "")
	oldest := cand(1, t0, "")
	all := func() []*reseedCandidate { return []*reseedCandidate{oldest, newest, middle} }

	byID := func(verdicts map[int64]coverageVerdict) func(*reseedCandidate) reseedCoverage {
		return func(c *reseedCandidate) reseedCoverage {
			return reseedCoverage{Verdict: verdicts[c.Meta.Id], Reason: "r"}
		}
	}

	t.Run("newest first, sorted by end time then id", func(t *testing.T) {
		c := all()
		sortReseedCandidates(c)
		if c[0] != newest || c[1] != middle || c[2] != oldest {
			t.Fatalf("order %d %d %d", c[0].Meta.Id, c[1].Meta.Id, c[2].Meta.Id)
		}
		same := []*reseedCandidate{cand(5, t0, ""), cand(9, t0, "")}
		sortReseedCandidates(same)
		if same[0].Meta.Id != 9 {
			t.Fatal("same end time: the higher id first")
		}
	})
	t.Run("the newest the primary can serve wins", func(t *testing.T) {
		c := all()
		sortReseedCandidates(c)
		got, none := pickReseedCandidate(c, byID(map[int64]coverageVerdict{3: coverageNotCovered, 2: coverageCovered, 1: coverageCovered}))
		if none != nil || got != middle {
			t.Fatalf("got %+v %v", got, none)
		}
	})
	t.Run("a rejected candidate is never judged", func(t *testing.T) {
		rej := cand(4, t0.Add(time.Hour), "not completed")
		c := append([]*reseedCandidate{rej}, all()...)
		sortReseedCandidates(c)
		judged := map[int64]bool{}
		got, _ := pickReseedCandidate(c, func(x *reseedCandidate) reseedCoverage {
			judged[x.Meta.Id] = true
			return covered()
		})
		if got != newest || judged[4] {
			t.Fatalf("got %v, rejected judged: %v", got.Meta.Id, judged[4])
		}
	})
	t.Run("none serves: refusal says why, with every candidate", func(t *testing.T) {
		c := append(all(), cand(7, t0, "its artifact is missing"))
		sortReseedCandidates(c)
		got, none := pickReseedCandidate(c, byID(map[int64]coverageVerdict{1: coverageNotCovered, 2: coverageNotCovered, 3: coverageNotCovered}))
		if got != nil || none == nil {
			t.Fatal("expected a refusal")
		}
		if none.Unknown {
			t.Fatal("a plain none is not unknown")
		}
		for _, want := range []string{"backup 1 ", "backup 2 ", "backup 3 ", "backup 7 of srv:3306: its artifact is missing", "not covered"} {
			if !strings.Contains(none.Error(), want) {
				t.Fatalf("the refusal lists every candidate and why, missing %q: %s", want, none.Error())
			}
		}
	})
	t.Run("unknown is told apart from not covered", func(t *testing.T) {
		c := all()
		sortReseedCandidates(c)
		_, none := pickReseedCandidate(c, byID(map[int64]coverageVerdict{3: coverageNotCovered, 2: coverageUnknown, 1: coverageNotCovered}))
		if none == nil || !none.Unknown || !strings.Contains(none.Error(), "known to be servable") {
			t.Fatalf("%v", none)
		}
		_, none = pickReseedCandidate(c, byID(map[int64]coverageVerdict{3: coverageNotCovered, 2: coverageNotCovered, 1: coverageNotCovered}))
		if none == nil || none.Unknown {
			t.Fatalf("%v", none)
		}
	})
	t.Run("no record at all", func(t *testing.T) {
		_, none := pickReseedCandidate(nil, byID(nil))
		if none == nil || !strings.Contains(none.Error(), "no logical backup record") {
			t.Fatalf("%v", none)
		}
	})
}

// ---- fixtures

func mariaVersion(t *testing.T) *version.Version {
	t.Helper()
	v, _ := version.NewVersionFromString("MariaDB", "11.8.10-MariaDB")
	if v == nil {
		t.Fatal("version")
	}
	return v
}

// newReseedCoverageCluster: db1 the primary, db2 the replica to reseed, each with a backup
// folder under a temp working directory.
func newReseedCoverageCluster(t *testing.T) (*Cluster, *ServerMonitor, *ServerMonitor) {
	t.Helper()
	sm := &state.StateMachine{}
	sm.Init()
	sm.Discovered = true
	cluster := &Cluster{
		Name:          "c1",
		Conf:          &config.Config{WorkingDir: t.TempDir(), BackupLogicalType: config.ConstBackupLogicalTypeMysqldump, BackupMysqlclientPath: os.Args[0]},
		StateMachine:  sm,
		Logrus:        logrus.New(),
		BackupMetaMap: backupmgr.NewBackupMetaMap(),
	}
	cluster.WorkloadStateMachine = &state.StateMachine{}
	cluster.WorkloadStateMachine.Init()
	mk := func(id, host string, st string) *ServerMonitor {
		return &ServerMonitor{Observation: rdbms.Observation{DBVersion: mariaVersion(t)},
			Id: id, Host: host, Port: "3306", URL: host + ":3306", State: st,
			ClusterGroup: cluster, Datadir: t.TempDir(),
			JobResults: config.NewTasksMap(),
		}
	}
	db1, db2 := mk("1", "db1", stateMaster), mk("2", "db2", stateSlave)
	cluster.master = db1
	cluster.Servers = serverList{db1, db2}
	// the servers' live server_id: db1 is the issue's primary (10141662); db2 is a replica that
	// authored nothing in the primary's binary logs (20000002), so these tests judge what the primary
	// retains and how the check is applied. The replica that did author (the issue's db2, 15733912) is
	// set by the tests of the own-server_id rule (reseed_own_events_test.go).
	withServerIDs(t, map[string]uint32{db1.URL: 10141662, db2.URL: 20000002})
	return cluster, db1, db2
}

// withServerIDs is what the replicas answer to SELECT @@GLOBAL.server_id (by URL); a server not in
// the map cannot be read. The reads made are counted in the returned counter.
func withServerIDs(t *testing.T, ids map[string]uint32) *int {
	t.Helper()
	old := readReseedTargetServerID
	reads := new(int)
	readReseedTargetServerID = func(target *ServerMonitor) (uint32, error) {
		*reads++
		id, ok := ids[target.URL]
		if !ok {
			return 0, errors.New("no connection to the replica")
		}
		return id, nil
	}
	t.Cleanup(func() { readReseedTargetServerID = old })
	return reads
}

// addLogicalBackup writes a backup artifact in the server's folder and records it as the
// server's last logical backup.
func addLogicalBackup(t *testing.T, s *ServerMonitor, id int64, end time.Time, gtid string) *backupmgr.BackupMetadata {
	t.Helper()
	dest := filepath.Join(s.GetMyBackupDirectory(), "mysqldump.sql.gz")
	if err := os.WriteFile(dest, []byte("dump"), 0o600); err != nil {
		t.Fatal(err)
	}
	m := &backupmgr.BackupMetadata{
		Id: id, EndTime: end, BackupMethod: backupmgr.BackupMethodLogical, BackupTool: config.ConstBackupLogicalTypeMysqldump,
		Source: s.URL, Dest: dest, Completed: true, BinLogGtid: gtid, BinLogFileName: "binlog.000001", BinLogFilePos: 442,
	}
	s.backupMetaMutex.Lock()
	s.LastBackupMeta.Logical = m
	s.backupMetaMutex.Unlock()
	s.ClusterGroup.BackupMetaMap.Set(id, m)
	return m
}

func withProbe(t *testing.T, p reseedMasterProbe) {
	t.Helper()
	old := newReseedProbe
	newReseedProbe = func(*ServerMonitor) reseedMasterProbe { return p }
	t.Cleanup(func() { newReseedProbe = old })
}

// #2398: failover db2 -> db1; db1 holds db2's old logical backup A (as taken on db1, from before
// the failover) while db2's newer backup B is in the catalogue; the primary purged past A.
func TestSelectLogicalReseedBackup_Issue2398(t *testing.T) {
	cluster, db1, db2 := newReseedCoverageCluster(t)
	t0 := time.Date(2026, 12, 17, 14, 24, 35, 0, time.UTC)
	a := addLogicalBackup(t, db1, 1797517475, t0, "0-10141662-1")
	b := addLogicalBackup(t, db2, 1797517919, t0.Add(7*time.Minute), "0-15733912-6")
	withProbe(t, issue2398Primary())

	sel, none := cluster.selectLogicalReseedBackup(db2, db1, config.ConstBackupLogicalTypeMysqldump)
	if none != nil {
		t.Fatalf("the newer backup of any server qualifies: %v", none)
	}
	if sel.Meta.Id != b.Id || sel.Server != db2 {
		t.Fatalf("selected backup %d of %s, want %d of db2", sel.Meta.Id, sel.Server.URL, b.Id)
	}

	// B is not on the primary's history: only A is left, and it is purged
	only := issue2398Primary()
	only.state = "0-10141662-8"
	withProbe(t, only)
	if _, none := cluster.selectLogicalReseedBackup(db2, db1, config.ConstBackupLogicalTypeMysqldump); none == nil || none.Unknown {
		t.Fatalf("no backup serves: %v", none)
	}
	_ = a
}

func TestLogicalReseedCandidates_Rejections(t *testing.T) {
	cluster, db1, db2 := newReseedCoverageCluster(t)
	t0 := time.Now()

	m1 := addLogicalBackup(t, db1, 1, t0, "0-1-1")
	m1.Discovered = true
	m2 := addLogicalBackup(t, db2, 2, t0, "0-1-1")
	m2.Completed = false

	byServer := func() map[string]*reseedCandidate {
		out := map[string]*reseedCandidate{}
		for _, c := range cluster.logicalReseedCandidates(config.ConstBackupLogicalTypeMysqldump, true) {
			out[c.Server.URL] = c
		}
		return out
	}
	got := byServer()
	if !strings.Contains(got["db1:3306"].Rejected, "reseeded on request only") {
		t.Fatalf("a discovered backup is never chosen by default: %q", got["db1:3306"].Rejected)
	}
	if got["db2:3306"].Rejected != "not completed" {
		t.Fatalf("%q", got["db2:3306"].Rejected)
	}

	m1.Discovered = false
	m2.Completed = true
	m2.BackupTool = config.ConstBackupLogicalTypeMydumper
	got = byServer()
	if got["db1:3306"].Rejected != "" || got["db1:3306"].Path != m1.Dest {
		t.Fatalf("usable backup: %+v", got["db1:3306"])
	}
	if !strings.Contains(got["db2:3306"].Rejected, "made with mydumper") {
		t.Fatalf("another tool's backup: %q", got["db2:3306"].Rejected)
	}

	m2.BackupTool = config.ConstBackupLogicalTypeMysqldump
	if err := os.Remove(m2.Dest); err != nil {
		t.Fatal(err)
	}
	got = byServer()
	if !strings.Contains(got["db2:3306"].Rejected, "is missing") {
		t.Fatalf("missing artifact: %q", got["db2:3306"].Rejected)
	}
}

// The refusal comes before anything is touched: no reseed armed, the wait cookie kept, no job,
// and the state that says why.
func TestJobReseedLogicalBackupPrepare_RefusesBeforeAnyChange(t *testing.T) {
	cluster, db1, db2 := newReseedCoverageCluster(t)
	t0 := time.Now()
	addLogicalBackup(t, db1, 1797517475, t0, "0-10141662-1") // purged past
	withProbe(t, issue2398Primary())
	if err := db2.SetWaitLogicalBackupCookie(); err != nil {
		t.Fatal(err)
	}

	plan, err := db2.JobReseedLogicalBackupPrepare(nil, "default")
	var none *errNoReseedBackup
	if !errors.As(err, &none) || plan != nil {
		t.Fatalf("expected the refusal, got plan %v err %v", plan, err)
	}
	if db2.HasReseedingState("reseedmysqldump") || db2.IsReseeding != "" {
		t.Fatal("the reseed must not be armed")
	}
	if !db2.HasWaitLogicalBackupCookie() {
		t.Fatal("the wait cookie must stay: nothing was requested")
	}
	if len(db2.reseedStoppedLinkList()) != 0 {
		t.Fatalf("no channel recorded as stopped: %v", db2.reseedStoppedLinkList())
	}
	if cluster.StateMachine.IsInStateList("WARN0075") {
		t.Fatal("WARN0075 (a reseed to run) must not be raised")
	}
	cluster.StateMachine.ClearState()
	db2.checkReseedRefusal()
	cluster.StateMachine.ClearState() // the tick that read it: IsInState answers for the last tick
	if !cluster.StateMachine.IsInStateList("WARN0392") {
		t.Fatal("WARN0392 must say the reseed was refused")
	}
	r, _ := db2.reseedRefusal.Load().(reseedRefusal)
	if !strings.Contains(r.desc, "Nothing was stopped, restored or changed") {
		t.Fatalf("the state must say what was left as found: %s", r.desc)
	}
}

// WARN0392 stays while the refusal stands, per kind, and is dropped when the primary changes.
func TestReseedRefusalState(t *testing.T) {
	cluster, db1, db2 := newReseedCoverageCluster(t)
	tick := func() bool {
		cluster.StateMachine.ClearState()
		db2.checkReseedRefusal()
		cluster.StateMachine.ClearState()
		return cluster.StateMachine.IsInStateList("WARN0392")
	}
	if tick() {
		t.Fatal("no refusal, no state")
	}
	db2.setReseedRefusal(true, db1, "no servable physical backup", reseedRefusedBeforeEffect)
	if !tick() || !tick() {
		t.Fatal("the state stays tick after tick")
	}
	db2.clearReseedRefusal(false) // a logical backup that can seed a replica does not clear a physical refusal
	if !tick() {
		t.Fatal("a physical refusal is not cleared by the logical kind")
	}
	db2.clearReseedRefusal(true)
	if tick() {
		t.Fatal("a physical request that passes clears it")
	}
	db2.setReseedRefusal(false, db1, "no servable logical backup", reseedRefusedBeforeEffect)
	cluster.master = db2 // the primary changed: the refusal was for db1
	db2.State, db1.State = stateMaster, stateSlave
	if tick() {
		t.Fatal("a refusal for another primary is stale")
	}
}

// The job reads the position of the backup the request chose, on the server it was taken on,
// not the primary's record: the primary holds the old backup A, the choice is db2's B.
func TestRecheckChosenBackupIsNotThePrimarysRecord(t *testing.T) {
	cluster, db1, db2 := newReseedCoverageCluster(t)
	addLogicalBackup(t, db1, 1, time.Now(), "0-10141662-1")
	b := addLogicalBackup(t, db2, 2, time.Now().Add(time.Minute), "0-15733912-6")
	withProbe(t, issue2398Primary())
	if err := db2.recheckSelectedReseedBackup("2", db2.URL, b.Dest, db1); err != nil {
		t.Fatalf("B on db2: %v", err)
	}
	if err := db2.recheckSelectedReseedBackup("2", db1.URL, b.Dest, db1); err == nil {
		t.Fatal("B is not db1's backup")
	}
	_ = cluster
}

func TestJobReseedLogicalBackupPrepare_UnknownCoverageRefuses(t *testing.T) {
	_, db1, db2 := newReseedCoverageCluster(t)
	addLogicalBackup(t, db1, 1, time.Now(), "0-10141662-9")
	withProbe(t, &fakeProbe{oldestErr: errors.New("access denied")})
	_, err := db2.JobReseedLogicalBackupPrepare(nil, "default")
	var none *errNoReseedBackup
	if !errors.As(err, &none) || !none.Unknown {
		t.Fatalf("an unreadable primary is a refusal, not a pass: %v", err)
	}
}

func TestJobReseedLogicalBackupPrepare_PITRAndLoadScriptKeepTheirChoice(t *testing.T) {
	// the check is skipped for them: with no backup at all they get the OLD error, not WARN0392
	for name, set := range map[string]func(*Cluster, *ServerMonitor){
		"point in time": func(_ *Cluster, s *ServerMonitor) { s.PointInTimeMeta.IsInPITR = true },
		"load script":   func(c *Cluster, _ *ServerMonitor) { c.Conf.BackupLoadScript = "/bin/true" },
	} {
		t.Run(name, func(t *testing.T) {
			cluster, _, db2 := newReseedCoverageCluster(t)
			withProbe(t, &fakeProbe{oldestErr: errors.New("must not be read")})
			set(cluster, db2)
			_, err := db2.JobReseedLogicalBackupPrepare(nil, "default")
			var none *errNoReseedBackup
			if errors.As(err, &none) {
				t.Fatalf("not subject to the check: %v", err)
			}
		})
	}
}

func TestAddLogicalReseedSelectionAndRecheck(t *testing.T) {
	cluster, db1, db2 := newReseedCoverageCluster(t)
	m := addLogicalBackup(t, db1, 11, time.Now(), "0-15733912-6")
	c := &reseedCandidate{Server: db1, Meta: m, Path: m.Dest}
	payload, err := buildLogicalReseedPayload("mysqldump", m.Dest, false, false, false, false, db2.URL, logicalReseedUserRestoreAssessment{})
	if err != nil {
		t.Fatal(err)
	}
	payload, err = addLogicalReseedSelection(payload, c)
	if err != nil || !strings.Contains(payload, `"selected_backup_id":"11"`) || !strings.Contains(payload, `"selected_backup_source":"db1:3306"`) || !strings.Contains(payload, `"backup_path"`) {
		t.Fatalf("%s %v", payload, err)
	}

	withProbe(t, issue2398Primary())
	if err := db2.recheckSelectedReseedBackup("11", db1.URL, m.Dest, db1); err != nil {
		t.Fatalf("still servable: %v", err)
	}
	// the primary purged since the request
	late := issue2398Primary()
	late.start = "0-15733912-7"
	withProbe(t, late)
	if err := db2.recheckSelectedReseedBackup("11", db1.URL, m.Dest, db1); err == nil || !strings.Contains(err.Error(), "can no longer be served") {
		t.Fatalf("purged since: %v", err)
	}
	withProbe(t, issue2398Primary())
	// replaced by a newer backup: not the one that was checked
	m2 := addLogicalBackup(t, db1, 12, time.Now(), "0-15733912-6")
	if err := db2.recheckSelectedReseedBackup("11", db1.URL, m.Dest, db1); err == nil || !strings.Contains(err.Error(), "no longer its last backup") {
		t.Fatalf("replaced: %v", err)
	}
	// the file is no longer the one checked
	if err := db2.recheckSelectedReseedBackup("12", db1.URL, filepath.Join(t.TempDir(), "other"), db1); err == nil || !strings.Contains(err.Error(), "no longer at") {
		t.Fatalf("other path: %v", err)
	}
	if err := os.Remove(m2.Dest); err != nil {
		t.Fatal(err)
	}
	if err := db2.recheckSelectedReseedBackup("12", db1.URL, m2.Dest, db1); err == nil || !strings.Contains(err.Error(), "gone") {
		t.Fatalf("file gone: %v", err)
	}
	_ = cluster
}

// ---- WARN0111

func TestLogicalBackupServesMaster(t *testing.T) {
	cluster, db1, _ := newReseedCoverageCluster(t)
	d, _, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	db1.Conn = sqlx.NewDb(d, "mysql")
	t0 := time.Now()
	addLogicalBackup(t, db1, 1, t0, "0-10141662-1")

	// the only backup is purged past: none can seed a replica
	withProbe(t, issue2398Primary())
	if ok, unknown, why := cluster.logicalBackupServesMaster(); ok || unknown || why == "" {
		t.Fatalf("invalid: ok=%v unknown=%v why=%q", ok, unknown, why)
	}
	// a backup the primary holds
	addLogicalBackup(t, db1, 2, t0.Add(time.Minute), "0-15733912-6")
	if ok, unknown, _ := cluster.logicalBackupServesMaster(); !ok || unknown {
		t.Fatalf("valid: ok=%v unknown=%v", ok, unknown)
	}

	// an unreadable primary: the previous answer of the same primary is kept twice, then the
	// warning says it cannot tell
	withProbe(t, &fakeProbe{oldestErr: errors.New("timeout")})
	for i := 1; i <= logicalBackupUnknownRetained; i++ {
		if ok, unknown, _ := cluster.logicalBackupServesMaster(); !ok || unknown {
			t.Fatalf("read failure %d is retained: ok=%v unknown=%v", i, ok, unknown)
		}
	}
	if ok, unknown, why := cluster.logicalBackupServesMaster(); ok || !unknown || why == "" {
		t.Fatalf("third failure opens the warning: ok=%v unknown=%v why=%q", ok, unknown, why)
	}
	// readable again
	withProbe(t, issue2398Primary())
	if ok, _, _ := cluster.logicalBackupServesMaster(); !ok {
		t.Fatal("valid again")
	}

	// the primary changes: nothing is retained across primaries
	db2 := cluster.Servers[1]
	db2.Conn = db1.Conn
	cluster.master = db2
	db2.State = stateMaster
	withProbe(t, &fakeProbe{oldestErr: errors.New("timeout")})
	if ok, unknown, _ := cluster.logicalBackupServesMaster(); ok || !unknown {
		t.Fatalf("a verdict for another primary is not reused: ok=%v unknown=%v", ok, unknown)
	}
}

func TestLogicalBackupServesMaster_NoPrimaryConnection(t *testing.T) {
	cluster, _, _ := newReseedCoverageCluster(t)
	if ok, unknown, _ := cluster.logicalBackupServesMaster(); ok || !unknown {
		t.Fatalf("no connection is unknown, not covered: ok=%v unknown=%v", ok, unknown)
	}
}

// HasValidBackup sets or deletes WARN0111 each time it runs: the state carried over the ticks
// between two evaluations is dropped at the next one, which the monitor reads as resolved and
// answers by running the waiting reseeds.
func TestHasValidBackup_WARN0111(t *testing.T) {
	cluster, db1, _ := newReseedCoverageCluster(t)
	d, _, _ := sqlmock.New()
	db1.Conn = sqlx.NewDb(d, "mysql")
	addLogicalBackup(t, db1, 1, time.Now(), "0-10141662-1")
	// cookie of a logical backup, as before: not what the warning is about any more
	if err := db1.createCookie("cookie_mysqldumpbackup"); err != nil {
		t.Fatal(err)
	}

	// evaluates as the monitor does, one tick: the states it set are the last tick's
	evaluate := func() bool {
		cluster.StateMachine.ClearState()
		cluster.HasValidBackup()
		cluster.StateMachine.ClearState()
		return cluster.StateMachine.IsInState("WARN0111")
	}

	withProbe(t, issue2398Primary())
	if !evaluate() {
		t.Fatal("a logical backup cookie is not a backup the primary can serve: WARN0111 stays open")
	}

	addLogicalBackup(t, db1, 2, time.Now().Add(time.Minute), "0-15733912-6")
	if evaluate() {
		t.Fatal("a backup the primary can serve closes WARN0111")
	}

	// unreadable: kept for the retained evaluations, then open and it says it could not tell
	withProbe(t, &fakeProbe{oldestErr: errors.New("timeout")})
	for i := 1; i <= logicalBackupUnknownRetained; i++ {
		if evaluate() {
			t.Fatalf("read failure %d must not open WARN0111", i)
		}
	}
	if !evaluate() {
		t.Fatal("unknown past the retention opens WARN0111")
	}
	for _, s := range cluster.StateMachine.GetLastTickStates() {
		if s.ErrKey == "WARN0111" && !strings.Contains(s.ErrDesc, "could not tell") {
			t.Fatalf("%s", s.ErrDesc)
		}
	}

	// every evaluation sets or deletes it: nothing is left to the carry-over of the other ticks
	withProbe(t, issue2398Primary())
	if evaluate() {
		t.Fatal("servable again: closed")
	}
}

// ---- physical

func addPhysicalBackup(t *testing.T, s *ServerMonitor, id int64, gtid string) (*backupmgr.BackupMetadata, string) {
	t.Helper()
	path := filepath.Join(s.GetMyBackupDirectory(), "mariabackup.xbtream")
	if err := os.WriteFile(path, []byte("xb"), 0o600); err != nil {
		t.Fatal(err)
	}
	m := &backupmgr.BackupMetadata{
		Id: id, BackupMethod: backupmgr.BackupMethodPhysical, BackupTool: "mariabackup", Source: s.URL,
		Dest: path, Completed: true, BinLogGtid: gtid, BinLogFileName: "binlog.000003", BinLogFilePos: 700,
	}
	s.backupMetaMutex.Lock()
	s.LastBackupMeta.Physical = m
	s.backupMetaMutex.Unlock()
	return m, path
}

func TestReseedablePhysicalBackup(t *testing.T) {
	cluster, db1, _ := newReseedCoverageCluster(t)

	if _, err := cluster.reseedablePhysicalBackup(db1, "/x/mariabackup.xbtream", "mariabackup"); err == nil || !strings.Contains(err.Error(), "no record") {
		t.Fatalf("no record: %v", err)
	}
	m, path := addPhysicalBackup(t, db1, 5, "0-15733912-6")
	if got, err := cluster.reseedablePhysicalBackup(db1, path, "mariabackup"); err != nil || got.Id != 5 {
		t.Fatalf("bound: %v %v", got, err)
	}
	// an encrypted artifact keeps its record: Dest names the .enc, the reseed resolves the plain name
	m.Dest = path + ".enc"
	if _, err := cluster.reseedablePhysicalBackup(db1, path, "mariabackup"); err != nil {
		t.Fatalf("encrypted: %v", err)
	}
	m.Dest = path

	for name, tc := range map[string]struct {
		mutate func()
		path   string
		tool   string
		want   string
	}{
		"running":      {func() { m.Completed = false }, path, "mariabackup", "not completed"},
		"other tool":   {func() {}, path, "xtrabackup", "made with mariabackup"},
		"other file":   {func() {}, path + ".gz", "mariabackup", "is for"},
		"no position":  {func() { m.BinLogGtid, m.BinLogFileName = "", "" }, path, "mariabackup", "no recorded binary log position"},
		"record moved": {func() { m.Dest = "/elsewhere/mariabackup.xbtream" }, path, "mariabackup", "is for"},
	} {
		t.Run(name, func(t *testing.T) {
			saved := *m
			t.Cleanup(func() { *m = saved })
			tc.mutate()
			if _, err := cluster.reseedablePhysicalBackup(db1, tc.path, tc.tool); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want %q: %v", tc.want, err)
			}
		})
	}
}

func TestCheckPhysicalReseedBackup(t *testing.T) {
	cluster, db1, db2 := newReseedCoverageCluster(t)
	_, path := addPhysicalBackup(t, db1, 5, "0-10141662-1")
	withProbe(t, issue2398Primary())
	if _, err := cluster.checkPhysicalReseedBackup(db2, db1, db1, path, "mariabackup"); err == nil || !strings.Contains(err.Error(), "cannot be used to seed") {
		t.Fatalf("purged physical backup: %v", err)
	}
	_, path = addPhysicalBackup(t, db1, 6, "0-15733912-6")
	if meta, err := cluster.checkPhysicalReseedBackup(db2, db1, db1, path, "mariabackup"); err != nil || meta.Id != 6 {
		t.Fatalf("servable: %v %v", meta, err)
	}

	// the job's look: replaced by another backup since the request
	if err := db2.recheckSelectedPhysicalReseedBackup("6", db1.URL, path, "mariabackup", db1); err != nil {
		t.Fatalf("recheck: %v", err)
	}
	addPhysicalBackup(t, db1, 7, "0-15733912-6")
	if err := db2.recheckSelectedPhysicalReseedBackup("6", db1.URL, path, "mariabackup", db1); err == nil || !strings.Contains(err.Error(), "was replaced by backup 7") {
		t.Fatalf("replaced: %v", err)
	}
}

// ---- the job never falls back from a backup its request chose

func TestAcceptLogicalPayloadPath(t *testing.T) {
	cluster, _, _ := newReseedCoverageCluster(t)
	dir := t.TempDir()
	present := filepath.Join(dir, "mysqldump.sql.gz")
	if err := os.WriteFile(present, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	gone := filepath.Join(dir, "gone.sql.gz")
	onlyEncrypted := filepath.Join(dir, "enc.sql.gz")
	if err := os.WriteFile(onlyEncrypted+".enc", []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	// a chosen backup: the path, or an error; never "resolve another one"
	if got, err := cluster.acceptLogicalPayloadPath(present, true); err != nil || got != present {
		t.Fatalf("present: %q %v", got, err)
	}
	if got, err := cluster.acceptLogicalPayloadPath(onlyEncrypted, true); err != nil || got != onlyEncrypted {
		t.Fatalf("encrypted sibling: %q %v", got, err)
	}
	for name, path := range map[string]string{"gone since the re-check": gone, "STREAM": "STREAM", "no path": ""} {
		if got, err := cluster.acceptLogicalPayloadPath(path, true); err == nil || got != "" {
			t.Fatalf("%s: a chosen backup must not fall back: %q %v", name, got, err)
		}
	}
	if _, err := cluster.acceptLogicalPayloadPath(gone, true); err == nil || !strings.Contains(err.Error(), "not falling back") {
		t.Fatalf("the reason says so: %v", err)
	}

	// a request that chose nothing keeps the old resolution: "" and no error
	for name, path := range map[string]string{"gone": gone, "STREAM": "STREAM", "no path": "", "encrypted sibling only": onlyEncrypted} {
		if got, err := cluster.acceptLogicalPayloadPath(path, false); err != nil || got != "" {
			t.Fatalf("%s, not chosen: %q %v", name, got, err)
		}
	}
	if got, err := cluster.acceptLogicalPayloadPath(present, false); err != nil || got != present {
		t.Fatalf("present, not chosen: %q %v", got, err)
	}
}

// ---- a cross-server file position is never accepted by its name

func TestSelectLogicalReseedBackup_PositionalCrossServer(t *testing.T) {
	cluster, db1, db2 := newReseedCoverageCluster(t)
	t0 := time.Now()
	// no GTID in the records: the replica is pointed by file and position
	own := addLogicalBackup(t, db1, 1, t0, "")
	own.BinLogFileName, own.BinLogFilePos = "binlog.000003", 442
	other := addLogicalBackup(t, db2, 2, t0.Add(time.Minute), "")
	other.BinLogFileName, other.BinLogFilePos = "binlog.000004", 4 // a name the primary holds too
	withProbe(t, &fakeProbe{files: files("binlog.000002", "binlog.000003", "binlog.000004")})

	sel, none := cluster.selectLogicalReseedBackup(db2, db1, config.ConstBackupLogicalTypeMysqldump)
	if none != nil || sel.Meta.Id != 1 || sel.Server != db1 {
		t.Fatalf("only the primary's own backup can be compared: %v %v", sel, none)
	}
	// without it, the newer backup of the other server is not served by a favourable name
	own.Completed = false
	_, none = cluster.selectLogicalReseedBackup(db2, db1, config.ConstBackupLogicalTypeMysqldump)
	if none == nil || !none.Unknown || !strings.Contains(none.Error(), "cannot be compared") {
		t.Fatalf("the cross-server position is unknown: %v", none)
	}
}

// ---- physical: what the request does, and when

// A physical default reseed refused by the check leaves the wait cookies, does not arm the reseed,
// inserts no job and stops or repoints nothing. What its selection does before the check (an archive
// fetch, the removal of a backup cookie whose file is missing) is unchanged and not covered here.
func TestJobReseedPhysicalBackup_RefusesBeforeCookiesAndChannels(t *testing.T) {
	cluster, db1, db2 := newReseedCoverageCluster(t)
	cluster.Conf.BackupPhysicalType = "mariabackup"
	_, _ = addPhysicalBackup(t, db1, 5, "0-10141662-1") // purged past
	withProbe(t, issue2398Primary())
	if err := db2.SetWaitMariabackupCookie(); err != nil {
		t.Fatal(err)
	}

	err := db2.JobReseedPhysicalBackup("default")
	if err == nil || !strings.Contains(err.Error(), "cannot be used to seed") {
		t.Fatalf("expected the refusal, got %v", err)
	}
	if !db2.HasWaitMariabackupCookie() {
		t.Fatal("the wait cookie must stay: the request was refused before it deleted it")
	}
	if db2.HasReseedingState("reseedmariabackup") || db2.IsReseeding != "" {
		t.Fatal("the reseed must not be armed")
	}
	if db2.JobResults.Get("reseedmariabackup") != nil {
		t.Fatal("no job may be inserted")
	}
	if len(db2.reseedStoppedLinkList()) != 0 {
		t.Fatalf("no channel recorded as stopped: %v", db2.reseedStoppedLinkList())
	}
	r, _ := db2.reseedRefusal.Load().(reseedRefusal)
	if !r.physical || !strings.Contains(r.desc, "Nothing was stopped") {
		t.Fatalf("%+v", r)
	}
}

// A backup the primary can serve is let through: the request goes on to what follows the check
// (here it stops at the job insert, the fixture has no jobs table), the wait cookie then deleted
// as before, and the payload it builds carries the file and the identity that were checked.
func TestJobReseedPhysicalBackup_ServableRequestGoesPastTheCheck(t *testing.T) {
	cluster, db1, db2 := newReseedCoverageCluster(t)
	cluster.Conf.BackupPhysicalType = "mariabackup"
	_, path := addPhysicalBackup(t, db1, 6, "0-15733912-6")
	withProbe(t, issue2398Primary())
	if err := db2.SetWaitMariabackupCookie(); err != nil {
		t.Fatal(err)
	}
	err := db2.JobReseedPhysicalBackup("default")
	if err == nil || !strings.Contains(err.Error(), "No pool connection") {
		t.Fatalf("expected to stop at the job insert, got %v", err)
	}
	if db2.HasWaitMariabackupCookie() {
		t.Fatal("past the check, the wait cookie is deleted as before")
	}
	if db2.HasReseedingState("reseedmariabackup") {
		t.Fatal("the reseed is released when the job could not be inserted")
	}
	if r, _ := db2.reseedRefusal.Load().(reseedRefusal); r.desc != "" {
		t.Fatalf("no refusal: %+v", r)
	}
	payload, perr := physicalReseedSelectionPayload(path, "mariabackup", db2.URL, 6, db1.URL)
	if perr != nil {
		t.Fatal(perr)
	}
	for _, want := range []string{`"backup_path":"` + path + `"`, `"selected_backup_id":"6"`, `"selected_backup_source":"` + db1.URL + `"`, `"is_pitr":"false"`} {
		if !strings.Contains(payload, want) {
			t.Fatalf("payload %s lacks %s", payload, want)
		}
	}
}
