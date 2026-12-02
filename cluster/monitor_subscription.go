// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"errors"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// One monitoring scheduler: the cluster tick (MONITOR_PLUGIN.md, "One scheduler").
//
// Every member of a cluster (database server, proxy, app) subscribes to its cluster's monitor:
// its object monitor, its interval, its deadline. The tick is the only scheduler: it calls the
// subscriptions that are due, one goroutine per member, and waits for each at most its deadline.
// A member over its deadline is not waited for: its own CheckLate says what that means for it (a
// failed ping for an app or a proxy, a "collection late" state for a database server), and the
// member is skipped while its check still runs. No lock of the cluster is held across a check.

// Checker is the part of Monitor the tick schedules: an id and a check. Every Monitor is one; a
// proxy is one through its proxyChecker.
type Checker interface {
	GetId() string
	Check(wg *sync.WaitGroup)
}

// checkLateReporter: a member told that its check is still running after its deadline. Called
// once per tick for as long as the check runs, from the scheduler's goroutine, never from the
// check's.
type checkLateReporter interface {
	CheckLate(running time.Duration)
}

// checkPendingReporter: a member with a failure being confirmed is due at every tick, whatever
// its interval (an app's failed route, a debounce in progress).
type checkPendingReporter interface {
	CheckPending() bool
}

// MonitorSubscription is what a member registers with its cluster (DEPLOY_VS_MONITOR_MODEL.md 4.7).
type MonitorSubscription struct {
	Member   string        // the member's id: server/<id>, proxy/<id>, app/<id>
	Monitor  Checker       // its object monitor; for a Source subscription, the member fed the result
	Interval time.Duration // 0 = every tick (servers, proxies); an app's app-monitor-interval
	Deadline time.Duration // 0 = the cluster's (monitorSubscriptionDeadline)
	Source   string        // the member whose result this one takes (an rdbms-mode app): no ping of its own
}

// Member id prefixes of the subscriptions the cluster keeps in step with its member lists.
const (
	subscriptionServerPrefix = "server/"
	subscriptionProxyPrefix  = "proxy/"
	subscriptionAppPrefix    = "app/"
)

// monitorSubscription is a subscription and its runtime.
type monitorSubscription struct {
	MonitorSubscription
	seq     uint64
	running atomic.Bool
	markDue atomic.Bool // MarkDue: due at the next tick whatever its interval, once

	mu        sync.Mutex    // guards the fields below
	runStart  time.Time     // the start of the check in flight
	settled   chan struct{} // closed when the check in flight ends or passes its deadline
	lastStart time.Time     // the start of the last check
	lastEnd   time.Time     // the end of the last completed check
	calls     uint64
	skipped   uint64
}

// monitorSubscriptions is the cluster's registry. Its own mutex, never the cluster's: subscribing
// never waits on a tick.
type monitorSubscriptions struct {
	mu   sync.Mutex
	seq  uint64
	subs map[string]*monitorSubscription
}

// monitorSubscriptionDeadline: how long the tick waits for one member's check: one connect
// timeout and a second of margin. Every check is bounded by that timeout (connectBounded for a
// server, the HTTP and TCP clients of an app), so a check that honours it ends within it.
func monitorSubscriptionDeadline(timeoutSeconds int) time.Duration {
	if timeoutSeconds <= 0 {
		timeoutSeconds = 5
	}
	return time.Duration(timeoutSeconds+1) * time.Second
}

// Subscribe registers a member with the cluster monitor, or updates its subscription (its
// runtime is kept: a check in flight stays single-flight).
func (cluster *Cluster) Subscribe(s MonitorSubscription) error {
	if strings.TrimSpace(s.Member) == "" {
		return errors.New("monitor subscription without a member")
	}
	if s.Monitor == nil {
		return errors.New("monitor subscription " + s.Member + " without a monitor")
	}
	r := &cluster.subscriptions
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.subs == nil {
		r.subs = make(map[string]*monitorSubscription)
	}
	if cur, ok := r.subs[s.Member]; ok {
		// Member never changes (read without the lock); the rest under it
		cur.mu.Lock()
		cur.Monitor, cur.Interval, cur.Deadline, cur.Source = s.Monitor, s.Interval, s.Deadline, s.Source
		cur.mu.Unlock()
		return nil
	}
	r.seq++
	r.subs[s.Member] = &monitorSubscription{MonitorSubscription: s, seq: r.seq}
	return nil
}

// Unsubscribe removes a member: it is no longer called. A check in flight ends on its own.
func (cluster *Cluster) Unsubscribe(member string) {
	r := &cluster.subscriptions
	r.mu.Lock()
	delete(r.subs, member)
	r.mu.Unlock()
}

