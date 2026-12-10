// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/dbhelper"
	"github.com/signal18/replication-manager/utils/state"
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

// columnstoreDownReason is the reason a probe error means ColumnStore cannot serve queries (its
// PrimProc gone, its system catalog unreachable), "" for any other error (the table dropped since
// the dictionary was read, a timeout of a busy server).
func columnstoreDownReason(err error) string {
	var me *mysql.MySQLError
	if err == nil || !errors.As(err, &me) {
		return ""
	}
	// ER_INTERNAL_ERROR: ColumnStore's own errors, the engine's message kept
	if me.Number == 1815 {
		return me.Message
	}
	return ""
}

// checkColumnstoreEngine probes ColumnStore on a server that has it loaded (every 60 ticks) and
// keeps the result: the probe is a read of one row of one of its ColumnStore tables, the path every
// ColumnStore query takes. A test child's PrimProc died (SIGSEGV) and every ColumnStore query failed
// with MCS-2033 for minutes while replication-manager showed nothing.
func (server *ServerMonitor) checkColumnstoreEngine() {
	if server.DBVersion == nil || server.DBVersion.IsPostgreSQL() || !server.HasInstallPlugin("Columnstore") {
		server.ColumnstoreDown = ""
		return
	}
	schema, table := server.columnstoreProbeTable()
	if table == "" {
		server.ColumnstoreDown = ""
		return
	}
	q, err := dbhelper.ColumnstoreProbe(server.Conn, server.DBVersion, schema, table, columnstoreProbeTimeout)
	if why := columnstoreDownReason(err); why != "" {
		server.ColumnstoreDown = fmt.Sprintf("%s (%s)", why, q)
		return
	}
	server.ColumnstoreDown = ""
}

// setColumnstoreDownState opens ERR00142 (HA domain, server level, ERROR: the engine serves no
// query) while the last probe failed; it closes when the probe answers again. Nothing is restarted
// by replication-manager: the operator restarts the database (its ColumnStore with it).
func (server *ServerMonitor) setColumnstoreDownState() {
	if server.ColumnstoreDown == "" {
		return
	}
	cluster := server.ClusterGroup
	cluster.SetState("ERR00142", state.State{ErrType: config.LvlErr, ErrDesc: fmt.Sprintf(clusterError["ERR00142"], server.URL, server.ColumnstoreDown), ErrFrom: "MON", ServerUrl: server.URL})
}
