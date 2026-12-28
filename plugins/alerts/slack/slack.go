// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

// Package slack is the Slack channel: the alert-slack-url hook and the Cloud18
// Mattermost-compatible hook, both in the cluster's LogSlack. It forwards log lines and state
// lines, as the logrus hooks did before the registry; its Accepts keeps the rule its call site
// had in LogModuleWithFieldsPrintf and logPrintStateTo; the intervention check stays at the
// call site.
package slack

import (
	"context"
	"time"

	"github.com/signal18/replication-manager/plugins/alerts"
)

func init() {
	alerts.RegisterKind(alerts.Kind{Name: alerts.ConstAlertChannelSlack, Order: 30, New: func(c alerts.Cluster) alerts.AlertChannel { return New(c) }})
}

// Channel fires the active Slack hooks (slack, cloud18).
type Channel struct{ cluster alerts.Cluster }

// New is the Slack channel of c.
func New(c alerts.Cluster) *Channel { return &Channel{cluster: c} }

func (c *Channel) Name() string           { return alerts.ConstAlertChannelSlack }
func (c *Channel) Enabled() bool          { return c.cluster.GetLogSlack() != nil }
func (c *Channel) Timeout() time.Duration { return 10 * time.Second } // each hook has its 5s

func (c *Channel) Accepts(ev alerts.AlertEvent) bool {
	hooks := c.cluster.GetLogSlack()
	if hooks == nil {
		return false
	}
	conf := c.cluster.GetConf()
	switch ev.Kind {
	case alerts.AlertLogLine:
		switch ev.Level {
		case "ERROR", "WARN":
			return !ev.Maintenance && conf.SlackURL != ""
		case "ALERT", "ALERTOK":
			return conf.Cloud18Alert && conf.Cloud18SubscriptionPlan != "free"
		case "START":
			return hooks.HasActiveHook()
		}
	case alerts.AlertStateLine:
		return alerts.InAlertTrigger(conf, ev.State.ErrKey) && hooks.HasActiveHook()
	case alerts.AlertHookMessage:
		return hooks.IsHookActive(ev.Hook)
	}
	return false
}

func (c *Channel) Send(_ context.Context, ev alerts.AlertEvent) error {
	entry := c.cluster.GetLogSlack().WithFields(ev.SlackFields).WithTime(ev.Time)
	switch ev.Kind {
	case alerts.AlertStateLine:
		if ev.Resolved {
			entry.Info(ev.Message)
		} else {
			entry.Error(ev.Message)
		}
	case alerts.AlertHookMessage:
		entry.Warn(ev.Message)
	default:
		switch ev.Level {
		case "ERROR", "ALERT":
			entry.Error(ev.Message)
		case "WARN", "START":
			entry.Warn(ev.Message)
		case "ALERTOK":
			entry.Info(ev.Message)
		}
	}
	return nil
}