// ServerMember, ProxyMember and AppMember are the subscription ids of the cluster's members.
func ServerMember(s *ServerMonitor) string { return subscriptionServerPrefix + s.Id }
func ProxyMember(p DatabaseProxy) string   { return subscriptionProxyPrefix + p.GetId() }
func AppMember(a *App) string              { return subscriptionAppPrefix + a.GetId() }

// MarkDue asks for a check of member at the next tick, whatever its interval (an action waiting
// on the state of what it just stopped or started). Idempotent, never a second check while one
// is in flight: the mark stays until a check starts. False when member is not subscribed.
func (cluster *Cluster) MarkDue(member string) bool {
	s := cluster.subscription(member)
	if s == nil {
		return false
	}
	s.markDue.Store(true)
	return true
}

// subscriptionsSnapshot: the subscriptions keep picks, in subscription order.
func (cluster *Cluster) subscriptionsSnapshot(keep func(*monitorSubscription) bool) []*monitorSubscription {
	r := &cluster.subscriptions
	r.mu.Lock()
	out := make([]*monitorSubscription, 0, len(r.subs))
	for _, s := range r.subs {
		if keep == nil || keep(s) {
			out = append(out, s)
		}
	}
	r.mu.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i].seq < out[j].seq })
	return out
}

func (cluster *Cluster) subscription(member string) *monitorSubscription {
	r := &cluster.subscriptions
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.subs[member]
}

// config returns the subscription's settings, read under its lock (Subscribe may update them).
func (s *monitorSubscription) config() MonitorSubscription {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.MonitorSubscription
}

// due: never run; a Source member once its source has completed a check since its own last run;
// interval 0; a failure being confirmed; or its interval elapsed (appCheckSlack: the tick's jitter
// never pushes a run to the next tick).
func (cluster *Cluster) subscriptionDue(s *monitorSubscription, cfg MonitorSubscription, now time.Time) bool {
	s.mu.Lock()
	lastStart := s.lastStart
	s.mu.Unlock()
	if cfg.Source != "" {
		src := cluster.subscription(cfg.Source)
		if src == nil {
			return false
		}
		src.mu.Lock()
		srcEnd := src.lastEnd
		src.mu.Unlock()
		return !srcEnd.IsZero() && (lastStart.IsZero() || srcEnd.After(lastStart))
	}
	if lastStart.IsZero() || cfg.Interval <= 0 || s.markDue.Load() {
		return true
	}
	if p, ok := cfg.Monitor.(checkPendingReporter); ok && p.CheckPending() {
		return true
	}
	return now.Sub(lastStart)+appCheckSlack >= cfg.Interval
}

// subscriptionRun is one check started by the tick: settled closes when the check ends or its
// deadline passes, whichever comes first.
type subscriptionRun struct {
	member  string
	settled chan struct{}
}

// startDueSubscriptions starts the due checks among subs and returns their runs. A member whose
// check is still running is skipped (counted) and, once over its deadline, told so again.
// onDone, when set, is called after each check, from the check's goroutine.
func (cluster *Cluster) startDueSubscriptions(subs []*monitorSubscription, now time.Time, onDone func(*monitorSubscription)) []subscriptionRun {
	runs := make([]subscriptionRun, 0, len(subs))
	for _, s := range subs {
		cfg := s.config()
		deadline := cfg.Deadline
		if deadline <= 0 {
			deadline = monitorSubscriptionDeadline(cluster.Conf.Timeout)
		}
		if s.running.Load() {
			s.mu.Lock()
			s.skipped++
			started := s.runStart
			settled := s.settled
			s.mu.Unlock()
			if running := now.Sub(started); running > deadline {
				if late, ok := cfg.Monitor.(checkLateReporter); ok {
					late.CheckLate(running)
				}
			} else if settled != nil {
				// a check started by another caller (a provisioning's discovery next to the
				// tick's) and still within its deadline: waited for like one of ours
				runs = append(runs, subscriptionRun{member: cfg.Member, settled: settled})
			}
			continue
		}
		if !cluster.subscriptionDue(s, cfg, now) {
			continue
		}
		if !s.running.CompareAndSwap(false, true) {
			continue
		}
		run := subscriptionRun{member: cfg.Member, settled: make(chan struct{})}
		s.markDue.Store(false)
		s.mu.Lock()
		s.runStart = now
		s.lastStart = now
		s.settled = run.settled
		s.calls++
		s.mu.Unlock()

		done := make(chan struct{})
		go func(s *monitorSubscription, m Checker) {
			defer close(done)
			defer func() {
				s.mu.Lock()
				s.lastEnd = time.Now()
				s.mu.Unlock()
				s.running.Store(false)
				if onDone != nil {
					onDone(s)
				}
			}()
			defer cluster.LogPanicToFile("monitor " + m.GetId())
			wg := new(sync.WaitGroup)
			wg.Add(1)
			m.Check(wg)
		}(s, cfg.Monitor)

		go func(m Checker, deadline time.Duration, start time.Time, settled chan struct{}) {
			defer close(settled)
			t := time.NewTimer(deadline)
			defer t.Stop()
			select {
			case <-done:
			case <-t.C:
				if late, ok := m.(checkLateReporter); ok {
					late.CheckLate(time.Since(start))
				}
			}
		}(cfg.Monitor, deadline, now, run.settled)
		runs = append(runs, run)
	}
	return runs
}

