package cluster

import (
	"regexp"
	"strings"
	"testing"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/s18log"
)

// #2451: the diagnostic of the relevant identities of an election (failedPrimaryGTIDSources). Pure functions and struct fixtures, no
// database. What is pinned: which of the sources established the identities, that a missing last-known executed set alone is not the
// compatibility fallback, that the fallback is only reported where the MySQL or Percona GTID path applies, that the level follows
// forcingLog (the monitoring tick must not log a warning), and that the line holds counts, never a GTID set.

func TestFailedPrimaryGTIDSourcesFromRows(t *testing.T) {
	newCl := func() (*Cluster, *ServerMonitor, *ServerMonitor, *ServerMonitor, []*ServerMonitor) {
		cl, m, a, relay := gAttributionCluster()
		gRow(a, "m", "3306", "Connecting", "Yes", 1, gP+":1-62", gP+":1-62")
		gRow(relay, "a", "3306", "Connecting", "Yes", 2, gP+":1-60", gP+":1-90")
		return cl, m, a, relay, []*ServerMonitor{a, relay}
	}
	cases := []struct {
		name  string
		setup func(m, a, relay *ServerMonitor)
		want  failedPrimaryGTIDSources
		level map[bool]string // forcingLog -> level, "" for no line
	}{
		{"reference, attributed replica and own UUID",
			func(m, a, relay *ServerMonitor) { m.GTIDBinlogPos, m.HashUUID = gl(gP+":1-67"), gOwn(gP) },
			failedPrimaryGTIDSources{master: "m:3306", applies: true, reference: 1, replicas: 1, retrieved: 1, own: true, relevant: 1},
			map[bool]string{true: config.LvlInfo, false: config.LvlDbg}},
		{"no reference: the attributed replica's Retrieved set alone is not the fallback",
			func(m, a, relay *ServerMonitor) { m.GTIDBinlogPos, m.HashUUID = nil, 0 },
			failedPrimaryGTIDSources{master: "m:3306", applies: true, replicas: 1, retrieved: 1, relevant: 1},
			map[bool]string{true: config.LvlInfo, false: config.LvlDbg}},
		{"no reference, nothing attributed: the master's own UUID alone is not the fallback",
			func(m, a, relay *ServerMonitor) {
				m.GTIDBinlogPos, m.HashUUID = nil, gOwn(gP)
				gRow(a, "elsewhere.example", "3306", "Connecting", "Yes", 99, gP+":1-62", gP+":1-62")
			},
			failedPrimaryGTIDSources{master: "m:3306", applies: true, own: true, relevant: 1},
			map[bool]string{true: config.LvlInfo, false: config.LvlDbg}},
		{"no reference, no UUID, nothing attributed: the compatibility fallback",
			func(m, a, relay *ServerMonitor) {
				m.GTIDBinlogPos, m.HashUUID = nil, 0
				gRow(a, "elsewhere.example", "3306", "Connecting", "Yes", 99, gP+":1-62", gP+":1-62")
			},
			failedPrimaryGTIDSources{master: "m:3306", applies: true},
			map[bool]string{true: config.LvlWarn, false: config.LvlDbg}},
		{"the master's last-known executed set is empty and nothing else is known: the compatibility fallback",
			func(m, a, relay *ServerMonitor) {
				m.GTIDBinlogPos, m.HashUUID = gl(""), 0
				gRow(a, "elsewhere.example", "3306", "Connecting", "Yes", 99, gP+":1-62", gP+":1-62")
			},
			failedPrimaryGTIDSources{master: "m:3306", applies: true},
			map[bool]string{true: config.LvlWarn, false: config.LvlDbg}},
		{"the master is alive: nothing",
			func(m, a, relay *ServerMonitor) { m.State = stateMaster },
			failedPrimaryGTIDSources{},
			map[bool]string{true: "", false: ""}},
		{"the replicas are MariaDB: nothing, whatever is known",
			func(m, a, relay *ServerMonitor) {
				m.GTIDBinlogPos, m.HashUUID = nil, 0
				a.DBVersion, relay.DBVersion = electionVersion("MariaDB", 10, 11), electionVersion("MariaDB", 10, 11)
			},
			failedPrimaryGTIDSources{master: "m:3306"},
			map[bool]string{true: "", false: ""}},
		{"no replica with GTID replication: nothing",
			func(m, a, relay *ServerMonitor) {
				m.GTIDBinlogPos, m.HashUUID = nil, 0
				a.HaveMySQLGTID, relay.HaveMySQLGTID = false, false
			},
			failedPrimaryGTIDSources{master: "m:3306"},
			map[bool]string{true: "", false: ""}},
		{"replicas of another cluster are not candidates: nothing",
			func(m, a, relay *ServerMonitor) {
				m.GTIDBinlogPos, m.HashUUID = nil, 0
				a.SourceClusterName, relay.SourceClusterName = "child", "child"
			},
			failedPrimaryGTIDSources{master: "m:3306"},
			map[bool]string{true: "", false: ""}},
	}
	uuidText := regexp.MustCompile(`[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-`)
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cl, m, a, relay, l := newCl()
			c.setup(m, a, relay)
			rel, got := cl.failedPrimaryGTIDFor(l)
			if got != c.want {
				t.Fatalf("sources\n got  %+v\n want %+v", got, c.want)
			}
			if len(rel) != c.want.relevant {
				t.Fatalf("relevant identities %d, sources say %d", len(rel), c.want.relevant)
			}
			for _, forcing := range []bool{true, false} {
				level, msg := got.diagnostic(forcing)
				if level != c.level[forcing] {
					t.Fatalf("forcingLog=%t: level %q, want %q (%s)", forcing, level, c.level[forcing], msg)
				}
				if (msg == "") != (level == "") {
					t.Fatalf("forcingLog=%t: level %q with text %q", forcing, level, msg)
				}
				if msg == "" {
					continue
				}
				if fallback := strings.Contains(msg, "none established"); fallback != (c.want.relevant == 0) {
					t.Fatalf("forcingLog=%t: the fallback text is %t for %d relevant identities: %s", forcing, fallback, c.want.relevant, msg)
				}
				if !strings.Contains(msg, "m:3306") {
					t.Fatalf("the failed master is not named: %s", msg)
				}
				// counts only: no GTID set, no UUID text, whatever the sets hold
				if strings.Contains(msg, gP) || uuidText.MatchString(msg) {
					t.Fatalf("the line holds a UUID: %s", msg)
				}
			}
		})
	}
}

