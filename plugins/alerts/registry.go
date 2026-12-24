// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// Authors: Guillaume Lefranc <guillaume@signal18.io>
//          Stephane Varoqui  <svaroqui@gmail.com>
// This source code is licensed under the GNU General Public License, version 3.

package alerts

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/signal18/replication-manager/config"
)

// DefaultAlertQueueLimit is the per-channel queue cap when alert-queue-limit is unset or <= 0:
// never unbounded (T18).
const DefaultAlertQueueLimit = 1000

// QueueLimit is alert-queue-limit, DefaultAlertQueueLimit when unset or <= 0. Read at each
// push, so a change applies live.
func QueueLimit(conf *config.Config) int {
	if conf != nil && conf.AlertQueueLimit > 0 {
		return conf.AlertQueueLimit
	}
	return DefaultAlertQueueLimit
}

// AlertDropStateHold is how long WARN0362 stays open after a channel's last drop, so a burst
// is seen in the GUI and the state does not flap with each alert (T5).
const AlertDropStateHold = 5 * time.Minute

// AlertFailureThreshold is the number of consecutive failed sends of a channel that opens
// WARN0363.
const AlertFailureThreshold = 3

// alertSendGrace is how long a send whose context ended may still take to return.
const alertSendGrace = time.Second

// alertStopWait bounds how long a cluster stop waits for a worker in the middle of a send
// that does not honour its context (the mail): the stop never hangs on a channel (F2).
const alertStopWait = 5 * time.Second

// Kind is a channel kind as its package registers it at init.
type Kind struct {
	// Name is the channel's name (ConstAlertChannel*).
	Name string
	// Order places the channel in the registry: the order the channels were called in
	// before the registry, which the API's status list keeps.
	Order int
	// New builds the cluster's channel.
	New func(c Cluster) AlertChannel
}

var (
	kindsMu sync.Mutex
	kinds   []Kind
)

// RegisterKind registers a channel kind (each channel package's init). A second kind of the
// same name is a programming error.
func RegisterKind(k Kind) {
	kindsMu.Lock()
	defer kindsMu.Unlock()
	for _, o := range kinds {
		if o.Name == k.Name {
			panic(fmt.Sprintf("alert channel kind %q registered twice", k.Name))
		}
	}
	kinds = append(kinds, k)
	sort.SliceStable(kinds, func(i, j int) bool { return kinds[i].Order < kinds[j].Order })
}

// NewChannels builds one channel of every registered kind for c, in the registry's order.
// Every channel is built whatever its settings: Enabled reads them at each alert, so a channel
// turned on through the API sends at the next alert.
func NewChannels(c Cluster) []AlertChannel {
	kindsMu.Lock()
	ks := append([]Kind(nil), kinds...)
	kindsMu.Unlock()
	out := make([]AlertChannel, 0, len(ks))
	for _, k := range ks {
		out = append(out, k.New(c))
	}
	return out
}

// queue is one channel's bounded queue and its worker's bookkeeping.
type queue struct {
	channel AlertChannel

	mu    sync.Mutex
	items []AlertEvent
	wake  chan struct{}
	start sync.Once

	dropped      atomic.Uint64 // monotonic, alerts dropped by the cap
	lastDropUnix atomic.Int64
	failures     atomic.Uint64 // consecutive failed sends; 0 after a success
	inFlight     atomic.Bool   // a send past its timeout still runs: the next one does not start
	lastErr      atomic.Value  // string, the last send error (redacted by the channel)
	sent         atomic.Uint64
}

func newQueue(ch AlertChannel) *queue {
	return &queue{channel: ch, wake: make(chan struct{}, 1)}
}

