// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/dbhelper"
)

// replicationUserHost is the host part of the replication account: the replicas connect from
// their own addresses, which a provisioning does not know in advance.
const replicationUserHost = "%"

// createReplicationUser creates the replication user on every server repman just provisioned,
// before the replication bootstrap (#2360). The OpenSVC and Kubernetes database containers only
// get the root password: without this, a cluster whose replication user is not the database
// user never replicates (IO error 1045, ERR00007 on every server).
//
// Each server gets its own copy, outside its binary log (dbhelper.CreateReplicationUser), so any
// of them can be promoted by a failover. Only called from Bootstrap, the provisioning: never on a
// database repman did not create (F1). prov-db-create-replication-user turns it off (T14).
func (cluster *Cluster) createReplicationUser() {
	if !cluster.Conf.ProvDBCreateReplicationUser {
		return
	}
	user, pass := cluster.GetRplUser(), cluster.GetRplPass()
	if user == "" || user == cluster.GetDbUser() {
		return // the database user replicates: it exists on every server
	}
	wait, step := cluster.replicationUserWait()
	// F1: only the servers this provisioning created (their provision cookie, set when their
	// service was provisioned without error); never a relay or a MaxScale binlog server. A server
	// whose own provisioning created the user on a real connection to it (the on-premise path)
	// is done already: the marker is never its proof.
	var targets, unmarked []*ServerMonitor
	done := 0
	for _, s := range cluster.Servers {
		switch {
		case s != nil && s.replUserAtProvision.Load():
			// before the relay test: a server not refreshed yet still has its initial
			// IsMaxscale (newServerMonitor), and this one is a database repman provisioned
			done++
		case s == nil || s.IsRelay || s.IsMaxscale:
		case s.HasProvisionCookie():
			targets = append(targets, s)
		default:
			unmarked = append(unmarked, s)
		}
	}
	created := 0
	// a server still unreachable at the end was logged as a warning by its last attempt
	createReplicationUserOn(targets, func(s *ServerMonitor, last bool) bool {
		retry, ok := s.createReplicationUser(user, pass, last)
		if ok {
			created++
		}
		return retry
	}, wait, step)
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Replication user %s created on %d of %d provisioned servers (%d had it from their own provisioning)", user, created, len(targets), done)
	if len(unmarked) > 0 {
		// never a silent "0 of 0": name the servers left out
		names := make([]string, 0, len(unmarked))
		for _, s := range unmarked {
			names = append(names, s.URL)
		}
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn, "Replication user %s not created on %s: no provision mark for this provisioning (ERR00007 follows if the user is missing there)", user, strings.Join(names, ", "))
	}
}

// replicationUserWait is the budget of the replication user creation after a provisioning: the
// servers were just provisioned, a name may not resolve or a port not answer yet (seen on a dev
// instance, MySQL 8.0.41: db3 not in DNS 36 s after the provision began), so each is tried again
// every monitoring tick within the budget of WaitDatabaseCanConn.
func (cluster *Cluster) replicationUserWait() (wait, step time.Duration) {
	step = time.Duration(cluster.Conf.MonitoringTicker) * time.Second
	if step <= 0 {
		step = 2 * time.Second
	}
	wait = time.Duration(cluster.Conf.MonitorWaitRetry) * step
	if wait <= 0 {
		wait = 2 * time.Minute
	}
	return wait, step
}

// provisionReplicationUser creates the replication user on server inside its own provisioning,
// once its database answers, on a connection to it (server.createReplicationUser:
// dbhelper.CreateReplicationUser, outside the binary log, the replication grant only, #2360), as
// the localhost provisioning does. The proof is the account created on that connection, never a
// marker file. nil when there is nothing to create (off, no separate replication user); an error
// naming the server when it could not be created within the budget.
func (cluster *Cluster) provisionReplicationUser(server *ServerMonitor) error {
	if !cluster.Conf.ProvDBCreateReplicationUser {
		return nil
	}
	user, pass := cluster.GetRplUser(), cluster.GetRplPass()
	if user == "" || user == cluster.GetDbUser() {
		return nil // the database user replicates: it exists on the server
	}
	wait, step := cluster.replicationUserWait()
	ok := false
	createReplicationUserOn([]*ServerMonitor{server}, func(s *ServerMonitor, last bool) bool {
		retry, created := s.createReplicationUser(user, pass, last)
		ok = created
		return retry
	}, wait, step)
	if !ok {
		return fmt.Errorf("the replication user %s could not be created on %s within %s (the reason is logged): its replicas would fail with error 1045", user, server.URL, wait)
	}
	server.replUserAtProvision.Store(true)
	return nil
}

// createReplicationUserOn calls attempt on every server, then again on those it asks to retry,
// every step until wait is spent; the last round is told it is the last. It returns the servers
// still asking for a retry at the end.
func createReplicationUserOn(servers []*ServerMonitor, attempt func(s *ServerMonitor, last bool) (retry bool), wait, step time.Duration) []*ServerMonitor {
	pending := make([]*ServerMonitor, 0, len(servers))
	for _, s := range servers {
		if s != nil {
			pending = append(pending, s)
		}
	}
	deadline := time.Now().Add(wait)
	for len(pending) > 0 {
		last := !time.Now().Add(step).Before(deadline)
		next := pending[:0:0]
		for _, s := range pending {
			if attempt(s, last) {
				next = append(next, s)
			}
		}
		pending = next
		if last || len(pending) == 0 {
			break
		}
		time.Sleep(step)
	}
	return pending
}

// createReplicationUser creates the replication user on this server, on a connection of its own
// (the session setting that keeps it out of the binary log must not reach the monitor's pool).
// The engine is read on that same connection, never through the monitor's Refresh, which would
// race the monitor loop on the server's state (#2360 review). It returns retry when the server
// cannot be reached yet or its engine is not known yet, ok when the account exists; an error from
// the server itself is final. A failure is logged as a warning (at debug while retries remain) and
// leaves the bootstrap to go on: ERR00007 then names the server.
func (server *ServerMonitor) createReplicationUser(user, pass string, last bool) (retry, ok bool) {
	cluster := server.ClusterGroup
	notYet := func(format string, args ...interface{}) (bool, bool) {
		level := config.LvlDbg
		if last {
			level = config.LvlWarn
		}
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, level, "Cannot create the replication user %s on %s: "+format, append([]interface{}{user, server.URL}, args...)...)
		return true, false
	}
	db, err := server.GetNewDBConn()
	if err != nil {
		return notYet("%s", err)
	}
	// a dedicated pool, closed below: the session setting cannot reach the monitor's
	defer db.Close()
	// the statements depend on the engine: one not known gets nothing rather than another
	// engine's SQL (T23)
	ver, _, err := dbhelper.GetDBVersion(db)
	if err != nil || ver == nil || ver.Flavor == "" || ver.Major == 0 {
		return notYet("the server's engine is not known yet (%v)", err)
	}
	timeout := time.Duration(cluster.Conf.ExecTimeout) * time.Second
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	conn, err := db.Connx(ctx)
	if err != nil {
		return notYet("%s", err)
	}
	defer conn.Close()
	logs, err := dbhelper.CreateReplicationUser(ctx, conn, ver, replicationUserHost, user, pass)
	cluster.LogSQL(logs, err, server.URL, "Provision", config.LvlErr, "Create the replication user: %s", err)
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn, "Cannot create the replication user %s on %s: %s", user, server.URL, err)
		return false, false
	}
	// F11: what was done, where, the statements with the password masked
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Replication user %s created on %s, outside the binary log: %s", user, server.URL, logs)
	return false, true
}
