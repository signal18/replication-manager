// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/state"
	"github.com/sirupsen/logrus"
)

// pinCluster is peerElectionCluster with server ids, as the monitor gives them (IsMaster compares ids).
func pinCluster() (*Cluster, *ServerMonitor, *ServerMonitor) {
	cl, a, b := peerElectionCluster()
	a.Id, b.Id = "a", "b"
	return cl, a, b
}

// withUptime sets the database uptime the server check collected for s (GetDatabaseUptime).
func withUptime(s *ServerMonitor, d time.Duration) {
	s.Status = config.NewStringsMap()
	s.Status.Set("UPTIME", strconv.FormatInt(int64(d/time.Second), 10))
}

// The old master the peer replaced, started again since its election, does not stop the active from taking
// the elected master: it is pinned with it, then fenced and rejoined (#2612). Any other answering server
// still does, and so does an old master that ran through the election or whose uptime is unknown.
func TestMasterFromPeerElectionOldMasterBackSince(t *testing.T) {
	// the peer's election a -> b two minutes ago, a answering again
	setup := func() (*Cluster, *ServerMonitor, *ServerMonitor) {
		cl, a, b := peerElectionCluster()
		pe := *cl.peerElection.Load()
		cr := *pe.crash
		cr.UnixTimestamp = time.Now().Add(-2 * time.Minute).Unix()
		pe.crash = &cr
		cl.peerElection.Store(&pe)
		a.lastCheck.Store(serverCheckRead)
		return cl, a, b
	}
	t.Run("started again after the election", func(t *testing.T) {
		cl, a, b := setup()
		withUptime(a, 20*time.Second)
		if m, pe := cl.masterFromPeerElection(); m != b || pe == nil {
			t.Fatalf("master %v, want b with the old master back since the election", m)
		}
	})
	refused := []struct {
		name  string
		setup func(cl *Cluster, a, b *ServerMonitor)
	}{
		{"it ran through the election", func(cl *Cluster, a, b *ServerMonitor) { withUptime(a, time.Hour) }},
		{"its uptime is unknown", func(cl *Cluster, a, b *ServerMonitor) { a.Status = nil }},
		{"its uptime reads 0", func(cl *Cluster, a, b *ServerMonitor) { withUptime(a, 0) }},
		{"another server answers", func(cl *Cluster, a, b *ServerMonitor) {
			withUptime(a, 20*time.Second)
			c := armingServer("c", "10.0.0.3", 3)
			c.ClusterGroup = cl
			c.lastCheck.Store(serverCheckRead)
			withUptime(c, 20*time.Second)
			cl.Servers = append(cl.Servers, c)
		}},
	}
	for _, c := range refused {
		t.Run(c.name, func(t *testing.T) {
			cl, a, b := setup()
			c.setup(cl, a, b)
			if m, _ := cl.masterFromPeerElection(); m != nil {
				t.Fatalf("master %v, want none", m)
			}
		})
	}
}

func TestOldMasterBackSince(t *testing.T) {
	now := time.Now()
	margin := oldMasterBackMargin(2) // 9 s with a 2 s ticker
	crash := &Crash{URL: "a:3306", ElectedMasterURL: "b:3306", UnixTimestamp: now.Add(-time.Minute).Unix()}
	a := armingServer("a", "10.0.0.1", 1)
	withUptime(a, 10*time.Second)
	if !oldMasterBackSince(a, crash, now, margin) {
		t.Fatal("the old master started 10 s ago, 50 s after the election: not taken as back since it")
	}
	b := armingServer("b", "10.0.0.2", 2)
	withUptime(b, 10*time.Second)
	if oldMasterBackSince(b, crash, now, margin) {
		t.Fatal("a server the election did not replace taken as its old master")
	}
	withUptime(a, 2*time.Minute)
	if oldMasterBackSince(a, crash, now, margin) {
		t.Fatal("an old master up since before the election taken as back since it")
	}
	// started 5 s after the election: within the margin (the uptime read a tick earlier, the clock skew), refused
	withUptime(a, 55*time.Second)
	if oldMasterBackSince(a, crash, now, margin) {
		t.Fatal("a start within the margin of the election taken as after it")
	}
	withUptime(a, 10*time.Second)
	replicaFrom(a, "b", "3306", 2, "Yes")
	if oldMasterBackSince(a, crash, now, margin) {
		t.Fatal("an old master that replicates taken as back on its own")
	}
	if oldMasterBackSince(a, nil, now, margin) || oldMasterBackSince(nil, crash, now, margin) {
		t.Fatal("no crash or no server taken")
	}
	if m := oldMasterBackMargin(0); m != 7*time.Second {
		t.Fatalf("margin with no ticker %s, want 7s", m)
	}
}

