// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"context"
	"fmt"
	"github.com/signal18/replication-manager/cluster/configurator"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/dbhelper"
	"github.com/signal18/replication-manager/utils/state"
)

// The shared fronts of the destination tables several indexes fill (CDC_S3_STREAM.md, "Several
// streams into one destination table"): each index with a slice fills <table>_s<slice> through its
// own plugin, versions and switches; replication-manager makes the front <table> on the child's
// master, a Spider table partitioned RANGE COLUMNS(cdc_source) whose partition of each slice reads
// that slice's table by name. A slice's switch renames its own table and changes nothing of the
// front; the front is made again only when the slices it should read differ from those its
// definition reads (a slice added, its table made by its first build; a slice removed).

// sharedFrontEvery: how often the shared fronts are checked
const sharedFrontEvery = 15 * time.Second

// sharedFrontLockWait: how long the maker waits for the front's named lock (another maker: an S3
// slice's repoint)
const sharedFrontLockWait = 10

// sharedFrontGroup is a destination table several sliced indexes fill.
type sharedFrontGroup struct {
	schema, table string
	slices        []config.ReplicationPluginIndex // by slice
}

// sharedFrontGroups are the destination tables of the sliced indexes, by schema.table.
func sharedFrontGroups(indexes []config.ReplicationPluginIndex) []sharedFrontGroup {
	by := map[string]*sharedFrontGroup{}
	var keys []string
	for _, e := range indexes {
		if e.Slice <= 0 || e.TableMode() {
			continue
		}
		k := strings.ToLower(e.SlaveSchema + "." + e.SlaveTable)
		g := by[k]
		if g == nil {
			g = &sharedFrontGroup{schema: e.SlaveSchema, table: e.SlaveTable}
			by[k] = g
			keys = append(keys, k)
		}
		g.slices = append(g.slices, e)
	}
	slices.Sort(keys)
	out := make([]sharedFrontGroup, 0, len(keys))
	for _, k := range keys {
		g := by[k]
		slices.SortFunc(g.slices, func(a, b config.ReplicationPluginIndex) int { return a.Slice - b.Slice })
		out = append(out, *g)
	}
	return out
}

// frontKeys is the count of connection keys a front of n slices reads through: one per slice, at
// most dbu (the server's DBU, 1 when unknown).
func frontKeys(n, dbu int) int {
	return max(1, min(n, max(dbu, 1)))
}

// syncSharedFronts makes the shared front of each table several sliced indexes fill, at most every
// sharedFrontEvery, on the child's master. A failure is the state WARN0379, with its reason.
func (cluster *Cluster) syncSharedFronts() {
	if time.Since(cluster.sharedFrontAt) >= sharedFrontEvery {
		cluster.sharedFrontAt = time.Now()
		why := map[string]string{}
		if groups := sharedFrontGroups(cluster.Conf.ReplicationPluginIndexList()); len(groups) > 0 {
			if m := cluster.GetMaster(); m != nil && m.Conn != nil && !m.IsDown() { // else the master's own state says why
				spider := ""
				if !m.IsPostgreSQLHost() { // a PostgreSQL target's front is a view
					spider = cluster.ensureFrontSpider(m)
				}
				for _, g := range groups {
					if spider != "" {
						why[g.schema+"."+g.table] = spider
						continue
					}
					if w := cluster.syncSharedFront(m.Conn, g); w != "" {
						why[g.schema+"."+g.table] = w
					}
				}
			}
		}
		cluster.sharedFrontWhy = why
	}
	// the state held between two checks (a tick's states are set again each tick)
	for t, w := range cluster.sharedFrontWhy {
		cluster.SetState("WARN0379", state.State{ErrType: config.LvlWarn, ErrDesc: fmt.Sprintf(clusterError["WARN0379"], t, cluster.Name, w), ErrFrom: "REPL"})
	}
}

