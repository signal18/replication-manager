// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"fmt"
	"strings"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/state"
)

// A replica whose filters differ from its master's is refused by the election
// (check-replication-filters, check-binlog-filters: isFailoverCandidate's own comparisons,
// IsEqualReplicationFilters and IsEqualBinlogFilters). The refusal was a log line of each election;
// it is a state (F7), set every tick on the replica it concerns, and its reason is on the server
// (FiltersDiffer) for the GUI's Filters block.

// checkFilters sets FiltersDiffer (which filters differ from the master's, "" none) and, when the
// check of those filters is on, WARN0374: the replica is not a failover candidate.
func (server *ServerMonitor) checkFilters() {
	cluster := server.ClusterGroup
	m := cluster.GetMaster()
	if m == nil || m == server || !server.IsSlave || server.DBVersion.IsPostgreSQL() {
		server.FiltersDiffer = ""
		return
	}
	var differ, refused []string
	if !cluster.IsEqualReplicationFilters(m, server) {
		differ = append(differ, "replication filters (replicate_*)")
		if cluster.Conf.CheckReplFilter {
			refused = append(refused, "replication filters (check-replication-filters)")
		}
	}
	if same, _ := cluster.IsEqualBinlogFilters(m, server); !same {
		differ = append(differ, "binlog filters (binlog_do_db, binlog_ignore_db)")
		if cluster.Conf.CheckBinFilter {
			refused = append(refused, "binlog filters (check-binlog-filters)")
		}
	}
	server.FiltersDiffer = strings.Join(differ, ", ")
	if len(refused) == 0 {
		return
	}
	cluster.SetState("WARN0374", state.State{ErrType: config.LvlWarn, ErrDesc: fmt.Sprintf(clusterError["WARN0374"], server.URL, strings.Join(refused, " and "), m.URL), ErrFrom: "TOPO", ServerUrl: server.URL})
}
