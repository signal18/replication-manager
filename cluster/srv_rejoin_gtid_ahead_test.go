package cluster

import (
	"io"
	"reflect"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/plugins/monitors/rdbms"
	"github.com/signal18/replication-manager/utils/gtid"
	"github.com/signal18/replication-manager/utils/state"
	"github.com/sirupsen/logrus"
)

// #2498: does a former primary that rejoins hold GTIDs the elected master does not (isReplicationAheadOfMasterElection)? The tests call
// the production comparator on struct fixtures, with the lists the production code makes (gtid.NewMySQLList and the CRC-64 table of the
// cluster): no database, no replication-manager instance. The recorded list is the crash record's FailoverIOGtid (the executed set of
// the elected master when it was promoted), the current one is the returning server's CurrentGtid (its executed set).
//
// Each case names its class, which says what a failure of it means:
//   - defect:    the tagged divergence of the issue (the returning UUID is ahead under a tag it already shared with the boundary)
//   - proposed:  the proposed handling of a tag the boundary does not hold; not a measured behaviour, a decision to review
//   - correction: valid GTID text whose first entries are not the same identity (the untagged group is in one list only): the first-entry
//     comparison reads one identity against another, the identity-by-identity comparison does not (the baseline verdict is the false one)
//   - control:   a behaviour that must not change (untagged MySQL, MariaDB, other UUIDs, cascading failover, the gate on the engine)
//   - order:     the verdict must not depend on the order of the entries of a list; the lists are reordered in memory (a server
//     produces its executed set in one order, the parser keeps it)
//   - synthetic: a list no server produces (a zero endpoint, a repeated identity); the expectation is the behaviour chosen for it

const (
	rjU = gU // the returning primary
	rjV = gV // another server's UUID
)

// rjl is the list of a MySQL executed set; {U} and {V} are the UUIDs of the returning primary and of another server.
func rjl(s string) *gtid.List {
	return gl(strings.NewReplacer("{U}", rjU, "{V}", rjV).Replace(s))
}

// rjRev is the same entries in reverse order (an in-memory list, not the parse of a text).
func rjRev(l *gtid.List) *gtid.List {
	r := make(gtid.List, len(*l))
	for i, g := range *l {
		r[len(*l)-1-i] = g
	}
	return &r
}

func rjCopy(l *gtid.List) gtid.List { return append(gtid.List(nil), (*l)...) }

// rjServer is the returning former primary: flavor, version and UUID decide its GTID identity (GetUniversalGtidServerID), current is
// its executed set.
func rjServer(flavor string, major, minor int, uuid string, current *gtid.List) *ServerMonitor {
	logger := logrus.New()
	logger.SetOutput(io.Discard)
	cl := &Cluster{Name: "rejoin", Conf: &config.Config{}, StateMachine: &state.StateMachine{}, Logrus: logger, crcTable: gtidTestCrc}
	cl.StateMachine.Init()
	s := &ServerMonitor{Observation: rdbms.Observation{DBVersion: electionVersion(flavor, major, minor), Variables: config.NewStringsMap()}, URL: "a:3306", Host: "a", Port: "3306", ServerID: 1, ClusterGroup: cl, SourceClusterName: cl.Name,
		CurrentGtid: current}
	s.Variables.Set("SERVER_UUID", uuid)
	return s
}

