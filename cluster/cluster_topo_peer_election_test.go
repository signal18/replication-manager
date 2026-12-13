// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"net/http"
	"net/http/httptest"
	"strings"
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
	cl.peerElection.Store(&peerElection{crash: &Crash{URL: a.URL, ElectedMasterURL: b.URL, UnixTimestamp: time.Now().Unix()}, fetched: time.Now()})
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
		{"an old answer", func(cl *Cluster, a, b *ServerMonitor) {
			pe := *cl.peerElection.Load()
			pe.fetched = time.Now().Add(-peerElectionMaxAge - time.Second)
			cl.peerElection.Store(&pe)
		}},
		{"a later master change recorded here", func(cl *Cluster, a, b *ServerMonitor) {
			cl.FailoverHistory = crashList{{URL: b.URL, ElectedMasterURL: a.URL, UnixTimestamp: cl.peerElection.Load().crash.UnixTimestamp + 60}}
		}},
		{"elected not a server of the cluster", func(cl *Cluster, a, b *ServerMonitor) {
			cl.peerElection.Store(&peerElection{crash: &Crash{URL: a.URL, ElectedMasterURL: "c:3306", UnixTimestamp: time.Now().Unix()}, fetched: time.Now()})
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

// The ask keeps the peer's answer for the discovery and changes nothing else: its last election when the
// peer gives one, none when it answers without one, the previous answer when it does not answer at all
// (#2538). No crash is kept here before the servers agree.
func TestAskPeerElectionKeepsAnswer(t *testing.T) {
	history := `{"failoverHistory":[{"URL":"a:3306","ElectedMasterURL":"b:3306","UnixTimestamp":1765600000}]}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/login":
			w.Write([]byte(`{"token":"t"}`))
		case "/api/clusters/c":
			w.Write([]byte(history))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	cl, a, _ := peerElectionCluster()
	cl.peerElection.Store(nil)
	cl.WorkingDir = t.TempDir()
	cl.Conf.ArbitrationPeerHosts = srv.URL
	cl.APIUsers = map[string]APIUser{"admin": {User: "admin", Password: "p", Grants: map[string]bool{config.GrantClusterTest: true}}}
	ask := func() {
		cl.peerElectionAskedAt = time.Time{}
		cl.askPeerElection()
	}

	ask()
	pe := cl.peerElection.Load()
	if pe == nil || pe.crash.URL != "a:3306" || pe.crash.ElectedMasterURL != "b:3306" || pe.crash.UnixTimestamp != 1765600000 || time.Since(pe.fetched) > time.Minute {
		t.Fatalf("kept %+v", pe)
	}
	if len(cl.Crashes) != 0 || a.State == stateFailed {
		t.Fatalf("the ask must change nothing here: %d crash(es), old master %s", len(cl.Crashes), a.State)
	}

	history = `{"failoverHistory":[]}`
	ask()
	if pe := cl.peerElection.Load(); pe != nil {
		t.Fatalf("an answer without election kept %+v", pe)
	}

	kept := &peerElection{crash: &Crash{URL: "a:3306", ElectedMasterURL: "b:3306"}, fetched: time.Now()}
	cl.peerElection.Store(kept)
	srv.Close()
	ask()
	if cl.peerElection.Load() != kept {
		t.Fatal("a peer that does not answer must leave the previous answer")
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

// The peer is asked only by the active, while no master is known, in calm, out of the minority, and at
// most every peerElectionAskInterval.
func TestAskPeerElectionGates(t *testing.T) {
	cl, a, _ := peerElectionCluster()
	cl.Conf.ArbitrationPeerHosts = "127.0.0.1:1"
	cl.master = a
	cl.askPeerElection()
	if !cl.peerElectionAskedAt.IsZero() {
		t.Fatal("asked with a master known")
	}
	cl.master = nil
	cl.IsSplitBrain = true
	cl.askPeerElection()
	if !cl.peerElectionAskedAt.IsZero() {
		t.Fatal("asked in a split brain")
	}
	cl.IsSplitBrain = false
	cl.Status = ConstMonitorStandby
	cl.askPeerElection()
	if !cl.peerElectionAskedAt.IsZero() {
		t.Fatal("asked as a standby")
	}
	cl.Status = ConstMonitorActif
	cl.askPeerElection() // no cluster-test user here: the fetch fails before any call, the ask is counted
	asked := cl.peerElectionAskedAt
	if asked.IsZero() {
		t.Fatal("not asked in calm without a master")
	}
	cl.askPeerElection()
	if cl.peerElectionAskedAt != asked {
		t.Fatal("asked again within the interval")
	}
}
