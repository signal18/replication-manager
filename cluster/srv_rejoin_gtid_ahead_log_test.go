package cluster

import (
	"bytes"
	"fmt"
	"strings"
	"testing"

	"github.com/signal18/replication-manager/utils/gtid"
)

// #2498: what the rejoin logs about the comparison of the returning server with the election boundary (isReplicationAheadOfMasterElection,
// logRejoinGtidSequences). For GTIDs identified by UUID and tag the lines name the identities, with the numeric ServerID and DomainID the
// lists hold (a tag name is a CRC-64 and is not reconstructed); the first matching sequence is not presented as the whole comparison.
// MariaDB and the other versions keep their lines. These tests pin new wording, so they have no run against the code before the change.

func rjLogServer(flavor string, major, minor int, current *gtid.List) (*ServerMonitor, *bytes.Buffer) {
	s := rjServer(flavor, major, minor, rjU, current)
	buf := &bytes.Buffer{}
	s.ClusterGroup.Logrus.SetOutput(buf)
	s.ClusterGroup.Conf.Daemon = true
	s.ClusterGroup.Conf.Verbose = true
	return s, buf
}

func TestRejoinGtidLogsNameTheIdentity(t *testing.T) {
	sid, alpha, beta, fresh := gOwn(rjU), gOwn("tag_alpha"), gOwn("tag_beta"), gOwn("tag_new")
	bound := "{U}:1-22:tag_alpha:1-10:tag_beta:1-12"

	t.Run("sequences: every identity of the server, not the first entry", func(t *testing.T) {
		cur := rjl("{U}:1-22:tag_alpha:1-15:tag_beta:1-12,{V}:1-9")
		s, buf := rjLogServer("MySQL", 8, 4, cur)
		s.logRejoinGtidSequences(&Crash{FailoverIOGtid: rjl(bound + ",{V}:1-7")})
		out := buf.String()
		for _, want := range []string{
			fmt.Sprintf("Rejoined GTID identities (domain-server-seq) 0-%d-22,%d-%d-15,%d-%d-12 from server id %d", sid, alpha, sid, beta, sid, sid),
			fmt.Sprintf("Crash Saved GTID identities (domain-server-seq) 0-%d-22,%d-%d-10,%d-%d-12 from server id %d", sid, alpha, sid, beta, sid, sid),
		} {
			if !strings.Contains(out, want) {
				t.Errorf("log lacks %q\n%s", want, out)
			}
		}
		if strings.Contains(out, fmt.Sprint(gOwn(rjV))) {
			t.Errorf("the log names another server's identity\n%s", out)
		}
	})

	t.Run("sequences: a server with nothing in the boundary", func(t *testing.T) {
		s, buf := rjLogServer("MySQL", 8, 4, rjl("{U}:1-5"))
		s.logRejoinGtidSequences(&Crash{FailoverIOGtid: rjl("{V}:1-30")})
		if want := fmt.Sprintf("Crash Saved GTID identities (domain-server-seq) none from server id %d", sid); !strings.Contains(buf.String(), want) {
			t.Errorf("log lacks %q\n%s", want, buf.String())
		}
	})

	t.Run("sequences: MariaDB keeps its lines", func(t *testing.T) {
		s, buf := rjLogServer("MariaDB", 11, 4, gtid.NewList("0-1-100,1-1-60"))
		s.logRejoinGtidSequences(&Crash{FailoverIOGtid: gtid.NewList("0-1-100,1-1-50")})
		for _, want := range []string{"Rejoined GTID sequence  100 from server id 1", "Crash Saved GTID sequence 100 from server id 1"} {
			if !strings.Contains(buf.String(), want) {
				t.Errorf("log lacks %q\n%s", want, buf.String())
			}
		}
		if strings.Contains(buf.String(), "identities") {
			t.Errorf("the MariaDB lines changed\n%s", buf.String())
		}
	})

	for _, c := range []struct {
		name          string
		flavor        string
		major, minor  int
		recorded, cur *gtid.List
		want, not     []string
	}{
		{name: "an existing tag ahead",
			recorded: rjl(bound), cur: rjl("{U}:1-22:tag_alpha:1-15:tag_beta:1-12"),
			want: []string{fmt.Sprintf("Rejoining node seq 15, master seq 10 on GTID domain %d of server id %d", alpha, sid)},
			not:  []string{"Cascading failover"}},
		{name: "the untagged group ahead keeps its first words",
			recorded: rjl("{U}:1-22"), cur: rjl("{U}:1-27"),
			want: []string{fmt.Sprintf("Rejoining node seq 27, master seq 22 on GTID domain 0 of server id %d", sid)},
			not:  []string{"Cascading failover"}},
		{name: "a tag the boundary does not hold",
			recorded: rjl(bound), cur: rjl("{U}:1-22:tag_alpha:1-10:tag_beta:1-12:tag_new:1-5"),
			want: []string{fmt.Sprintf("Rejoining node seq 5, master has no seq on GTID domain %d of server id %d", fresh, sid)},
			not:  []string{"Cascading failover", "master seq"}},
		{name: "nothing of the server in the boundary",
			recorded: rjl("{V}:1-30"), cur: rjl("{U}:1-5"),
			want: []string{"Cascading failover, found empty GTID, forcing full state transfer"},
			not:  []string{"Rejoining node seq"}},
		{name: "not ahead logs no ahead line",
			recorded: rjl(bound), cur: rjl("{U}:1-22:tag_alpha:1-10:tag_beta:1-9"),
			not: []string{"Rejoining node seq", "Cascading failover"}},
		{name: "MariaDB keeps its ahead line", flavor: "MariaDB", major: 11, minor: 4,
			recorded: gtid.NewList("0-1-100"), cur: gtid.NewList("0-1-105"),
			want: []string{"Rejoining node seq 105, master seq 100"},
			not:  []string{"on GTID domain"}},
	} {
		c := c
		t.Run("verdict: "+c.name, func(t *testing.T) {
			flavor, major, minor := c.flavor, c.major, c.minor
			if flavor == "" {
				flavor, major, minor = "MySQL", 8, 4
			}
			s, buf := rjLogServer(flavor, major, minor, c.cur)
			s.isReplicationAheadOfMasterElection(&Crash{FailoverIOGtid: c.recorded})
			for _, want := range c.want {
				if !strings.Contains(buf.String(), want) {
					t.Errorf("log lacks %q\n%s", want, buf.String())
				}
			}
			for _, not := range c.not {
				if strings.Contains(buf.String(), not) {
					t.Errorf("log holds %q\n%s", not, buf.String())
				}
			}
		})
	}
}
