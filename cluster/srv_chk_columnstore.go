// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/signal18/replication-manager/plugins/monitors/rdbms"
)

// columnstoreProbeTimeout bounds the ColumnStore probe (a stuck engine never holds the tick long).
const columnstoreProbeTimeout = 10 * time.Second

// columnstoreProbeTable is the ColumnStore table the probe reads: the first by name in the server's
// table dictionary (the schema monitor's), "" when it knows none (then nothing is probed: an
// engine without a table serves nothing to fail).
func (server *ServerMonitor) columnstoreProbeTable() (string, string) {
	if server.DictTables == nil {
		return "", ""
	}
	var names []string
	byName := map[string][2]string{}
	for k, t := range server.DictTables.ToNewMap() {
		if t != nil && strings.EqualFold(t.Engine, "Columnstore") {
			names = append(names, k)
			byName[k] = [2]string{t.TableSchema, t.TableName}
		}
	}
	if len(names) == 0 {
		return "", ""
	}
	sort.Strings(names)
	p := byName[names[0]]
	return p[0], p[1]
}

// checkColumnstoreEngine probes ColumnStore on a server that has it loaded (every 60 ticks) and
// keeps the result: the probe is a read of one row of one of its ColumnStore tables, the path every
// ColumnStore query takes. A test child's PrimProc died (SIGSEGV) and every ColumnStore query failed
// with MCS-2033 for minutes while replication-manager showed nothing.
// The engine Refresh (plugins/monitors/rdbms) probes it with the plugins, on a server whose
// ColumnStore plugin is active and whose dictionary knows a ColumnStore table (probe not done:
// nothing to probe). ERR00142 (HA domain, server level, ERROR: the engine serves no query) is the
// engine's check (rdbms.ChecksColumnstore), opened every tick while the last probe failed; it
// closes when the probe answers again. Nothing is restarted by replication-manager: the operator
// restarts the database (its ColumnStore with it).
func (server *ServerMonitor) checkColumnstoreEngine(probe rdbms.Read[string]) {
	if !probe.Done {
		server.ColumnstoreDown = ""
		return
	}
	if why := rdbms.ColumnstoreDownReason(probe.Err); why != "" {
		server.ColumnstoreDown = fmt.Sprintf("%s (%s)", why, probe.Value)
		return
	}
	server.ColumnstoreDown = ""
}
