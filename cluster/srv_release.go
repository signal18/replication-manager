// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"time"

	"github.com/hpcloud/tail"
	"github.com/signal18/replication-manager/config"
)

// logTailerStopTimeout bounds the wait for one tailer to end. A stop never holds its
// caller (a cluster delete, a topology rebuild under the cluster lock) longer than this.
var logTailerStopTimeout = 5 * time.Second

// stopLogTailer ends one tailer and, with it, the watcher reading its Lines channel.
// The tail library sends each line on an unbuffered channel without watching for its
// own stop, so a tailer whose reader is gone would never end: the channel is drained
// until the library closes it, and the wait is bounded.
//
// Cleanup (the inotify watch release) is deliberately not called: the tail goroutine
// releases its own watch when it ends, and the shared inotify tracker counts watches
// per file name, so a second release would steal the watch of the new tailer that the
// next monitor of the same host opens on the same file.
func stopLogTailer(t *tail.Tail) {
	if t == nil {
		return
	}
	t.Kill(nil)
	go func() {
		for range t.Lines {
		}
	}()
	select {
	case <-t.Dead():
	case <-time.After(logTailerStopTimeout):
	}
}

// StopLogTailers stops the four fetched-DB-log tailers and their watchers, and clears
// the fields so a later stop or restart has nothing left to stop.
func (server *ServerMonitor) StopLogTailers() {
	server.logTailersMu.Lock()
	tailers := []*tail.Tail{server.ErrorLogTailer, server.SlowLogTailer, server.AuditLogTailer, server.SqlErrorLogTailer}
	server.ErrorLogTailer, server.SlowLogTailer, server.AuditLogTailer, server.SqlErrorLogTailer = nil, nil, nil, nil
	server.logTailersMu.Unlock()
	for _, t := range tailers {
		stopLogTailer(t)
	}
}

// Release stops every goroutine the monitor started for its own life (the log tailers
// and their watchers, the SSH tunnel) and releases the binlog event stream it leases on
// the primary. It is called when the monitor leaves its cluster: the cluster is deleted
// or stopped, the topology is rebuilt (new monitors replace the old ones), the server is
// removed. The database connection is left alone: other code may still hold this
// monitor for a moment, and the pool closes with the process or the garbage collector.
// Release is idempotent; once it has run, the tailers are never started again.
func (server *ServerMonitor) Release() {
	if server == nil || !server.released.CompareAndSwap(false, true) {
		return
	}
	server.StopLogTailers()
	server.CloseBinlogEventSyncer()
	server.closeTunnel()
}

// closeTunnel closes the local listener of the SSH tunnel, which ends Tunnel's accept loop.
func (server *ServerMonitor) closeTunnel() {
	server.logTailersMu.Lock()
	l := server.tunnelListener
	server.tunnelListener = nil
	server.logTailersMu.Unlock()
	if l != nil {
		l.Close()
	}
}

// releaseServerMonitors releases the monitors dropped from the cluster's server list.
// A monitor owned by another cluster (a child's server added to the parent's list) was
// created by this cluster, so its goroutines are this cluster's to stop.
func (cluster *Cluster) releaseServerMonitors(servers []*ServerMonitor) {
	for _, s := range servers {
		if s != nil {
			s.Release()
		}
	}
}

// releaseProxyMonitor stops what a proxy monitor runs in the background: the
// internal MyProxy listener and its accept loop.
func releaseProxyMonitor(pr DatabaseProxy) {
	if mp, ok := pr.(*MyProxyProxy); ok && mp.InternalProxy != nil {
		mp.InternalProxy.Close()
		mp.InternalProxy = nil
	}
}

// releaseMonitors stops the background goroutines of every server and proxy monitor of
// the cluster: the last step of a cluster delete or stop. Without it each deleted
// cluster left four log tailers, four watchers and their inotify goroutines per server
// running for the life of the process (T18).
func (cluster *Cluster) releaseMonitors() {
	// read without the cluster lock: a stop must never wait on a lock a stuck goroutine
	// holds (F2); the monitor loop has exited, nothing rebuilds the lists any more
	servers := append([]*ServerMonitor(nil), cluster.Servers...)
	proxies := append([]DatabaseProxy(nil), cluster.Proxies...)
	cluster.releaseServerMonitors(servers)
	for _, pr := range proxies {
		releaseProxyMonitor(pr)
	}
	// the cluster's action registry (running actions, failed and refused members) goes too
	actionRegistries.Delete(cluster)
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlDbg, "Released %d server and %d proxy monitors of %s", len(servers), len(proxies), cluster.Name)
}