// push adds ev, dropping the oldest events when over limit. On a drop the slice is copied
// into a fresh array, so the dropped events are freed (T18). Returns how many were dropped.
func (q *queue) push(ev AlertEvent, limit int) int {
	q.mu.Lock()
	q.items = append(q.items, ev)
	dropped := 0
	if n := len(q.items); n > limit {
		dropped = n - limit
		kept := make([]AlertEvent, limit)
		copy(kept, q.items[dropped:])
		q.items = kept
	}
	q.mu.Unlock()
	if dropped > 0 {
		q.dropped.Add(uint64(dropped))
		q.lastDropUnix.Store(time.Now().UnixNano())
	}
	select {
	case q.wake <- struct{}{}:
	default:
	}
	return dropped
}

func (q *queue) pop() (AlertEvent, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.items) == 0 {
		return AlertEvent{}, false
	}
	ev := q.items[0]
	q.items[0] = AlertEvent{}
	q.items = q.items[1:]
	if len(q.items) == 0 {
		q.items = nil // release the backing array
	}
	return ev, true
}

func (q *queue) len() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.items)
}

// Registry is a cluster's alert channels, each with its queue and worker.
type Registry struct {
	host   Cluster
	queues []*queue // fixed order: the order the channels were called in before

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// NewRegistry builds the registry of host over channels (NewChannels(host) in the cluster),
// as newOrchestratorList builds its orchestrators.
func NewRegistry(host Cluster, channels []AlertChannel) *Registry {
	ctx, cancel := context.WithCancel(context.Background())
	r := &Registry{host: host, ctx: ctx, cancel: cancel}
	for _, ch := range channels {
		r.queues = append(r.queues, newQueue(ch))
	}
	return r
}

// SetChannelsForTesting replaces the registry's channels (tests: a blocking or failing
// channel in place of the real ones).
func (r *Registry) SetChannelsForTesting(channels ...AlertChannel) {
	r.queues = nil
	for _, ch := range channels {
		r.queues = append(r.queues, newQueue(ch))
	}
}

// Channel returns the registered channel of that name, nil if none.
func (r *Registry) Channel(name string) AlertChannel {
	for _, q := range r.queues {
		if q.channel.Name() == name {
			return q.channel
		}
	}
	return nil
}

// QueueLimit is the per-channel cap in force.
func (r *Registry) QueueLimit() int { return QueueLimit(r.host.GetConf()) }

// Dispatch hands ev to every enabled channel that accepts it. It only enqueues: the sends run
// on the channels' workers, never on the caller (the monitor tick, a log call). It returns the
// number of channels that took the event.
func (r *Registry) Dispatch(ev AlertEvent) int {
	if ev.Time.IsZero() {
		ev.Time = time.Now()
	}
	n := 0
	for _, q := range r.queues {
		if q.channel.Accepts(ev) && q.channel.Enabled() { // Accepts first: Enabled may cost more (the mail's recipients)
			r.enqueue(q, ev)
			n++
		}
	}
	return n
}

func (r *Registry) enqueue(q *queue, ev AlertEvent) {
	if r.ctx.Err() != nil {
		return // stopped
	}
	q.start.Do(func() {
		r.wg.Add(1)
		go r.work(q)
	})
	q.push(ev, r.QueueLimit())
}

// work sends the queue's events one at a time, each bounded by the channel's timeout.
func (r *Registry) work(q *queue) {
	defer r.wg.Done()
	defer r.host.LogPanicToFile("alert-channel-" + q.channel.Name())
	for {
		select {
		case <-r.ctx.Done():
			return
		case <-q.wake:
		}
		for {
			ev, ok := q.pop()
			if !ok {
				break
			}
			if r.ctx.Err() != nil {
				return
			}
			r.send(q, ev)
		}
	}
}

// send runs one Send under the channel's timeout, in a goroutine of its own: a channel that
// does not honour its context (the mail, a hook with its own client) or that panics never
// stops its worker. A send past its timeout is counted failed; while it still runs, the
// next events of that channel fail at once instead of piling up goroutines (one at most per
// channel, F2/T18).
func (r *Registry) send(q *queue, ev AlertEvent) {
	timeout := q.channel.Timeout()
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	var err error
	if q.inFlight.Load() {
		err = errors.New("its previous send is still running past its timeout")
	} else {
		ctx, cancel := context.WithTimeout(r.ctx, timeout)
		defer cancel()
		q.inFlight.Store(true)
		done := make(chan error, 1)
		go func() {
			defer q.inFlight.Store(false)
			defer func() {
				if p := recover(); p != nil {
					done <- fmt.Errorf("panic in the send: %v", p)
				}
			}()
			done <- q.channel.Send(ctx, ev)
		}()
		select {
		case err = <-done:
		case <-ctx.Done():
			select {
			case err = <-done: // it ended with its context
			case <-time.After(alertSendGrace):
				err = fmt.Errorf("no answer after %s", timeout)
			}
		}
	}
	if err == nil {
		q.failures.Store(0)
		q.sent.Add(1)
		return
	}
	n := q.failures.Add(1)
	q.lastErr.Store(err.Error())
	if n <= AlertFailureThreshold {
		r.host.LogModulePrintf(r.host.GetConf().Verbose, config.ConstLogModGeneral, config.LvlErr, "Could not send %s alert: %s", q.channel.Name(), err)
	}
}

// Stop ends the workers; the events still queued are not sent.
func (r *Registry) Stop() {
	r.cancel()
	done := make(chan struct{})
	go func() {
		r.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(alertStopWait):
	}
}

// AlertChannelStatus is one channel's queue as the API shows it.
type AlertChannelStatus struct {
	Name     string `json:"name"`
	Enabled  bool   `json:"enabled"`
	Queued   int    `json:"queued"`
	Sent     uint64 `json:"sent"`
	Dropped  uint64 `json:"dropped"`
	Failures uint64 `json:"failures"`
	LastErr  string `json:"lastError,omitempty"`
}

// Status lists the channels with their queue counters.
func (r *Registry) Status() []AlertChannelStatus {
	var out []AlertChannelStatus
	for _, q := range r.queues {
		s := AlertChannelStatus{
			Name:     q.channel.Name(),
			Enabled:  q.channel.Enabled(),
			Queued:   q.len(),
			Sent:     q.sent.Load(),
			Dropped:  q.dropped.Load(),
			Failures: q.failures.Load(),
		}
		if v, ok := q.lastErr.Load().(string); ok && s.Failures > 0 {
			s.LastErr = v
		}
		out = append(out, s)
	}
	return out
}

// Check runs once per monitor tick (cluster.CheckAlertChannels, which opens the states): it
// returns the channels that dropped alerts in the last AlertDropStateHold (WARN0362) and the
// enabled channels whose last sends failed (WARN0363), both sorted, and queues the resend of
// the channels that have one (Alertmanager) when resend is true (the active monitor, as the
// state alerts are sent on the active monitor only).
func (r *Registry) Check(now time.Time, resend bool) (dropping, failing []string) {
	for _, q := range r.queues {
		if last := q.lastDropUnix.Load(); last > 0 && now.Sub(time.Unix(0, last)) < AlertDropStateHold {
			dropping = append(dropping, fmt.Sprintf("%s (%d dropped)", q.channel.Name(), q.dropped.Load()))
		}
		// a channel switched off sends nothing more: its last failures no longer hold WARN0363
		if q.failures.Load() >= AlertFailureThreshold && q.channel.Enabled() {
			msg, _ := q.lastErr.Load().(string)
			failing = append(failing, fmt.Sprintf("%s: %s", q.channel.Name(), msg))
		}
		if res, ok := q.channel.(Resender); ok && q.channel.Enabled() && res.ResendDue(now) {
			if resend {
				r.enqueue(q, AlertEvent{Kind: AlertResend, Time: now})
			}
		}
	}
	sort.Strings(dropping)
	sort.Strings(failing)
	return dropping, failing
}
