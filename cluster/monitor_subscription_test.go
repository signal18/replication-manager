// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/signal18/replication-manager/config"
)

// fakeChecker is a member whose check takes hold (or blocks on release when set).
type fakeChecker struct {
	id      string
	hold    time.Duration
	release chan struct{}
	calls   atomic.Int64
	late    atomic.Int64
	onCheck func()
}

func (f *fakeChecker) GetId() string { return f.id }

func (f *fakeChecker) Check(wg *sync.WaitGroup) {
	defer wg.Done()
	f.calls.Add(1)
	if f.onCheck != nil {
		f.onCheck()
	}
	if f.release != nil {
		<-f.release
	}
	time.Sleep(f.hold)
}

func (f *fakeChecker) CheckLate(running time.Duration) { f.late.Add(1) }

func newSubscriptionTestCluster() *Cluster {
	return &Cluster{Name: "subs", Conf: &config.Config{Timeout: 1, MaxFail: 3}}
}

// A server whose check hangs is waited for at most its deadline, is told it is late, and is
// skipped (not waited for) at the next tick while it still hangs; the other servers are checked.
func TestSubscriptionServerPhaseBoundedByDeadline(t *testing.T) {
	cl := newSubscriptionTestCluster()
	hung := &fakeChecker{id: "db1", release: make(chan struct{})}
	defer close(hung.release)
	ok := &fakeChecker{id: "db2"}
	cl.Subscribe(MonitorSubscription{Member: "server/db1", Monitor: hung, Deadline: 200 * time.Millisecond})
	cl.Subscribe(MonitorSubscription{Member: "server/db2", Monitor: ok, Deadline: 200 * time.Millisecond})

	start := time.Now()
	cl.pingServers()
	if d := time.Since(start); d > time.Second {
		t.Fatalf("the server phase waited %s for a hung server: at most its deadline", d)
	}
	if hung.late.Load() != 1 {
		t.Fatalf("the hung server must be told it is late once, got %d", hung.late.Load())
	}
	start = time.Now()
	cl.pingServers()
	if d := time.Since(start); d > 100*time.Millisecond {
		t.Fatalf("a server still hanging past its deadline must not be waited for again, waited %s", d)
	}
	if hung.calls.Load() != 1 {
		t.Fatalf("a check in flight must not be started twice, got %d calls", hung.calls.Load())
	}
	if hung.late.Load() != 2 {
		t.Fatalf("the hung server must be told it is late at every tick, got %d", hung.late.Load())
	}
	if ok.calls.Load() != 2 {
		t.Fatalf("the healthy server must be checked at every tick, got %d", ok.calls.Load())
	}
}

// A hanging app never delays the server phase nor what follows it (failover detection): the
// apps' checks are started and not waited for.
func TestSubscriptionHangingAppNeverDelaysServers(t *testing.T) {
	cl := newSubscriptionTestCluster()
	app := &fakeChecker{id: "app1", release: make(chan struct{})}
	defer close(app.release)
	srv := &fakeChecker{id: "db1"}
	cl.Subscribe(MonitorSubscription{Member: "app/app1", Monitor: app})
	cl.Subscribe(MonitorSubscription{Member: "server/db1", Monitor: srv, Deadline: 5 * time.Second})

	for tick := 0; tick < 5; tick++ {
		start := time.Now()
		cl.pingServers()
		cl.startDueSubscriptions(cl.subscriptionsSnapshot(subscriptionHasPrefix(subscriptionAppPrefix)), time.Now(), nil)
		// the failover detection runs here, in the tick
		if d := time.Since(start); d > 200*time.Millisecond {
			t.Fatalf("tick %d: servers and the failover detection waited %s behind a hung app", tick, d)
		}
	}
	if srv.calls.Load() != 5 {
		t.Fatalf("the server must be checked at every tick, got %d", srv.calls.Load())
	}
	// the app's check runs in its own goroutine, started not waited for: give it the time to be
	// scheduled (a busy runner ran the assertion before it, CI 2026-12-10), then it stays one call
	for deadline := time.Now().Add(time.Second); app.calls.Load() == 0 && time.Now().Before(deadline); {
		time.Sleep(5 * time.Millisecond)
	}
	if app.calls.Load() != 1 {
		t.Fatalf("the hung app must be checked once (single-flight), got %d", app.calls.Load())
	}
}

// Unsubscribe stops the calls.
func TestSubscriptionUnsubscribeStopsCalls(t *testing.T) {
	cl := newSubscriptionTestCluster()
	m := &fakeChecker{id: "p1"}
	cl.Subscribe(MonitorSubscription{Member: "proxy/p1", Monitor: m})
	run := func() {
		waitSubscriptionRuns(cl.startDueSubscriptions(cl.subscriptionsSnapshot(nil), time.Now(), nil))
	}
	run()
	run()
	if m.calls.Load() != 2 {
		t.Fatalf("expected 2 calls, got %d", m.calls.Load())
	}
	cl.Unsubscribe("proxy/p1")
	run()
	run()
	if m.calls.Load() != 2 {
		t.Fatalf("an unsubscribed member must not be called, got %d calls", m.calls.Load())
	}
	if err := cl.Subscribe(MonitorSubscription{Member: "", Monitor: m}); err == nil {
		t.Fatal("a subscription without a member must be refused")
	}
	if err := cl.Subscribe(MonitorSubscription{Member: "x"}); err == nil {
		t.Fatal("a subscription without a monitor must be refused")
	}
}

