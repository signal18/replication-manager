// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/dbhelper"
	"github.com/signal18/replication-manager/utils/state"
)

// replicationUserHost is the host part of the replication account: the replicas connect from
// their own addresses, which a provisioning does not know in advance.
const replicationUserHost = "%"

// ErrReplicationUserNotCreated: the provisioning could not create the replication user on a
// server it brought up (HA domain, server level). A WARNING, not an ERROR: an ERROR in the HA
// state machine stops the topology discovery (CanMonitor), and the consequence the operator
// must act on, a replica that cannot connect, is ERR00007 already; this state says why.
const ErrReplicationUserNotCreated = "WARN0390"

// afterDatabasesProvisioned runs, once and for every orchestrator, the steps a provisioning
// needs after the backend brought the database services up and they answer
// (WaitDatabaseCanConn): a backend only gets the machine or container up and the database
// started (#2628). Today the step is the replication user; the provision marker and the
// replication bootstrap follow in ProvisionServices and Bootstrap.
//
// servers are the database servers this provisioning brought up. A cluster of one server, or
// an active-passive one, gets no replication (Bootstrap): no replication user either, as
// before.
func (cluster *Cluster) afterDatabasesProvisioned(servers []*ServerMonitor) {
	if cluster.HasConfigTopoActivePassive() || len(cluster.Servers) <= 1 {
		return
	}
	cluster.createReplicationUser(servers)
}

// createReplicationUser creates the replication user on every server of servers, the ones the
// provisioning just brought up, before the replication bootstrap (#2360). The OpenSVC and
// Kubernetes database containers only get the root password, the on-premise hosts what their
// bootstrap script gives, the localhost servers what their first start grants: without this,
// a cluster whose replication user is not the database user never replicates (IO error 1045,
// ERR00007 on every server).
//
// Each server gets its own copy, outside its binary log (dbhelper.CreateReplicationUser), so any
// of them can be promoted by a failover. The servers are databases repman itself provisioned:
// the "not discovered yet" guard of a new ServerMonitor (IsMaxscale until its first read,
// newServerMonitor) is for the servers repman discovers, not for these, which the failover
// state of the provisioning keeps the monitor from reading (#2627: "created on 0 of 0"). Only
// called from the provisioning: never on a database repman did not create (F1).
// prov-db-create-replication-user turns it off (T14). A server where it fails keeps
// ErrReplicationUserNotCreated, naming it and the reason (T3, F7).
func (cluster *Cluster) createReplicationUser(servers []*ServerMonitor) {
	if !cluster.Conf.ProvDBCreateReplicationUser {
		return
	}
	user, pass := cluster.GetRplUser(), cluster.GetRplPass()
	if user == "" || user == cluster.GetDbUser() {
		return // the database user replicates: it exists on every server
	}
	wait, step := cluster.provisionStepWait()
	targets := make([]*ServerMonitor, 0, len(servers))
	for _, s := range servers {
		if s != nil {
			targets = append(targets, s)
		}
	}
	failed := map[*ServerMonitor]error{}
	retryProvisionStep(targets, func(s *ServerMonitor, last bool) bool {
		retry, err := s.createReplicationUser(user, pass, last)
		if err != nil {
			failed[s] = err
		} else {
			delete(failed, s)
		}
		return retry
	}, wait, step)
	var names []string
	for _, s := range targets {
		if err := failed[s]; err != nil {
			s.setReplicationUserErr(err.Error())
			names = append(names, s.URL)
		} else {
			s.setReplicationUserErr("")
		}
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Replication user %s created on %d of %d provisioned servers", user, len(targets)-len(names), len(targets))
	if len(names) > 0 {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn, "Replication user %s not created on %s (%s): their replicas will fail with error 1045", user, strings.Join(names, ", "), ErrReplicationUserNotCreated)
	}
}

