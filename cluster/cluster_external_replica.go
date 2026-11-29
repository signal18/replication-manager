// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"github.com/signal18/replication-manager/cluster/replplugin/wire"
	"github.com/signal18/replication-manager/config"
)

// An external replica (#2473, "a replication is a replication"): a replica of this cluster's
// master that is a server of another cluster, found as the child clusters are
// (GetChildClusters: a native channel or a CDC feed of the child's master that takes this
// cluster as its source), or this cluster's own S3 publish. Only the child's master is one;
// the child's own replicas stay under it. It is shown where a replica is (the master's JSON,
// the cluster's, the GUI); election, failover, quorum, rejoin and reseed work on this
// cluster's servers and do not see it, as they do not see a child cluster's servers today.

// ExternalReplica is one such replica, read from the other cluster's monitored master.
type ExternalReplica struct {
	Name         string `json:"name"`              // the link: its channel or feed name
	Cluster      string `json:"cluster,omitempty"` // the other cluster ("" for the S3 publish: on another replication-manager)
	Server       string `json:"server"`            // the replica's URL, or the bucket path of the S3 publish
	Plugin       string `json:"plugin"`
	PluginType   string `json:"pluginType"`
	PluginLabel  string `json:"pluginLabel"`
	PluginIcon   string `json:"pluginIcon,omitempty"`
	Transport    string `json:"transport,omitempty"`
	State        string `json:"state"` // the replica server's state, or the publish plugin's
	CopyRunning  bool   `json:"copyRunning"`
	ApplyRunning bool   `json:"applyRunning"`
	LagSeconds   int64  `json:"lagSeconds"`
	GTID         string `json:"gtid,omitempty"`
	LastError    string `json:"lastError,omitempty"`
}

// externalReplicas are the external replicas of this cluster's master, now.
func (cluster *Cluster) externalReplicas() []ExternalReplica {
	out := []ExternalReplica{}
	for _, c := range cluster.GetChildClusters() {
		cm := c.GetMaster()
		if cm == nil {
			continue
		}
		for _, rep := range cm.Replications {
			if !cluster.isSourceOf(rep) {
				continue
			}
			out = append(out, externalReplicaOf(c.Name, cm.URL, cm.State, rep))
		}
	}
	for _, s := range cluster.ReplicationStreams() {
		if s.Side != "publish" {
			continue
		}
		e := ExternalReplica{Name: s.Name, Server: "s3://" + s.Bucket + "/" + s.Prefix, Plugin: s.Plugin, PluginType: string(ReplicationKindCDC),
			PluginLabel: s.PluginLabel, PluginIcon: s.PluginIcon, Transport: wire.TransportS3, State: s.State, CopyRunning: s.Running, ApplyRunning: s.Running,
			LagSeconds: s.LagSeconds, GTID: s.GTIDRead, LastError: s.LastError}
		if !s.Running {
			e.State = "stopped"
		}
		out = append(out, e)
	}
	return out
}

func externalReplicaOf(clusterName, url, state string, rep Replication) ExternalReplica {
	row, m := rep.Row(), rep.Plugin()
	e := ExternalReplica{Name: row.ConnectionName.String, Cluster: clusterName, Server: url, Plugin: m.Name, PluginType: m.Type, PluginLabel: m.Label, PluginIcon: m.Icon,
		State: state, CopyRunning: row.SlaveIORunning.String == "Yes", ApplyRunning: row.SlaveSQLRunning.String == "Yes", GTID: row.GtidSlavePos.String}
	if e.PluginLabel == "" {
		e.PluginLabel = m.Name
	}
	if t, ok := rep.(interface{ transportName() string }); ok {
		e.Transport = t.transportName()
	}
	if row.SecondsBehindMaster.Valid {
		e.LagSeconds = row.SecondsBehindMaster.Int64
	}
	if row.LastIOError.String != "" {
		e.LastError = row.LastIOError.String
	} else if row.LastSQLError.String != "" {
		e.LastError = row.LastSQLError.String
	}
	return e
}

// refreshExternalReplicas sets the list on the master and the cluster, each tick after the
// child servers' discovery; an external replica gone since the last tick goes through
// externalReplicaGone, the one place a state for it would be raised.
func (cluster *Cluster) refreshExternalReplicas() {
	cur := cluster.externalReplicas()
	prev := cluster.ExternalReplicas
	for _, p := range prev {
		found := false
		for _, c := range cur {
			if c.Cluster == p.Cluster && c.Server == p.Server && c.Name == p.Name {
				found = true
				break
			}
		}
		if !found {
			cluster.externalReplicaGone(p)
		}
	}
	cluster.ExternalReplicas = cur
	if m := cluster.GetMaster(); m != nil {
		m.ExternalReplicas = cur
	}
}

// externalReplicaGone: an external replica no longer follows this master (the maintainer's
// open question: no state yet, a log line).
func (cluster *Cluster) externalReplicaGone(e ExternalReplica) {
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTopology, config.LvlInfo, "External replica %s of %s (%s, %s) no longer follows this master", e.Server, cluster.Name, e.Cluster, e.PluginLabel)
}
