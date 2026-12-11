// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Authors: Guillaume Lefranc <guillaume@signal18.io>
//          Stephane Varoqui  <stephane@signal18.io>
// This source code is licensed under the GNU General Public License, version 3.

package regtest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"time"

	"github.com/signal18/replication-manager/cluster"
	"github.com/signal18/replication-manager/cluster/configurator"
	"github.com/signal18/replication-manager/config"
)

const (
	stagingRegtestCreate  = 20 * time.Minute
	stagingRegtestBackup  = 10 * time.Minute
	stagingRegtestDeleted = 5 * time.Minute
)

// TestCreateStaging (#1988) creates a staging cluster of this cluster through the real
// route and checks what the staging doc asks: on the staging cluster one Master, one
// Slave and one StandAlone (the detached staging server); the staging master
// replicating from this cluster's master through the channel "staging", IO and SQL
// running; the GTID domain of its own name; the proxy monitored. The staging cluster
// is deleted at the end, whatever the outcome.
func (regtest *RegTest) TestCreateStaging(cl *cluster.Cluster, conf string, test *cluster.Test) bool {
	return testCreateChildCluster(cl, "staging", config.GrantClusterStaging, map[string]int{"Master": 1, "Slave": 1, "StandAlone": 1})
}

// TestCreateChild (#1997): the same with a child cluster, which detaches nothing: one
// Master and one Slave, the master replicating from this cluster's master through the
// channel "child".
func (regtest *RegTest) TestCreateChild(cl *cluster.Cluster, conf string, test *cluster.Test) bool {
	return testCreateChildCluster(cl, "child", config.GrantClusterReplication, map[string]int{"Master": 1, "Slave": 1})
}

// TestCreateStagingSplitdump and TestCreateChildSplitdump (#2124): the same seeded from a
// splitdump parent backup (backup-mysqldump-splitdump, preprod belair), the restore path that
// left the child master without gtid_slave_pos (error 1236) and then positioned it after the
// load (error 1948); the plain tests seed from a single-file dump (the default).
func (regtest *RegTest) TestCreateStagingSplitdump(cl *cluster.Cluster, conf string, test *cluster.Test) bool {
	return withSplitdumpParentBackup(cl, "staging", func() bool {
		return testCreateChildCluster(cl, "staging", config.GrantClusterStaging, map[string]int{"Master": 1, "Slave": 1, "StandAlone": 1})
	})
}

func (regtest *RegTest) TestCreateChildSplitdump(cl *cluster.Cluster, conf string, test *cluster.Test) bool {
	return withSplitdumpParentBackup(cl, "child", func() bool {
		return testCreateChildCluster(cl, "child", config.GrantClusterReplication, map[string]int{"Master": 1, "Slave": 1})
	})
}

// useSplitdumpParentBackup makes cl back up as a mysqldump splitdump and returns the function
// that puts its backup settings back.
func useSplitdumpParentBackup(cl *cluster.Cluster) func() {
	logicalType, split := cl.Conf.BackupLogicalType, cl.Conf.BackupMysqldumpSplitDump
	cl.Conf.BackupLogicalType, cl.Conf.BackupMysqldumpSplitDump = config.ConstBackupLogicalTypeMysqldump, true
	return func() { cl.Conf.BackupLogicalType, cl.Conf.BackupMysqldumpSplitDump = logicalType, split }
}

// withSplitdumpParentBackup runs create with cl backed up as a splitdump: a fresh logical
// backup taken in that layout, the seed checked to be that directory; cl's backup settings are
// put back after.
func withSplitdumpParentBackup(cl *cluster.Cluster, kind string, create func() bool) bool {
	defer useSplitdumpParentBackup(cl)()
	if cl.GetMaster() == nil {
		tlsLogf(cl, "Skipping Create %s splitdump: no master", kind)
		return true
	}
	if err := cl.GetMaster().JobBackupLogical(context.Background()); err != nil {
		tlsLogf(cl, "FAIL Create %s splitdump: splitdump backup of %s: %s", kind, cl.Name, err)
		return false
	}
	seed, _, err := cl.ParentLogicalBackup()
	if err != nil || filepath.Base(seed) != "splitdump" {
		tlsLogf(cl, "FAIL Create %s splitdump: the seed is %q (%v), not the splitdump directory", kind, seed, err)
		return false
	}
	return create()
}

func testCreateChildCluster(cl *cluster.Cluster, kind string, grant string, wantStates map[string]int) bool {
	run, skipped, ok := createCheckedChild(cl, kind, grant, wantStates)
	if run.created {
		defer stagingDelete(cl, run.tok, run.name)
	}
	return skipped || ok
}

// childRun is a child cluster a regtest created: delete it with stagingDelete.
type childRun struct {
	name, tok string
	created   bool
}

// createCheckedChild creates a child (or staging) cluster of cl through the route and
// checks it (#1988, #1997); the caller deletes it when created. skipped: the cluster
// cannot have one (not provisioned, no master, itself staging).
func createCheckedChild(cl *cluster.Cluster, kind string, grant string, wantStates map[string]int) (run childRun, skipped bool, ok bool) {
	return createCheckedChildWith(cl, kind, grant, wantStates, nil)
}