// The fixture itself: the identity the production code derives for the returning server is the one of the entries the parser makes
// for its UUID, so a verdict of the cases below is never the effect of a fixture whose identities do not meet.
func TestRejoinAheadFixtureIdentity(t *testing.T) {
	for _, v := range []struct {
		flavor      string
		major, minr int
	}{{"MySQL", 8, 4}, {"MySQL", 8, 0}, {"MySQL", 5, 7}, {"Percona", 8, 0}} {
		l := rjl("{U}:1-22:tag_alpha:1-10")
		s := rjServer(v.flavor, v.major, v.minr, rjU, l)
		if got, want := s.GetUniversalGtidServerID(), (*l)[0].ServerID; got != want {
			t.Errorf("%s %d.%d: GetUniversalGtidServerID() = %d, the parsed ServerID is %d", v.flavor, v.major, v.minr, got, want)
		}
		if got, want := s.GetUniversalGtidServerID(), gOwn(rjU); got != want {
			t.Errorf("%s %d.%d: GetUniversalGtidServerID() = %d, the CRC-64 of the upper-case UUID is %d", v.flavor, v.major, v.minr, got, want)
		}
	}
}

func TestIsReplicationAheadOfMasterElectionMySQLTagged(t *testing.T) {
	const (
		bound  = "{U}:1-22:tag_alpha:1-10:tag_beta:1-12" // the boundary of the measured scenarios
		tagged = "{U}:tag_alpha:1-10:tag_beta:1-12"      // a UUID that has only tagged transactions
	)
	reorderedBound := func() *gtid.List { return rjRev(rjl(bound)) }
	for _, c := range []struct {
		class, name   string
		flavor        string
		major, minor  int
		uuid          string
		recorded, cur *gtid.List
		want          bool
	}{
		// the untagged behaviour that exists today
		{class: "control", name: "untagged equal", recorded: rjl("{U}:1-22"), cur: rjl("{U}:1-22"), want: false},
		{class: "control", name: "untagged higher", recorded: rjl("{U}:1-22"), cur: rjl("{U}:1-27"), want: true},
		{class: "control", name: "untagged lower", recorded: rjl("{U}:1-22"), cur: rjl("{U}:1-20"), want: false},
		{class: "control", name: "untagged and tagged equal (healthy rejoin)", recorded: rjl(bound), cur: rjl(bound), want: false},
		{class: "control", name: "untagged higher, a tag behind", recorded: rjl(bound), cur: rjl("{U}:1-27:tag_alpha:1-8:tag_beta:1-12"), want: true},

		// the issue: the tail is tagged, the untagged endpoint is unchanged
		{class: "defect", name: "five transactions under an existing tag, untagged equal", recorded: rjl(bound), cur: rjl("{U}:1-22:tag_alpha:1-15:tag_beta:1-12"), want: true},
		{class: "defect", name: "the other existing tag ahead", recorded: rjl(bound), cur: rjl("{U}:1-22:tag_alpha:1-10:tag_beta:1-14"), want: true},
		{class: "defect", name: "a tag ahead while the untagged endpoint is behind", recorded: rjl(bound), cur: rjl("{U}:1-20:tag_alpha:1-15:tag_beta:1-12"), want: true},
		{class: "defect", name: "a tag ahead while the other tag is behind", recorded: rjl(bound), cur: rjl("{U}:1-22:tag_alpha:1-15:tag_beta:1-9"), want: true},
		{class: "defect", name: "recorded from the upper-case set, as the failover records it", recorded: gl(strings.ToUpper(strings.ReplaceAll(bound, "{U}", rjU))), cur: rjl("{U}:1-22:tag_alpha:1-15:tag_beta:1-12"), want: true},
		{class: "defect", name: "tag first in the text (a tagged-only UUID), the second tag ahead", recorded: rjl(tagged), cur: rjl("{U}:tag_alpha:1-10:tag_beta:1-15"), want: true},
		{class: "control", name: "tagged-only UUID equal", recorded: rjl(tagged), cur: rjl(tagged), want: false},
		{class: "control", name: "tagged-only UUID, the first tag ahead", recorded: rjl(tagged), cur: rjl("{U}:tag_alpha:1-15:tag_beta:1-12"), want: true},
		{class: "control", name: "tagged-only UUID, all tags behind", recorded: rjl(tagged), cur: rjl("{U}:tag_alpha:1-8:tag_beta:1-9"), want: false},
		{class: "control", name: "a tag the returning server lacks does not make it ahead", recorded: rjl(bound), cur: rjl("{U}:1-22:tag_alpha:1-10"), want: false},

		// proposed: a tag the boundary does not hold
		{class: "proposed", name: "a tag used only on the returning server", recorded: rjl(bound), cur: rjl("{U}:1-22:tag_alpha:1-10:tag_beta:1-12:tag_new:1-5"), want: true},
		{class: "proposed", name: "a tag on a UUID whose boundary is untagged", recorded: rjl("{U}:1-22"), cur: rjl("{U}:1-22:tag_new:1-5"), want: true},

		// the untagged group is in one list only: the first entry of the UUID is not the same identity in the two lists (the first-entry
		// comparison reads the tagged endpoint of one list against the untagged endpoint of the other)
		{class: "correction", name: "an untagged group the returning server lacks, its tag equal", recorded: rjl("{U}:1-5:tag_alpha:1-10"), cur: rjl("{U}:tag_alpha:1-10"), want: false},
		{class: "proposed", name: "an untagged group the boundary lacks, the tag equal", recorded: rjl("{U}:tag_alpha:1-10"), cur: rjl("{U}:1-5:tag_alpha:1-10"), want: true},

		// another UUID is never the returning server
		{class: "control", name: "another UUID ahead under the same tag", recorded: rjl("{U}:1-22:tag_alpha:1-10,{V}:tag_alpha:1-5"), cur: rjl("{U}:1-22:tag_alpha:1-10,{V}:tag_alpha:1-9"), want: false},
		{class: "control", name: "another UUID ahead, untagged, listed first", recorded: rjl("{V}:1-30,{U}:1-22:tag_alpha:1-10"), cur: rjl("{V}:1-40,{U}:1-22:tag_alpha:1-10"), want: false},
		{class: "defect", name: "another UUID behind, the returning UUID's tag ahead", recorded: rjl("{U}:1-22:tag_alpha:1-10,{V}:tag_alpha:1-5"), cur: rjl("{U}:1-22:tag_alpha:1-15,{V}:tag_alpha:1-3"), want: true},
		{class: "control", name: "a tag of another UUID is not a new tag of the returning UUID", recorded: rjl("{U}:1-22:tag_alpha:1-10"), cur: rjl("{U}:1-22:tag_alpha:1-10,{V}:tag_new:1-5"), want: false},

		// cascading failover: the boundary holds nothing of the returning server
		{class: "control", name: "the returning UUID is not in the boundary", recorded: rjl("{V}:1-30"), cur: rjl("{U}:1-5"), want: true},
		{class: "control", name: "the returning UUID is not in the boundary, nothing executed", recorded: rjl("{V}:1-30"), cur: rjl(""), want: true},
		{class: "control", name: "the returning UUID is not in the boundary, tagged", recorded: rjl("{V}:tag_alpha:1-30"), cur: rjl("{U}:tag_alpha:1-5"), want: true},
		{class: "synthetic", name: "the boundary has the returning UUID with a zero endpoint only", recorded: &gtid.List{{ServerID: gOwn(rjU), SeqNo: 0}}, cur: rjl("{U}:1-5"), want: true},
		{class: "synthetic", name: "zero endpoints in every identity of the boundary", recorded: &gtid.List{{ServerID: gOwn(rjU), SeqNo: 0}, {ServerID: gOwn(rjU), DomainID: gOwn("TAG_ALPHA"), SeqNo: 0}}, cur: rjl("{U}:1-5:tag_alpha:1-5"), want: true},
		{class: "synthetic", name: "a zero untagged endpoint, then a positive tagged one, nothing ahead (not the cascading condition)",
			recorded: &gtid.List{{ServerID: gOwn(rjU), SeqNo: 0}, {ServerID: gOwn(rjU), DomainID: gOwn("TAG_ALPHA"), SeqNo: 10}},
			cur:      &gtid.List{{ServerID: gOwn(rjU), SeqNo: 0}, {ServerID: gOwn(rjU), DomainID: gOwn("TAG_ALPHA"), SeqNo: 10}}, want: false},
		{class: "synthetic", name: "a positive endpoint under a zero one in the boundary, the tag ahead",
			recorded: &gtid.List{{ServerID: gOwn(rjU), DomainID: gOwn("TAG_ALPHA"), SeqNo: 0}, {ServerID: gOwn(rjU), SeqNo: 22}},
			cur:      &gtid.List{{ServerID: gOwn(rjU), DomainID: gOwn("TAG_ALPHA"), SeqNo: 3}, {ServerID: gOwn(rjU), SeqNo: 22}}, want: true},

		// the order of the entries is not part of the verdict
		{class: "order", name: "equal entries, the boundary in reverse order", recorded: reorderedBound(), cur: rjl(bound), want: false},
		{class: "order", name: "equal entries, the current list in reverse order", recorded: rjl(bound), cur: reorderedBound(), want: false},
		{class: "order", name: "a tag ahead, the current list in reverse order", recorded: rjl(bound), cur: rjRev(rjl("{U}:1-22:tag_alpha:1-15:tag_beta:1-12")), want: true},
		{class: "order", name: "a tag ahead, the boundary in reverse order", recorded: reorderedBound(), cur: rjl("{U}:1-22:tag_alpha:1-15:tag_beta:1-12"), want: true},
		{class: "order", name: "nothing ahead, both in reverse order, a tag behind", recorded: reorderedBound(), cur: rjRev(rjl("{U}:1-22:tag_alpha:1-8:tag_beta:1-12")), want: false},
		{class: "synthetic", name: "an identity twice in the boundary: the highest endpoint counts", recorded: &gtid.List{{ServerID: gOwn(rjU), SeqNo: 22}, {ServerID: gOwn(rjU), DomainID: gOwn("TAG_ALPHA"), SeqNo: 10}, {ServerID: gOwn(rjU), DomainID: gOwn("TAG_ALPHA"), SeqNo: 15}}, cur: rjl("{U}:1-22:tag_alpha:1-12"), want: false},
		{class: "synthetic", name: "an identity twice in the boundary, the other order", recorded: &gtid.List{{ServerID: gOwn(rjU), SeqNo: 22}, {ServerID: gOwn(rjU), DomainID: gOwn("TAG_ALPHA"), SeqNo: 15}, {ServerID: gOwn(rjU), DomainID: gOwn("TAG_ALPHA"), SeqNo: 10}}, cur: rjl("{U}:1-22:tag_alpha:1-12"), want: false},
		{class: "synthetic", name: "an identity twice in the current list: the highest endpoint counts", recorded: rjl(bound), cur: &gtid.List{{ServerID: gOwn(rjU), SeqNo: 22}, {ServerID: gOwn(rjU), DomainID: gOwn("TAG_ALPHA"), SeqNo: 8}, {ServerID: gOwn(rjU), DomainID: gOwn("TAG_ALPHA"), SeqNo: 15}}, want: true},

		// the same tagged divergence on every MySQL or Percona version the identity applies to
		{class: "defect", name: "Percona 8.0, tagged tail", flavor: "Percona", major: 8, minor: 0, recorded: rjl(bound), cur: rjl("{U}:1-22:tag_alpha:1-15:tag_beta:1-12"), want: true},
		{class: "control", name: "Percona 8.0, healthy", flavor: "Percona", major: 8, minor: 0, recorded: rjl(bound), cur: rjl(bound), want: false},
		{class: "defect", name: "MySQL 8.0, tagged tail", flavor: "MySQL", major: 8, minor: 0, recorded: rjl(bound), cur: rjl("{U}:1-22:tag_alpha:1-15:tag_beta:1-12"), want: true},
		{class: "defect", name: "MySQL 5.7, tagged tail", flavor: "MySQL", major: 5, minor: 7, recorded: rjl(bound), cur: rjl("{U}:1-22:tag_alpha:1-15:tag_beta:1-12"), want: true},
	} {
		c := c
		t.Run(c.class+"/"+c.name, func(t *testing.T) {
			flavor, major, minor := c.flavor, c.major, c.minor
			if flavor == "" {
				flavor, major, minor = "MySQL", 8, 4
			}
			s := rjServer(flavor, major, minor, rjU, c.cur)
			crash := &Crash{URL: s.URL, FailoverIOGtid: c.recorded, ElectedMasterURL: "b:3306"}
			recBefore, curBefore := rjCopy(c.recorded), rjCopy(c.cur)

			if got := s.isReplicationAheadOfMasterElection(crash); got != c.want {
				t.Errorf("isReplicationAheadOfMasterElection = %t, want %t\n current  %s\n recorded %s", got, c.want, c.cur.Sprint(), c.recorded.Sprint())
			}
			if !reflect.DeepEqual(rjCopy(c.recorded), recBefore) || !reflect.DeepEqual(rjCopy(c.cur), curBefore) {
				t.Errorf("an input list was modified\n recorded %s -> %s\n current  %s -> %s", gtid.List(recBefore).Sprint(), c.recorded.Sprint(), gtid.List(curBefore).Sprint(), c.cur.Sprint())
			}
		})
	}
}

