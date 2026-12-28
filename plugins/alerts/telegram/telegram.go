// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

// Package telegram is the Telegram channel: the alert email's text through a Telegram bot.
package telegram

import (
	"context"
	"strings"
	"time"

	"github.com/signal18/replication-manager/plugins/alerts"
	"github.com/signal18/replication-manager/utils/alert/telegram"
)

func init() {
	alerts.RegisterKind(alerts.Kind{Name: alerts.ConstAlertChannelTelegram, Order: 70, New: func(c alerts.Cluster) alerts.AlertChannel { return New(c) }})
}

// Channel sends the alert email's text through a Telegram bot, for the same events as the
// mail: the states of monitoring-alert-trigger and the server state changes. The bot token is
// a secret (F9) and never in a log or an error (F10): the client redacts it from every error,
// the request URL holding it.
type Channel struct{ cluster alerts.Cluster }

// New is the Telegram channel of c.
func New(c alerts.Cluster) *Channel { return &Channel{cluster: c} }

func (c *Channel) Name() string { return alerts.ConstAlertChannelTelegram }

func (c *Channel) Enabled() bool {
	conf := c.cluster.GetConf()
	return conf.AlertTelegram && conf.AlertTelegramBotToken != "" && strings.TrimSpace(conf.AlertTelegramChatID) != ""
}

func (c *Channel) Accepts(ev alerts.AlertEvent) bool { return alerts.IsStateAlert(ev) }

func (c *Channel) Timeout() time.Duration {
	if t := c.cluster.GetConf().AlertTelegramTimeout; t > 0 {
		return time.Duration(t) * time.Second
	}
	return 10 * time.Second
}

func (c *Channel) Send(ctx context.Context, ev alerts.AlertEvent) error {
	conf := c.cluster.GetConf()
	client := telegram.New(conf.AlertTelegramAPIURL, conf.GetDecryptedValue("alert-telegram-bot-token"), conf.AlertTelegramChatID, conf.AlertTelegramParseMode, c.Timeout())
	a := ev.Alert
	return client.Send(ctx, client.Format(a.Subject(), strings.TrimRight(a.Text(), "\n")))
}
