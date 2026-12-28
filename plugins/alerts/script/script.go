// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

// Package script is the alert-script channel (F6: the client's own alerting).
package script

import (
	"context"
	"os/exec"
	"time"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/plugins/alerts"
	"github.com/signal18/replication-manager/plugins/orchestrators"
	"github.com/signal18/replication-manager/utils/misc"
)

func init() {
	alerts.RegisterKind(alerts.Kind{Name: alerts.ConstAlertChannelScript, Order: 20, New: func(c alerts.Cluster) alerts.AlertChannel { return New(c) }})
}

// outputTail is how much of the script's output the completion line quotes: its tail,
// bounded (T18), so a chatty script never grows the memory.
const outputTail = 4096

// Channel runs alert-script with the cluster, the host, the previous and the new state, for
// the same events as the mail. It runs on its worker, killed after alert-script-timeout, never
// on the monitor tick.
type Channel struct{ cluster alerts.Cluster }

// New is the script channel of c.
func New(c alerts.Cluster) *Channel { return &Channel{cluster: c} }

func (c *Channel) Name() string                      { return alerts.ConstAlertChannelScript }
func (c *Channel) Enabled() bool                     { return c.cluster.GetConf().AlertScript != "" }
func (c *Channel) Accepts(ev alerts.AlertEvent) bool { return alerts.IsStateAlert(ev) }

func (c *Channel) Timeout() time.Duration {
	if t := c.cluster.GetConf().AlertScriptTimeout; t > 0 {
		return time.Duration(t) * time.Second
	}
	return 300 * time.Second
}

func (c *Channel) Send(ctx context.Context, ev alerts.AlertEvent) error {
	cluster := c.cluster
	conf := cluster.GetConf()
	script := conf.AlertScript
	if script == "" {
		return nil
	}
	a := ev.Alert
	cluster.LogModulePrintf(conf.Verbose, config.ConstLogModGeneral, "INFO", "Calling alert script")
	cmd := exec.CommandContext(ctx, script, a.Cluster, a.Host, a.PrevState, a.State)
	out := misc.NewTailBuffer(outputTail) // one writer for both streams: exec writes it from one goroutine
	cmd.Stdout, cmd.Stderr = out, out
	orchestrators.OwnProcessGroup(cmd) // the timeout kills the script's children too
	cmd.WaitDelay = 5 * time.Second    // a child keeping the pipes open does not hold the worker
	err := cmd.Run()
	if err != nil {
		cluster.LogModulePrintf(conf.Verbose, config.ConstLogModGeneral, "ERROR", "Alert script: %s", err)
	}
	cluster.LogModulePrintf(conf.Verbose, config.ConstLogModGeneral, "INFO", "Alert script complete: %s", string(out.Bytes()))
	return err
}
