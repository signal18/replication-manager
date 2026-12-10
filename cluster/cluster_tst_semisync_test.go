// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"strings"
	"testing"

	"github.com/signal18/replication-manager/config"
)

// A server without a connection (stopped by a previous test) makes the semi-sync switch of the
// regression tests an error naming it, never a nil dereference (the run-test API answered with a
// recovered panic, dev3 08/12).
func TestSemisyncSwitchServerWithoutConnection(t *testing.T) {
	cl := &Cluster{Conf: &config.Config{}}
	cl.Servers = []*ServerMonitor{{URL: "db2:3306", State: stateFailed, ClusterGroup: cl}}
	for _, f := range []func() error{cl.DisableSemisync, cl.EnableSemisync} {
		if err := f(); err == nil || !strings.Contains(err.Error(), "db2:3306") {
			t.Fatalf("want an error naming the server, got %v", err)
		}
	}
}