// A member is called on its interval, and at every tick while a failure is pending.
func TestSubscriptionInterval(t *testing.T) {
	cl := newSubscriptionTestCluster()
	m := &fakeChecker{id: "a"}
	cl.Subscribe(MonitorSubscription{Member: "app/a", Monitor: m, Interval: time.Hour})
	now := time.Now()
	for i := 0; i < 3; i++ {
		waitSubscriptionRuns(cl.startDueSubscriptions(cl.subscriptionsSnapshot(nil), now.Add(time.Duration(i)*time.Second), nil))
		for cl.subscriptionRunning("app/a") {
			time.Sleep(time.Millisecond)
		}
	}
	if m.calls.Load() != 1 {
		t.Fatalf("a member within its interval must not be called again, got %d calls", m.calls.Load())
	}
	waitSubscriptionRuns(cl.startDueSubscriptions(cl.subscriptionsSnapshot(nil), now.Add(time.Hour), nil))
	if m.calls.Load() != 2 {
		t.Fatalf("a member past its interval must be called, got %d calls", m.calls.Load())
	}
}

// An rdbms-mode app takes its server's result: it is not called before its server has been
// checked, then takes the server's state with no check (no ping, no fail count) of its own.
func TestSubscriptionRDBMSAppReadsItsServer(t *testing.T) {
	cl, app, srv := newRDBMSTestCluster(AppMonitorModeRDBMS)
	srv.Id = "db1"
	cl.syncMonitorSubscriptions()
	sub := cl.subscription(subscriptionAppPrefix + app.GetId())
	if sub == nil || sub.config().Source != subscriptionServerPrefix+"db1" {
		t.Fatalf("the rdbms app must subscribe to its server's result, got %+v", sub)
	}
	// the server's check: a stand-in that observes the server failed
	check := &fakeChecker{id: "db1", onCheck: func() { srv.State = stateFailed }}
	cl.Subscribe(MonitorSubscription{Member: subscriptionServerPrefix + "db1", Monitor: check})

	cl.startAppChecks()
	waitAppChecksIdle(t, cl, 2*time.Second)
	if app.GetState() != stateMaster {
		t.Fatalf("the app must wait for its server's result, got state %q", app.GetState())
	}
	cl.pingServers()
	cl.startAppChecks()
	waitAppChecksIdle(t, cl, 2*time.Second)
	if app.GetState() != stateFailed {
		t.Fatalf("the app must take its server's state, got %q", app.GetState())
	}
	if app.GetFailCount() != 0 {
		t.Fatalf("the rdbms app must run no check of its own, fail count %d", app.GetFailCount())
	}
	// no new server result: the app is not called again
	before := sub.calls
	cl.startAppChecks()
	waitAppChecksIdle(t, cl, 2*time.Second)
	if sub.calls != before {
		t.Fatal("the rdbms app must be called only once per result of its server")
	}
}

// Over N ticks with a member that never returns, the goroutines stay bounded: one check per
// member in flight, the deadline watchers gone at their deadline.
func TestSubscriptionNoGoroutineLeak(t *testing.T) {
	cl := newSubscriptionTestCluster()
	hung := &fakeChecker{id: "h", release: make(chan struct{})}
	cl.Subscribe(MonitorSubscription{Member: "app/h", Monitor: hung, Deadline: 20 * time.Millisecond})
	for i := 0; i < 5; i++ {
		cl.Subscribe(MonitorSubscription{Member: "server/s" + string(rune('0'+i)), Monitor: &fakeChecker{id: "s"}, Deadline: 20 * time.Millisecond})
	}
	runtime.GC()
	base := runtime.NumGoroutine()
	for tick := 0; tick < 200; tick++ {
		cl.pingServers()
		cl.startDueSubscriptions(cl.subscriptionsSnapshot(subscriptionHasPrefix(subscriptionAppPrefix)), time.Now(), nil)
	}
	time.Sleep(100 * time.Millisecond)
	if n := runtime.NumGoroutine(); n > base+2 {
		t.Fatalf("goroutines grew from %d to %d over 200 ticks", base, n)
	}
	if hung.calls.Load() != 1 {
		t.Fatalf("the hung member must be checked once, got %d", hung.calls.Load())
	}
	close(hung.release)
	time.Sleep(50 * time.Millisecond)
	if n := runtime.NumGoroutine(); n > base {
		t.Fatalf("goroutines %d after the hung check returned, base %d", n, base)
	}
}

