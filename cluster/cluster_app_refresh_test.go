package cluster

import (
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/state"
)

// newAppRefreshTestApp builds an App wired to cluster, following the shape
// of newMonitoringTestApp (app_error_test.go) but sharing the caller's
// Cluster instance so cluster.Apps can hold several apps pointing back at
// the same cluster -- the same shape production uses (needed to exercise
// the apps' subscriptions and their aggregation).
func newAppRefreshTestApp(cluster *Cluster, name string, routes []config.Route) *App {
	return &App{
		Id:                   name,
		Name:                 name,
		Host:                 "127.0.0.1",
		Mutex:                &sync.Mutex{},
		ErrState:             make(map[string]state.State),
		AppErrConsecutiveMap: make(map[string]int),
		AppConfig: &config.AppConfig{
			Deployment: &config.Deployment{Routes: routes},
		},
		ClusterGroup: cluster,
	}
}

// blockingHTTPServer returns a test server whose handler signals on entered
// (once per request) and then blocks until block is closed. Closing block
// releases the current and all future requests (reads from a closed channel
// never block), so a single close is enough to let a whole Refresh() call
// (which may hit the handler more than once -- local then external check)
// run to completion.
func blockingHTTPServer(entered chan<- struct{}, block <-chan struct{}) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		entered <- struct{}{}
		<-block
		w.WriteHeader(http.StatusOK)
	}))
}

// httpRouteFor builds a route that makes both the local and external check
// hit srv: Host+DestinationPort is what GetAppLocalHTTPStatus dials, CName
// is what the external GetAppHTTPStatus call dials directly.
func httpRouteFor(srv *httptest.Server) config.Route {
	_, port, err := net.SplitHostPort(srv.Listener.Addr().String())
	if err != nil {
		panic(err)
	}
	return config.Route{Protocol: "http", CName: "127.0.0.1:" + port, DestinationPort: port, Primary: true}
}

// startAppChecksNow subscribes the cluster's members and starts the apps' due checks, as a tick
// does (TopologyDiscover's sync, then startAppChecks).
func startAppChecksNow(cluster *Cluster) {
	cluster.syncMonitorSubscriptions()
	cluster.startAppChecks()
}

// waitAppChecksIdle waits until no app check is in flight.
func waitAppChecksIdle(t *testing.T, cluster *Cluster, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		busy := false
		for _, s := range cluster.subscriptionsSnapshot(subscriptionHasPrefix(subscriptionAppPrefix)) {
			if s.running.Load() {
				busy = true
			}
		}
		if !busy {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("timed out waiting for the app checks to end")
}

// An app whose check is still running is skipped at the next tick (single-flight per app) and
// counted, never checked twice at once.
func TestAppChecks_SingleFlightPerApp(t *testing.T) {
	entered := make(chan struct{}, 8)
	block := make(chan struct{})
	var hits int64

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&hits, 1)
		entered <- struct{}{}
		<-block
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	cluster := &Cluster{Name: "single-flight", Conf: &config.Config{Timeout: 5}}
	app := newAppRefreshTestApp(cluster, "app1", []config.Route{httpRouteFor(srv)})
	cluster.Apps = []*App{app}

	startAppChecksNow(cluster)
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for the app's check to start")
	}

	start := time.Now()
	startAppChecksNow(cluster)
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("the tick must never wait for an app, took %s", elapsed)
	}
	if got := atomic.LoadInt64(&hits); got != 1 {
		t.Fatalf("expected exactly 1 check hit while the first check is in flight, got %d", got)
	}
	if cluster.AppRefreshSkippedCount != 1 {
		t.Fatalf("expected AppRefreshSkippedCount=1, got %d", cluster.AppRefreshSkippedCount)
	}

	close(block)
	waitAppChecksIdle(t, cluster, 2*time.Second)
	// one Refresh() on one http route: the local check, then the external one
	if got := atomic.LoadInt64(&hits); got != 2 {
		t.Fatalf("expected exactly 2 total check hits from one check, got %d", got)
	}
	if atomic.LoadUint64(&cluster.appRefreshEpoch) != 1 {
		t.Fatalf("expected appRefreshEpoch=1 after one completed check, got %d", cluster.appRefreshEpoch)
	}
}

