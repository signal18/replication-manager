// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"testing"

	"github.com/signal18/replication-manager/config"
)

// #2544: the ProxySQL bootstrap writes nothing on a standby, and it runs once, at the first monitoring
// pass. A cluster that becomes Active later (a restart as standby, the active lost) has it due, and the
// next monitoring pass runs it (tickBody, initProxySQL). Only a promotion makes it due.
func TestProxySQLBootstrapDueOnPromotion(t *testing.T) {
	c := &Cluster{Name: "c", Conf: &config.Config{}, Status: ConstMonitorStandby}
	if c.proxysqlBootstrapDue.Load() {
		t.Fatal("a new cluster has no bootstrap due")
	}
	c.SetActiveStatus(ConstMonitorStandby)
	if c.proxysqlBootstrapDue.Load() {
		t.Fatal("standby to standby: no bootstrap due")
	}
	c.SetActiveStatus(ConstMonitorActif)
	if !c.proxysqlBootstrapDue.Load() {
		t.Fatal("standby to active: the bootstrap is due")
	}
	c.proxysqlBootstrapDue.Store(false) // the pass ran it
	c.SetActiveStatus(ConstMonitorActif)
	if c.proxysqlBootstrapDue.Load() {
		t.Fatal("active to active: no bootstrap due")
	}
	c.SetActiveStatus(ConstMonitorStandby)
	if c.proxysqlBootstrapDue.Load() {
		t.Fatal("active to standby: no bootstrap due")
	}
	c.SetActiveStatus(ConstMonitorActif)
	if !c.proxysqlBootstrapDue.Load() {
		t.Fatal("every promotion makes it due again")
	}
}
