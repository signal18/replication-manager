// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/plugins/replication/wire"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/dbhelper"
	"github.com/signal18/replication-manager/utils/state"
)

// The generated parallel views of the indexes (CDC_S3_STREAM.md, "Generated parallel views of an
// index"): for each view an index names (its option views), replication-manager keeps on the child's
// master the jobs (one GROUP BY per partition of the index's table, each through a connection key
// of its own) and the objects that run them (f_<name>, v_<name>, p_<name>), made again only when
// the definition changes. Run on a goroutine of its own, at most every parallelViewEvery and one at
// a time: the monitor's tick never waits for it (F2). A failure is WARN0380 with its reason.

// parallelViewEvery: how often the views are checked
const parallelViewEvery = 15 * time.Second

// syncParallelViews starts a check of the views when due and none runs, and holds the states of
// the last one.
func (cluster *Cluster) syncParallelViews() {
	if time.Since(cluster.parallelViewAt) >= parallelViewEvery && cluster.parallelViewRunning.CompareAndSwap(false, true) {
		cluster.parallelViewAt = time.Now()
		go func() {
			defer cluster.parallelViewRunning.Store(false)
			why := map[string]string{}
			if m := cluster.GetMaster(); m != nil && m.Conn != nil && !m.IsDown() && !m.IsPostgreSQLHost() {
				for _, e := range cluster.Conf.ReplicationPluginIndexList() {
					if len(e.Views) == 0 || e.TableMode() {
						continue
					}
					if w := cluster.ensureFrontSpider(m); w != "" {
						why[e.Name] = w
						continue
					}
					for v, w := range cluster.syncIndexViews(m.Conn, e) {
						why[e.SlaveSchema+".v_"+v] = w
					}
				}
			}
			cluster.parallelViewWhy.Store(&why)
		}()
	}
	if p := cluster.parallelViewWhy.Load(); p != nil {
		for v, w := range *p {
			cluster.SetState("WARN0380", state.State{ErrType: config.LvlWarn, ErrDesc: fmt.Sprintf(clusterError["WARN0380"], v, cluster.Name, w), ErrFrom: "REPL"})
		}
	}
}

// viewSources are the parts of the index's table e fills that its views' jobs read, one job each:
// a native partitioned table's partitions (PARTITION (p)), an S3 index's per-partition tables (the
// table its front reads now for each partition), else the table whole.
func (cluster *Cluster) viewSources(ctx context.Context, conn *sqlx.Conn, e config.ReplicationPluginIndex) ([]dbhelper.ViewSource, string, error) {
	table := e.SliceTable()
	if cluster.analyticIndexDest(e) == ReplicationPluginMariaDBS3CDC {
		tables, q, err := dbhelper.FrontPartitionTables(ctx, conn, e.SlaveSchema, table)
		if err != nil {
			return nil, q, err
		}
		names := make([]string, 0, len(tables))
		for p := range tables {
			names = append(names, p)
		}
		slices.Sort(names)
		out := make([]dbhelper.ViewSource, len(names))
		for i, p := range names {
			out[i] = dbhelper.ViewSource{Table: tables[p]}
		}
		return out, q, nil
	}
	parts, q, err := dbhelper.GetPartitionNames(ctx, conn, e.SlaveSchema, table)
	if err != nil {
		return nil, q, err
	}
	if len(parts) == 0 {
		return []dbhelper.ViewSource{{Table: table}}, q, nil
	}
	out := make([]dbhelper.ViewSource, len(parts))
	for i, p := range parts {
		out[i] = dbhelper.ViewSource{Table: table, Partition: p}
	}
	return out, q, nil
}