// createCheckedChildWith is createCheckedChild with more fields in the request (a topology, a
// destination plugin and its tables).
func createCheckedChildWith(cl *cluster.Cluster, kind string, grant string, wantStates map[string]int, extra map[string]any) (run childRun, skipped bool, ok bool) {
	orch := cl.GetOrchestrator()
	if orch != config.ConstOrchestratorOpenSVC && orch != config.ConstOrchestratorKubernetes || cl.Conf.TopologyStaging || cl.GetMaster() == nil {
		tlsLogf(cl, "Skipping Create "+kind+": needs a provisioned (OpenSVC or Kubernetes) cluster with a master, not itself staging")
		return run, true, false
	}
	if APIToken == nil || APIRequest == nil || APIRequestBody == nil {
		tlsLogf(cl, "FAIL Create "+kind+": API hooks not wired")
		return run, false, false
	}
	tok, err := APIToken(cl, grant, config.GrantClusterCreate)
	run.tok = tok
	if err != nil {
		tlsLogf(cl, "FAIL Create "+kind+": %s", err)
		return run, false, false
	}
	name := cl.Name + "-" + kind + "-regtest"
	if n, ok := extra["name"].(string); ok && n != "" {
		name = n // a name of its own: the previous run's unprovisioning may still hold the default one
	}
	run.name = name
	parentMaster := cl.GetMaster().Host

	// The parent's logical backup is the seed: take one when there is none.
	if _, _, err := cl.ParentLogicalBackup(); err != nil {
		tlsLogf(cl, "Create %s: %s, taking a logical backup", kind, err)
		go cl.GetMaster().JobBackupLogical(context.Background())
		if err := tlsWait(stagingRegtestBackup, func() error { _, _, err := cl.ParentLogicalBackup(); return err }); err != nil {
			tlsLogf(cl, "FAIL Create "+kind+": no logical backup on %s: %s", cl.Name, err)
			return run, false, false
		}
	}

	// The plan: domain and channel name.
	var plan struct {
		Name, Domain, SourceName, OwnSourceName string
	}
	body := map[string]any{"name": name}
	for k, v := range extra {
		body[k] = v
	}
	if err := stagingPost(tok, cl.Name, kind, body, http.StatusOK, &plan); err != nil {
		tlsLogf(cl, "FAIL Create "+kind+": plan: %s", err)
		return run, false, false
	}
	// the domain of the child's name, never the parent's
	parentDomain := cl.Configurator.GetConfigReplicationDomain(cl.Name)
	if plan.Domain != configurator.ReplicationDomainOfName(name) || plan.Domain == parentDomain || plan.SourceName != cl.Conf.MasterConn || plan.OwnSourceName != kind {
		tlsLogf(cl, "FAIL Create "+kind+": plan domain %q (parent %s) source %q own %q", plan.Domain, parentDomain, plan.SourceName, plan.OwnSourceName)
		return run, false, false
	}

	body["confirm"] = true
	if err := stagingPost(tok, cl.Name, kind, body, http.StatusAccepted, nil); err != nil {
		tlsLogf(cl, "FAIL Create "+kind+": create: %s", err)
		return run, false, false
	}
	run.created = true

	base := "/api/clusters/" + name
	// The expected topology; a stop (WARN0239) ends the wait with its reason.
	if err := stagingWait(stagingRegtestCreate, func() error {
		if desc := stagingAlert(tok, base, "WARN0239"); desc != "" {
			return stagingStop{desc}
		}
		var servers []map[string]any
		if err := stagingGet(tok, base+"/topology/servers", &servers); err != nil {
			return err
		}
		count := map[string]int{}
		for _, s := range servers {
			count[stagingString(s["state"])]++
		}
		total := 0
		for st, n := range wantStates {
			total += n
			if count[st] != n {
				return fmt.Errorf("servers %v, want %v", count, wantStates)
			}
		}
		if len(servers) != total {
			return fmt.Errorf("servers %v, want %v", count, wantStates)
		}
		return nil
	}); err != nil {
		tlsLogf(cl, "FAIL Create "+kind+": topology of %s: %s", name, err)
		return run, false, false
	}

	// The new master, still Master, replicates from this cluster's master through this
	// cluster's replication-source-name, the same name on both sides. An index-mode child is fed
	// by its replication plugin only and has no native channel: the caller checks its rows.
	if childHasNativeChannel(extra) {
		if err := waitChildNativeChannel(cl, tok, base, parentMaster); err != nil {
			tlsLogf(cl, "FAIL Create "+kind+": %s", err)
			return run, false, false
		}
	}

	// The proxy is monitored (the staging proxy logs in with the parent's user).
	if err := tlsWait(3*time.Minute, func() error {
		var proxies []map[string]any
		if err := stagingGet(tok, base+"/topology/proxies", &proxies); err != nil {
			return err
		}
		for _, p := range proxies {
			if st := stagingString(p["state"]); st != "ProxyRunning" {
				return fmt.Errorf("proxy %s is %s", stagingString(p["host"]), st)
			}
		}
		return nil
	}); err != nil {
		tlsLogf(cl, "FAIL Create "+kind+": %s", err)
		return run, false, false
	}
	channel := fmt.Sprintf("channel %q from %s running", cl.Conf.MasterConn, parentMaster)
	if !childHasNativeChannel(extra) {
		channel = "no native channel (index mode)"
	}
	tlsLogf(cl, "PASS Create %s: %s from %s: %v, %s, own channel %s, domain %s, proxy running", kind, name, cl.Name, wantStates, channel, kind, plan.Domain)
	return run, false, true
}

