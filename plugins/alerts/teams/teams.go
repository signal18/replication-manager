// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

// Package teams is the Microsoft Teams channel: a message card posted to alert-teams-url.
package teams

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"time"

	msteams "github.com/atc0005/go-teams-notify/v2"
	"github.com/atc0005/go-teams-notify/v2/messagecard"
	"github.com/signal18/replication-manager/plugins/alerts"
)

func init() {
	alerts.RegisterKind(alerts.Kind{Name: alerts.ConstAlertChannelTeams, Order: 50, New: func(c alerts.Cluster) alerts.AlertChannel { return New(c) }})
}

// Channel posts a message card to alert-teams-url.
type Channel struct{ cluster alerts.Cluster }

// New is the Teams channel of c.
func New(c alerts.Cluster) *Channel { return &Channel{cluster: c} }

func (c *Channel) Name() string           { return alerts.ConstAlertChannelTeams }
func (c *Channel) Enabled() bool          { return c.cluster.GetConf().TeamsUrl != "" }
func (c *Channel) Timeout() time.Duration { return alerts.SendTimeout(c.cluster.GetConf()) }

func (c *Channel) Accepts(ev alerts.AlertEvent) bool {
	conf := c.cluster.GetConf()
	switch ev.Kind {
	case alerts.AlertLogLine:
		switch ev.Level {
		case "ERROR", "WARN":
			return !ev.Maintenance
		case "ALERT", "ALERTOK", "START":
			return true
		}
	case alerts.AlertStateLine:
		if conf.TeamsAlertState == "" {
			return false
		}
		for _, code := range strings.Split(conf.TeamsAlertState, ",") {
			if strings.Contains(ev.State.ErrKey, code) {
				return true
			}
		}
	}
	return false
}

func (c *Channel) Send(ctx context.Context, ev alerts.AlertEvent) error {
	sendMsTeams(ctx, c.cluster, ev.Level, ev.TeamsText)
	return nil
}

func sendMsTeams(ctx context.Context, cluster alerts.Cluster, level string, text string) {
	conf := cluster.GetConf()
	logger := cluster.GetLogrus()
	// init the client
	mstClient := msteams.NewTeamsClient()

	// setup webhook url
	webhookUrl := conf.TeamsUrl
	webhookProxyUrl := conf.TeamsProxyUrl

	proxyUrl, err := url.Parse(webhookProxyUrl)

	// Create a copy of the default mstClient.HTTPClient
	httpClient := mstClient.HTTPClient()

	if webhookProxyUrl != "" {
		if err == nil {
			httpClient.Transport = &http.Transport{Proxy: http.ProxyURL(proxyUrl)}
		} else {
			// the proxy URL may carry credentials: log the parse error only
			logger.Printf("Failed to parse alert-teams-proxy-url. Using the default HTTP client without a proxy.")
		}
	} else {
		logger.Printf("Proxy URL is empty. Using the default HTTP client without a proxy.")
	}

	// setup message card
	msgCard := messagecard.NewMessageCard()
	msgCard.Title = "Replication-Manager alert. Monitor: " + conf.MonitorAddress
	switch level {
	case "ERROR":
		msgCard.ThemeColor = "#4169e1"
	case "ALERT":
		msgCard.ThemeColor = "#b22222"
	case "WARN":
		msgCard.ThemeColor = "#112233"
	}

	msgCard.Text = text
	// send
	if err := mstClient.SendWithContext(ctx, webhookUrl, msgCard); err != nil {
		// the client's errors quote the webhook URL, the credential
		msg := err.Error()
		if webhookUrl != "" {
			msg = strings.ReplaceAll(msg, webhookUrl, "<alert-teams-url>")
		}
		logger.Printf("failed to send MSTeams alert message: %s", msg)
	}
}
