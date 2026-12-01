// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import "testing"

// A cluster without a proxy waits for none (test mode's provision).
func TestWaitProxyEqualMasterWithoutProxy(t *testing.T) {
	c := newEnginesBundleCluster("mariadb:12.3.4")
	if err := c.WaitProxyEqualMaster(); err != nil {
		t.Fatal(err)
	}
}