// cluster.Apps reassigned wholesale (newAppList, cluster_del.go) while the members subscribe.
// Run with -race.
func TestAppChecks_ConcurrentAppListRebuildNoRace(t *testing.T) {
	cluster := &Cluster{Name: "list-rebuild", Conf: &config.Config{Timeout: 5}}
	app1 := newAppRefreshTestApp(cluster, "app1", nil)
	app2 := newAppRefreshTestApp(cluster, "app2", nil)
	cluster.Apps = []*App{app1, app2}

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
				cluster.Lock()
				cluster.Apps = []*App{app1, app2}
				cluster.Unlock()
			}
		}
	}()
	deadline := time.Now().Add(200 * time.Millisecond)
	for time.Now().Before(deadline) {
		startAppChecksNow(cluster)
	}
	close(stop)
	wg.Wait()
	waitAppChecksIdle(t, cluster, 10*time.Second)
}

// Each app publishes its findings when its own check ends: a fast app is published while a slow
// one is still checking, and the aggregate never holds a half-written app.
func TestAppChecks_PublishPerApp(t *testing.T) {
	entered := make(chan struct{}, 8)
	block := make(chan struct{})
	slowSrv := blockingHTTPServer(entered, block)
	defer slowSrv.Close()

	cluster := &Cluster{Name: "per-app-publish", Conf: &config.Config{Timeout: 5, AppErrorDebounceThreshold: 1}}
	slowApp := newAppRefreshTestApp(cluster, "slow", []config.Route{httpRouteFor(slowSrv)})
	failApp := newAppRefreshTestApp(cluster, "fail", []config.Route{
		{Protocol: "tcp", CName: "127.0.0.1", Port: "1", DestinationPort: "1", Primary: true},
	})
	cluster.Apps = []*App{slowApp, failApp}

	startAppChecksNow(cluster)
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for the slow app's check to start")
	}
	wantKey := state.BuildStateKey(ErrAppTCPConnectFailed, failApp.Host)
	deadline := time.Now().Add(2 * time.Second)
	published := false
	for time.Now().Before(deadline) && !published {
		if snap := cluster.publishedAppErrStates.Load(); snap != nil {
			_, published = (*snap)[wantKey]
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !published {
		t.Fatal("the fast-failing app's finding must be published while the slow app still checks")
	}
	close(block)
	waitAppChecksIdle(t, cluster, 2*time.Second)
}

// Two apps raising the same code both survive into the published aggregate, keyed by app.
func TestAppChecks_PreservesPerAppErrorsWithSameCode(t *testing.T) {
	cluster := &Cluster{Name: "same-code-per-app", Conf: &config.Config{Timeout: 5, AppErrorDebounceThreshold: 1}}
	failAppA := newAppRefreshTestApp(cluster, "fail-a", []config.Route{
		{Protocol: "tcp", CName: "127.0.0.1", Port: "1", DestinationPort: "1", Primary: true},
	})
	failAppA.Host = "app-a.example.com"
	failAppB := newAppRefreshTestApp(cluster, "fail-b", []config.Route{
		{Protocol: "tcp", CName: "127.0.0.1", Port: "1", DestinationPort: "1", Primary: true},
	})
	failAppB.Host = "app-b.example.com"
	cluster.Apps = []*App{failAppA, failAppB}

	startAppChecksNow(cluster)
	waitAppChecksIdle(t, cluster, 10*time.Second)

	snap := cluster.publishedAppErrStates.Load()
	if snap == nil {
		t.Fatal("expected a published snapshot")
	}
	keyA := state.BuildStateKey(ErrAppTCPConnectFailed, failAppA.Host)
	keyB := state.BuildStateKey(ErrAppTCPConnectFailed, failAppB.Host)
	stA, okA := (*snap)[keyA]
	stB, okB := (*snap)[keyB]
	if !okA || !okB {
		t.Fatalf("expected both apps' %s errors to survive aggregation, got snapshot %v", ErrAppTCPConnectFailed, *snap)
	}
	if stA.ServerUrl != failAppA.Host || stB.ServerUrl != failAppB.Host {
		t.Fatalf("expected each entry to retain its own app's ServerUrl, got %q and %q", stA.ServerUrl, stB.ServerUrl)
	}

	// an app dropped from the cluster is unsubscribed and its findings leave the aggregate
	cluster.Lock()
	cluster.Apps = []*App{failAppA}
	cluster.Unlock()
	cluster.syncMonitorSubscriptions()
	snap = cluster.publishedAppErrStates.Load()
	if _, ok := (*snap)[keyB]; ok {
		t.Fatal("a dropped app's finding must leave the published aggregate")
	}
	if cluster.subscription(subscriptionAppPrefix+"fail-b") != nil {
		t.Fatal("a dropped app must be unsubscribed")
	}
}

// The freshness fields describe the apps' checks: the count, the last end, no check in flight.
func TestAppChecks_FreshnessFields(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to start test listener: %v", err)
	}
	defer ln.Close()
	port := ln.Addr().(*net.TCPAddr).Port

	cluster := &Cluster{Name: "freshness", Conf: &config.Config{Timeout: 5}}
	app := newAppRefreshTestApp(cluster, "app1", []config.Route{
		{Protocol: "tcp", CName: "127.0.0.1", Port: strconv.Itoa(port), DestinationPort: strconv.Itoa(port), Primary: true},
	})
	cluster.Apps = []*App{app}

	before := time.Now()
	startAppChecksNow(cluster)
	waitAppChecksIdle(t, cluster, 5*time.Second)
	cluster.startAppChecks() // not due (interval): only refreshes the fields
	if cluster.AppRefreshLastAppCount != 1 {
		t.Fatalf("expected AppRefreshLastAppCount=1, got %d", cluster.AppRefreshLastAppCount)
	}
	if !cluster.AppRefreshLastStart.IsZero() {
		t.Fatalf("no check in flight: AppRefreshLastStart must be zero, got %s", cluster.AppRefreshLastStart)
	}
	if cluster.AppRefreshLastEnd.Before(before) {
		t.Fatalf("AppRefreshLastEnd %s before the check started %s", cluster.AppRefreshLastEnd, before)
	}
	if cluster.AppRefreshLastDurationMs < 0 {
		t.Fatalf("expected non-negative AppRefreshLastDurationMs, got %d", cluster.AppRefreshLastDurationMs)
	}
}