// Engines and versions for which the identity of the returning server is not a MySQL or Percona UUID keep the comparison by the
// first entry of the server: MariaDB (one position per domain, the server_id is the real one), MySQL before 5.7 and a server whose
// version is not known. The cases give two domains (or ServerID-0 entries) that one server ID shares, the second one ahead: the
// comparison by the first entry does not see it, and that stays.
func TestIsReplicationAheadOfMasterElectionOtherEnginesKeepTheFirstEntry(t *testing.T) {
	for _, c := range []struct {
		class, name   string
		flavor        string
		major, minor  int
		noVersion     bool
		recorded, cur *gtid.List
		want          bool
	}{
		{class: "control", name: "MariaDB equal", flavor: "MariaDB", major: 11, minor: 4, recorded: gtid.NewList("0-1-100"), cur: gtid.NewList("0-1-100"), want: false},
		{class: "control", name: "MariaDB ahead", flavor: "MariaDB", major: 11, minor: 4, recorded: gtid.NewList("0-1-100"), cur: gtid.NewList("0-1-105"), want: true},
		{class: "control", name: "MariaDB behind", flavor: "MariaDB", major: 11, minor: 4, recorded: gtid.NewList("0-1-100"), cur: gtid.NewList("0-1-95"), want: false},
		{class: "control", name: "MariaDB, the server is not in the boundary (cascading)", flavor: "MariaDB", major: 11, minor: 4, recorded: gtid.NewList("0-2-100"), cur: gtid.NewList("0-1-100"), want: true},
		{class: "control", name: "MariaDB, a second domain of the same server ahead: the first entry decides", flavor: "MariaDB", major: 11, minor: 4, recorded: gtid.NewList("0-1-100,1-1-50"), cur: gtid.NewList("0-1-100,1-1-60"), want: false},
		{class: "control", name: "MariaDB, the first entry ahead, a later domain behind", flavor: "MariaDB", major: 11, minor: 4, recorded: gtid.NewList("0-1-100,1-1-50"), cur: gtid.NewList("0-1-105,1-1-40"), want: true},
		{class: "control", name: "MySQL 5.6: no UUID identity, the first entry of server ID 0 decides", flavor: "MySQL", major: 5, minor: 6, recorded: gtid.NewList("0-0-100,1-0-50"), cur: gtid.NewList("0-0-100,1-0-60"), want: false},
		{class: "control", name: "unknown version: the server_id and the first entry decide", noVersion: true, recorded: gtid.NewList("0-1-100,1-1-50"), cur: gtid.NewList("0-1-100,1-1-60"), want: false},
		{class: "control", name: "unknown version, ahead on the first entry", noVersion: true, recorded: gtid.NewList("0-1-100,1-1-50"), cur: gtid.NewList("0-1-101,1-1-50"), want: true},
	} {
		c := c
		t.Run(c.class+"/"+c.name, func(t *testing.T) {
			s := rjServer(c.flavor, c.major, c.minor, rjU, c.cur)
			if c.noVersion {
				s.DBVersion = nil
			}
			crash := &Crash{URL: s.URL, FailoverIOGtid: c.recorded, ElectedMasterURL: "b:3306"}
			recBefore, curBefore := rjCopy(c.recorded), rjCopy(c.cur)
			if got := s.isReplicationAheadOfMasterElection(crash); got != c.want {
				t.Errorf("isReplicationAheadOfMasterElection = %t, want %t\n current  %s\n recorded %s", got, c.want, c.cur.Sprint(), c.recorded.Sprint())
			}
			if !reflect.DeepEqual(rjCopy(c.recorded), recBefore) || !reflect.DeepEqual(rjCopy(c.cur), curBefore) {
				t.Errorf("an input list was modified")
			}
		})
	}
}

