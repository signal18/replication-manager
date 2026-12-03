// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"errors"
	"fmt"

	"github.com/signal18/replication-manager/config"
)

// An operator's action on ONE link of a server (the API's replication-link-actions, a link row's
// menu): the link named, through its plugin's verbs (the Replication interface), never every
// channel. Law T27: the link is kept; a stop and a reset of the positions are recorded by the verbs
// themselves (WARN0352, the server, the channel, what was done and by whom), cleared once the link
// runs again; a failed action stays a state (WARN0373) as the server-wide stop-slave's.

// The actions of a link, as the API names them.
const (
	LinkActionStop           = "stop"
	LinkActionStart          = "start"
	LinkActionSkipEvent      = "skip-event"
	LinkActionResetPositions = "reset-positions"
)

// ErrNoSuchLink: the server has no link of that name.
var ErrNoSuchLink = errors.New("no such replication link on this server")

// ReplicationLinkAction runs action on the server's link named link (its name on the server: a
// native channel, "" for the default one; a CDC link cdc:<feed>); it returns the statements run.
//   - stop, start: the link's Stop or Start;
//   - skip-event: stop, skip the next event of its apply, start (SkipReplicationEvent, on this link);
//   - reset-positions: stop, then RESET SLAVE '<channel>' without ALL; left stopped, the operator
//     starts it.
func (server *ServerMonitor) ReplicationLinkAction(link, action string) (string, error) {
	r := server.Replications.Named(link)
	if r == nil && server.ClusterGroup != nil {
		// a CDC link into an app (Manticore, Valkey, Memcached...) is no server's: the dashboard
		// shows it on the app's row (cdcFeedsOfApp), and its Stop / Start act on its feed here
		r = server.ClusterGroup.appFeedLink(server, link)
	}
	if r == nil {
		return "", fmt.Errorf("%w: '%s' on %s", ErrNoSuchLink, link, server.URL)
	}
	var steps []func(string) (string, error)
	switch action {
	case LinkActionStop:
		steps = []func(string) (string, error){r.Stop}
	case LinkActionStart:
		steps = []func(string) (string, error){r.Start}
	case LinkActionSkipEvent:
		steps = []func(string) (string, error){r.Stop, r.SkipEvent, r.Start}
	case LinkActionResetPositions:
		steps = []func(string) (string, error){r.Stop, r.ResetPositions}
	default:
		return "", fmt.Errorf("%w: %s", ErrReplicationNotSupported, action)
	}
	var logs string
	for _, step := range steps {
		q, err := step(LinkByOperator)
		if q != "" {
			logs += q + ";\n"
		}
		if err != nil {
			server.recordLinkActionErr(link, action, err)
			return logs, fmt.Errorf("%s of link '%s' on %s: %w", action, link, server.URL, err)
		}
	}
	server.recordLinkActionErr(link, action, nil)
	cluster := server.ClusterGroup
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTopology, config.LvlInfo, "Operator %s of link '%s' on %s: %s", action, link, server.URL, logs)
	return logs, nil
}