func TestEmitAppErrors_ReadsPublishedSnapshotNotLiveApps(t *testing.T) {
	cluster := &Cluster{
		Name:         "emit-errors",
		Conf:         &config.Config{},
		StateMachine: &state.StateMachine{},
	}
	cluster.StateMachine.Init()

	// A live app with an error that has NOT been published yet -- e.g. a
	// batch that's still in flight. EmitAppErrors must not see this.
	liveOnlyApp := newAppRefreshTestApp(cluster, "live-only", nil)
	liveOnlyApp.ErrState[ErrAppTCPConnectFailed] = state.State{ErrKey: ErrAppTCPConnectFailed, ErrDesc: "should not be emitted"}
	cluster.Apps = []*App{liveOnlyApp}

	published := map[string]state.State{
		ErrAppConnectFailed: {ErrKey: ErrAppConnectFailed, ErrDesc: "published batch error"},
	}
	cluster.publishedAppErrStates.Store(&published)

	cluster.EmitAppErrors()

	if !cluster.StateMachine.IsInState(ErrAppConnectFailed) {
		t.Fatalf("expected %s from the published snapshot to be emitted", ErrAppConnectFailed)
	}
	if cluster.StateMachine.IsInState(ErrAppTCPConnectFailed) {
		t.Fatalf("expected %s (live-only, unpublished) to NOT be emitted", ErrAppTCPConnectFailed)
	}
}

func TestEmitAppErrors_NoPublishedSnapshotYetIsNoop(t *testing.T) {
	cluster := &Cluster{
		Name:         "emit-errors-cold",
		Conf:         &config.Config{},
		StateMachine: &state.StateMachine{},
	}
	cluster.StateMachine.Init()

	// Should not panic and should not emit anything before any batch has
	// ever completed.
	cluster.EmitAppErrors()

	if cluster.StateMachine.IsInState(ErrAppConnectFailed) {
		t.Fatalf("did not expect any state before the first published batch")
	}
}

