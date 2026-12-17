// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Authors: Guillaume Lefranc <guillaume@signal18.io>
//          Stephane Varoqui  <svaroqui@gmail.com>
// This source code is licensed under the GNU General Public License, version 3.
// Redistribution/Reuse of this code is permitted under the GNU v3 license, as
// an additional term, ALL code must carry the original Author(s) credit in comment form.
// See LICENSE in this directory for the integral text.

package cluster

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/signal18/replication-manager/cluster/nbc"
	"github.com/signal18/replication-manager/config"
)

func (cluster *Cluster) WaitFailoverEndState() {
	for cluster.StateMachine.IsInFailover() {
		time.Sleep(time.Second)
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Waiting for failover stopped.")
	}
	time.Sleep(recoverTime * time.Second)
}

func (cluster *Cluster) WaitFailoverEnd() error {
	cluster.WaitFailoverEndState()
	return nil

}

func (cluster *Cluster) WaitFailover(wg *sync.WaitGroup) {
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Waiting failover end")
	defer wg.Done()
	exitloop := 0
	cluster.failoverCond = nbc.New()
	ticker := time.NewTicker(time.Millisecond * time.Duration(cluster.Conf.MonitoringTicker*1000))
	for int64(exitloop) < cluster.Conf.MonitorWaitRetry {
		select {
		case <-ticker.C:
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Waiting failover end")
			exitloop++
		case <-cluster.failoverCond.Recv:
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Failover end receive from channel failoverCond")
			return
		}
	}
	if exitloop == 9999999 {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Failover end")
	} else {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Failover end timeout")
	}
}

func (cluster *Cluster) WaitSwitchover(wg *sync.WaitGroup) {
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Waiting switchover end")
	defer wg.Done()
	exitloop := 0
	cluster.switchoverCond = nbc.New()
	ticker := time.NewTicker(time.Millisecond * time.Duration(cluster.Conf.MonitoringTicker*1000))
	for int64(exitloop) < cluster.Conf.MonitorWaitRetry {
		select {
		case <-ticker.C:
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Waiting switchover end")
			exitloop++
		case <-cluster.switchoverCond.Recv:
			exitloop = 9999999
		}
	}
	if exitloop == 9999999 {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Switchover end")
	} else {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Switchover end timeout")
	}
}

func (cluster *Cluster) WaitRejoin(wg *sync.WaitGroup) {

	defer wg.Done()
	logline := cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Waiting Rejoin")
	exitloop := 0
	cluster.rejoinCond = nbc.New()
	ticker := time.NewTicker(time.Millisecond * time.Duration(cluster.Conf.MonitoringTicker*1000))

	for int64(exitloop) < cluster.Conf.MonitorWaitRetry {

		select {
		case <-ticker.C:
			cluster.LogUpdate(logline, config.LvlInfo, "Waiting Rejoin %d", exitloop)
			exitloop++
		case <-cluster.rejoinCond.Recv:
			exitloop = 9999999

		}

	}
	if exitloop == 9999999 {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Rejoin Finished")

	} else {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Rejoin timeout")
	}
}

func (cluster *Cluster) WaitClusterStop() error {
	exitloop := 0
	ticker := time.NewTicker(time.Millisecond * time.Duration(cluster.Conf.MonitoringTicker*1000))
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Waiting for cluster shutdown")
	for int64(exitloop) < cluster.Conf.MonitorWaitRetry {
		<-ticker.C
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Waiting for cluster shutdown")
		exitloop++
		// All cluster down
		if cluster.StateMachine.IsInState("ERR00021") {
			exitloop = 9999999
		}
		if cluster.HasAllDbDown() {
			exitloop = 9999999
		}
	}
	if exitloop == 9999999 {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Cluster is shutdown")
	} else {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Cluster shutdown timeout")
		return errors.New("Failed to stop the cluster")
	}
	return nil
}

