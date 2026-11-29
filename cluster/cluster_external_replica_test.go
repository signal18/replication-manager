// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"database/sql"
	"testing"
	"time"

	"github.com/signal18/replication-manager/cluster/replplugin/wire"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/dbhelper"
)

// A child cluster is found by the same rule whatever its link's plugin, and only its master is
// an external replica of the parent's master; the parent's own servers and replicas are what
// they were (election, failover and quorum read those, never the external replicas).
func TestExternalReplicasFollowTheChildDiscovery(t *testing.T) {
	parent := &Cluster{Name: "parent", Conf: &config.Config{}}
	pm := &ServerMonitor{Host: "db1.parent", Port: "3306", URL: "db1.parent:3306", ClusterGroup: parent, State: stateMaster}
	pr := &ServerMonitor{Host: "db2.parent", Port: "3306", URL: "db2.parent:3306", ClusterGroup: parent, State: stateSlave}
	parent.Servers, parent.master, parent.slaves = serverList{pm, pr}, pm, serverList{pr}

	native := &Cluster{Name: "child", Conf: &config.Config{}}
	nm := &ServerMonitor{Host: "db1.child", Port: "3306", URL: "db1.child:3306", ClusterGroup: native, State: stateSlave}
	nr := &ServerMonitor{Host: "db2.child", Port: "3306", URL: "db2.child:3306", ClusterGroup: native, State: stateSlave}
	native.Servers, native.master = serverList{nm, nr}, nm
	row := channel("parent", "db1.parent", "Yes", "Yes")
	row.SecondsBehindMaster = sql.NullInt64{Int64: 3, Valid: true}
	row.GtidSlavePos = sql.NullString{String: "0-1-42", Valid: true}
	nm.Replications = nm.replicationsOfRows(row)
	// the child's replica follows the child's master: not a replica of the parent
	nr.Replications = nr.replicationsOfRows(channel("", "db1.child", "Yes", "Yes"))

	dwh := &Cluster{Name: "dwh", Conf: &config.Config{}}
	dm := &ServerMonitor{Host: "db1.dwh", Port: "3306", URL: "db1.dwh:3306", ClusterGroup: dwh, State: stateMaster}
	dwh.Servers, dwh.master = serverList{dm}, dm
	feedRow := dbhelper.SlaveStatus{ConnectionName: sql.NullString{String: "cdc:innodb", Valid: true}, MasterHost: sql.NullString{String: "db1.parent", Valid: true},
		MasterPort: sql.NullString{String: "3306", Valid: true}, SlaveIORunning: sql.NullString{String: "Yes", Valid: true}, SlaveSQLRunning: sql.NullString{String: "Yes", Valid: true}}
	dm.Replications = ReplicationList{&replicationBase{manifest: defaultCDCManifest("innodb"), row: feedRow, name: "cdc:innodb"}}

	other := &Cluster{Name: "other", Conf: &config.Config{}}
	om := &ServerMonitor{Host: "db1.other", Port: "3306", URL: "db1.other:3306", ClusterGroup: other, State: stateMaster}
	other.Servers, other.master = serverList{om}, om

	all := map[string]*Cluster{"parent": parent, "child": native, "dwh": dwh, "other": other}
	for _, c := range all {
		c.clusterList = all
	}

	children := parent.GetChildClusters()
	if len(children) != 2 || children["child"] == nil || children["dwh"] == nil {
		t.Fatalf("children %v: a native child and a CDC child, one rule", children)
	}
	ext := parent.externalReplicas()
	if len(ext) != 2 {
		t.Fatalf("external replicas %+v: the two children's masters only", ext)
	}
	byServer := map[string]ExternalReplica{}
	for _, e := range ext {
		byServer[e.Server] = e
	}
	n := byServer["db1.child:3306"]
	if n.State != stateSlave || n.Cluster != "child" || n.PluginLabel != "Native" || n.LagSeconds != 3 || n.GTID != "0-1-42" || !n.CopyRunning || !n.ApplyRunning {
		t.Errorf("native child master %+v", n)
	}
	if d := byServer["db1.dwh:3306"]; d.Cluster != "dwh" || d.PluginLabel != "MariaDB (InnoDB) CDC" || d.PluginType != string(ReplicationKindCDC) {
		t.Errorf("CDC child master %+v", d)
	}
	if _, ok := byServer["db2.child:3306"]; ok {
		t.Error("the child's own replica listed on the parent")
	}
	// the parent's servers and replicas are untouched: nothing else reads the list
	parent.refreshExternalReplicas()
	if len(parent.Servers) != 2 || len(parent.GetSlaves()) != 1 || parent.GetSlaves()[0] != pr || len(pm.ExternalReplicas) != 2 {
		t.Fatalf("servers %d slaves %d master's external %d", len(parent.Servers), len(parent.GetSlaves()), len(pm.ExternalReplicas))
	}
}