// TestEmitAppErrors_EmitsPerAppStateForSameErrorCode is a regression test
// covering the full publish -> emit path: a published snapshot holding the
// same error code for two different apps (composite-keyed, as
// maybeRefreshAppsAsync now produces) must result in both apps' states
// landing in the cluster-wide state machine, not just one.
func TestEmitAppErrors_EmitsPerAppStateForSameErrorCode(t *testing.T) {
	cluster := &Cluster{
		Name:         "emit-errors-per-app",
		Conf:         &config.Config{},
		StateMachine: &state.StateMachine{},
	}
	cluster.StateMachine.Init()

	hostA := "app-a.example.com"
	hostB := "app-b.example.com"
	published := map[string]state.State{
		state.BuildStateKey(ErrAppUnexpectedStatus, hostA): {ErrKey: ErrAppUnexpectedStatus, ServerUrl: hostA, ErrDesc: "app A unexpected status"},
		state.BuildStateKey(ErrAppUnexpectedStatus, hostB): {ErrKey: ErrAppUnexpectedStatus, ServerUrl: hostB, ErrDesc: "app B unexpected status"},
	}
	cluster.publishedAppErrStates.Store(&published)

	cluster.EmitAppErrors()

	keyA := state.BuildStateKey(ErrAppUnexpectedStatus, hostA)
	keyB := state.BuildStateKey(ErrAppUnexpectedStatus, hostB)
	if !cluster.StateMachine.IsInState(keyA) {
		t.Fatalf("expected app A's %s to be emitted under %s", ErrAppUnexpectedStatus, keyA)
	}
	if !cluster.StateMachine.IsInState(keyB) {
		t.Fatalf("expected app B's %s to be emitted under %s", ErrAppUnexpectedStatus, keyB)
	}
}

func TestAppRefreshStaleness(t *testing.T) {
	now := time.Now()
	threshold := 20 * time.Second

	cases := []struct {
		name       string
		inProgress bool
		lastStart  time.Time
		lastEnd    time.Time
		wantStale  bool
		wantStuck  bool
	}{
		{
			name:      "never run yet",
			wantStale: false,
			wantStuck: false,
		},
		{
			name:      "recently completed, not stale",
			lastEnd:   now.Add(-1 * time.Second),
			wantStale: false,
			wantStuck: false,
		},
		{
			name:      "completed long ago, stale",
			lastEnd:   now.Add(-1 * time.Hour),
			wantStale: true,
			wantStuck: false,
		},
		{
			name:       "in progress, started recently, not stuck",
			inProgress: true,
			lastStart:  now.Add(-1 * time.Second),
			wantStale:  false,
			wantStuck:  false,
		},
		{
			name:       "in progress, started long ago, stuck",
			inProgress: true,
			lastStart:  now.Add(-1 * time.Hour),
			wantStale:  false,
			wantStuck:  true,
		},
		{
			name:       "in progress overrides a stale prior completion",
			inProgress: true,
			lastStart:  now.Add(-1 * time.Second),
			lastEnd:    now.Add(-1 * time.Hour),
			wantStale:  false,
			wantStuck:  false,
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			stale, stuck := appRefreshStaleness(tc.inProgress, tc.lastStart, tc.lastEnd, now, threshold)
			if stale != tc.wantStale || stuck != tc.wantStuck {
				t.Fatalf("appRefreshStaleness() = (stale=%v, stuck=%v), want (stale=%v, stuck=%v)",
					stale, stuck, tc.wantStale, tc.wantStuck)
			}
		})
	}
}