// The elected master taken, the old master is pinned Failed, state and previous state, and a failed check
// below the failure count keeps it Failed: its next answer is the Failed->up edge, where the active fences
// and rejoins it, however soon it comes back (#2612).
func TestPinFailedOnPeerCrash(t *testing.T) {
	t.Run("old master down", func(t *testing.T) {
		cl, a, b := pinCluster()
		cl.WorkingDir = t.TempDir()
		a.SetPrevState(stateSuspect)
		a.SetState(stateSuspect)
		if !cl.setMasterFromPeerElection() || cl.master != b {
			t.Fatalf("master %v, want b", cl.master)
		}
		if !a.peerCrashPin.Load() || a.State != stateFailed || a.PrevState != stateFailed {
			t.Fatalf("old master pin %t state %s prev %s, want pinned Failed/Failed", a.peerCrashPin.Load(), a.State, a.PrevState)
		}
		// a failed check below failover-falsepositive-ping-counter: Suspect for any server, not for the pinned one
		a.setSuspectUnlessPinned()
		if a.State != stateFailed {
			t.Fatalf("pinned old master set %s by a failed check, want Failed kept", a.State)
		}
		c := armingServer("c", "10.0.0.3", 3)
		c.Id = "c"
		c.ClusterGroup = cl
		c.SetState(stateFailed)
		c.setSuspectUnlessPinned()
		if c.State != stateSuspect {
			t.Fatalf("unpinned server %s after a failed check, want Suspect", c.State)
		}
	})
	t.Run("old master back since the election", func(t *testing.T) {
		cl, a, b := pinCluster()
		cl.WorkingDir = t.TempDir()
		pe := *cl.peerElection.Load()
		cr := *pe.crash
		cr.UnixTimestamp = time.Now().Add(-time.Minute).Unix()
		pe.crash = &cr
		cl.peerElection.Store(&pe)
		a.lastCheck.Store(serverCheckRead)
		withUptime(a, 5*time.Second)
		a.SetPrevState(stateUnconn)
		a.SetState(stateUnconn)
		if !cl.setMasterFromPeerElection() || cl.master != b {
			t.Fatalf("master %v, want b", cl.master)
		}
		if !a.peerCrashPin.Load() || a.State != stateFailed || a.PrevState != stateFailed {
			t.Fatalf("old master pin %t state %s prev %s, want pinned Failed/Failed for its next answer", a.peerCrashPin.Load(), a.State, a.PrevState)
		}
		if cr := cl.getCrashFromJoiner(a.URL); cr == nil || cr.ElectedMasterURL != b.URL {
			t.Fatalf("the peer's crash is not kept for the rejoin of %s: %+v", a.URL, cr)
		}
	})
	t.Run("a standby pins nothing", func(t *testing.T) {
		cl, a, _ := pinCluster()
		cl.WorkingDir = t.TempDir()
		cl.Status = ConstMonitorStandby
		a.SetPrevState(stateSuspect)
		a.SetState(stateSuspect)
		cl.materializePeerCrash(&Crash{URL: a.URL, ElectedMasterURL: "b:3306", UnixTimestamp: time.Now().Unix()})
		if a.peerCrashPin.Load() || a.State == stateFailed {
			t.Fatalf("a standby pinned the old master: pin %t state %s", a.peerCrashPin.Load(), a.State)
		}
	})
	t.Run("its Failed->up edge on the active consumes the pin", func(t *testing.T) {
		cl, a, _ := pinCluster()
		a.pinFailedOnPeerCrash()
		cl.Status = ConstMonitorStandby
		a.consumePeerCrashPin()
		if !a.peerCrashPin.Load() {
			t.Fatal("a standby consumed the pin")
		}
		cl.Status = ConstMonitorActif
		a.consumePeerCrashPin()
		if a.peerCrashPin.Load() {
			t.Fatal("the pin outlived the edge on the active")
		}
		// a later failed check is one like any other: Suspect below the failure count
		a.setSuspectUnlessPinned()
		if a.State != stateSuspect {
			t.Fatalf("state %s after the edge and a failed check, want Suspect", a.State)
		}
	})
	t.Run("the elected master is never pinned", func(t *testing.T) {
		cl, _, b := pinCluster()
		cl.WorkingDir = t.TempDir()
		cl.master = b
		b.SetMaster()
		cl.materializePeerCrash(&Crash{URL: b.URL, ElectedMasterURL: "a:3306", UnixTimestamp: time.Now().Unix()})
		if b.peerCrashPin.Load() || b.State == stateFailed {
			t.Fatalf("the master pinned: pin %t state %s", b.peerCrashPin.Load(), b.State)
		}
	})
}

