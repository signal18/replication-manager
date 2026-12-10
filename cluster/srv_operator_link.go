// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/state"
)

// An operator's stop or start of a server's replication (the API's stop-slave and start-slave,
// the GUI's Stop/Start Replication) acts on the native channel the server really replicates
// through (law T27: by name, never "all"):
//   - the channel of its cluster's replication-source-name, when the server has it;
//   - else its links from a parent cluster, each by its own name: a child cluster's master
//     replicates from its parent through the parent's replication-source-name, not its own (dev3-child
//     30/11: a stop on 'child' answered 200 and stopped nothing, the link ran on 'bench').
// Each channel's error is returned, never dropped, and stays a state (WARN0373) until the next
// action on that channel succeeds or linkActionErrKeep passes.

// linkActionErrKeep: how long a failed operator action stays a state without a new attempt.
const linkActionErrKeep = 10 * time.Minute

// ErrNoOperatorLink: the server has no native channel to stop or start.
var ErrNoOperatorLink = errors.New("no replication channel on this server: neither its cluster's replication-source-name nor a link from a parent cluster")

type linkActionErr struct {
	op, err string
	at      time.Time
}

type linkActionErrs struct {
	mu   sync.Mutex
	errs map[string]linkActionErr
}

// OperatorLinks are the native channels an operator's stop or start acts on.
func (server *ServerMonitor) OperatorLinks() ReplicationList {
	own := server.ClusterGroup.Conf.MasterConn
	for _, r := range server.NativeReplications() {
		if r.Name() == own {
			return ReplicationList{r}
		}
	}
	var out ReplicationList
	for _, l := range server.ClusterGroup.parentLinks(server) {
		if KindOf(l.rep) == ReplicationKindNative {
			out = append(out, l.rep)
		}
	}
	return out
}

// OperatorLinkAction stops (start false) or starts the server's operator links, as the operator
// (reason LinkByOperator); it returns the channels acted on and every channel's error.
func (server *ServerMonitor) OperatorLinkAction(start bool) ([]string, error) {
	links := server.OperatorLinks()
	if len(links) == 0 {
		return nil, ErrNoOperatorLink
	}
	op := "stop"
	if start {
		op = "start"
	}
	var names []string
	var errs []error
	for _, r := range links {
		name := r.Name()
		label := name
		if label == "" {
			label = "default"
		}
		names = append(names, label)
		var err error
		if start {
			_, err = r.Start(LinkByOperator)
		} else {
			_, err = r.Stop(LinkByOperator)
		}
		server.recordLinkActionErr(name, op, err)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s of channel '%s' on %s: %w", op, label, server.URL, err))
		}
	}
	return names, errors.Join(errs...)
}

// recordLinkActionErr keeps the channel's failed action (err nil clears it).
func (server *ServerMonitor) recordLinkActionErr(channel, op string, err error) {
	s := &server.linkActionErrs
	s.mu.Lock()
	defer s.mu.Unlock()
	if err == nil {
		delete(s.errs, channel)
		return
	}
	if s.errs == nil {
		s.errs = map[string]linkActionErr{}
	}
	s.errs[channel] = linkActionErr{op: op, err: err.Error(), at: time.Now()}
}

// checkLinkActionErrs sets WARN0373 for the failed operator actions kept, every tick.
func (server *ServerMonitor) checkLinkActionErrs() {
	s := &server.linkActionErrs
	s.mu.Lock()
	var lines []string
	for ch, e := range s.errs {
		if time.Since(e.at) > linkActionErrKeep {
			delete(s.errs, ch)
			continue
		}
		if ch == "" {
			ch = "default"
		}
		lines = append(lines, fmt.Sprintf("%s of '%s' failed at %s: %s", e.op, ch, e.at.UTC().Format(time.RFC3339), e.err))
	}
	s.mu.Unlock()
	if len(lines) == 0 {
		return
	}
	cluster := server.ClusterGroup
	cluster.SetState("WARN0373", state.State{ErrType: config.LvlWarn, ErrDesc: fmt.Sprintf(clusterError["WARN0373"], server.URL, cluster.redactCredentialUsers(strings.Join(lines, "; "))), ErrFrom: "TOPO", ServerUrl: server.URL})
}