// Across instances: the destination names its source as its parent, the source shows each
// subscriber as an external replica, stale when its object is old.
func TestRemoteParentAndChildren(t *testing.T) {
	dst := &Cluster{Name: "dev4-tpcc", Conf: &config.Config{ReplicationPluginFeedS3Provider: "cloud18", ReplicationPluginFeedS3SourceCluster: "dev3-tpcc", ReplicationPluginFeedS3SourceUri: "a.dev3.z", ClusterHead: "local-head"}}
	p := dst.GetRemoteParentCluster()
	if p == nil || p.Label != "dev3-tpcc on a.dev3.z" {
		t.Fatalf("remote parent %+v", p)
	}
	if ps := dst.ParentClusters(); len(ps) != 2 || ps[0].Name != "local-head" || ps[1].Label != "dev3-tpcc on a.dev3.z" {
		t.Fatalf("parents %+v", ps)
	}
	dst.Conf.ReplicationPluginFeedS3Provider = ""
	if dst.GetRemoteParentCluster() != nil {
		t.Fatal("a remote parent without an S3 feed")
	}

	src := &Cluster{Name: "dev3-tpcc", Conf: &config.Config{ReplicationPluginPublishS3Provider: "cloud18", ReplicationPluginCheckpointInterval: 10}}
	now := time.Now()
	row := `{"connectionName":{"String":"cdc:feed","Valid":true},"slaveIoRunning":{"String":"Yes","Valid":true},"slaveSqlRunning":{"String":"Yes","Valid":true},"secondsBehindMaster":{"Int64":12,"Valid":true},"gtidSlavePos":{"String":"0-1-9","Valid":true},"plugin":"repl-mariadb-mariadb-cdc","pluginType":"cdc","pluginLabel":"MariaDB (InnoDB) CDC","transport":"s3"}`
	fresh := wire.S3Subscriber{URI: "a.dev4.z", Cluster: "dev4-tpcc", Server: "db1.dev4-tpcc:3306", Flavor: "MariaDB", APIPublicURL: "https://dev4.example", AppliedSeq: 540, Replication: []byte(row), Time: now.Add(-5 * time.Second).UTC().Format(time.RFC3339)}
	e := src.subscriberReplica(fresh, 544, now)
	if e.Server != "db1.dev4-tpcc:3306" || e.Flavor != "MariaDB" || e.Cluster != "dev4-tpcc" || e.URI != "a.dev4.z" || !e.Remote || e.PluginLabel != "MariaDB (InnoDB) CDC" || e.Transport != "s3" || e.State != stateSlave || e.LagCheckpoints != 4 || e.LagSeconds != 12 || !e.ApplyRunning || e.GTID != "0-1-9" || e.Link != "https://dev4.example" || e.Name != "cdc:feed" {
		t.Errorf("fresh subscriber %+v", e)
	}
	caught := fresh
	caught.AppliedSeq = 544
	if e := src.subscriberReplica(caught, 544, now); e.LagCheckpoints != 0 {
		t.Errorf("caught up %+v", e)
	}
	old := fresh
	old.Time = now.Add(-2 * time.Minute).UTC().Format(time.RFC3339)
	if e := src.subscriberReplica(old, 544, now); e.State != stateSuspect || e.CopyRunning || e.ApplyRunning {
		t.Errorf("stale subscriber %+v", e)
	}
	// the last listing is what the tick reads (a recent one: no listing started)
	src.replSubscribers.Store(&replSubscribers{at: now, subs: []wire.S3Subscriber{fresh}})
	if subs := src.GetRemoteChildClusters(); len(subs) != 1 || subs[0].Cluster != "dev4-tpcc" {
		t.Fatalf("remote children %+v", subs)
	}
}

// The state of an external replica is the monitor's own rule for its replicas: checked against
// checkStoppedReplication then checkLateReplication on a server of the cluster, row by row.
func TestReplicaRowStateIsTheMonitorRule(t *testing.T) {
	c := &Cluster{Name: "c", Conf: &config.Config{FailMaxDelay: 30, RplChecks: true}}
	row := func(io, sq string, lag int64) dbhelper.SlaveStatus {
		r := channel("c", "db1", io, sq)
		r.SecondsBehindMaster = sql.NullInt64{Int64: lag, Valid: true}
		return r
	}
	for _, r := range []dbhelper.SlaveStatus{row("Yes", "Yes", 0), row("Yes", "Yes", 31), row("No", "Yes", 0), row("Yes", "No", 0), row("No", "No", 0), row("Connecting", "Yes", 0), row("Yes", "Yes", 30)} {
		sv := &ServerMonitor{URL: "db2:3306", ClusterGroup: c, State: stateSlave}
		if sv.checkStoppedReplication(&r) == "Running OK" {
			sv.checkLateReplication(&r)
		}
		if got := replicaRowState(r, c.Conf.FailMaxDelay, c.Conf.RplChecks); got != sv.State {
			t.Errorf("io %s sql %s lag %d: %s, the monitor says %s", r.SlaveIORunning.String, r.SlaveSQLRunning.String, r.SecondsBehindMaster.Int64, got, sv.State)
		}
	}
	errRow := row("Yes", "Yes", 0)
	errRow.LastSQLError = sql.NullString{String: "apply retried", Valid: true}
	if c.externalReplicaState(errRow) != stateSlaveErr {
		t.Error("a last error is SlaveErr")
	}
}