// ensureFrontSpider: the Spider engine active on the child's master for the shared fronts. Its db
// tag (added with the sliced index, PutReplicationPluginIndex) loads it through the tag's own
// dynamic statements (INSTALL SONAME and its settings: the tag's mariadb_command, as AddDBTag runs
// it), run here when the master does not have it active; "" active, else why not.
func (cluster *Cluster) ensureFrontSpider(m *ServerMonitor) string {
	if m.HasInstallPlugin("SPIDER") {
		return ""
	}
	// the monitor's plugin list is refreshed now and then: the server asked (a loaded Spider was
	// loaded again every check)
	if c, err := m.Conn.Connx(context.Background()); err == nil {
		st, _, err := dbhelper.GetPluginStatusConn(context.Background(), c, "SPIDER", m.DBVersion)
		c.Close()
		if err == nil && st == dbhelper.PluginActive {
			return ""
		}
	}
	if !cluster.Configurator.HaveTag(configurator.TypeDB, "spider") {
		return "the Spider engine is not loaded on the child and its db tag spider is not set: put the sliced index again (it adds the tag)"
	}
	if !m.IsMariaDB() {
		return "the Spider engine is MariaDB's: the child's master is not MariaDB"
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Shared fronts of %s: loading the Spider engine on %s (the db tag spider's statements)", cluster.Name, m.URL)
	if err, _ := m.ExecScriptSQL(strings.Split(m.GetDatabaseDynamicConfig("spider", "mariadb_command"), ";")); err != nil {
		return fmt.Sprintf("the Spider engine could not be loaded on %s: %v", m.URL, err)
	}
	return "" // loaded now; the master's plugin list says so at its next refresh
}

// syncSharedFront makes the shared front of g when its slices' tables differ from those its
// definition reads; "" done or nothing to do, else why not.
func (cluster *Cluster) syncSharedFront(db *sqlx.DB, g sharedFrontGroup) string {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	conn, err := db.Connx(ctx)
	if err != nil {
		return err.Error()
	}
	defer conn.Close()
	if dbhelper.IsPostgresConn(conn) {
		// a PostgreSQL target: a view UNION ALL of the slices' tables (PostgreSQL appends them,
		// never materializes), made again when a slice is added or removed
		var tables []string
		for _, e := range g.slices {
			ok, q, err := dbhelper.TableExists(ctx, conn, g.schema, e.SliceTable())
			if err != nil {
				return fmt.Sprintf("%v (%s)", err, q)
			}
			if ok {
				tables = append(tables, e.SliceTable())
			}
		}
		if len(tables) == 0 {
			return ""
		}
		made, q, err := dbhelper.SyncSharedFrontViewPostgres(ctx, conn, g.schema, g.table, tables)
		if err != nil {
			return fmt.Sprintf("%v (%s)", err, q)
		}
		if made {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Shared front %s.%s of %s: %s", g.schema, g.table, cluster.Name, q)
		}
		return ""
	}
	// the slices whose table exists (made by its first build): a partition reading a missing table
	// makes the whole front fail
	var want []dbhelper.FrontSlice
	column, like := "", ""
	for _, e := range g.slices {
		ok, q, err := dbhelper.TableExists(ctx, conn, g.schema, e.SliceTable())
		if err != nil {
			return fmt.Sprintf("%v (%s)", err, q)
		}
		if !ok {
			continue
		}
		// an S3 slice's table is its plugin's Spider front: its S3 tables read directly
		fs, col, q, err := dbhelper.FrontSliceOf(ctx, conn, g.schema, e.SliceTable(), e.Slice)
		if err != nil {
			return fmt.Sprintf("%v (%s)", err, q)
		}
		if len(fs.Parts) > 0 {
			if column != "" && !strings.EqualFold(column, col) {
				return fmt.Sprintf("its S3 slices are partitioned on %s and %s: one partition column for one table", column, col)
			}
			column = col
		} else if like == "" {
			like = e.SliceTable() // a table of rows: the front's columns from it
		}
		want = append(want, fs)
	}
	if len(want) == 0 {
		return ""
	}
	if like == "" {
		like = g.slices[0].SliceTable()
		for _, e := range g.slices {
			if e.Slice == want[0].Slice {
				like = e.SliceTable()
			}
		}
	}
	keys := frontKeys(dbhelper.FrontPartitionCount(want), cluster.GetProvDbuFromConfigPerNode())
	dbhelper.AssignFrontServers(g.schema, want, keys)
	exists, q, err := dbhelper.TableExists(ctx, conn, g.schema, g.table)
	if err != nil {
		return fmt.Sprintf("%v (%s)", err, q)
	}
	if exists {
		spider, q, err := dbhelper.IsSpiderTable(ctx, conn, g.schema, g.table)
		if err != nil {
			return fmt.Sprintf("%v (%s)", err, q)
		}
		if !spider {
			// never dropped (F1): an index that filled the table alone before its slices
			return fmt.Sprintf("%s.%s exists and is not a shared front (a table an index filled alone before the slices): it is never dropped, rename or drop it and the front is made", g.schema, g.table)
		}
		d, q, err := dbhelper.GetSpiderDefinition(ctx, conn, g.schema, g.table)
		if err != nil {
			return fmt.Sprintf("%v (%s)", err, q)
		}
		if dbhelper.EqualFrontSlices(dbhelper.SharedFrontSlices(d), want) {
			return ""
		}
	}
	lock := dbhelper.SharedFrontLockName(g.schema, g.table)
	got, q, err := dbhelper.GetNamedLock(ctx, conn, lock, sharedFrontLockWait)
	if err != nil {
		return fmt.Sprintf("%v (%s)", err, q)
	}
	if !got {
		return fmt.Sprintf("its named lock %s is held by another session (an S3 slice's repoint): made at the next pass", lock)
	}
	defer dbhelper.ReleaseNamedLock(ctx, conn, lock)
	// the connection keys: one account and Spider server each (their passwords drawn on the
	// target, never logged: F10)
	if _, q, err := dbhelper.EnsureSpiderLinkKeys(ctx, conn, g.schema, keys); err != nil {
		return fmt.Sprintf("the Spider link: %v (%s)", err, q)
	}
	// exact results from every Spider front (a wrong SUM, wrong group keys on 12.3.4)
	if q, err := dbhelper.SpiderFrontGlobals(ctx, conn); err != nil {
		return fmt.Sprintf("%v (%s)", err, q)
	}
	ddl, q, err := dbhelper.GetTableDefinition(ctx, conn, g.schema, like)
	if err != nil {
		return fmt.Sprintf("%v (%s)", err, q)
	}
	body, err := dbhelper.TableBodyOfDefinition(ddl)
	if err != nil {
		return fmt.Sprintf("%s.%s: %v", g.schema, like, err)
	}
	stmts, err := dbhelper.SharedFrontStatements(g.schema, g.table, g.table+"_fnew", g.table+"_fold", body, dbhelper.PrimaryKeyOfDefinition(ddl), column, want, exists)
	if err != nil {
		return err.Error()
	}
	for _, s := range stmts {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Shared front %s.%s of %s: %s", g.schema, g.table, cluster.Name, s)
		if _, err := conn.ExecContext(ctx, s); err != nil {
			return fmt.Sprintf("%v (%s)", err, s)
		}
	}
	return ""
}

// maxSpiderLinkKeys: the most connection keys a schema's Spider link may have (the DBU of a node)
const maxSpiderLinkKeys = 256

// RotateSpiderLinks gives every connection key of the Spider links of the child's index schemas
// a new password, on its master (dbhelper.RotateSpiderLink: under the named lock of each front
// reading through the key, the account and server made again, then those fronts flushed: none keeps
// the old password). Each rotation is logged (its statements redacted, F10); the keys rotated
// are returned (schema: servers).
func (cluster *Cluster) RotateSpiderLinks() (map[string][]string, error) {
	m := cluster.GetMaster()
	if m == nil || m.Conn == nil || m.IsDown() {
		return nil, fmt.Errorf("cluster %s has no master to rotate its Spider links on", cluster.Name)
	}
	if m.IsPostgreSQLHost() {
		return nil, fmt.Errorf("a PostgreSQL target has no Spider link")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	conn, err := m.Conn.Connx(ctx)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	schemas := map[string]bool{}
	for _, e := range cluster.Conf.ReplicationPluginIndexList() {
		if e.SlaveSchema != "" {
			schemas[e.SlaveSchema] = true
		}
	}
	out := map[string][]string{}
	for _, schema := range slices.Sorted(maps.Keys(schemas)) {
		for k := 0; k < maxSpiderLinkKeys; k++ {
			ran, err := dbhelper.RotateSpiderLink(ctx, conn, schema, k, sharedFrontLockWait)
			if err != nil {
				return out, fmt.Errorf("the Spider link %s: %w (%s)", dbhelper.SpiderLinkKeyName(schema, k), err, strings.Join(ran, "; "))
			}
			if len(ran) == 0 {
				break // no such key: the keys are numbered from 0
			}
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Spider link %s of %s rotated: %s", dbhelper.SpiderLinkKeyName(schema, k), cluster.Name, strings.Join(ran, "; "))
			out[schema] = append(out[schema], dbhelper.SpiderLinkKeyName(schema, k))
		}
	}
	return out, nil
}
