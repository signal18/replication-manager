// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package regtest

import (
	"bytes"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/signal18/replication-manager/cluster"
	"github.com/signal18/replication-manager/plugins/replication/wire"
	"github.com/signal18/replication-manager/config"
)

// testAnalyticChildIndexFollowsMaster: an index of an analytic child follows its parent's master
// (CDC_CORE.md "The source"), on the TPC-C schema of testAnalyticChildDenormalize. One index
// (order lines ⋈ orders ⋈ customer ⋈ item) and a write load of new orders on the parent during:
//   - a switchover of the parent: the index's TOML moves to the new master, the denormalized
//     table then equals the query on the parent;
//   - a second index put after the switchover: the first index's TOML is not written again (its
//     plugin does not restart) and keeps the new master; the new index runs on the new master;
//     then removed;
//   - a failover of the parent (its master stopped): the index moves to the elected master and
//     resumes from its position, the denormalized table equals the query again. The old master
//     is started again.
// The child is deleted and the schemas dropped at the end.

const tpccItemsIndex = "items"

func (regtest *RegTest) TestAnalyticChildIndexFollowsMaster(cl *cluster.Cluster, conf string, test *cluster.Test) bool {
	const name = "AnalyticChildIndexFollowsMaster"
	fail := func(format string, args ...any) bool {
		tlsLogf(cl, "FAIL "+name+": "+format, args...)
		return false
	}
	master := cl.GetMaster()
	if master == nil || !master.IsMariaDB() || len(cl.GetSlaves()) == 0 {
		tlsLogf(cl, "Skipping %s: needs a MariaDB master and a replica", name)
		return true
	}
	if APIToken == nil || APIRequest == nil || APIRequestBody == nil {
		tlsLogf(cl, "Skipping %s: no API in this run", name)
		return true
	}
	tc, cleanup, skipped, err := tpccAnalyticChild(cl, "fm")
	defer cleanup()
	if skipped {
		return true
	}
	if err != nil {
		return fail("%s", err)
	}
	if err := tc.putIndex(config.ReplicationPluginIndex{Name: tpccIndexName, SQL: tpccDenormalizingQuery(), SlaveSchema: tpccDenormSchema, SlaveTable: tpccDenormTable}); err != nil {
		return fail("%s", err)
	}
	if err := tpccSameDenormalized(cl, tc.child, tc.dest); err != nil {
		return fail("after the init: %s", err)
	}
	next := 300001 // the load's next order id

	// the switchover, under the load
	old := cl.GetMaster()
	if err := tpccLoadDuring(cl, &next, func() error {
		cl.SwitchoverWaitTest()
		return tc.waitIndexOn(cl, tpccIndexName, old)
	}); err != nil {
		return fail("switchover: %s", err)
	}
	if err := tpccSameDenormalized(cl, tc.child, tc.dest); err != nil {
		return fail("after the switchover: %s", err)
	}
	tlsLogf(cl, "%s: the index moved from %s to %s at the switchover, the denormalized table equal to the query", name, old.URL, cl.GetMaster().URL)

	// an index put after the switchover leaves the first index's TOML as it is
	path := tc.indexPath(tpccIndexName)
	before, err := os.ReadFile(path)
	if err != nil {
		return fail("%s", err)
	}
	info, _ := os.Stat(path)
	items := config.ReplicationPluginIndex{Name: tpccItemsIndex, SQL: "SELECT i_id, i_name, i_price FROM " + tpccSchema + ".item", SlaveSchema: tpccDenormSchema, SlaveTable: "items"}
	if err := tc.putIndex(items); err != nil {
		return fail("%s", err)
	}
	if err := tc.waitIndexOn(cl, tpccItemsIndex, nil); err != nil {
		return fail("the index put after the switchover: %s", err)
	}
	after, _ := os.ReadFile(path)
	info2, _ := os.Stat(path)
	if !bytes.Equal(before, after) || info == nil || info2 == nil || !info.ModTime().Equal(info2.ModTime()) {
		return fail("an index put after the switchover wrote %s again (its plugin restarted): source %s", path, tc.indexSource(tpccIndexName))
	}
	if code, _, resp, err := APIRequest(tc.tok, http.MethodPost, tc.base+"/replication-plugin-index-actions/remove/"+tpccItemsIndex); err != nil || code != 200 {
		return fail("index %s removed: HTTP %d %v %s", tpccItemsIndex, code, err, resp)
	}
	tlsLogf(cl, "%s: an index put after the switchover left %s untouched, the new index on %s", name, tpccIndexName, cl.GetMaster().URL)

	// the failover, under the load: the master stopped
	old = cl.GetMaster()
	oldURL := old.URL
	if err := tpccLoadDuring(cl, &next, func() error {
		cl.FailoverAndWait()
		if m := cl.GetMaster(); m == nil || m.URL == oldURL {
			return fmt.Errorf("no failover: master %v", m)
		}
		return tc.waitIndexOn(cl, tpccIndexName, old)
	}); err != nil {
		cl.StartDatabaseService(cl.GetServerFromURL(oldURL))
		return fail("failover: %s", err)
	}
	if err := tpccSameDenormalized(cl, tc.child, tc.dest); err != nil {
		cl.StartDatabaseService(cl.GetServerFromURL(oldURL))
		return fail("after the failover: %s", err)
	}
	if sv := cl.GetServerFromURL(oldURL); sv != nil {
		if err := cl.StartDatabaseWaitRejoin(sv); err != nil {
			tlsLogf(cl, "%s: the old master %s not rejoined: %s", name, oldURL, err)
		}
	}
	tlsLogf(cl, "PASS %s: %s's index followed %s's master through a switchover and a failover (%s), resumed from its position each time, the denormalized table equal to the query; an index put after the switchover restarted no other index", name, tc.run.name, cl.Name, cl.GetMaster().URL)
	return true
}