// provisionStepWait is the budget of a step that follows a provisioning (the replication user,
// the end of a Galera bootstrap): the servers were just provisioned, a name may not resolve or a
// port not answer yet (seen on a dev instance, MySQL 8.0.41: db3 not in DNS 36 s after the
// provision began), so each is tried again every monitoring tick within the budget of
// WaitDatabaseCanConn.
func (cluster *Cluster) provisionStepWait() (wait, step time.Duration) {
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

// retryProvisionStep calls attempt on every server, then again on those it asks to retry,
// every step until wait is spent; the last round is told it is the last. It returns the servers
// still asking for a retry at the end.
func retryProvisionStep(servers []*ServerMonitor, attempt func(s *ServerMonitor, last bool) (retry bool), wait, step time.Duration) []*ServerMonitor {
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

// newProvisionStepDB opens the connection pool a step that follows a provisioning works on: a
// pool of its own on the server's DSN, never the monitor's (the session setting that keeps the
// replication user out of the binary log must not reach it, and during a provisioning the
// monitor does not read the servers). A variable so the tests give a sqlmock.
var newProvisionStepDB = func(server *ServerMonitor) (*sqlx.DB, error) { return server.GetNewDBConn() }

// createReplicationUser creates the replication user on this server, on a connection of its own.
// The engine is read on that same connection, never through the monitor's Refresh, which would
// race the monitor loop on the server's state (#2360 review). It returns retry when the server
// cannot be reached yet or its engine is not known yet; err is nil once the account exists, and
// otherwise says why it does not. An error from the server itself is final. A failure is logged
// as a warning (at debug while retries remain).
func (server *ServerMonitor) createReplicationUser(user, pass string, last bool) (retry bool, err error) {
	cluster := server.ClusterGroup
	notYet := func(cause error) (bool, error) {
		level := config.LvlDbg
		if last {
			level = config.LvlWarn
		}
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, level, "Cannot create the replication user %s on %s: %s", user, server.URL, cluster.redactCredentialError(cause))
		return true, cause
	}
	db, err := newProvisionStepDB(server)
	if err != nil {
		return notYet(err)
	}
	// a dedicated pool, closed below: the session setting cannot reach the monitor's
	defer db.Close()
	// the statements depend on the engine: one not known gets nothing rather than another
	// engine's SQL (T23)
	ver, _, err := dbhelper.GetDBVersion(db)
	if err != nil || ver == nil || ver.Flavor == "" || ver.Major == 0 {
		if err == nil {
			err = errors.New("the server's engine is not known yet")
		}
		return notYet(err)
	}
	timeout := time.Duration(cluster.Conf.ExecTimeout) * time.Second
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	conn, err := db.Connx(ctx)
	if err != nil {
		return notYet(err)
	}
	defer conn.Close()
	logs, err := dbhelper.CreateReplicationUser(ctx, conn, ver, replicationUserHost, user, pass)
	cluster.LogSQL(logs, err, server.URL, "Provision", config.LvlErr, "Create the replication user: %s", err)
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn, "Cannot create the replication user %s on %s: %s", user, server.URL, err)
		return false, err
	}
	// F11: what was done, where, the statements with the password masked
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Replication user %s created on %s, outside the binary log: %s", user, server.URL, logs)
	return false, nil
}

// setReplicationUserErr keeps why the provisioning could not create the replication user on the
// server ("" clears it): ErrReplicationUserNotCreated while it is kept.
func (server *ServerMonitor) setReplicationUserErr(reason string) {
	if reason == "" {
		server.replicationUserErr.Store(nil)
		return
	}
	server.replicationUserErr.Store(&reason)
}

// checkReplicationUserErr sets ErrReplicationUserNotCreated, every tick, while the last
// provisioning of the server could not create the replication user on it. The state goes when a
// later provisioning creates it, when the server is unprovisioned (ForgetInstance), or when the
// monitor sees the account with its replication grant on the server (CheckPrivileges): what is
// observed wins over what the provisioning reported (F5).
func (server *ServerMonitor) checkReplicationUserErr() {
	reason := server.replicationUserErr.Load()
	if reason == nil {
		return
	}
	cluster := server.ClusterGroup
	cluster.SetState(ErrReplicationUserNotCreated, state.State{ErrType: config.LvlWarn,
		ErrDesc: fmt.Sprintf(clusterError[ErrReplicationUserNotCreated], cluster.GetRplUser(), server.URL, cluster.redactCredentialError(errors.New(*reason))),
		ErrFrom: "TOPO", ServerUrl: server.URL})
}