func (cluster *Cluster) WaitProxyEqualMaster() error {
	// a cluster without a proxy has none to wait for: a child of one database (an analytic CDC
	// child) failed its provision in test mode, "Failed to join master via proxy" (01/12)
	if len(cluster.Proxies) == 0 {
		return nil
	}
	exitloop := 0
	ticker := time.NewTicker(time.Millisecond * time.Duration(cluster.Conf.MonitoringTicker*1000))
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Waiting for proxy to join master")
	for int64(exitloop) < cluster.Conf.MonitorWaitRetry {
		<-ticker.C
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Waiting for proxy to join master %d", exitloop)
		exitloop++
		// All cluster down
		if cluster.IsProxyEqualMaster() {
			exitloop = 9999999
		}
	}
	if exitloop == 9999999 {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Proxy can join master")
	} else {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Proxy to join master timeout")
		return errors.New("Failed to join master via proxy")
	}
	return nil
}

func (cluster *Cluster) WaitMariaDBStop(server *ServerMonitor) error {
	exitloop := 0
	ticker := time.NewTicker(time.Millisecond * time.Duration(cluster.Conf.MonitoringTicker*1000))
	for int64(exitloop) < cluster.Conf.MonitorWaitRetry {
		<-ticker.C
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Waiting MariaDB shutdown")
		exitloop++
		_, err := os.FindProcess(server.Process.Pid)
		if err != nil {
			exitloop = 9999999
		}
	}
	if exitloop == 9999999 {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "MariaDB shutdown")
	} else {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "MariaDB shutdown timeout")
		return errors.New("Failed to Stop MariaDB")
	}
	return nil
}

func (cluster *Cluster) WaitDatabaseStart(server *ServerMonitor) error {
	return server.WaitDatabaseStart()
}

func (cluster *Cluster) WaitDatabaseSuspect(server *ServerMonitor) error {
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Wait state suspect on %s", server.URL)
	exitloop := 0
	ticker := time.NewTicker(time.Millisecond * time.Duration(cluster.Conf.MonitoringTicker*1000))
	for int64(exitloop) < cluster.Conf.MonitorWaitRetry {
		<-ticker.C

		exitloop++

		err := server.Refresh()
		if err != nil {

			exitloop = 9999999
		} else {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Waiting state suspect on %s failed with error %s ", server.URL, err)
		}
	}
	if exitloop == 9999999 {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Waiting state suspect reach on %s", server.URL)
	} else {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Wait state suspect timeout on %s", server.URL)
		return errors.New("Failed to wait state suspect")
	}
	return nil
}