// waitSubscriptionRuns waits until every run has settled: each ended, or passed its deadline.
func waitSubscriptionRuns(runs []subscriptionRun) {
	for _, r := range runs {
		<-r.settled
	}
}

// subscriptionRunning reports whether member has a check in flight.
func (cluster *Cluster) subscriptionRunning(member string) bool {
	if s := cluster.subscription(member); s != nil {
		return s.running.Load()
	}
	return false
}

// subscriptionInFlight: the start of the oldest check in flight among subs (zero when none), the
// latest end of a completed one and the longest last duration, for the apps' freshness signal.
func subscriptionsFreshness(subs []*monitorSubscription) (oldestInFlight, lastEnd time.Time, longest time.Duration, skipped uint64) {
	for _, s := range subs {
		s.mu.Lock()
		if s.running.Load() && (oldestInFlight.IsZero() || s.runStart.Before(oldestInFlight)) {
			oldestInFlight = s.runStart
		}
		if s.lastEnd.After(lastEnd) {
			lastEnd = s.lastEnd
		}
		if !s.lastEnd.IsZero() && s.lastEnd.After(s.lastStart) {
			if d := s.lastEnd.Sub(s.lastStart); d > longest {
				longest = d
			}
		}
		skipped += s.skipped
		s.mu.Unlock()
	}
	return
}

func subscriptionHasPrefix(prefix string) func(*monitorSubscription) bool {
	return func(s *monitorSubscription) bool { return strings.HasPrefix(s.Member, prefix) }
}

// syncMonitorSubscriptions keeps the registry in step with the members the cluster observes
// (F5: the lists are the truth): every server, proxy and app is subscribed, a member gone is
// unsubscribed, and the settings that change at run time (an app's interval, its rdbms source)
// are refreshed. Members subscribe on create or load through it: the tick runs it first.
func (cluster *Cluster) syncMonitorSubscriptions() {
	cluster.Lock()
	servers := append([]*ServerMonitor(nil), cluster.Servers...)
	proxies := append([]DatabaseProxy(nil), cluster.Proxies...)
	apps := append([]*App(nil), cluster.Apps...)
	cluster.Unlock()

	seen := make(map[string]bool, len(servers)+len(proxies)+len(apps))
	for _, s := range servers {
		if s == nil {
			continue
		}
		id := ServerMember(s)
		seen[id] = true
		cluster.Subscribe(MonitorSubscription{Member: id, Monitor: s})
	}
	for _, p := range proxies {
		if p == nil {
			continue
		}
		id := ProxyMember(p)
		seen[id] = true
		cluster.Subscribe(MonitorSubscription{Member: id, Monitor: cluster.proxyCheckerOf(p)})
	}
	for _, a := range apps {
		if a == nil {
			continue
		}
		id := AppMember(a)
		seen[id] = true
		sub := MonitorSubscription{Member: id, Monitor: a, Interval: a.subscriptionInterval()}
		if srv := cluster.appMonitorServer(a); srv != nil {
			sub.Source = ServerMember(srv)
			sub.Interval = 0
		}
		cluster.Subscribe(sub)
	}
	for _, s := range cluster.subscriptionsSnapshot(nil) {
		m := s.Member
		managed := strings.HasPrefix(m, subscriptionServerPrefix) || strings.HasPrefix(m, subscriptionProxyPrefix) || strings.HasPrefix(m, subscriptionAppPrefix)
		if managed && !seen[m] {
			cluster.Unsubscribe(m)
			if strings.HasPrefix(m, subscriptionProxyPrefix) {
				cluster.dropProxyChecker(strings.TrimPrefix(m, subscriptionProxyPrefix))
			}
			if strings.HasPrefix(m, subscriptionAppPrefix) {
				cluster.dropAppErrStates(strings.TrimPrefix(m, subscriptionAppPrefix))
			}
		}
	}
}