// WARN0389 names the pinned old master and the elected master while the pin holds, and closes with it.
func TestAssertPeerCrashPins(t *testing.T) {
	cl, a, b := pinCluster()
	cl.WorkingDir = t.TempDir()
	if !cl.setMasterFromPeerElection() {
		t.Fatal("the elected master not taken")
	}
	cl.assertPeerCrashPins()
	st, ok := (*cl.StateMachine.CurState)["WARN0389@"+a.URL]
	if !ok {
		t.Fatalf("WARN0389 not open for the pinned old master %s", a.URL)
	}
	if !strings.Contains(st.ErrDesc, a.URL) || !strings.Contains(st.ErrDesc, b.URL) {
		t.Fatalf("WARN0389 does not name the old master and the elected one: %q", st.ErrDesc)
	}
	// replicating again: settled, no state at the next tick
	a.peerCrashPin.Store(false)
	cl.StateMachine.Init()
	cl.assertPeerCrashPins()
	if _, ok := (*cl.StateMachine.CurState)["WARN0389@"+a.URL]; ok {
		t.Fatal("WARN0389 still open once the pin is settled")
	}
	// autorejoin off: the state does not promise a rejoin
	a.peerCrashPin.Store(true)
	cl.Conf.Autorejoin = false
	cl.StateMachine.Init()
	cl.assertPeerCrashPins()
	if st := (*cl.StateMachine.CurState)["WARN0389@"+a.URL]; !strings.Contains(st.ErrDesc, "autorejoin is off") {
		t.Fatalf("WARN0389 with autorejoin off: %q", st.ErrDesc)
	}
	// a monitor that is no longer active drives nothing: the pin is dropped, no state
	cl.Status = ConstMonitorStandby
	cl.StateMachine.Init()
	cl.assertPeerCrashPins()
	if a.peerCrashPin.Load() {
		t.Fatal("a standby keeps a pin")
	}
	if _, ok := (*cl.StateMachine.CurState)["WARN0389@"+a.URL]; ok {
		t.Fatal("WARN0389 open on a standby")
	}
	cl.Status = ConstMonitorActif
	// made master since (an operator's switchover): no old master any more
	a.peerCrashPin.Store(true)
	cl.master = a
	a.SetMaster()
	cl.StateMachine.Init()
	cl.assertPeerCrashPins()
	if a.peerCrashPin.Load() {
		t.Fatal("a pinned server made master keeps its pin")
	}
	if _, ok := (*cl.StateMachine.CurState)["WARN0389@"+a.URL]; ok {
		t.Fatal("WARN0389 open for a master")
	}
}

// The failure branch of the real server check (Ping, a refused connection): below the failure count a pinned
// old master stays Failed, state and previous state, so its next answer is the Failed->up edge; a server that
// is not pinned is Suspect, as before (#2612).
func TestPingKeepsPeerCrashPin(t *testing.T) {
	newServer := func(t *testing.T) *ServerMonitor {
		port := closedPort(t)
		c := &Cluster{
			Name:         "c1",
			Conf:         &config.Config{Timeout: 1, ReadTimeout: 1, CheckType: "tcp", MaxFail: 5, WorkingDir: t.TempDir()},
			StateMachine: &state.StateMachine{},
			Logrus:       logrus.New(),
			Status:       ConstMonitorActif,
		}
		c.StateMachine.Init()
		s := &ServerMonitor{URL: "127.0.0.1:" + port, Host: "127.0.0.1", Port: port, User: "u", Pass: "p", ClusterGroup: c, TLSConfigUsed: ConstTLSCurrentConfig, Datadir: t.TempDir()}
		c.Servers = []*ServerMonitor{s}
		s.SetDSN()
		return s
	}
	ping := func(s *ServerMonitor) {
		var wg sync.WaitGroup
		wg.Add(1)
		s.Ping(&wg)
		wg.Wait()
	}
	pinned := newServer(t)
	pinned.SetPrevState(stateSuspect)
	pinned.SetState(stateSuspect)
	pinned.pinFailedOnPeerCrash()
	for i := 0; i < 3; i++ {
		ping(pinned)
		if pinned.State != stateFailed || pinned.PrevState != stateFailed {
			t.Fatalf("failed check %d of the pinned old master: state %s prev %s, want Failed/Failed", i+1, pinned.State, pinned.PrevState)
		}
	}
	if pinned.FailCount != 3 {
		t.Fatalf("fail count %d, want 3: the pin changes the state only", pinned.FailCount)
	}
	plain := newServer(t)
	plain.SetPrevState(stateFailed)
	plain.SetState(stateFailed)
	ping(plain)
	if plain.State != stateSuspect || plain.PrevState != stateSuspect {
		t.Fatalf("unpinned server after a failed check: state %s prev %s, want Suspect/Suspect", plain.State, plain.PrevState)
	}
}
