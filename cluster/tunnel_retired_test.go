// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/signal18/replication-manager/config"
)

// The SSH tunnel is retired: a config that still sets monitoring-tunnel-host connects to the
// server itself, never to a local forward, and starts nothing.
func TestRetiredTunnelHostIgnoredByDSN(t *testing.T) {
	c := &Cluster{Name: "c1", Conf: &config.Config{Timeout: 2, ReadTimeout: 2, TunnelHost: "bastion:22",
		TunnelCredential: "tunnel:secret", TunnelKeyPath: "/nonexistent/id_rsa"}}
	s := &ServerMonitor{URL: "db1:3306", Host: "db1", Port: "3306", User: "u", Pass: "p", ClusterGroup: c, TLSConfigUsed: ConstTLSCurrentConfig}
	c.Servers = []*ServerMonitor{s}
	s.SetDSN()
	if !strings.Contains(s.DSN, "tcp(db1:3306)") || strings.Contains(s.DSN, "127.0.0.1") {
		t.Fatalf("DSN with the retired tunnel set = %q, want the server address", s.DSN)
	}
	s.Release() // nothing to close, never blocks
}

// What the tunnel path was made of is gone, and no file of the monitor or proxy connection
// path stops the process: an SSH or dial error there used to call log.Fatalln (F2).
func TestRetiredTunnelCodeGone(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	// and the proxies moved under plugins/proxies
	moved, err := filepath.Glob("../plugins/proxies/*/*.go")
	if err != nil {
		t.Fatal(err)
	}
	files = append(files, moved...)
	gone := regexp.MustCompile(`\.Tunnel\(\)|TunnelPort|TunnelWritePort|tunnelListener|Conf\.Tunnel(Host|KeyPath|Credential)`)
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if m := gone.Find(b); m != nil {
			t.Errorf("%s still uses the retired tunnel: %s", f, m)
		}
	}
	if _, err := os.Stat("tunnel.go"); err == nil {
		t.Error("tunnel.go is back")
	}
	exits := regexp.MustCompile(`log\.Fatal|os\.Exit\(`)
	for _, f := range []string{"srv.go", "srv_set.go", "srv_release.go", "srv_monitor_port.go", "prx.go", "prx_get.go", "../plugins/proxies/maxscale/maxscale.go"} {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if m := exits.Find(b); m != nil {
			t.Errorf("%s stops the process (%s): the monitor must survive a connection error", f, m)
		}
	}
}