// tpccLoadDuring writes new orders on the parent's current master while during runs, and ten
// seconds before and after it; a write refused while the master changes is retried.
func tpccLoadDuring(cl *cluster.Cluster, next *int, during func() error) error {
	stop, done := make(chan struct{}), make(chan error, 1)
	go func() {
		errs := 0
		for {
			select {
			case <-stop:
				done <- nil
				return
			default:
			}
			o := *next
			d, c := 1+o%tpccDistricts, 1+o%tpccCustomers
			stmts := []string{"START TRANSACTION", fmt.Sprintf("INSERT INTO %s.orders VALUES (1, %d, %d, %d, NOW(), NULL, 2)", tpccSchema, d, o, c)}
			for n := 1; n <= 2; n++ {
				stmts = append(stmts, fmt.Sprintf("INSERT INTO %s.order_line VALUES (1, %d, %d, %d, %d, %d, %d.10)", tpccSchema, d, o, n, 1+(o*n)%tpccItems, n, n))
			}
			if o%5 == 0 {
				stmts = append(stmts, fmt.Sprintf("UPDATE %s.customer SET c_last = CONCAT('L', %d) WHERE c_w_id = 1 AND c_d_id = %d AND c_id = %d", tpccSchema, o, d, c))
			}
			stmts = append(stmts, "COMMIT")
			m := cl.GetMaster()
			if m == nil || m.Conn == nil || tlsExecOneConn(m, stmts...) != nil {
				// the master changing: the order id is used again (a failed transaction left
				// nothing), never a transaction replayed on another server
				if errs++; errs > 600 {
					done <- fmt.Errorf("the load could not write for 2 minutes")
					return
				}
				time.Sleep(200 * time.Millisecond)
				continue
			}
			*next = o + 1
		}
	}()
	time.Sleep(10 * time.Second)
	err := during()
	time.Sleep(10 * time.Second)
	close(stop)
	if lerr := <-done; err == nil {
		err = lerr
	}
	return err
}

// indexPath is the TOML of the child's index (cluster.analyticIndexPath).
func (tc *tpccChild) indexPath(index string) string {
	return filepath.Join(tc.child.Conf.WorkingDir, tc.child.Name, "replication-plugins", "index-"+index+".toml")
}

// indexSource is the source host of the index's TOML, "" when it cannot be read.
func (tc *tpccChild) indexSource(index string) string {
	var c wire.Config
	if _, err := toml.DecodeFile(tc.indexPath(index), &c); err != nil {
		return ""
	}
	return c.Source.Host
}

// waitIndexOn waits until the index's TOML names the parent's current master, never old.
func (tc *tpccChild) waitIndexOn(cl *cluster.Cluster, index string, old *cluster.ServerMonitor) error {
	return tlsWait(3*time.Minute, func() error {
		m := cl.GetMaster()
		if m == nil || (old != nil && m.URL == old.URL) {
			return fmt.Errorf("no new master on %s yet", cl.Name)
		}
		if src := tc.indexSource(index); src != m.Host {
			return fmt.Errorf("index %s reads %q, the master is %s", index, src, m.Host)
		}
		return nil
	})
}
