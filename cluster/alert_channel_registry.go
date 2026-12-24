// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// Authors: Guillaume Lefranc <guillaume@signal18.io>
//          Stephane Varoqui  <svaroqui@gmail.com>
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"fmt"
	"strings"
	"time"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/plugins/alerts"
	"github.com/signal18/replication-manager/utils/state"
)

// The cluster's side of the alert channels (plugins/alerts, ALERT_CHANNELS.md): the registry
// is built over the channel kinds the binary links (plugins/alerts/builtin), every alert is
// handed to it through dispatchAlert, and the drop and failure states it reports are opened
// here, in the cluster's state machine.

// alertChannels is the cluster's registry, built at first use: a log line can be printed
// before InitFromConf.
func (cluster *Cluster) alertChannels() *alerts.Registry {
	cluster.alertChannelsOnce.Do(func() {
		cluster.alertChannelReg = alerts.NewRegistry(cluster, alerts.NewChannels(cluster))
	})
	return cluster.alertChannelReg
}

// AlertChannel returns the registered channel of that name, nil if none.
func (cluster *Cluster) AlertChannel(name string) alerts.AlertChannel {
	return cluster.alertChannels().Channel(name)
}

// dispatchAlert hands ev to every enabled channel that accepts it (alerts.Registry.Dispatch):
// it only enqueues, the sends run on the channels' workers. It returns the number of channels
// that took the event.
func (cluster *Cluster) dispatchAlert(ev alerts.AlertEvent) int {
	return cluster.alertChannels().Dispatch(ev)
}

// stopAlertChannels ends the alert workers (Cluster.Stop).
func (cluster *Cluster) stopAlertChannels() {
	if cluster.alertChannelReg != nil {
		cluster.alertChannelReg.Stop()
	}
}

// GetAlertChannelStatus lists the channels with their queue counters.
func (cluster *Cluster) GetAlertChannelStatus() []alerts.AlertChannelStatus {
	return cluster.alertChannels().Status()
}

// CheckAlertChannels runs once per monitor tick: it opens WARN0362 while a channel has
// dropped alerts in the last alerts.AlertDropStateHold, WARN0363 while a channel's last sends
// failed, and queues the resend of the channels that have one (Alertmanager), on the active
// monitor only, as SendAlert sends on the active monitor only.
func (cluster *Cluster) CheckAlertChannels() {
	r := cluster.alertChannels()
	dropping, failing := r.Check(time.Now(), cluster.Status == ConstMonitorActif || !cluster.IsDiscovered())
	if len(dropping) > 0 {
		cluster.SetState("WARN0362", state.State{ErrType: config.LvlWarn, ErrDesc: fmt.Sprintf(clusterError["WARN0362"], r.QueueLimit(), strings.Join(dropping, ", ")), ErrFrom: "ALERT"})
	}
	if len(failing) > 0 {
		cluster.SetState("WARN0363", state.State{ErrType: config.LvlWarn, ErrDesc: fmt.Sprintf(clusterError["WARN0363"], strings.Join(failing, "; ")), ErrFrom: "ALERT"})
	}
}

// SendAlertHookMessage sends msg to the Slack hooks when the hook named (slack, cloud18) is
// active; false when it is not. The send-alert API and the local-login notice.
func (cluster *Cluster) SendAlertHookMessage(hook string, fields map[string]interface{}, msg string) bool {
	if cluster.LogSlack == nil || !cluster.LogSlack.IsHookActive(hook) {
		return false
	}
	return cluster.dispatchAlert(alerts.AlertEvent{Kind: alerts.AlertHookMessage, Hook: hook, Message: msg, SlackFields: alerts.CopyFields(fields)}) > 0
}
