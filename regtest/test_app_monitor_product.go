// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package regtest

import (
	"bufio"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/signal18/replication-manager/cluster"
	"github.com/signal18/replication-manager/config"
)

// TestAppMonitorProduct: a monitor-only app in app-monitor-mode redis, through the real monitoring
// loop (MONITOR_PLUGIN.md, "Apps behind the Monitor interface"):
//  1. on a server that answers INFO, the app settles on AppRunning with its product status (flavor,
//     version, role primary with one replica link) and the config finding APPERR017 (no maxmemory);
//  2. when the server stops answering, the app goes Failed with APPERR013 (the product check is
//     the app's check: one state);
//  3. when it answers again, the app comes back to AppRunning and APPERR013 closes;
//  4. monitor-app-product off: the app is probed on its port, its product status goes away.
//
// The server is a listener of this process on 127.0.0.1 speaking the few RESP replies the plugin
// reads. Nothing is deployed. A real Valkey/Memcached is exercised on the dev instances, where the
// apps are provisioned from their templates.
func (regtest *RegTest) TestAppMonitorProduct(cl *cluster.Cluster, conf string, test *cluster.Test) bool {
	logf := func(level, format string, args ...interface{}) {
		cl.LogModulePrintf(cl.Conf.Verbose, config.ConstLogModGeneral, level, format, args...)
	}
	const info = "# Server\r\nredis_version:7.2.4\r\nvalkey_version:8.1.0\r\n# Memory\r\nused_memory:1048576\r\nmaxmemory:0\r\nmaxmemory_policy:noeviction\r\n# Persistence\r\nrdb_last_bgsave_status:ok\r\naof_enabled:0\r\n# Replication\r\nrole:master\r\nconnected_slaves:1\r\nslave0:ip=10.0.0.2,port=6379,state=online,offset=90,lag=0\r\nmaster_repl_offset:100\r\n"

	var down atomic.Bool
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		logf(config.LvlErr, "TEST app-monitor-product: FAIL could not start the server: %s", err)
		return false
	}
	var conns sync.WaitGroup
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			conns.Add(1)
			go func(c net.Conn) {
				defer conns.Done()
				defer c.Close()
				if down.Load() {
					return // accepted and closed: the INFO read fails
				}
				r := bufio.NewReader(c)
				for {
					line, err := r.ReadString('\n')
					if err != nil {
						return
					}
					if !strings.HasPrefix(line, "*") {
						continue
					}
					n, _ := strconv.Atoi(strings.TrimSpace(line[1:]))
					cmd := ""
					for i := 0; i < n; i++ {
						r.ReadString('\n')
						a, _ := r.ReadString('\n')
						if i == 0 {
							cmd = strings.ToUpper(strings.TrimSpace(a))
						}
					}
					if cmd == "INFO" {
						c.Write([]byte("$" + strconv.Itoa(len(info)) + "\r\n" + info + "\r\n"))
					} else {
						c.Write([]byte("+OK\r\n"))
					}
				}
			}(c)
		}
	}()
	host := "127.0.0.1"
	port := strconv.Itoa(ln.Addr().(*net.TCPAddr).Port)

	var app *cluster.App
	defer func() {
		cl.Conf.MonitorAppProduct = true
		if app != nil {
			if err := cl.RemoveAppMonitor(app.GetHost(), app.GetPort()); err != nil {
				logf(config.LvlWarn, "TEST app-monitor-product: teardown: RemoveAppMonitor failed: %s", err)
			}
		}
		ln.Close()
		conns.Wait()
	}()
	cl.Conf.MonitorAppProduct = true

	if err := cl.AddSeededApp(host, port, "", "", true); err != nil {
		logf(config.LvlErr, "TEST app-monitor-product: FAIL adding a monitor-only app: %s", err)
		return false
	}
	app = cl.GetAppByConfig(&config.AppConfig{AppHost: host, AppPort: port})
	if app == nil {
		logf(config.LvlErr, "TEST app-monitor-product: FAIL the added app is not in the cluster")
		return false
	}
	for k, v := range map[string]string{"app-monitor-mode": "redis", "app-monitor-interval": "1"} {
		if err := app.SetSetting(k, v); err != nil {
			logf(config.LvlErr, "TEST app-monitor-product: FAIL setting %s: %s", k, err)
			return false
		}
	}

	tick := time.Duration(cl.Conf.MonitoringTicker) * time.Second
	if tick <= 0 {
		tick = 2 * time.Second
	}
	threshold := cl.Conf.AppErrorDebounceThreshold
	if threshold <= 0 {
		threshold = 3
	}
	wait := time.Duration(threshold+3)*(tick+time.Duration(cl.Conf.Timeout)*time.Second) + 30*time.Second
	waitFor := func(cond func() bool) bool { return proxyReadBackendWaitFor(wait, cond) }
	hasErr := func(key string) bool {
		app.Lock()
		defer app.Unlock()
		_, ok := app.ErrState[key]
		return ok
	}

	if !waitFor(func() bool {
		st := app.GetProductStatus()
		return app.GetState() == appStateRunningForTest && st != nil && st.Version == "8.1.0"
	}) {
		logf(config.LvlErr, "TEST app-monitor-product: FAIL the app did not settle on %s with its product status within %s, got %s %+v", appStateRunningForTest, wait, app.GetState(), app.GetProductStatus())
		return false
	}
	st := app.GetProductStatus()
	if st.Flavor != "valkey" || app.Role() != cluster.MonitorRolePrimary || len(st.Links) != 1 || st.Links[0].OffsetLag != 10 || app.Kind() != cluster.MonitorKindApp {
		logf(config.LvlErr, "TEST app-monitor-product: FAIL product status: kind %s role %s %+v", app.Kind(), app.Role(), st)
		return false
	}
	// the finding becomes a state after the debounce (appErrorDebounceThreshold consecutive checks):
	// wait for it as for the status
	if !waitFor(func() bool { return hasErr(cluster.ErrAppProductNoMaxMemory) }) {
		logf(config.LvlErr, "TEST app-monitor-product: FAIL no maxmemory did not open %s", cluster.ErrAppProductNoMaxMemory)
		return false
	}
	logf("TEST", "app-monitor-product: answering server -> %s, valkey 8.1.0 primary, 1 replica link, %s -- OK", appStateRunningForTest, cluster.ErrAppProductNoMaxMemory)

	down.Store(true)
	if !waitFor(func() bool { return app.GetState() == "Failed" && hasErr(cluster.ErrAppProductCheck) }) {
		logf(config.LvlErr, "TEST app-monitor-product: FAIL a server that stopped answering did not open Failed with %s within %s, got %s", cluster.ErrAppProductCheck, wait, app.GetState())
		return false
	}
	if hasErr(cluster.ErrAppProductNoMaxMemory) {
		logf(config.LvlErr, "TEST app-monitor-product: FAIL the findings of an unread product must close")
		return false
	}
	logf("TEST", "app-monitor-product: server not answering -> Failed with %s -- OK", cluster.ErrAppProductCheck)

	down.Store(false)
	if !waitFor(func() bool { return app.GetState() == appStateRunningForTest && !hasErr(cluster.ErrAppProductCheck) }) {
		logf(config.LvlErr, "TEST app-monitor-product: FAIL the app did not recover to %s within %s, got %s", appStateRunningForTest, wait, app.GetState())
		return false
	}
	logf("TEST", "app-monitor-product: server answering again -> %s, %s closed -- OK", appStateRunningForTest, cluster.ErrAppProductCheck)

	cl.Conf.MonitorAppProduct = false
	if !waitFor(func() bool { return app.GetProductStatus() == nil && app.GetState() == appStateRunningForTest }) {
		logf(config.LvlErr, "TEST app-monitor-product: FAIL monitor-app-product off did not fall back to the port probe, status %+v", app.GetProductStatus())
		return false
	}
	logf("TEST", "app-monitor-product: monitor-app-product off -> port probe, no product status -- OK")
	return true
}
