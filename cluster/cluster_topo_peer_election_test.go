// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/state"
)

// peerElectionCluster: the restarted active of #2538, arbitration on, in calm: the old master a down
// (its last check failed), the elected b answering, no replica, the peer's election a -> b just read.
func peerElectionCluster() (*Cluster, *ServerMonitor, *ServerMonitor) {
	a := &ServerMonitor{URL: "a:3306", Host: "a", IP: "10.0.0.1", Port: "3306", ServerID: 1}
	b := &ServerMonitor{URL: "b:3306", Host: "b", IP: "10.0.0.2", Port: "3306", ServerID: 2}
	a.lastCheck.Store(serverCheckFailed)
	b.lastCheck.Store(serverCheckRead)
	cl := &Cluster{Name: "c", Status: ConstMonitorActif, Conf: &config.Config{TopologyTarget: config.TopoMasterSlave, Arbitration: true}, StateMachine: &state.StateMachine{}}
	cl.StateMachine.Init()
	a.ClusterGroup, b.ClusterGroup = cl, cl
	cl.Servers = []*ServerMonitor{a, b}
	cl.peerElection.Store(&peerElection{crash: &Crash{URL: a.URL, ElectedMasterURL: b.URL, UnixTimestamp: time.Now().Unix()}, peerMaster: b.URL, fetched: time.Now()})
	return cl, a, b
}

// The master the peer elected is taken only when what the servers show agrees (#2538).
func TestMasterFromPeerElection(t *testing.T) {
	t.Run("elected answers alone", func(t *testing.T) {
		cl, _, b := peerElectionCluster()
		if m, pe := cl.masterFromPeerElection(); m != b || pe == nil || pe.crash.URL != "a:3306" {
			t.Fatalf("master %v (election %+v), want b replacing a", m, pe)
		}
	})
	refused := []struct {
		name  string
		setup func(cl *Cluster, a, b *ServerMonitor)
	}{
		{"master known", func(cl *Cluster, a, b *ServerMonitor) { cl.master = a }},
		{"arbitration off", func(cl *Cluster, a, b *ServerMonitor) { cl.Conf.Arbitration = false }},
		{"standby", func(cl *Cluster, a, b *ServerMonitor) { cl.Status = ConstMonitorStandby }},
		{"split brain", func(cl *Cluster, a, b *ServerMonitor) { cl.IsSplitBrain = true }},
		{"minority", func(cl *Cluster, a, b *ServerMonitor) { cl.IsFailedArbitrator = true }},
		{"galera target", func(cl *Cluster, a, b *ServerMonitor) { cl.Conf.TopologyTarget = config.TopoMultiMasterWsrep }},
		{"active-passive target", func(cl *Cluster, a, b *ServerMonitor) { cl.Conf.TopologyTarget = config.TopoActivePassive }},
		{"a replica answers", func(cl *Cluster, a, b *ServerMonitor) { cl.slaves = append(cl.slaves, a) }},
		{"no answer from the peer", func(cl *Cluster, a, b *ServerMonitor) { cl.peerElection.Store(nil) }},
		{"the peer has no election", func(cl *Cluster, a, b *ServerMonitor) {
			cl.peerElection.Store(&peerElection{crash: &Crash{URL: a.URL}, fetched: time.Now()})
		}},
		{"the peer monitors another master now", func(cl *Cluster, a, b *ServerMonitor) {
			pe := *cl.peerElection.Load()
			pe.peerMaster = a.URL
			cl.peerElection.Store(&pe)
		}},
		{"the peer monitors no master now", func(cl *Cluster, a, b *ServerMonitor) {
			pe := *cl.peerElection.Load()
			pe.peerMaster = ""
			cl.peerElection.Store(&pe)
		}},
		{"an old answer", func(cl *Cluster, a, b *ServerMonitor) {
			pe := *cl.peerElection.Load()
			pe.fetched = time.Now().Add(-peerElectionMaxAge - time.Second)
			cl.peerElection.Store(&pe)
		}},
		{"a later master change recorded here", func(cl *Cluster, a, b *ServerMonitor) {
			cl.FailoverHistory = crashList{{URL: b.URL, ElectedMasterURL: a.URL, UnixTimestamp: cl.peerElection.Load().crash.UnixTimestamp + 60}}
		}},
		{"elected not a server of the cluster", func(cl *Cluster, a, b *ServerMonitor) {
			cl.peerElection.Store(&peerElection{crash: &Crash{URL: a.URL, ElectedMasterURL: "c:3306", UnixTimestamp: time.Now().Unix()}, peerMaster: "c:3306", fetched: time.Now()})
		}},
		{"elected ignored", func(cl *Cluster, a, b *ServerMonitor) { b.Ignored = true }},
		{"elected never read", func(cl *Cluster, a, b *ServerMonitor) { b.lastCheck.Store(serverCheckNone) }},
		{"elected does not answer", func(cl *Cluster, a, b *ServerMonitor) { b.lastCheck.Store(serverCheckFailed) }},
		{"elected replicates", func(cl *Cluster, a, b *ServerMonitor) { b.IsSlave = true }},
		{"the old master answers too", func(cl *Cluster, a, b *ServerMonitor) { a.lastCheck.Store(serverCheckRead) }},
	}
	for _, c := range refused {
		t.Run(c.name, func(t *testing.T) {
			cl, a, b := peerElectionCluster()
			c.setup(cl, a, b)
			if m, pe := cl.masterFromPeerElection(); m != nil || pe != nil {
				t.Fatalf("master %v, want none", m)
			}
		})
	}
	t.Run("a later election of the peer itself is taken", func(t *testing.T) {
		cl, a, b := peerElectionCluster()
		// the peer's crash materialized here has the same time as the peer's answer
		cl.FailoverHistory = crashList{{URL: a.URL, ElectedMasterURL: b.URL, UnixTimestamp: cl.peerElection.Load().crash.UnixTimestamp}}
		if m, _ := cl.masterFromPeerElection(); m != b {
			t.Fatalf("master %v, want b", m)
		}
	})
}

