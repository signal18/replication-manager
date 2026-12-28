// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package alerts_test

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/signal18/replication-manager/plugins/alerts"
	"github.com/signal18/replication-manager/plugins/alerts/alertstest"
	_ "github.com/signal18/replication-manager/plugins/alerts/builtin"
)

// funcChannel sends with fn, under timeout.
type funcChannel struct {
	timeout time.Duration
	fn      func(ctx context.Context) error
}

func (f *funcChannel) Name() string                                        { return "func" }
func (f *funcChannel) Enabled() bool                                       { return true }
func (f *funcChannel) Accepts(ev alerts.AlertEvent) bool                   { return true }
func (f *funcChannel) Timeout() time.Duration                              { return f.timeout }
func (f *funcChannel) Send(ctx context.Context, _ alerts.AlertEvent) error { return f.fn(ctx) }

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func status(r *alerts.Registry) alerts.AlertChannelStatus { return r.Status()[0] }

// A send that ignores its context fails at its timeout, the worker goes on, and while that
// send still runs the next ones fail at once: one stuck goroutine per channel at most (F2).
func TestAlertChannelIgnoringContextTimesOut(t *testing.T) {
	release := make(chan struct{})
	var running atomic.Int32
	r := alerts.NewRegistry(alertstest.New(), []alerts.AlertChannel{&funcChannel{timeout: 100 * time.Millisecond, fn: func(context.Context) error {
		running.Add(1)
		defer running.Add(-1)
		<-release // a mailer with no deadline
		return nil
	}}})
	t.Cleanup(r.Stop)
	start := time.Now()
	for i := 0; i < 3; i++ {
		r.Dispatch(alerts.AlertEvent{Kind: alerts.AlertLogLine, Level: "ALERT", Message: "x"})
	}
	waitFor(t, func() bool { return status(r).Failures >= 2 })
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("the worker waited %s on a stuck send", d)
	}
	if n := running.Load(); n != 1 {
		t.Fatalf("%d sends running, want 1", n)
	}
	close(release)
	waitFor(t, func() bool { return running.Load() == 0 })
	// the in-flight flag is cleared right after the stuck send returns: the next sends go
	waitFor(t, func() bool {
		r.Dispatch(alerts.AlertEvent{Kind: alerts.AlertLogLine, Level: "ALERT", Message: "y"})
		return status(r).Sent >= 1
	})
}

// The built-in channels are registered in the order they were called in before the
// registry, which the API's status list keeps.
func TestBuiltinChannelOrder(t *testing.T) {
	var got []string
	for _, ch := range alerts.NewChannels(alertstest.New()) {
		got = append(got, ch.Name())
	}
	want := []string{alerts.ConstAlertChannelMail, alerts.ConstAlertChannelScript, alerts.ConstAlertChannelSlack,
		alerts.ConstAlertChannelPushover, alerts.ConstAlertChannelTeams, alerts.ConstAlertChannelAlertmanager, alerts.ConstAlertChannelTelegram}
	if len(got) != len(want) {
		t.Fatalf("channels %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("channels %v, want %v", got, want)
		}
	}
}