// UsedGtidAtElection decides between the GTID comparison and the positional one; it is not changed. A boundary with no entry at all
// is not a GTID boundary; entries are, whatever their endpoints.
func TestUsedGtidAtElectionDistinctions(t *testing.T) {
	for _, c := range []struct {
		name string
		l    *gtid.List
		want bool
	}{
		{"nil", nil, false},
		{"no entry", &gtid.List{}, false},
		{"entries", rjl("{U}:1-22:tag_alpha:1-10"), true},
		{"entries with zero endpoints", &gtid.List{{ServerID: gOwn(rjU), SeqNo: 0}}, true},
	} {
		s := rjServer("MySQL", 8, 4, rjU, rjl("{U}:1-22"))
		if got := s.UsedGtidAtElection(&Crash{FailoverIOGtid: c.l}); got != c.want {
			t.Errorf("%s: UsedGtidAtElection = %t, want %t", c.name, got, c.want)
		}
	}
}

// Without a GTID boundary the comparison stays the positional one (extra events after the saved binary log position): the GTID
// comparison is not reached, whatever the lists of the server hold.
func TestIsReplicationAheadOfMasterElectionPositionalWithoutGtidBoundary(t *testing.T) {
	for _, c := range []struct {
		name     string
		recorded *gtid.List
		events   int
		want     bool
	}{
		{"no boundary list, extra events", nil, 3, true},
		{"empty boundary list, extra events", &gtid.List{}, 3, true},
		{"no boundary list, only the next event", nil, 1, false},
		{"empty boundary list, no event", &gtid.List{}, 0, false},
	} {
		c := c
		t.Run(c.name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			s := rjServer("MySQL", 8, 4, rjU, rjl("{U}:1-22:tag_alpha:1-15"))
			s.Conn = sqlx.NewDb(db, "sqlmock")
			rows := sqlmock.NewRows([]string{"Log_name", "Pos"})
			for i := 0; i < c.events; i++ {
				rows.AddRow("mysql-bin.000001", 1234+i)
			}
			mock.ExpectQuery("SHOW BINLOG EVENTS").WithArgs("mysql-bin.000001", "1234").WillReturnRows(rows)
			crash := &Crash{URL: s.URL, FailoverIOGtid: c.recorded, FailoverMasterLogFile: "mysql-bin.000001", FailoverMasterLogPos: "1234"}
			if got := s.isReplicationAheadOfMasterElection(crash); got != c.want {
				t.Errorf("isReplicationAheadOfMasterElection = %t, want %t", got, c.want)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Errorf("the positional comparison was not made: %v", err)
			}
		})
	}
}
