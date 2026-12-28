// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"database/sql"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/signal18/replication-manager/plugins/replication/wire"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/dbhelper"
	"github.com/signal18/replication-manager/utils/state"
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
	if d := byServer["db1.dwh:3306"]; d.Cluster != "dwh" || d.PluginLabel != "MariaDB CDC" || d.PluginType != string(ReplicationKindCDC) {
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

	src := &Cluster{Name: "dev3-tpcc", Conf: &config.Config{ReplicationPluginPublishS3Provider: "cloud18", ReplicationPluginCheckpointInterval: 10, ReplicationPluginSubscriberTimeout: 300}}
	now := time.Now()
	row := `{"connectionName":{"String":"cdc:feed","Valid":true},"slaveIoRunning":{"String":"Yes","Valid":true},"slaveSqlRunning":{"String":"Yes","Valid":true},"secondsBehindMaster":{"Int64":12,"Valid":true},"gtidSlavePos":{"String":"0-1-9","Valid":true},"plugin":"repl-mariadb-mariadb-cdc","pluginType":"cdc","pluginLabel":"MariaDB CDC","transport":"s3"}`
	fresh := wire.S3Subscriber{URI: "a.dev4.z", Cluster: "dev4-tpcc", Server: "db1.dev4-tpcc:3306", Flavor: "MariaDB", APIPublicURL: "https://dev4.example", AppliedSeq: 540, Replication: []byte(row), Time: now.Add(-5 * time.Second).UTC().Format(time.RFC3339)}
	e := src.subscriberReplica(fresh, 544, now)
	if e.Server != "db1.dev4-tpcc:3306" || e.Flavor != "MariaDB" || e.Cluster != "dev4-tpcc" || e.URI != "a.dev4.z" || !e.Remote || e.PluginLabel != "MariaDB CDC" || e.Transport != "s3" || e.State != stateSlave || e.LagCheckpoints != 4 || e.LagSeconds != 12 || !e.ApplyRunning || e.GTID != "0-1-9" || e.Link != "https://dev4.example" || e.Name != "all" {
		t.Errorf("fresh subscriber %+v", e)
	}
	caught := fresh
	caught.AppliedSeq = 544
	if e := src.subscriberReplica(caught, 544, now); e.LagCheckpoints != 0 {
		t.Errorf("caught up %+v", e)
	}
	// the reader as a replica (CDC_S3_STREAM.md): its link to the stream is its IO thread, its
	// apply its SQL thread, the state the monitor's own rule on them
	idle := fresh
	idle.Time = now.Add(-4 * time.Minute).UTC().Format(time.RFC3339)
	if e := src.subscriberReplica(idle, 544, now); e.State != stateSlave || !e.CopyRunning {
		t.Errorf("a reader seen 4 minutes ago, timeout 300 s: %s, want Slave reading", e.State)
	}
	// silent past the timeout, no stop: IO Connecting, the state a replica in Connecting has
	old := fresh
	old.Time = now.Add(-6 * time.Minute).UTC().Format(time.RFC3339)
	if r := src.subscriberRow(old, now).SlaveStatus; r.SlaveIORunning.String != "Connecting" || r.SlaveSQLRunning.String != "Yes" {
		t.Errorf("a silent reader's threads: IO %s SQL %s, want Connecting and Yes", r.SlaveIORunning.String, r.SlaveSQLRunning.String)
	}
	if e := src.subscriberReplica(old, 544, now); e.State != replicaRowState(src.subscriberRow(old, now).SlaveStatus, 0, false) || e.CopyRunning || e.LastError != "" {
		t.Errorf("a silent reader takes the monitor's state of a replica in Connecting: %+v", e)
	}
	// stopped on purpose by its own replication-manager: IO No, SQL No, no error (a STOP SLAVE)
	stopped := old
	stopped.Stopped = true
	if e := src.subscriberReplica(stopped, 544, now); e.State != stateSlaveErr || e.CopyRunning || e.ApplyRunning || e.LastError != "" {
		t.Errorf("a reader stopped on purpose: %+v, want the state of a stopped slave, no error", e)
	}
	// a missing checkpoint: SQL No with its Last_SQL_Error, SlaveErr, and the red signal
	gap := fresh
	gap.Replication = []byte(`{"connectionName":{"String":"cdc:feed","Valid":true},"slaveIoRunning":{"String":"Yes","Valid":true},"slaveSqlRunning":{"String":"No","Valid":true},"lastSqlError":{"String":"checkpoint 541 missing, needs reseed","Valid":true}}`)
	e = src.subscriberReplica(gap, 544, now)
	if e.State != stateSlaveErr || e.LastError != "checkpoint 541 missing, needs reseed" {
		t.Errorf("a reader behind a deleted checkpoint: %+v", e)
	}
	if l := newCDCLink(src, e, nil, nil, nil); l.State != stateSlaveErr || !l.CrossClusterLink || l.Kind() != MonitorKindCDC {
		t.Errorf("its monitored object: state %s crossClusterLink %v kind %s, want SlaveErr, the link (the red signal), monitor_cdc", l.State, l.CrossClusterLink, l.Kind())
	}
	// 0 switches the timeout off: never Connecting for silence
	src.Conf.ReplicationPluginSubscriberTimeout = 0
	if r := src.subscriberRow(old, now).SlaveStatus; r.SlaveIORunning.String != "Yes" {
		t.Errorf("replication-plugin-subscriber-timeout 0 is off: IO %s", r.SlaveIORunning.String)
	}
	src.Conf.ReplicationPluginSubscriberTimeout = 300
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

// A CDC link is a monitored object (monitor_cdc), for a remote subscriber and a bare S3 publish:
// the fields every monitored object has, its replication row as a native replication's, its CDC
// info section.
func TestCDCLinkIsAMonitoredObject(t *testing.T) {
	keys := func(l *CDCLink) map[string]json.RawMessage {
		b, err := json.Marshal(l)
		if err != nil {
			t.Fatal(err)
		}
		var m map[string]json.RawMessage
		json.Unmarshal(b, &m)
		return m
	}
	str := func(m map[string]json.RawMessage, k string) string {
		var v string
		json.Unmarshal(m[k], &v)
		return v
	}
	check := func(what string, l *CDCLink, host, state, flavor string) {
		var mon Monitor = l
		if mon.Kind() != MonitorKindCDC || mon.Role() != MonitorRoleReplica || mon.GetState() != state {
			t.Errorf("%s: kind %s role %s state %s", what, mon.Kind(), mon.Role(), mon.GetState())
		}
		m := keys(l)
		for _, k := range []string{"kind", "id", "name", "url", "host", "port", "state", "ignored", "isSlave", "dbVersion", "replications", "slaveGtid", "replicationType", "link", "cdcInfo"} {
			if _, ok := m[k]; !ok {
				t.Errorf("%s: no %s", what, k)
			}
		}
		if str(m, "kind") != MonitorKindCDC || str(m, "host") != host || str(m, "readOnly") != "ON" || str(m, "replicationType") != "cdc" {
			t.Errorf("%s: %s", what, m)
		}
		var v map[string]any
		json.Unmarshal(m["dbVersion"], &v)
		if v["flavor"] != flavor {
			t.Errorf("%s: dbVersion %v", what, v)
		}
		var reps []map[string]json.RawMessage
		if json.Unmarshal(m["replications"], &reps) != nil || len(reps) != 1 || reps[0]["slaveIoRunning"] == nil || reps[0]["pluginType"] == nil || reps[0]["usingGtid"] == nil {
			t.Errorf("%s: replications %s", what, m["replications"])
		}
	}
	info := &CDCInfo{Index: "all", Path: "s3://repman/2/publishers/p/u/c/all", PublishedSeq: 7, AppliedSeq: 5, LagCheckpoints: 2, CheckpointBytes: 1200}
	// a remote subscriber: its object's row and version
	src := &Cluster{Name: "dev3-tpcc", Conf: &config.Config{ReplicationPluginCheckpointInterval: 10}}
	subRow := `{"connectionName":{"String":"cdc:feed","Valid":true},"usingGtid":{"String":"Slave_Pos","Valid":true},"slaveIoRunning":{"String":"Yes","Valid":true},"slaveSqlRunning":{"String":"Yes","Valid":true},"plugin":"repl-mariadb-mariadb-cdc","pluginType":"cdc","pluginLabel":"MariaDB CDC","transport":"s3"}`
	sub := wire.S3Subscriber{URI: "a.dev4.z", Cluster: "dev4-tpcc", Server: "db1.dev4-tpcc:3306", Flavor: "MariaDB", DBVersion: []byte(`{"flavor":"MariaDB","major":11}`), Replication: []byte(subRow), Time: time.Now().UTC().Format(time.RFC3339)}
	e := src.subscriberReplica(sub, 1, time.Now())
	l := newCDCLink(src, e, sub.Replication, sub.DBVersion, info)
	check("remote subscriber", l, "a.dev4.z/dev4-tpcc", stateSlave, "MariaDB")
	if sv := l.StatusValues(); sv["PUBLISHED_SEQ"] != "7" || sv["LAG_CHECKPOINTS"] != "2" || sv["CHECKPOINT_BYTES"] != "1200" {
		t.Errorf("status values %v", sv)
	}
	// a bare S3 publish: its bucket path, a row built from its fields
	pub := ExternalReplica{Name: "cdc:publish", Destination: "s3://repman/2/publishers/p/u/c", Plugin: "repl-mariadb-mariadb-cdc", PluginType: "cdc", Transport: "s3", State: stateSlave, CopyRunning: true, ApplyRunning: true}
	check("bare publish", newCDCLink(src, pub, externalReplicaRow(pub), nil, info), "s3://repman/2/publishers/p/u/c", stateSlave, "")
	// its check moves its state, the previous one kept
	l.Link.State = stateSlaveErr
	l.Check(nil)
	if l.State != stateSlaveErr || l.PrevState != stateSlave {
		t.Errorf("check: %s from %s", l.State, l.PrevState)
	}
}

// The signal of the GUI is one back-end flag: a link between two clusters, whatever its plugin.
func TestCrossClusterLink(t *testing.T) {
	parent := &Cluster{Name: "parent", Conf: &config.Config{}}
	pm := &ServerMonitor{Host: "db1.parent", Port: "3306", URL: "db1.parent:3306", ClusterGroup: parent}
	parent.Servers, parent.master = serverList{pm}, pm

	child := &Cluster{Name: "child", Conf: &config.Config{}}
	nm := &ServerMonitor{Host: "db1.child", Port: "3306", URL: "db1.child:3306", ClusterGroup: child}
	nr := &ServerMonitor{Host: "db2.child", Port: "3306", URL: "db2.child:3306", ClusterGroup: child}
	child.Servers, child.master = serverList{nm, nr}, nm
	nm.Replications = nm.replicationsOfRows(channel("parent", "db1.parent", "Yes", "Yes"))
	nr.Replications = nr.replicationsOfRows(channel("", "db1.child", "Yes", "Yes"))

	dwh := &Cluster{Name: "dwh", Conf: &config.Config{}}
	dm := &ServerMonitor{Host: "db1.dwh", Port: "3306", URL: "db1.dwh:3306", ClusterGroup: dwh}
	dwh.Servers, dwh.master = serverList{dm}, dm
	cdcRow := channel("cdc:innodb", "db1.parent", "Yes", "Yes")
	cdcRow.Kind = string(ReplicationKindCDC)
	dm.Replications = ReplicationList{&replicationBase{manifest: defaultCDCManifest("innodb"), row: cdcRow, name: "cdc:innodb"}}

	remote := &Cluster{Name: "dev4-tpcc", Conf: &config.Config{}}
	rm := &ServerMonitor{Host: "db1.dev4", Port: "3306", URL: "db1.dev4:3306", ClusterGroup: remote}
	remote.Servers, remote.master = serverList{rm}, rm
	s3Row := channel("cdc:feed", "a.dev3.z/dev3-tpcc", "Yes", "Yes")
	s3Row.Kind = string(ReplicationKindCDC)
	rm.Replications = ReplicationList{&replicationBase{manifest: defaultCDCManifest("innodb"), row: s3Row, name: "cdc:feed", transport: wire.TransportS3}}

	all := map[string]*Cluster{"parent": parent, "child": child, "dwh": dwh, "dev4-tpcc": remote}
	for _, c := range all {
		c.clusterList = all
	}
	for what, tc := range map[string]struct {
		c    *Cluster
		sv   *ServerMonitor
		want bool
	}{
		"native child master":            {child, nm, true},
		"CDC child master":               {dwh, dm, true},
		"remote S3 child master":         {remote, rm, true},
		"a plain replica of the cluster": {child, nr, false},
		"own master with no parent":      {parent, pm, false},
	} {
		if got := tc.c.crossClusterLink(tc.sv); got != tc.want {
			t.Errorf("%s: %v, want %v", what, got, tc.want)
		}
	}
	child.refreshExternalReplicas()
	if !nm.CrossClusterLink || nr.CrossClusterLink {
		t.Errorf("the flag in the servers' JSON: master %v replica %v", nm.CrossClusterLink, nr.CrossClusterLink)
	}
}

// A parent/child link that stops, whatever its plugin: on the child's master, WARN0368 (server
// level, HA domain), closed on the first tick the link runs again; on the parent, the external
// replica is SlaveErr, the state of any stopped replica. Neither side changes anything else: the
// child's master stays the master of its cluster, readable by its proxies; the external replica
// is never one of the parent's servers, so the parent's proxies, rejoin and lost-events checks,
// which work on those, never see it.
func TestParentLinkStoppedState(t *testing.T) {
	parent := &Cluster{Name: "parent", Conf: &config.Config{}}
	pm := &ServerMonitor{Host: "db1.parent", Port: "3306", URL: "db1.parent:3306", ClusterGroup: parent, State: stateMaster}
	pr := &ServerMonitor{Host: "db2.parent", Port: "3306", URL: "db2.parent:3306", ClusterGroup: parent, State: stateSlave}
	parent.Servers, parent.master, parent.slaves = serverList{pm, pr}, pm, serverList{pr}

	native := &Cluster{Name: "child", Conf: &config.Config{}}
	nm := &ServerMonitor{Host: "db1.child", Port: "3306", URL: "db1.child:3306", ClusterGroup: native, State: stateMaster}
	nr := &ServerMonitor{Host: "db2.child", Port: "3306", URL: "db2.child:3306", ClusterGroup: native, State: stateSlaveErr}
	native.Servers, native.master, native.slaves = serverList{nm, nr}, nm, serverList{nr}
	stopped := channel("parent", "db1.parent", "No", "Yes")
	stopped.LastIOError = sql.NullString{String: "error reconnecting to master", Valid: true}
	nm.Replications = nm.replicationsOfRows(stopped)
	// the child's own replica, stopped too: its own SlaveErr, never WARN0368
	nr.Replications = nr.replicationsOfRows(channel("", "db1.child", "No", "No"))

	dwh := &Cluster{Name: "dwh", Conf: &config.Config{}}
	dm := &ServerMonitor{Host: "db1.dwh", Port: "3306", URL: "db1.dwh:3306", ClusterGroup: dwh, State: stateMaster}
	dwh.Servers, dwh.master = serverList{dm}, dm
	feed := channel("cdc:innodb", "db1.parent", "Yes", "No")
	feed.Kind = string(ReplicationKindCDC)
	dm.Replications = ReplicationList{&replicationBase{manifest: defaultCDCManifest("innodb"), row: feed, name: "cdc:innodb"}}

	remote := &Cluster{Name: "dev4-tpcc", Conf: &config.Config{}}
	rm := &ServerMonitor{Host: "db1.dev4", Port: "3306", URL: "db1.dev4:3306", ClusterGroup: remote, State: stateMaster}
	remote.Servers, remote.master = serverList{rm}, rm
	s3 := channel("cdc:feed", "a.dev3.z/dev3-tpcc", "Yes", "Yes") // threads running, apply retrying
	s3.Kind = string(ReplicationKindCDC)
	s3.LastSQLError = sql.NullString{String: "apply checkpoint 12: duplicate key", Valid: true}
	rm.Replications = ReplicationList{&replicationBase{manifest: defaultCDCManifest("innodb"), row: s3, name: "cdc:feed", transport: wire.TransportS3}}

	all := map[string]*Cluster{"parent": parent, "child": native, "dwh": dwh, "dev4-tpcc": remote}
	for _, c := range all {
		c.clusterList = all
		c.StateMachine = new(state.StateMachine)
		c.StateMachine.Init()
	}
	open := func(c *Cluster, sv *ServerMonitor) bool { return c.StateMachine.CurState.Search("WARN0368@" + sv.URL) }

	for _, c := range []*Cluster{native, dwh, remote} {
		c.refreshExternalReplicas()
	}
	for what, tc := range map[string]struct {
		c  *Cluster
		sv *ServerMonitor
	}{"native child master": {native, nm}, "CDC child master": {dwh, dm}, "remote S3 child master": {remote, rm}} {
		if !open(tc.c, tc.sv) {
			t.Errorf("%s: its stopped link to the parent opens no WARN0368", what)
		}
		if tc.sv.State != stateMaster || tc.sv.hasBrokenReplicationForRead() || tc.c.GetMaster() != tc.sv {
			t.Errorf("%s: the state changed its own cluster: state %s, read-broken %v", what, tc.sv.State, tc.sv.hasBrokenReplicationForRead())
		}
	}
	if open(native, nr) {
		t.Error("a replica of the child's own master is not a parent link")
	}
	if nr.State != stateSlaveErr {
		t.Errorf("the child's own replica keeps its own state, got %s", nr.State)
	}
	// the parent: SlaveErr external replicas; its table lists the children's real masters (their own
	// state, Master), each with its stopped link said (the red pills of its replication row, the red
	// blinking signal: crossClusterLink and parentLinkStopped); nothing added to its servers
	parent.refreshExternalReplicas()
	if len(parent.ChildServers) != 2 {
		t.Fatalf("child servers %+v, want the two local children's masters", parent.ChildServers)
	}
	for _, e := range parent.ExternalReplicas {
		if e.State != stateSlaveErr {
			t.Errorf("external replica %s: state %s, want SlaveErr", e.Name, e.State)
		}
	}
	for _, cs := range parent.ChildServers {
		if cs.Kind() != MonitorKindRDBMS || cs.State != stateMaster || !cs.CrossClusterLink || cs.ParentLinkStopped == "" {
			t.Errorf("child master %s: kind %s state %s crossClusterLink %v parentLinkStopped %q, want its own state, the link and its stop", cs.URL, cs.Kind(), cs.State, cs.CrossClusterLink, cs.ParentLinkStopped)
		}
		for _, r := range cs.Replications {
			if row := r.Row(); row.SlaveIORunning.String == "Yes" && row.SlaveSQLRunning.String == "Yes" {
				t.Errorf("child master %s: its stopped link's row runs", cs.URL)
			}
		}
	}
	if len(parent.Servers) != 2 || parent.Servers[0] != pm || parent.Servers[1] != pr || len(parent.slaves) != 1 {
		t.Errorf("the parent's servers changed: %d servers, %d slaves", len(parent.Servers), len(parent.slaves))
	}
	if pm.State != stateMaster || pr.State != stateSlave || parent.StateMachine.CurState.Search("WARN0368@"+pm.URL) {
		t.Errorf("the parent's own servers changed: master %s replica %s", pm.State, pr.State)
	}

	// the link runs again: the next tick closes the state
	nm.Replications = nm.replicationsOfRows(channel("parent", "db1.parent", "Yes", "Yes"))
	native.StateMachine.ClearState()
	native.refreshExternalReplicas()
	if open(native, nm) {
		t.Error("WARN0368 stays open once the link runs again")
	}
	if nm.ParentLinkStopped != "" {
		t.Error("parentLinkStopped stays set once the link runs again")
	}
	// T27: the CDC link stopped because repman moves it to the parent's new master (a switchover):
	// the move's state (WARN0352: the link, old and new source, why), never WARN0368's advice to
	// start it; an error on the moved link brings WARN0368 back
	dm.recordLinkChange("cdc:innodb", linkOpChangeSource+" from db1.parent:3306 to db2.parent:3306", LinkBySwitchover+" of parent")
	dwh.StateMachine.ClearState()
	dwh.refreshExternalReplicas()
	if open(dwh, dm) {
		t.Error("WARN0368 opened for a link repman is moving at a switchover")
	}
	dwh.Conf.MonitoringTicker = 2
	dm.checkLinkChanges()
	if !dwh.StateMachine.CurState.Search("WARN0352@" + dm.URL) {
		t.Error("no state names the link moved by the switchover")
	}
	feed.LastSQLError = sql.NullString{String: "Error 1236", Valid: true}
	dm.Replications = ReplicationList{&replicationBase{manifest: defaultCDCManifest("innodb"), row: feed, name: "cdc:innodb"}}
	dwh.StateMachine.ClearState()
	dwh.refreshExternalReplicas()
	if !open(dwh, dm) {
		t.Error("an error on the moved link opens no WARN0368")
	}
}

// A native link's default channel is the empty name, everywhere: in MariaDB, 'default' would
// name another connection, so no label ever replaces it (a displayed name could end up in a
// CHANGE MASTER). A CDC link shows its index stream: all, or the index's name; display only.
func TestLinkChannelNames(t *testing.T) {
	native := channel("", "db1.parent", "No", "No")
	if got := linkChannel(native); got != "" {
		t.Fatalf("an empty native channel: %q, want \"\"", got)
	}
	if got := linkChannel(channel("parent", "db1.parent", "Yes", "Yes")); got != "parent" {
		t.Fatalf("a named native channel: %q", got)
	}
	for name, want := range map[string]string{"cdc:feed": "all", "cdc:feed-orders": "orders", "cdc:publish": "all", "cdc:publish-orders": "orders", "cdc:innodb": "all", "cdc:index-sales_duck": "sales_duck"} {
		row := channel(name, "x", "Yes", "Yes")
		row.Kind = string(ReplicationKindCDC)
		if got := linkChannel(row); got != want {
			t.Errorf("%s: %q, want %q", name, got, want)
		}
	}

	parent := &Cluster{Name: "parent", Conf: &config.Config{}}
	pm := &ServerMonitor{Host: "db1.parent", Port: "3306", URL: "db1.parent:3306", ClusterGroup: parent, State: stateMaster}
	parent.Servers, parent.master = serverList{pm}, pm
	child := &Cluster{Name: "child", Conf: &config.Config{}}
	cm := &ServerMonitor{Host: "db1.child", Port: "3306", URL: "db1.child:3306", ClusterGroup: child, State: stateMaster}
	child.Servers, child.master = serverList{cm}, cm
	cm.Replications = cm.replicationsOfRows(native)
	all := map[string]*Cluster{"parent": parent, "child": child}
	for _, c := range all {
		c.clusterList = all
		c.StateMachine = new(state.StateMachine)
		c.StateMachine.Init()
	}
	// the external replica's name and row
	parent.refreshExternalReplicas()
	if len(parent.ExternalReplicas) != 1 || parent.ExternalReplicas[0].Name != "" {
		t.Fatalf("the external replica's channel: %+v", parent.ExternalReplicas)
	}
	if len(parent.ChildServers) != 1 || parent.ChildServers[0] != cm || cm.Replications[0].Row().ConnectionName.String != "" {
		t.Fatalf("the child's master and its row: %+v", parent.ChildServers)
	}
	// WARN0368's text
	child.refreshExternalReplicas()
	found := false
	for k, st := range *child.StateMachine.CurState {
		if strings.HasPrefix(k, "WARN0368") {
			found = true
			if !strings.Contains(st.ErrDesc, "channel , stopped") || strings.Contains(st.ErrDesc, "default") {
				t.Fatalf("WARN0368 with an empty channel: %s", st.ErrDesc)
			}
		}
	}
	if !found {
		t.Fatal("no WARN0368 for the stopped link")
	}
}

// A CDC feed disabled in its TOML (an index-mode child's whole-table feed) is a link, but not a
// stopped one: no WARN0368. The same row not started (enabled, no runner) still opens it.
func TestDisabledCDCFeedIsNotAStoppedLink(t *testing.T) {
	disabled := channel("cdc:repl-mariadb-mariadb-cdc", "db1.parent", "No", "No")
	disabled.Kind = string(ReplicationKindCDC)
	disabled.SlaveSQLRunningState = sql.NullString{String: "disabled", Valid: true}
	if !cdcFeedDisabled(disabled) {
		t.Fatal("a disabled CDC row is not seen as disabled")
	}
	notStarted := disabled
	notStarted.SlaveSQLRunningState = sql.NullString{String: "not started", Valid: true}
	if cdcFeedDisabled(notStarted) {
		t.Fatal("a CDC row not started is seen as disabled")
	}
	native := channel("", "db1.parent", "No", "No")
	native.SlaveSQLRunningState = sql.NullString{String: "disabled", Valid: true}
	if cdcFeedDisabled(native) {
		t.Fatal("a native row is never a disabled CDC feed")
	}
}

// A replication row carries its state in the replicas' words; an index link of a CDC child is an
// index: SlaveIdx, SlaveIdxLate, SlaveIdxErr (the GUI's replica rows of a child, under its master).
func TestReplicationLinkState(t *testing.T) {
	c := &Cluster{Name: "child", Conf: &config.Config{FailMaxDelay: 30, RplChecks: true}}
	late := func(row dbhelper.SlaveStatus) dbhelper.SlaveStatus {
		row.SecondsBehindMaster = sql.NullInt64{Int64: 60, Valid: true}
		return row
	}
	for _, tc := range []struct {
		row  dbhelper.SlaveStatus
		want string
	}{
		{channel("", "db1.parent", "Yes", "Yes"), stateSlave},
		{channel("", "db1.parent", "Yes", "No"), stateSlaveErr},
		{late(channel("", "db1.parent", "Yes", "Yes")), stateSlaveLate},
		{channel("cdc:index-sales", "db1.parent", "Yes", "Yes"), stateSlaveIdx},
		{channel("cdc:index-sales", "db1.parent", "No", "Yes"), stateSlaveIdxErr},
		{late(channel("cdc:index-sales", "db1.parent", "Yes", "Yes")), stateSlaveIdxLate},
	} {
		if got := c.replicationLinkState(tc.row); got != tc.want {
			t.Errorf("%s io=%s sql=%s lag=%d: %q, want %q", tc.row.ConnectionName.String, tc.row.SlaveIORunning.String, tc.row.SlaveSQLRunning.String, tc.row.SecondsBehindMaster.Int64, got, tc.want)
		}
	}
	var none *Cluster
	if got := none.replicationLinkState(channel("", "x", "Yes", "Yes")); got != "" {
		t.Errorf("no cluster: %q", got)
	}
}

// After a restart, before the child's topology is discovered, its master is unknown and its CDC link
// waits on it: no WARN0368 for that tick (it opened and resolved two seconds later at each restart).
func TestParentLinkNoStateBeforeChildMasterKnown(t *testing.T) {
	dwh := &Cluster{Name: "dwh", Conf: &config.Config{}}
	dm := &ServerMonitor{Host: "db1.dwh", Port: "3306", URL: "db1.dwh:3306", ClusterGroup: dwh, State: stateMaster}
	dwh.Servers = serverList{dm}
	feed := channel("cdc:innodb", "db1.parent", "No", "No")
	feed.Kind = string(ReplicationKindCDC)
	dm.Replications = ReplicationList{&replicationBase{manifest: defaultCDCManifest("innodb"), row: feed, name: "cdc:innodb"}}
	parent := &Cluster{Name: "parent", Conf: &config.Config{}}
	pm := &ServerMonitor{Host: "db1.parent", Port: "3306", URL: "db1.parent:3306", ClusterGroup: parent, State: stateMaster}
	parent.Servers, parent.master = serverList{pm}, pm
	all := map[string]*Cluster{"parent": parent, "dwh": dwh}
	for _, c := range all {
		c.clusterList = all
		c.StateMachine = new(state.StateMachine)
		c.StateMachine.Init()
	}
	dwh.checkParentLinks(dm)
	if dwh.StateMachine.CurState.Search("WARN0368@"+dm.URL) || dm.ParentLinkStopped != "" {
		t.Fatal("no master known yet: the waiting link opens no WARN0368")
	}
	dwh.master = dm
	dwh.checkParentLinks(dm)
	if !dwh.StateMachine.CurState.Search("WARN0368@" + dm.URL) {
		t.Fatal("master known: the stopped link opens WARN0368")
	}
}