// WaitDatabaseReplica waits for server to replicate again (IsSlave, state Slave), read by URL
// at each tick: a rejoin signals its end (WaitRejoin) before the next monitoring pass makes
// the rejoined server a replica, and a consistency check run in between leaves it out (#2228).
func (cluster *Cluster) WaitDatabaseReplica(server *ServerMonitor) error {
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Waiting state slave on %s", server.URL)
	ticker := time.NewTicker(time.Millisecond * time.Duration(cluster.Conf.MonitoringTicker*1000))
	defer ticker.Stop()
	for exitloop := int64(0); exitloop < cluster.Conf.MonitorWaitRetry; exitloop++ {
		<-ticker.C
		if s := cluster.GetServerFromURL(server.URL); s != nil && s.IsSlave && s.State == stateSlave {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Waiting state slave reach on %s", server.URL)
			return nil
		}
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Wait state slave timeout on %s", server.URL)
	return errors.New("Failed to wait state slave")
}

func (cluster *Cluster) WaitDatabaseFailed(server *ServerMonitor) error {
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Waiting state failed on %s", server.URL)
	exitloop := 0
	ticker := time.NewTicker(time.Millisecond * time.Duration(cluster.Conf.MonitoringTicker*1000))
	defer ticker.Stop()
	for int64(exitloop) < cluster.Conf.MonitorWaitRetry {
		<-ticker.C

		exitloop++

		// read by URL at each tick, like WaitDatabaseReplica (#2228): the monitor may
		// have replaced the server object since the wait started
		s := cluster.GetServerFromURL(server.URL)
		if s == nil {
			s = server
		}
		if s.IsInStateFailed() {
			exitloop = 9999999
		} else {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Waiting state failed on %s %d current state:%s", server.URL, exitloop, s.State)
		}
	}
	if exitloop == 9999999 {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Waiting state failed reach on %s", server.URL)
	} else {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Wait state failed timeout on %s", server.URL)
		return errors.New("Failed to wait state failed")
	}
	return nil
}

func (cluster *Cluster) WaitBootstrapDiscovery() error {
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Waiting Bootstrap and discovery")
	exitloop := 0
	ticker := time.NewTicker(time.Millisecond * time.Duration(cluster.Conf.MonitoringTicker*1000))
	for int64(exitloop) < cluster.Conf.MonitorWaitRetry {
		<-ticker.C
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Waiting Bootstrap and discovery")
		exitloop++
		if cluster.StateMachine.IsDiscovered() {
			exitloop = 9999999
		}
	}
	if exitloop == 9999999 {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Cluster is bootstraped and discovered")
	} else {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Bootstrap timeout")
		return errors.New("Failed Bootstrap timeout")
	}
	return nil
}

func (cluster *Cluster) waitMasterDiscovery() error {
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Waiting Master Found")
	exitloop := 0
	ticker := time.NewTicker(time.Millisecond * time.Duration(cluster.Conf.MonitoringTicker*1000))
	for int64(exitloop) < cluster.Conf.MonitorWaitRetry {
		<-ticker.C
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Waiting Master Found")
		exitloop++
		if cluster.GetMaster() != nil {
			exitloop = 9999999
		}
	}
	if exitloop == 9999999 {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Master founded")
	} else {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Master found timeout")
		return errors.New("Failed Master search timeout")
	}
	return nil
}

func (cluster *Cluster) AllDatabaseCanConn() bool {
	return len(cluster.unconnectedDatabases()) == 0
}

// unconnectedDatabases lists the servers the monitor holds no connection pool to: the pool is made
// at the first answer of a server and kept for the life of its monitor, so these are the servers
// that never answered since the monitor started (a new cluster, a server added, a restart or a
// reload of replication-manager).
func (cluster *Cluster) unconnectedDatabases() []string {
	var urls []string
	for _, s := range cluster.Servers {
		if s.Conn == nil {
			urls = append(urls, s.URL)
		}
	}
	return urls
}

func (cluster *Cluster) WaitDatabaseCanConn() error {
	exitloop := 0
	ticker := time.NewTicker(time.Millisecond * time.Duration(cluster.Conf.MonitoringTicker*1000))

	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Waiting for cluster to start")
	for int64(exitloop) < cluster.Conf.MonitorWaitRetry {
		<-ticker.C
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Waiting for cluster to start")
		exitloop++
		// if cluster.AllDatabaseCanConn() && cluster.HasAllDbUp() { // HasAllDbUp is topology dependent
		if cluster.AllDatabaseCanConn() {
			exitloop = 9999999
		}
	}
	if exitloop == 9999999 {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "All databases can connect")
	} else {
		// the servers waited for are named: the provisioning's state says which did not answer (#2642)
		left := strings.Join(cluster.unconnectedDatabases(), ", ")
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Timeout waiting for database to be connected: %s", left)
		return fmt.Errorf("Connections to databases failure: %s did not answer within %d monitoring ticks", left, cluster.Conf.MonitorWaitRetry)
	}
	return nil
}

func (cluster *Cluster) WaitAlertDisable() {
	time.Sleep(time.Duration(cluster.Conf.SchedulerAlertDisableTime) * time.Second)
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "Alerting is enabled from scheduler")
	cluster.IsAlertDisable = false
}