// A monitoring tick (forcingLog false) never logs a warning or an error for the sources of an election; during a failover attempt only
// the compatibility fallback is a warning, and a missing last-known executed set alone is not that fallback.
func TestFailedPrimaryGTIDDiagnosticLevels(t *testing.T) {
	fallback := failedPrimaryGTIDSources{master: "m:3306", applies: true}
	established := []failedPrimaryGTIDSources{
		{master: "m:3306", applies: true, reference: 2, replicas: 1, retrieved: 1, own: true, relevant: 2},
		{master: "m:3306", applies: true, replicas: 1, retrieved: 1, relevant: 1}, // no last-known executed set
		{master: "m:3306", applies: true, own: true, relevant: 1},                 // no last-known executed set, nothing attributed
	}
	for _, s := range append([]failedPrimaryGTIDSources{fallback}, established...) {
		if level, _ := s.diagnostic(false); level == config.LvlWarn || level == config.LvlErr {
			t.Fatalf("a monitoring tick logs %s for %+v", level, s)
		}
	}
	if level, msg := fallback.diagnostic(true); level != config.LvlWarn || !strings.Contains(msg, "none established") {
		t.Fatalf("the fallback during a failover attempt: %q %q", level, msg)
	}
	for _, s := range established {
		if level, msg := s.diagnostic(true); level != config.LvlInfo || strings.Contains(msg, "none established") {
			t.Fatalf("an established set is reported as %q %q for %+v", level, msg, s)
		}
	}
}

// The line goes to the election log once per call, nothing is written where the failed-master reading does not apply, and a
// monitoring tick adds nothing with the default log level.
func TestLogFailedPrimaryGTID(t *testing.T) {
	cl, _, _, _ := gAttributionCluster()
	tl := s18log.NewTermLog(8)
	cl.tlog = &tl
	lines := func() (out []string) {
		for _, s := range tl.Buffer {
			if s != "" {
				out = append(out, s)
			}
		}
		return
	}
	cl.logFailedPrimaryGTID(true, failedPrimaryGTIDSources{})
	if len(lines()) != 0 {
		t.Fatalf("a line where the reading does not apply: %v", lines())
	}
	cl.logFailedPrimaryGTID(true, failedPrimaryGTIDSources{master: "m:3306", applies: true})
	if got := lines(); len(got) != 1 || !strings.Contains(got[0], "WARN") || !strings.Contains(got[0], "none established") {
		t.Fatalf("the fallback of a failover attempt: %v", got)
	}
	cl.logFailedPrimaryGTID(true, failedPrimaryGTIDSources{master: "m:3306", applies: true, replicas: 1, retrieved: 1, relevant: 1})
	if got := lines(); len(got) != 2 || !strings.Contains(got[0], "INFO") || strings.Contains(got[0], "WARN") {
		t.Fatalf("an established set of a failover attempt: %v", got)
	}
	cl.logFailedPrimaryGTID(false, failedPrimaryGTIDSources{master: "m:3306", applies: true})
	if got := lines(); len(got) != 2 {
		t.Fatalf("a monitoring tick wrote a line with the default log level: %v", got)
	}
}
