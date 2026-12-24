// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

// Package pushover is the Pushover channel: the hook of the cluster's LogPushover, for the
// ALERT, ALERTOK and START lines.
package pushover

import (
	"context"
	"errors"
	"sync/atomic"
	"time"

	"github.com/signal18/replication-manager/plugins/alerts"
	log "github.com/sirupsen/logrus"
)

func init() {
	alerts.RegisterKind(alerts.Kind{Name: alerts.ConstAlertChannelPushover, Order: 40, New: func(c alerts.Cluster) alerts.AlertChannel { return New(c) }})
}

// Channel fires the Pushover hook for the ALERT, ALERTOK and START lines.
type Channel struct {
	cluster alerts.Cluster
	// inFlight: the Pushover client has no deadline (http.DefaultClient). A send that
	// outlives the timeout keeps running, alone: the next one waits for it to end instead
	// of starting a second goroutine, so a hung API never piles up goroutines.
	inFlight atomic.Bool
}

// New is the Pushover channel of c.
func New(c alerts.Cluster) *Channel { return &Channel{cluster: c} }

func (c *Channel) Name() string { return alerts.ConstAlertChannelPushover }

func (c *Channel) Enabled() bool {
	conf := c.cluster.GetConf()
	return c.cluster.GetLogPushover() != nil && conf.PushoverAppToken != "" && conf.PushoverUserToken != ""
}

func (c *Channel) Accepts(ev alerts.AlertEvent) bool {
	return ev.Kind == alerts.AlertLogLine && (ev.Level == "ALERT" || ev.Level == "ALERTOK" || ev.Level == "START")
}

func (c *Channel) Timeout() time.Duration { return alerts.SendTimeout(c.cluster.GetConf()) }

func (c *Channel) Send(ctx context.Context, ev alerts.AlertEvent) error {
	if !c.inFlight.CompareAndSwap(false, true) {
		return errors.New("the previous Pushover send has not ended")
	}
	logger := c.cluster.GetLogPushover()
	done := make(chan struct{})
	go func() {
		defer c.inFlight.Store(false)
		defer close(done)
		entry := logger.WithFields(log.Fields(ev.Fields)).WithTime(ev.Time)
		switch ev.Level {
		case "ALERT":
			entry.Error(ev.Message)
		case "START":
			entry.Warn(ev.Message)
		case "ALERTOK":
			entry.Info(ev.Message)
		}
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return errors.New("Pushover send timed out")
	}
}
