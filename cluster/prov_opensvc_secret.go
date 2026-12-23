// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/config/credstore"
	"github.com/signal18/replication-manager/opensvc"
	"github.com/signal18/replication-manager/utils/state"
)

// writeOpenSVCRootPassword writes the database root password in the cluster's OpenSVC env
// secret, through the v2 or v3 API the agent speaks, and reports it to the stores. A failure
// keeps WARN0275 open (checkOpenSVCRootPassword writes the key again), a success closes it:
// a reprovision would otherwise start the databases with the old password (#2255). A write
// overlapped by a later one (a rotation during a retry) leaves the state open: which value
// the agent kept is unknown, the retry writes the current one.
func (cluster *Cluster) writeOpenSVCRootPassword(svc opensvc.Collector, password string) error {
	c := &cluster.secretKv
	c.mu.Lock()
	c.orchestratorWrites++
	write := c.orchestratorWrites
	c.mu.Unlock()
	// through the store writer: it saves the superseded value to MYSQL_ROOT_PASSWORD_OLD before
	// it overwrites the key, within one bounded budget (#2356). A direct write here would leave the
	// queue nothing to save: the old password would be lost.
	_, err := cluster.openSVCStore().WriteWith(context.Background(), svc, []credstore.StoreItem{{
		Entry: orchestratorStoreEntry, Key: "MYSQL_ROOT_PASSWORD", Version: cluster.selfVersion(password),
	}}, cluster.storeTimeout())
	c.mu.Lock()
	wasBehind := c.orchestratorBehind != ""
	c.orchestratorTried = time.Now()
	switch {
	case err != nil:
		c.orchestratorBehind = err.Error()
	case write != c.orchestratorWrites:
		c.orchestratorBehind = "a later write overlapped this one"
	default:
		c.orchestratorBehind = ""
	}
	c.mu.Unlock()
	if err != nil {
		// once per state: the retries of an open WARN0275 log at debug
		level := config.LvlErr
		if wasBehind {
			level = config.LvlDbg
		}
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, level, "Can not write MYSQL_ROOT_PASSWORD in the OpenSVC secret %s/sec/env: %s", cluster.Name, err)
		return err
	}
	cluster.reportOrchestratorSecret("env", "MYSQL_ROOT_PASSWORD", password)
	return nil
}

// checkOpenSVCRootPassword runs at each tick on the active monitor. After the start it reads
// the env secret (v3 agents), every secret-kv-retry-interval until the agent answers, and
// opens WARN0275 when it holds another password than the current one: a state lost at a
// restart or a failover is found again. While the secret is
// behind, WARN0275 is raised and, every secret-kv-retry-interval, the current database
// password is written again. Both run in the background: never blocks the tick.
func (cluster *Cluster) checkOpenSVCRootPassword() {
	c := &cluster.secretKv
	c.mu.Lock()
	why, tried, checked := c.orchestratorBehind, c.orchestratorTried, c.orchestratorChecked
	c.mu.Unlock()
	retry := time.Duration(cluster.Conf.SecretKvRetryInterval) * time.Second
	if retry <= 0 {
		retry = time.Minute
	}
	if !checked {
		// read again every interval until the agent answers: after a failover it may not yet
		if time.Since(tried) >= retry && c.orchestratorWriting.CompareAndSwap(false, true) {
			go func() {
				defer c.orchestratorWriting.Store(false)
				answered := cluster.verifyOpenSVCRootPassword(cluster.OpenSVCConnect())
				c.mu.Lock()
				if answered {
					c.orchestratorChecked = true
				} else if c.orchestratorBehind == "" {
					c.orchestratorTried = time.Now()
				}
				c.mu.Unlock()
			}()
		}
	}
	if why == "" {
		return
	}
	cluster.SecurityStateMachine.AddState("WARN0275", state.State{ErrType: "WARNING", ErrFrom: "SECURITY",
		ErrDesc: fmt.Sprintf(clusterError["WARN0275"], cluster.Name, why)})
	if time.Since(tried) < retry || !c.orchestratorWriting.CompareAndSwap(false, true) {
		return
	}
	go func() {
		defer c.orchestratorWriting.Store(false)
		cluster.writeOpenSVCRootPassword(cluster.OpenSVCConnect(), cluster.GetDbPass())
	}()
}

// verifyOpenSVCRootPassword compares the env secret's MYSQL_ROOT_PASSWORD with the current
// database password and marks the secret behind when they differ (the next tick writes it).
// It returns whether the agent answered: false on a v2 agent until the version is known, or
// when the agent is unreachable, so the caller reads again. A v2 agent has no read of a key:
// nothing is checked. A missing secret raises nothing: a cluster monitored, not provisioned,
// on OpenSVC has none.
func (cluster *Cluster) verifyOpenSVCRootPassword(svc opensvc.Collector) bool {
	if !svc.IsV3() {
		return cluster.GetOrchestratorVersion() == "v2" || svc.UseCollectorAPI
	}
	cur, err := svc.GetSecretKeyValueV3(cluster.Name, "env", "MYSQL_ROOT_PASSWORD")
	var se *opensvc.StatusError
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlDbg, "Can not read MYSQL_ROOT_PASSWORD of the OpenSVC secret %s/sec/env: %s", cluster.Name, err)
		return errors.As(err, &se) && se.StatusCode == http.StatusNotFound
	}
	if string(cur) == cluster.GetDbPass() {
		return true
	}
	c := &cluster.secretKv
	c.mu.Lock()
	if c.orchestratorBehind == "" {
		c.orchestratorBehind = "found at start: it differs from the current password"
		c.orchestratorTried = time.Time{}
	}
	c.mu.Unlock()
	return true
}