// childHasNativeChannel: a child created with these extra fields replicates through a native
// channel; an index-mode child (mode "index") is fed by its replication plugin only.
func childHasNativeChannel(extra map[string]any) bool {
	mode, _ := extra["mode"].(string)
	return mode != "index"
}

// waitChildNativeChannel waits for the child's master to run the parent's
// replication-source-name channel from the parent's master.
// The channel starts once the seed is restored, as long as the parent's dump takes (a TPC-C parent of
// 455 MB compressed took more than the 2 minutes waited before: the test failed and its cleanup
// deleted the child in the middle of its restore): the creation's own time, a stop (WARN0239) ending it.
func waitChildNativeChannel(cl *cluster.Cluster, tok, base, parentMaster string) error {
	return stagingWait(stagingRegtestCreate, func() error {
		if desc := stagingAlert(tok, base, "WARN0239"); desc != "" {
			return stagingStop{desc}
		}
		var master struct {
			Replications []map[string]any `json:"replications"`
		}
		if err := stagingGet(tok, base+"/topology/master", &master); err != nil {
			return err
		}
		for _, r := range master.Replications {
			if stagingString(r["connectionName"]) == cl.Conf.MasterConn && stagingString(r["masterHost"]) == parentMaster &&
				stagingString(r["slaveIoRunning"]) == "Yes" && stagingString(r["slaveSqlRunning"]) == "Yes" {
				return nil
			}
		}
		return fmt.Errorf("no running channel %q from %s: %v", cl.Conf.MasterConn, parentMaster, master.Replications)
	})
}

type stagingStop struct{ desc string }

// stagingWait is tlsWait ending at once on a reported stop (stagingStop), returned.
func stagingWait(timeout time.Duration, cond func() error) error {
	var stop error
	err := tlsWait(timeout, func() error {
		err := cond()
		var s stagingStop
		if errors.As(err, &s) {
			stop = err
			return nil
		}
		return err
	})
	if stop != nil {
		return stop
	}
	return err
}

func (s stagingStop) Error() string { return "creation stopped: " + s.desc }

// stagingString reads a JSON value that is a string or a sql.NullString ({String, Valid}).
func stagingString(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case map[string]any:
		s, _ := x["String"].(string)
		return s
	}
	return ""
}

func stagingPost(tok, parent, kind string, body map[string]any, want int, out any) error {
	b, _ := json.Marshal(body)
	code, _, resp, err := APIRequestBody(tok, http.MethodPost, "/api/clusters/"+parent+"/actions/create-"+kind, b)
	if err != nil {
		return err
	}
	if code != want {
		return fmt.Errorf("HTTP %d: %s", code, resp)
	}
	if out != nil {
		return json.Unmarshal(resp, out)
	}
	return nil
}

func stagingGet(tok, path string, out any) error {
	code, _, resp, err := APIRequest(tok, http.MethodGet, path)
	if err != nil {
		return err
	}
	if code != http.StatusOK {
		return fmt.Errorf("%s: HTTP %d", path, code)
	}
	return json.Unmarshal(resp, out)
}

// stagingAlert returns the description of an open state of the cluster, "" when none.
func stagingAlert(tok, base, key string) string {
	var alerts map[string][]map[string]any
	if stagingGet(tok, base+"/topology/alerts", &alerts) != nil {
		return ""
	}
	for _, list := range alerts {
		for _, a := range list {
			if stagingString(a["number"]) == key {
				return stagingString(a["desc"])
			}
		}
	}
	return ""
}

// stagingDelete drops the staging cluster (unprovision included) and waits until it is
// gone, logging how long it took (#1994: seconds, not the 4 minutes of a stuck wait).
func stagingDelete(cl *cluster.Cluster, tok, name string) {
	start := time.Now()
	if _, _, _, err := APIRequest(tok, http.MethodPost, "/api/clusters/actions/delete/"+name); err != nil {
		tlsLogf(cl, "Create cleanup: delete %s: %s (waiting for it anyway)", name, err)
	}
	err := tlsWait(stagingRegtestDeleted, func() error {
		var clusters []map[string]any
		if err := stagingGet(tok, "/api/clusters", &clusters); err != nil {
			return err
		}
		for _, c := range clusters {
			if stagingString(c["name"]) == name {
				return fmt.Errorf("%s still listed", name)
			}
		}
		return nil
	})
	tlsLogf(cl, "Create cleanup: %s deleted in %s (%v)", name, time.Since(start).Round(time.Second), err)
}
