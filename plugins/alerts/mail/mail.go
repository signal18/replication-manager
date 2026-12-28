// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

// Package mail is the alert email channel.
package mail

import (
	"context"
	"time"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/plugins/alerts"
)

func init() {
	alerts.RegisterKind(alerts.Kind{Name: alerts.ConstAlertChannelMail, Order: 10, New: func(c alerts.Cluster) alerts.AlertChannel { return New(c) }})
}

// Channel is the alert email: to mail-to and the holders of alert-mail-receiver
// (GetAlertMailRecipients), for the states of monitoring-alert-trigger and the server state
// changes. A failed send is counted by RecordAlertMailSend, which opens WARN0138
// (CheckSendMail), as before the registry.
type Channel struct{ cluster alerts.Cluster }

// New is the mail channel of c.
func New(c alerts.Cluster) *Channel { return &Channel{cluster: c} }

func (c *Channel) Name() string { return alerts.ConstAlertChannelMail }

func (c *Channel) Enabled() bool { return c.cluster.GetAlertMailRecipients() != "" }

func (c *Channel) Accepts(ev alerts.AlertEvent) bool { return alerts.IsStateAlert(ev) }

func (c *Channel) Timeout() time.Duration {
	// the mailer has its own (mail-timeout); this bounds the worker beyond it
	return time.Duration(c.cluster.GetConf().MailTimeout+10) * time.Second
}

func (c *Channel) Send(_ context.Context, ev alerts.AlertEvent) error {
	cluster := c.cluster
	to := cluster.GetAlertMailRecipients()
	if to == "" {
		return nil
	}
	m, err := cluster.GetAlertMailer()
	if err != nil {
		cluster.LogModulePrintf(cluster.GetConf().Verbose, config.ConstLogModGeneral, "ERROR", "Could not send alert: %s ", err)
		return nil
	}
	a := ev.Alert
	if err := a.EmailMessage(to, m); err != nil {
		// WARN0138 as before, and the channel's failure state (WARN0363) like every channel;
		// the registry logs the first failures
		cluster.RecordAlertMailSend(err)
		return err
	}
	cluster.RecordAlertMailSend(nil)
	return nil
}