// Why the peer's election is not taken is logged once per change.
func TestHintPeerElection(t *testing.T) {
	cl, _, b := peerElectionCluster()
	b.lastCheck.Store(serverCheckFailed)
	cl.masterFromPeerElection()
	first := cl.peerElectionHint
	if !strings.Contains(first, "does not answer") {
		t.Fatalf("hint %q", first)
	}
	cl.masterFromPeerElection()
	if cl.peerElectionHint != first {
		t.Fatalf("hint changed without a change: %q", cl.peerElectionHint)
	}
	b.lastCheck.Store(serverCheckRead)
	if m, _ := cl.masterFromPeerElection(); m != b || cl.peerElectionHint != "" {
		t.Fatalf("master %v, hint %q: want b and the hint cleared", m, cl.peerElectionHint)
	}
}

// scriptedPeer is an arbitration peer for cluster "c": its sign-in, its failover history and the master it
// monitors now, both changeable while it runs.
type scriptedPeer struct {
	srv     *httptest.Server
	mu      sync.Mutex
	history string
	master  string
}

func (p *scriptedPeer) set(history, master string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if history != "" {
		p.history = history
	}
	if master != "" {
		p.master = master
	}
}

func newScriptedPeer(t *testing.T) *scriptedPeer {
	p := &scriptedPeer{
		history: `{"failoverHistory":[{"URL":"a:3306","ElectedMasterURL":"b:3306","UnixTimestamp":1765600000}]}`,
		master:  `{"url":"b:3306","state":"Master"}`,
	}
	p.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		defer p.mu.Unlock()
		switch r.URL.Path {
		case "/api/login":
			w.Write([]byte(`{"token":"t"}`))
		case "/api/clusters/c":
			w.Write([]byte(p.history))
		case "/api/clusters/c/topology/master":
			w.Write([]byte(p.master))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(p.srv.Close)
	return p
}

// withPeer points cl at the scripted peer, with a cluster-test user and its own working directory.
func withPeer(t *testing.T, cl *Cluster, p *scriptedPeer) {
	cl.WorkingDir = t.TempDir()
	cl.Conf.ArbitrationPeerHosts = p.srv.URL
	cl.APIUsers = map[string]APIUser{"admin": {User: "admin", Password: "p", Grants: map[string]bool{config.GrantClusterTest: true}}}
}

// The ask keeps the peer's answer for the discovery and changes nothing else: its last election and the
// master it monitors now when the peer gives one, none when it answers without one or with a stale one,
// the previous answer when it does not answer at all (#2538). No crash is kept here before the servers
// agree.
func TestReadPeerElection(t *testing.T) {
	p := newScriptedPeer(t)
	cl, a, _ := peerElectionCluster()
	cl.peerElection.Store(nil)
	withPeer(t, cl, p)

	cl.readPeerElection()
	pe := cl.peerElection.Load()
	if pe == nil || pe.crash.URL != "a:3306" || pe.crash.ElectedMasterURL != "b:3306" || pe.crash.UnixTimestamp != 1765600000 || pe.peerMaster != "b:3306" || time.Since(pe.fetched) > time.Minute {
		t.Fatalf("kept %+v", pe)
	}
	if len(cl.Crashes) != 0 || a.State == stateFailed {
		t.Fatalf("the ask must change nothing here: %d crash(es), old master %s", len(cl.Crashes), a.State)
	}

	p.set("", `null`)
	cl.readPeerElection()
	if pe := cl.peerElection.Load(); pe == nil || pe.peerMaster != "" {
		t.Fatalf("a peer that knows no master now: kept %+v", pe)
	}

	// a long-lived instance whose master changed after the peer's election: the election is history
	cl.MasterChangeTs = 1765600000 + 60
	cl.readPeerElection()
	if pe := cl.peerElection.Load(); pe != nil {
		t.Fatalf("an election older than the last master change here kept %+v", pe)
	}
	cl.MasterChangeTs = 0

	p.set(`{"failoverHistory":[]}`, "")
	cl.readPeerElection()
	if pe := cl.peerElection.Load(); pe != nil {
		t.Fatalf("an answer without election kept %+v", pe)
	}

	kept := &peerElection{crash: &Crash{URL: "a:3306", ElectedMasterURL: "b:3306"}, peerMaster: "b:3306", fetched: time.Now()}
	cl.peerElection.Store(kept)
	p.srv.Close()
	cl.readPeerElection()
	if cl.peerElection.Load() != kept {
		t.Fatal("a peer that does not answer must leave the previous answer")
	}
}

// fetchMasterFromPeer, split in fetchPeerLastCrash and materializePeerCrash (#2538), does what it did for its
// callers: the elected master's URL, the peer's crash kept here, its old master pinned Failed.
func TestFetchMasterFromPeerUnchanged(t *testing.T) {
	p := newScriptedPeer(t)
	cl, a, _ := peerElectionCluster()
	withPeer(t, cl, p)
	elected, err := cl.fetchMasterFromPeer()
	if err != nil || elected != "b:3306" {
		t.Fatalf("elected %q, error %v", elected, err)
	}
	if cr := cl.getCrashFromJoiner(a.URL); cr == nil || cr.ElectedMasterURL != "b:3306" || cr.UnixTimestamp != 1765600000 {
		t.Fatalf("the peer's crash is not kept: %+v", cr)
	}
	if a.State != stateFailed {
		t.Fatalf("the old master is %s, want pinned Failed", a.State)
	}
	if elected, err := cl.fetchMasterFromPeer(); err != nil || elected != "b:3306" || len(cl.Crashes) != 1 {
		t.Fatalf("a second fetch: elected %q, error %v, %d crash(es) (one is kept)", elected, err, len(cl.Crashes))
	}
	cl.Conf.ArbitrationPeerHosts = ""
	if elected, err := cl.fetchMasterFromPeer(); err != nil || elected != "" {
		t.Fatalf("no peer: elected %q, error %v", elected, err)
	}
}

// The master the peer elected is set once the servers agree, and only then its crash is kept here, for the
// old master's rejoin (#2538).
func TestSetMasterFromPeerElection(t *testing.T) {
	cl, a, b := peerElectionCluster()
	cl.WorkingDir = t.TempDir()
	b.lastCheck.Store(serverCheckFailed)
	if cl.setMasterFromPeerElection() || cl.master != nil || len(cl.Crashes) != 0 {
		t.Fatalf("set with the elected server not answering: master %v, %d crash(es)", cl.master, len(cl.Crashes))
	}
	b.lastCheck.Store(serverCheckRead)
	if !cl.setMasterFromPeerElection() || cl.master != b || b.State != stateMaster {
		t.Fatalf("master %v (state %s), want b Master", cl.master, b.State)
	}
	if cr := cl.getCrashFromJoiner(a.URL); cr == nil || cr.ElectedMasterURL != b.URL {
		t.Fatalf("the peer's crash is not kept for the rejoin of %s: %+v", a.URL, cr)
	}
	if cl.setMasterFromPeerElection() {
		t.Fatal("set again with a master known")
	}
}

// The peer is asked only by the active, with arbitration on, while no master is known, in calm, out of the
// minority, one ask at a time and at most every peerElectionAskInterval, in the background.
func TestAskPeerElectionGates(t *testing.T) {
	cl, a, _ := peerElectionCluster()
	cl.Conf.ArbitrationPeerHosts = "127.0.0.1:1"
	asked := func() bool { return !cl.peerElectionAskedAt.IsZero() }
	cl.master = a
	cl.askPeerElection()
	if asked() {
		t.Fatal("asked with a master known")
	}
	cl.master = nil
	for _, c := range []struct {
		name string
		set  func(on bool)
	}{
		{"in a split brain", func(on bool) { cl.IsSplitBrain = on }},
		{"as a standby", func(on bool) {
			cl.Status = ConstMonitorActif
			if on {
				cl.Status = ConstMonitorStandby
			}
		}},
		{"as the minority", func(on bool) { cl.IsFailedArbitrator = on }},
		{"with arbitration off", func(on bool) { cl.Conf.Arbitration = !on }},
	} {
		c.set(true)
		cl.askPeerElection()
		c.set(false)
		if asked() {
			t.Fatalf("asked %s", c.name)
		}
	}
	cl.peerElectionAsking.Store(true)
	cl.askPeerElection()
	if asked() {
		t.Fatal("asked while an ask is running")
	}
	cl.peerElectionAsking.Store(false)
	cl.askPeerElection() // no cluster-test user here: the ask fails before any call, it is counted
	cl.tickWG.Wait()
	first := cl.peerElectionAskedAt
	if first.IsZero() || cl.peerElectionAsking.Load() {
		t.Fatalf("not asked in calm without a master (asked at %v, running %t)", first, cl.peerElectionAsking.Load())
	}
	cl.askPeerElection()
	cl.tickWG.Wait()
	if cl.peerElectionAskedAt != first {
		t.Fatal("asked again within the interval")
	}
}

// A standby reaches fetchMasterFromPeer from the extra-master branch, in calm too (#2544). A peer that
// refuses or does not answer costs a bounded time (the session's 5 s) and changes nothing here: no master,
// no crash kept, the old master not pinned.
func TestFetchMasterFromPeerUnreachable(t *testing.T) {
	for _, tc := range []struct {
		name string
		peer func(t *testing.T) string
		max  time.Duration
	}{
		{"connection refused", func(t *testing.T) string {
			l, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			addr := l.Addr().String()
			l.Close() // nothing listens there any more
			return addr
		}, 2 * time.Second},
		{"no answer", func(t *testing.T) string {
			// accepts and never answers, as a peer whose packets are dropped
			l, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			var mu sync.Mutex
			var conns []net.Conn
			go func() {
				for {
					c, err := l.Accept()
					if err != nil {
						return
					}
					mu.Lock()
					conns = append(conns, c)
					mu.Unlock()
				}
			}()
			t.Cleanup(func() {
				l.Close()
				mu.Lock()
				defer mu.Unlock()
				for _, c := range conns {
					c.Close()
				}
			})
			return l.Addr().String()
		}, 7 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cl, a, _ := peerElectionCluster()
			cl.Status = ConstMonitorStandby
			cl.WorkingDir = t.TempDir()
			cl.Conf.ArbitrationPeerHosts = tc.peer(t)
			cl.APIUsers = map[string]APIUser{"admin": {User: "admin", Password: "p", Grants: map[string]bool{config.GrantClusterTest: true}}}
			start := time.Now()
			elected, err := cl.fetchMasterFromPeer()
			if took := time.Since(start); took > tc.max {
				t.Fatalf("took %s, bound %s", took, tc.max)
			}
			if err == nil || elected != "" {
				t.Fatalf("elected %q, error %v: want an error and no master", elected, err)
			}
			if len(cl.Crashes) != 0 || a.State == stateFailed {
				t.Fatalf("an unreachable peer changes nothing: %d crash(es), old master %s", len(cl.Crashes), a.State)
			}
		})
	}
}