// syncIndexViews keeps the views of index e: their jobs rewritten when the table's partitions
// change, their objects made again when their definition changes; why each one failed, by name.
func (cluster *Cluster) syncIndexViews(db *sqlx.DB, e config.ReplicationPluginIndex) map[string]string {
	why := map[string]string{}
	fail := func(v, format string, a ...any) { why[v] = fmt.Sprintf(format, a...) }
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	conn, err := db.Connx(ctx)
	if err != nil {
		for _, v := range e.Views {
			fail(v.Name, "%v", err)
		}
		return why
	}
	defer conn.Close()
	ok, q, err := dbhelper.TableExists(ctx, conn, e.SlaveSchema, e.SliceTable())
	if err != nil || !ok {
		if err != nil {
			for _, v := range e.Views {
				fail(v.Name, "%v (%s)", err, q)
			}
		}
		return why // made by the index's first build: the views come after it
	}
	srcs, q, err := cluster.viewSources(ctx, conn, e)
	if err != nil {
		for _, v := range e.Views {
			fail(v.Name, "the partitions of %s.%s: %v (%s)", e.SlaveSchema, e.SliceTable(), err, q)
		}
		return why
	}
	if q, err := dbhelper.EnsureViewJobsTable(ctx, conn, wire.CDCSchema); err != nil {
		for _, v := range e.Views {
			fail(v.Name, "%v (%s)", err, q)
		}
		return why
	}
	// the connection keys: an account and a Spider server each (passwords drawn on the target,
	// never logged: F10), as many as the target's DBU, at most one per partition
	keys := frontKeys(len(srcs), cluster.GetProvDbuFromConfigPerNode())
	servers, q, err := dbhelper.EnsureSpiderLinkKeys(ctx, conn, e.SlaveSchema, keys)
	if err != nil {
		for _, v := range e.Views {
			fail(v.Name, "the Spider link: %v (%s)", err, q)
		}
		return why
	}
	if _, err := dbhelper.EnsureSpiderBgDirectSQL(ctx, conn); err != nil {
		for _, v := range e.Views {
			fail(v.Name, "%v", err)
		}
		return why
	}
	for _, def := range e.Views {
		v, err := def.Parsed()
		if err != nil {
			fail(def.Name, "%v", err)
			continue
		}
		jobs, err := v.ViewJobs(e.SlaveSchema, srcs, servers)
		if err != nil {
			fail(v.Name, "%v", err)
			continue
		}
		have, q, err := dbhelper.GetViewJobs(ctx, conn, wire.CDCSchema, e.SlaveSchema, v.Name)
		if err != nil {
			fail(v.Name, "%v (%s)", err, q)
			continue
		}
		if !slices.Equal(have, jobs) {
			if q, err := dbhelper.SetViewJobs(ctx, conn, wire.CDCSchema, e.SlaveSchema, v.Name, jobs); err != nil {
				fail(v.Name, "its jobs: %v (%s)", err, q)
				continue
			}
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Parallel view %s.v_%s of %s: %d jobs over %d connection keys, e.g. %s", e.SlaveSchema, v.Name, cluster.Name, len(jobs), len(servers), jobs[0].Query)
		}
		sum, q, err := dbhelper.ParallelViewChecksum(ctx, conn, e.SlaveSchema, v.Name)
		if err != nil {
			fail(v.Name, "%v (%s)", err, q)
			continue
		}
		if sum == v.Checksum() {
			continue
		}
		partial, final, q, err := dbhelper.ProbeParallelView(ctx, conn, e.SlaveSchema, v, srcs[0])
		if err != nil {
			fail(v.Name, "its probe: %v (%s)", err, q)
			continue
		}
		stmts, err := dbhelper.ParallelViewObjects(e.SlaveSchema, wire.CDCSchema, v, partial, final)
		if err != nil {
			fail(v.Name, "%v", err)
			continue
		}
		for _, s := range stmts {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Parallel view %s.v_%s of %s: %s", e.SlaveSchema, v.Name, cluster.Name, s)
			if _, err := conn.ExecContext(ctx, s); err != nil {
				fail(v.Name, "%v (%s)", err, strings.SplitN(s, "\n", 2)[0])
				break
			}
		}
	}
	return why
}
