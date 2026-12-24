// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"github.com/signal18/replication-manager/plugins/alerts"
	"github.com/signal18/replication-manager/utils/alert/mailer"
	"github.com/signal18/replication-manager/utils/alert/slackman"
	log "github.com/sirupsen/logrus"
)

// The cluster as an alert channel sees it (alerts.Cluster): what the channels of
// plugins/alerts read of their cluster, nothing more.
var _ alerts.Cluster = (*Cluster)(nil)

// IsAlertSuppressed: an intervention or the alert-disable window holds the alerts.
func (cluster *Cluster) IsAlertSuppressed() bool {
	return cluster.IsIntervention || cluster.IsAlertDisable
}

// GetAlertMailRecipients are the addresses of an alert email: mail-to and the holders of
// alert-mail-receiver.
func (cluster *Cluster) GetAlertMailRecipients() string {
	return cluster.GetAlertRecipients(AlertRecipient{To: cluster.Conf.MailTo, All: true})
}

// GetAlertMailer is the cluster's mailer, built at first use (InitMailer).
func (cluster *Cluster) GetAlertMailer() (*mailer.Mailer, error) {
	if cluster.Mailer == nil {
		if err := cluster.InitMailer(); err != nil {
			return nil, err
		}
	}
	return cluster.Mailer, nil
}

// RecordAlertMailSend counts a failed alert email in failSendCount, which opens WARN0138
// (CheckSendMail); a success resets it.
func (cluster *Cluster) RecordAlertMailSend(err error) {
	if err != nil {
		cluster.failSendCount.Add(1)
		return
	}
	cluster.failSendCount.Store(0)
}

// GetLogSlack holds the Slack hooks.
func (cluster *Cluster) GetLogSlack() *slackman.SlackManager { return cluster.LogSlack }

// GetLogPushover is the logger carrying the Pushover hook.
func (cluster *Cluster) GetLogPushover() *log.Logger { return cluster.LogPushover }

// GetLogrus is the cluster's own logger.
func (cluster *Cluster) GetLogrus() *log.Logger { return cluster.Logrus }