// TestAppRefreshStaleThreshold guards two fixes for a flat threshold not
// scaling with app count:
//
//  1. Worst-case batch duration is roughly
//     ceil(apps/AppRefreshConcurrency) x routesPerApp x Conf.Timeout, which
//     at even 5 apps and default settings can exceed a flat
//     10xMonitoringTicker floor under a plausible worst case, producing
//     false "stuck" warnings on a batch that's still working normally.
//  2. Bound (1)'s fix -- scaling off the *last observed* batch duration --
//     still lags by one batch when the fleet just grew (e.g. 1 app -> 11
//     apps): the last duration reflects the old, small fleet, so the first
//     larger batch would still false-positive before any history catches
//     up. The current-fleet-size bound must react immediately, using the
//     current snapshot's app count rather than history.
func TestAppRefreshStaleThreshold(t *testing.T) {
	cases := []struct {
		name             string
		monitoringTicker int64
		appCount         int
		concurrency      int
		timeoutSeconds   int
		lastDurationMs   int64
		want             time.Duration
	}{
		{
			name:             "no batch completed yet: flat floor",
			monitoringTicker: 2,
			appCount:         1,
			concurrency:      2,
			timeoutSeconds:   5,
			lastDurationMs:   0,
			want:             20 * time.Second,
		},
		{
			name:             "fast batch, small fleet: flat floor still wins",
			monitoringTicker: 2,
			appCount:         1,
			concurrency:      2,
			timeoutSeconds:   5,
			lastDurationMs:   1000, // 4x = 4s, less than the 20s floor
			want:             20 * time.Second,
		},
		{
			name:             "slow observed batch: adaptive-from-history wins",
			monitoringTicker: 2,
			appCount:         1,
			concurrency:      2,
			timeoutSeconds:   5,
			lastDurationMs:   25000, // 4x = 100s, more than the 20s floor
			want:             100 * time.Second,
		},
		{
			name:             "fleet just grew, no history yet: current-size bound wins",
			monitoringTicker: 2,
			appCount:         11,
			concurrency:      2,
			timeoutSeconds:   5,
			lastDurationMs:   200, // still reflects the old 1-app fleet
			// ceil(11/2)=6 rounds x 5s x4 = 120s
			want: 120 * time.Second,
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			got := appRefreshStaleThreshold(tc.monitoringTicker, tc.appCount, tc.concurrency, tc.timeoutSeconds, tc.lastDurationMs)
			if got != tc.want {
				t.Fatalf("appRefreshStaleThreshold(%d, %d, %d, %d, %d) = %s, want %s",
					tc.monitoringTicker, tc.appCount, tc.concurrency, tc.timeoutSeconds, tc.lastDurationMs, got, tc.want)
			}
		})
	}
}

// TestAppRefresh_TracksInProgressDuringSlowCheck guards the App-level
// (not batch-level) RefreshInProgress/LastRefreshDurationMs fields:
// RefreshInProgress must be observably true for the whole duration of a
// slow Refresh() call, and LastRefreshDurationMs must reflect that it
// actually blocked, not just that Refresh() was called.
func TestAppRefresh_TracksInProgressDuringSlowCheck(t *testing.T) {
	entered := make(chan struct{}, 4)
	block := make(chan struct{})
	srv := blockingHTTPServer(entered, block)
	defer srv.Close()

	cluster := &Cluster{
		Name: "app-refresh-tracking",
		Conf: &config.Config{Timeout: 5},
	}
	app := newAppRefreshTestApp(cluster, "app1", []config.Route{httpRouteFor(srv)})

	done := make(chan struct{})
	go func() {
		app.Refresh()
		close(done)
	}()

	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for the refresh to start checking the app")
	}

	app.Lock()
	inProgress := app.RefreshInProgress
	app.Unlock()
	if !inProgress {
		t.Fatalf("expected RefreshInProgress=true while Refresh() is still running")
	}

	// the check stays blocked long enough to be measured in milliseconds: released at once,
	// it lasted under 1 ms and LastRefreshDurationMs was 0 in half the runs
	time.Sleep(20 * time.Millisecond)
	close(block)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Refresh() to finish")
	}

	app.Lock()
	inProgress = app.RefreshInProgress
	lastDurationMs := app.LastRefreshDurationMs
	app.Unlock()
	if inProgress {
		t.Fatalf("expected RefreshInProgress=false after Refresh() finishes")
	}
	if lastDurationMs <= 0 {
		t.Fatalf("expected positive LastRefreshDurationMs for a check that blocked, got %d", lastDurationMs)
	}
}