// A proxy whose Refresh outlives its deadline counts a failed check: Suspect, then Failed at
// MaxFail, through the same apply as a failed Refresh.
func TestSubscriptionLateProxyCountsFailure(t *testing.T) {
	cl := newSubscriptionTestCluster()
	pr := &Proxy{Id: "px1", State: stateProxyRunning, PrevState: stateProxyRunning, ClusterGroup: cl}
	pc := cl.proxyCheckerOf(pr)
	for i := 1; i <= 3; i++ {
		pc.CheckLate(2 * time.Second)
		if pr.GetFailCount() != i {
			t.Fatalf("late check %d: fail count %d", i, pr.GetFailCount())
		}
	}
	if pr.GetState() != stateFailed {
		t.Fatalf("a proxy late MaxFail times must be Failed, got %q", pr.GetState())
	}
	cl.applyProxyRefresh(pr, nil)
	if pr.GetState() != stateProxyRunning || pr.GetFailCount() != 0 {
		t.Fatalf("a proxy that answers again must be running, got %q fail %d", pr.GetState(), pr.GetFailCount())
	}
}

// The servers are checked without the cluster lock: the API's add and remove paths rebuild
// cluster.Servers under it meanwhile. Run with -race.
func TestSubscriptionServerPhaseWithoutClusterLockNoRace(t *testing.T) {
	cl := newSubscriptionTestCluster()
	s1 := &ServerMonitor{Id: "db1", ClusterGroup: cl}
	s2 := &ServerMonitor{Id: "db2", ClusterGroup: cl}
	cl.Servers = []*ServerMonitor{s1, s2}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				cl.Lock()
				cl.Servers = []*ServerMonitor{s1, s2}
				cl.Unlock()
			}
		}
	}()
	for i := 0; i < 50; i++ {
		cl.syncMonitorSubscriptions()
		// a stand-in for each server's check: the lock must be free while it runs
		for _, id := range []string{"db1", "db2"} {
			cl.Subscribe(MonitorSubscription{Member: subscriptionServerPrefix + id, Monitor: &fakeChecker{id: id, onCheck: func() {
				cl.Lock()
				_ = len(cl.Servers)
				cl.Unlock()
			}}})
		}
		done := make(chan struct{})
		go func() { cl.pingServers(); close(done) }()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("the server phase must not hold the cluster lock across a check")
		}
	}
	close(stop)
	wg.Wait()
}

// A cluster of apps only (no database server) subscribes its apps: they are checked.
func TestSubscriptionAppsOnlyCluster(t *testing.T) {
	cl := newSubscriptionTestCluster()
	app := newAppRefreshTestApp(cl, "cache1", nil)
	cl.Apps = []*App{app}
	wg := new(sync.WaitGroup)
	wg.Add(1)
	if err := cl.TopologyDiscover(wg); err == nil {
		t.Fatal("a cluster without database servers has no topology to discover")
	}
	if cl.subscription(subscriptionAppPrefix+"cache1") == nil {
		t.Fatal("the app of a cluster without database servers must be subscribed")
	}
}

// CheckLate is called from the tick: it never waits on a check that holds the member's apply
// lock (an app's orchestrator call, a proxy's change-state script).
func TestSubscriptionCheckLateNeverBlocks(t *testing.T) {
	cl := newSubscriptionTestCluster()
	pr := &Proxy{Id: "px1", ClusterGroup: cl}
	pc := cl.proxyCheckerOf(pr)
	app := newAppRefreshTestApp(cl, "a1", nil)
	pc.applyMu.Lock()
	app.stateApplyMu.Lock()
	done := make(chan struct{})
	go func() {
		pc.CheckLate(time.Minute)
		app.CheckLate(time.Minute)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("CheckLate waited on a member's apply lock")
	}
	pc.applyMu.Unlock()
	app.stateApplyMu.Unlock()
}

// MarkDue: the member is checked at the next tick whatever its interval, once; never a second
// check while one is in flight; idempotent.
func TestSubscriptionMarkDue(t *testing.T) {
	cl := newSubscriptionTestCluster()
	m := &fakeChecker{id: "a", release: make(chan struct{})}
	cl.Subscribe(MonitorSubscription{Member: "app/a", Monitor: m, Interval: time.Hour})
	tick := func() { cl.startDueSubscriptions(cl.subscriptionsSnapshot(nil), time.Now(), nil) }
	idle := func() {
		for cl.subscriptionRunning("app/a") {
			time.Sleep(time.Millisecond)
		}
	}
	tick() // first check, in flight until release
	for m.calls.Load() == 0 {
		time.Sleep(time.Millisecond)
	}
	if !cl.MarkDue("app/a") || !cl.MarkDue("app/a") {
		t.Fatal("MarkDue of a subscribed member must answer true")
	}
	tick()
	if m.calls.Load() != 1 {
		t.Fatalf("MarkDue must not start a second check while one is in flight, got %d", m.calls.Load())
	}
	close(m.release)
	idle()
	tick()
	idle()
	if m.calls.Load() != 2 {
		t.Fatalf("a marked member must be checked at the next tick, got %d", m.calls.Load())
	}
	tick()
	idle()
	if m.calls.Load() != 2 {
		t.Fatalf("the mark is used once, got %d", m.calls.Load())
	}
	if cl.MarkDue("app/none") {
		t.Fatal("MarkDue of an unknown member must answer false")
	}
}
