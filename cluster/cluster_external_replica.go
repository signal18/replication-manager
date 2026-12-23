// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/signal18/replication-manager/plugins/replication/wire"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/dbhelper"
	"github.com/signal18/replication-manager/utils/s3helper"
	"github.com/signal18/replication-manager/utils/state"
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
	Name   string `json:"name"`   // the link: its channel or feed name
	Server string `json:"server"` // the replica server's name as repman names servers (host:port); "" for an S3 publish no one subscribed to yet
	// ServerID: the server's id in its cluster, for a server of this instance: the GUI's actions
	// on it use its cluster's own routes and rights (stop-slave, start-slave)
	ServerID string `json:"serverId,omitempty"`
	Flavor   string `json:"flavor,omitempty"`  // its engine (utils/version flavor), for its icon
	Cluster  string `json:"cluster,omitempty"` // its cluster
	URI      string `json:"uri,omitempty"`     // its replication-manager's URI (this instance's for a local child)
	// Remote: a cluster of another replication-manager (an S3 subscriber): no action from here
	Remote bool `json:"remote,omitempty"`
	// Destination: where an S3 publish no one subscribed to yet writes (s3://bucket/prefix)
	Destination  string `json:"destination,omitempty"`
	Plugin       string `json:"plugin"`
	PluginType   string `json:"pluginType"`
	PluginLabel  string `json:"pluginLabel"`
	PluginIcon   string `json:"pluginIcon,omitempty"`
	Transport    string `json:"transport,omitempty"`
	State        string `json:"state"` // Slave, SlaveLate, SlaveErr, Suspect: the words of this cluster's replicas
	CopyRunning  bool   `json:"copyRunning"`
	ApplyRunning bool   `json:"applyRunning"`
	LagSeconds   int64  `json:"lagSeconds"`
	// LagCheckpoints, LastSeen, Account: a remote child (an S3 subscriber): the checkpoints it
	// has not applied yet, when its subscriber object was written, the account it runs as
	LagCheckpoints int64  `json:"lagCheckpoints,omitempty"`
	LastSeen       string `json:"lastSeen,omitempty"`
	Account        string `json:"account,omitempty"`
	Link           string `json:"link,omitempty"` // the remote replication-manager's public address
	GTID           string `json:"gtid,omitempty"`
	LastError      string `json:"lastError,omitempty"`
}

// replicaRowState is the server state word of a replica from its replication row, by the rules
// checkStoppedReplication and checkLateReplication apply to this cluster's own replicas (a
// server that is not a relay): a copy or apply thread stopped is SlaveErr, a copy thread
// connecting is Slave, a lag over failover-max-slave-delay (with replication-checks) is
// SlaveLate, else Slave. TestReplicaRowStateIsTheMonitorRule keeps it the monitor's rule.
func replicaRowState(ss dbhelper.SlaveStatus, maxDelay int64, rplChecks bool) string {
	io, sq := ss.SlaveIORunning.String, ss.SlaveSQLRunning.String
	switch {
	case sq == "Yes" && io == "No", sq == "No" && io == "Yes", sq == "No" && io == "No":
		return stateSlaveErr
	case io == "Connecting":
		return stateSlave
	case ss.SecondsBehindMaster.Int64 > maxDelay && rplChecks:
		return stateSlaveLate
	}
	return stateSlave
}

// externalReplicaState is an external replica's state, the words of this cluster's replicas:
// replicaRowState, and a last error is SlaveErr too (a CDC apply retrying keeps its threads
// "running"). A remote reader's row is mapped first (subscriberRow): silent, its IO thread is
// Connecting, as a replica past slave_net_timeout.
func (cluster *Cluster) externalReplicaState(ss dbhelper.SlaveStatus) string {
	st := replicaRowState(ss, cluster.Conf.FailMaxDelay, cluster.Conf.RplChecks)
	if st == stateSlave && (ss.LastIOError.String != "" || ss.LastSQLError.String != "") {
		return stateSlaveErr
	}
	return st
}

// externalReplicas are the external replicas of this cluster's master, now.
func (cluster *Cluster) externalReplicas() []ExternalReplica {
	out, _, _ := cluster.externalReplicasAndServers()
	return out
}

// externalReplicasAndServers are the external replicas of this cluster's master, in one pass, with
// the monitored objects the GUI lists for them (MONITOR_PLUGIN.md): the masters of its child
// clusters of this instance, their real objects (monitor_rdbms), and its CDC links to destinations
// of other instances and its publish no one reads yet (monitor_cdc).
func (cluster *Cluster) externalReplicasAndServers() ([]ExternalReplica, []*ServerMonitor, []*CDCLink) {
	out := []ExternalReplica{}
	children := []*ServerMonitor{}
	links := []*CDCLink{}
	for _, c := range cluster.GetChildClusters() {
		cm := c.GetMaster()
		if cm == nil {
			continue
		}
		listed := false
		for _, rep := range cm.Replications {
			if !cluster.isSourceOf(rep) {
				continue
			}
			e := externalReplicaOf(c.Name, cm.URL, rep)
			e.ServerID, e.URI = cm.Id, cluster.Conf.Cloud18InstanceURI()
			if cm.DBVersion != nil {
				e.Flavor = cm.DBVersion.Flavor
			}
			e.State = cluster.externalReplicaState(rep.Row())
			out = append(out, e)
			if !listed {
				children, listed = append(children, cm), true
			}
		}
	}
	published := map[string]ReplicationStreamStatus{}
	var streams []ReplicationStreamStatus
	for _, s := range cluster.ReplicationStreams() {
		if s.Side == "publish" {
			published[s.Stream] = s
			streams = append(streams, s)
		}
	}
	if len(streams) > 0 {
		// its remote children, from their subscriber objects, each on its index stream
		subs := cluster.GetRemoteChildClusters()
		now := time.Now()
		seen := map[string]bool{}
		for _, sub := range subs {
			e := cluster.subscriberReplica(sub, published[sub.Stream].PublishedSeq, now)
			seen[sub.Stream] = true
			out = append(out, e)
			row, _ := json.Marshal(cluster.subscriberRow(sub, now)) // the threads the state was read from
			info := cluster.cdcInfoOf(published[sub.Stream], e)
			info.AppliedSeq, info.LastCheckpoint, info.PendingReset = sub.AppliedSeq, sub.Time, sub.Reset
			if sub.Account != "" {
				info.RunsAs = sub.Account
			}
			if sub.Index != nil {
				info.DestSchema, info.TargetEngine = sub.Index.Schema, sub.Index.TargetEngine
			}
			l := newCDCLink(cluster, e, withLinkChannel(row, e.Name), sub.DBVersion, info)
			// its other side, read from its replication-manager; unreachable: the bucket's view and a state
			if r := cluster.cdcRemoteOf(sub.APIPublicURL, sub.Cluster, sub.Stream); r != nil {
				l.Remote = r
				if r.Reachable && r.Reader != nil {
					info.AppliedSeq, info.LagSeconds, info.LagCheckpoints = r.Reader.AppliedSeq, r.Reader.LagSeconds, r.Reader.LagCheckpoints
				} else if !r.Reachable {
					cluster.SetState("WARN0371", state.State{ErrType: config.LvlWarn, ErrDesc: fmt.Sprintf(clusterError["WARN0371"], e.Name, sub.URI+"/"+sub.Cluster, sub.APIPublicURL, r.Error), ErrFrom: "TOPO", ServerUrl: l.URL})
				}
			}
			links = append(links, l)
		}
		// a stream no one has subscribed to yet: the publish itself (the bucket)
		for _, s := range streams {
			if seen[s.Stream] {
				continue
			}
			e := ExternalReplica{Name: linkChannel(dbhelper.SlaveStatus{ConnectionName: sql.NullString{String: s.Name, Valid: true}, Kind: string(ReplicationKindCDC)}), Destination: "s3://" + s.Bucket + "/" + s.Prefix, Plugin: s.Plugin, PluginType: string(ReplicationKindCDC),
				PluginLabel: s.PluginLabel, PluginIcon: s.PluginIcon, Transport: wire.TransportS3, State: s.State, CopyRunning: s.Running, ApplyRunning: s.Running,
				LagSeconds: s.LagSeconds, GTID: s.GTIDRead, LastError: s.LastError}
			// the publish's own row: its threads are the plugin's process
			yes := map[bool]string{true: "Yes", false: "No"}
			pubRow := dbhelper.SlaveStatus{SlaveIORunning: sql.NullString{String: yes[s.Running], Valid: true}, SlaveSQLRunning: sql.NullString{String: yes[s.Running], Valid: true},
				SecondsBehindMaster: sql.NullInt64{Int64: s.LagSeconds, Valid: true}, LastSQLError: sql.NullString{String: s.LastError, Valid: s.LastError != ""}}
			e.State = cluster.externalReplicaState(pubRow)
			out = append(out, e)
			info := cluster.cdcInfoOf(s, e)
			info.AppliedSeq, info.LastCheckpoint = s.AppliedSeq, s.StatusTime
			links = append(links, newCDCLink(cluster, e, externalReplicaRow(e), nil, info))
		}
	}
	return out, children, links
}

// cdcInfoOf is the CDC info of a link on the published stream s.
func (cluster *Cluster) cdcInfoOf(s ReplicationStreamStatus, e ExternalReplica) *CDCInfo {
	index := s.Stream
	if index == "" {
		index = config.ReplicationStreamAll
	}
	return &CDCInfo{Index: index, Path: "s3://" + s.Bucket + "/" + s.Prefix, Provider: cluster.Conf.ReplicationPluginPublishS3Provider,
		RunsAs: cluster.Conf.ReplicationPluginPublishCloud18User, StartedBy: cluster.Conf.ReplicationPluginPublishStartedBy,
		PublishedSeq: s.PublishedSeq, LagSeconds: e.LagSeconds, LagCheckpoints: e.LagCheckpoints,
		CheckpointBytes: s.LastCheckpointBytes, PublishedBytes: s.PublishedBytes, Usage: s.Usage}
}

// linkChannel is the channel name a link between two clusters shows (the external replica's name
// and row, WARN0368): a native channel its own name as it is ("" for the default one); a CDC link the
// index stream it carries, all (the default stream) or the index's name (feed-<index>,
// publish-<index>, and index-<index> for an index of a child of this instance: without it, every
// index of a child read "all"). The servers' own replication rows keep their real channel name
// (the actions use it).
func linkChannel(row dbhelper.SlaveStatus) string {
	name := row.ConnectionName.String
	if row.Kind == string(ReplicationKindCDC) || strings.HasPrefix(name, cdcLinkPrefix) {
		link := strings.TrimPrefix(name, cdcLinkPrefix)
		for _, side := range []string{"feed-", "publish-", replPluginIndexDestPrefix} {
			if strings.HasPrefix(link, side) {
				return strings.TrimPrefix(link, side)
			}
		}
		return config.ReplicationStreamAll
	}
	return name // a native channel as it is, "" for the default one
}

// withLinkChannel is a replication row's JSON with its connection name set to its link channel.
func withLinkChannel(raw json.RawMessage, channel string) json.RawMessage {
	var r replicationJSON
	if json.Unmarshal(raw, &r) != nil {
		return raw
	}
	r.SlaveStatus.ConnectionName = sql.NullString{String: channel, Valid: true}
	b, err := json.Marshal(r)
	if err != nil {
		return raw
	}
	return b
}

func externalReplicaOf(clusterName, url string, rep Replication) ExternalReplica {
	row, m := rep.Row(), rep.Plugin()
	e := ExternalReplica{Name: linkChannel(row), Cluster: clusterName, Server: url, Plugin: m.Name, PluginType: m.Type, PluginLabel: m.Label, PluginIcon: m.Icon,
		CopyRunning: row.SlaveIORunning.String == "Yes", ApplyRunning: row.SlaveSQLRunning.String == "Yes", GTID: row.GtidSlavePos.String}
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
	cur, children, links := cluster.externalReplicasAndServers()
	cluster.ChildServers, cluster.CDCLinks = children, links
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
	cluster.Parents = cluster.ParentClusters()
	for _, sv := range cluster.Servers {
		sv.CrossClusterLink = cluster.crossClusterLink(sv)
		cluster.checkParentLinks(sv)
	}
	cluster.publishReplSubscriber()
	if m := cluster.GetMaster(); m != nil {
		m.ExternalReplicas = cur
	}
}

// parentLink is a replication of sv from another cluster (a link between parent and child,
// whatever its plugin): a native channel or a CDC feed whose source is a server of another
// cluster of this instance (GetParentClusterFromReplicationSource, the rule GetChildClusters
// and isSourceOf apply from the parent's side), or the S3 feed, whose parent is on another
// instance. parent names that cluster.
type parentLink struct {
	rep    Replication
	parent string
}

// parentLinks are sv's links to a parent cluster.
func (cluster *Cluster) parentLinks(sv *ServerMonitor) []parentLink {
	if sv == nil {
		return nil
	}
	var out []parentLink
	for _, rep := range sv.Replications {
		if t, ok := rep.(interface{ transportName() string }); ok && t.transportName() == wire.TransportS3 {
			name := rep.Row().MasterHost.String
			if p := cluster.GetRemoteParentCluster(); p != nil {
				name = p.Label
			}
			out = append(out, parentLink{rep: rep, parent: name})
			continue
		}
		if c := cluster.GetParentClusterFromReplicationSource(rep.Row()); c != nil {
			out = append(out, parentLink{rep: rep, parent: c.Name})
		}
	}
	return out
}

// crossClusterLink: sv replicates from another cluster. What the GUI marks with the signal
// (ServerMonitor.CrossClusterLink).
func (cluster *Cluster) crossClusterLink(sv *ServerMonitor) bool {
	return len(cluster.parentLinks(sv)) > 0
}

// checkParentLinks opens WARN0368 on sv (server level, HA domain) for each of its links to a
// parent cluster that stopped, by the rule the parent applies to it as its external replica
// (externalReplicaState: the monitor's rule for its own replicas, a last error included), for
// every plugin. It runs every tick, so the state closes on the first tick the link runs again
// and never flaps between ticks. It is a state only: sv's own state (the child's master), its
// cluster's proxies, rejoin and election are left as they are (TestParentLinkStoppedState).
func (cluster *Cluster) checkParentLinks(sv *ServerMonitor) {
	stopped := ""
	defer func() { sv.ParentLinkStopped = stopped }()
	// No master known yet (the first ticks after a restart, before the topology is discovered): a
	// CDC link then waits on that master by design (childMasterDownReason), it has not stopped; a
	// WARN0368 opened and resolved two seconds later at every restart is noise in the HA view (T4).
	// A child whose master stays unknown says so by its own cluster states.
	if cluster.GetMaster() == nil {
		return
	}
	for _, l := range cluster.parentLinks(sv) {
		ss := l.rep.Row()
		// A CDC feed turned off in its TOML (enabled = false) is stopped on purpose, not broken:
		// an index-mode child keeps its whole-table feed disabled while its indexes apply.
		if cdcFeedDisabled(ss) {
			continue
		}
		if cluster.externalReplicaState(ss) != stateSlaveErr {
			continue
		}
		lastErr := ss.LastSQLError.String
		if ss.LastIOError.String != "" {
			lastErr = ss.LastIOError.String
		}
		// a link repman is moving to its parent's new master (a switchover, a failover: T27) is
		// stopped by that move, which its own state says (WARN0352: the link, its old and new
		// source, why); WARN0368 and its advice to start the link come back only with an error
		if lastErr == "" && sv.linkMoving(l.rep.Name()) {
			continue
		}
		if lastErr == "" {
			lastErr = "none"
		}
		desc := fmt.Sprintf(clusterError["WARN0368"], sv.URL, l.parent, linkChannel(ss), ss.SlaveIORunning.String, ss.SlaveSQLRunning.String, cluster.redactCredentialUsers(lastErr))
		cluster.SetState("WARN0368", state.State{ErrType: config.LvlWarn, ErrDesc: desc, ErrFrom: "TOPO", ServerUrl: sv.URL})
		stopped = desc
	}
}

// cdcFeedDisabled: the row of a CDC feed whose TOML says enabled = false (cdcRow).
func cdcFeedDisabled(ss dbhelper.SlaveStatus) bool {
	return ss.Kind == string(ReplicationKindCDC) && ss.SlaveSQLRunningState.String == "disabled"
}

// externalReplicaGone: an external replica no longer follows this master (the maintainer's
// open question: no state yet, a log line).
func (cluster *Cluster) externalReplicaGone(e ExternalReplica) {
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModTopology, config.LvlInfo, "External replica %s of %s (%s, %s) no longer follows this master", e.Server, cluster.Name, e.Cluster, e.PluginLabel)
}

// The child discovery across replication-manager instances, through an S3 stream (#2473): the
// same family as GetChildClusters, by the stream instead of a cluster of this instance.
//   - GetRemoteChildClusters: the apply ends of this cluster's S3 publish, from the subscriber
//     objects they write in the bucket (<prefix>/subscribers/<uri>/<cluster>), listed at the
//     stream's checkpoint interval, out of the monitor tick (F2), bounded (T18);
//   - GetRemoteParentCluster: the source an S3 feed names (its URI and cluster).

// replStreamMaxSubscribers bounds the subscribers listed and read per refresh (T18).
const replStreamMaxSubscribers = 64

// subscriberSilent says whether a reader's subscriber object, last written at seen (RFC 3339),
// is older than replication-plugin-subscriber-timeout (0: never): the stream's slave_net_timeout.
// The reader writes it at every checkpoint interval, applying, idle or stopped
// (publishReplSubscriber).
func (cluster *Cluster) subscriberSilent(seen string, now time.Time) bool {
	timeout := cluster.Conf.ReplicationPluginSubscriberTimeout
	if timeout <= 0 {
		return false
	}
	t, err := time.Parse(time.RFC3339, seen)
	return err != nil || now.Sub(t) > time.Duration(timeout)*time.Second
}

// subscriberRow is a reader's replication row as the source sees it (CDC_S3_STREAM.md, the
// reader as a replica): the row its replication-manager wrote, with its IO thread (its link to
// the stream) and its SQL thread (its apply) mapped onto a replica's:
//   - stopped on purpose (Stopped): IO No and SQL No, no error, a STOP SLAVE;
//   - silent past replication-plugin-subscriber-timeout without a stop: IO Connecting, a
//     replica that lost its master past slave_net_timeout;
//   - else the row as written: a missing checkpoint is SQL No with its Last_SQL_Error.
//
// The state then comes from the monitor's own rule on these fields (externalReplicaState).
func (cluster *Cluster) subscriberRow(sub wire.S3Subscriber, now time.Time) replicationJSON {
	var r replicationJSON
	if len(sub.Replication) > 0 {
		json.Unmarshal(sub.Replication, &r)
	}
	if r.SlaveStatus.ConnectionName.String == "" {
		r.SlaveStatus.ConnectionName = sql.NullString{String: cdcLinkPrefix + "feed", Valid: true}
	}
	switch {
	case sub.Stopped:
		r.SlaveStatus.SlaveIORunning = sql.NullString{String: "No", Valid: true}
		r.SlaveStatus.SlaveSQLRunning = sql.NullString{String: "No", Valid: true}
		r.SlaveStatus.LastIOError, r.SlaveStatus.LastSQLError = sql.NullString{}, sql.NullString{}
	case cluster.subscriberSilent(sub.Time, now):
		r.SlaveStatus.SlaveIORunning = sql.NullString{String: "Connecting", Valid: true}
	}
	return r
}

// RemoteCluster is a cluster of another replication-manager: its name, its instance's URI.
type RemoteCluster struct {
	Name  string `json:"name"`
	URI   string `json:"uri,omitempty"`
	Label string `json:"label"` // "<cluster> on <uri>"
}

func remoteLabel(name, uri string) string {
	if uri == "" {
		return name
	}
	return name + " on " + uri
}

// GetRemoteParentCluster is the source the cluster's S3 feed names, nil without one.
func (cluster *Cluster) GetRemoteParentCluster() *RemoteCluster {
	if strings.TrimSpace(cluster.Conf.ReplicationPluginFeedS3Provider) == "" || cluster.Conf.ReplicationPluginFeedS3SourceCluster == "" {
		return nil
	}
	return &RemoteCluster{Name: cluster.Conf.ReplicationPluginFeedS3SourceCluster, URI: cluster.Conf.ReplicationPluginFeedS3SourceUri,
		Label: remoteLabel(cluster.Conf.ReplicationPluginFeedS3SourceCluster, cluster.Conf.ReplicationPluginFeedS3SourceUri)}
}

// ParentClusters are the cluster's parents: its cluster head (a child of this instance) and
// the source of its S3 feed (a child of another instance).
func (cluster *Cluster) ParentClusters() []RemoteCluster {
	out := []RemoteCluster{}
	if h := strings.TrimSpace(cluster.Conf.ClusterHead); h != "" {
		out = append(out, RemoteCluster{Name: h, Label: h})
	}
	if p := cluster.GetRemoteParentCluster(); p != nil {
		out = append(out, *p)
	}
	return out
}

// replSubscribers is the last listing of the publish's subscribers, and when it ran.
type replSubscribers struct {
	at   time.Time
	subs []wire.S3Subscriber
	err  string
}

// GetRemoteChildClusters are the subscribers of the cluster's S3 publish, as last listed; it
// starts a new listing in the background when the last one is older than the checkpoint
// interval (never on the monitor's goroutine: a slow bucket never stalls the tick).
func (cluster *Cluster) GetRemoteChildClusters() []wire.S3Subscriber {
	if strings.TrimSpace(cluster.Conf.ReplicationPluginPublishS3Provider) == "" {
		return nil
	}
	last, _ := cluster.replSubscribers.Load().(*replSubscribers)
	interval := time.Duration(cluster.replPluginCheckpointMs()) * time.Millisecond
	if (last == nil || time.Since(last.at) >= interval) && cluster.replSubscribersRunning.CompareAndSwap(false, true) {
		go func() {
			defer cluster.replSubscribersRunning.Store(false)
			subs, err := cluster.listReplSubscribers()
			r := &replSubscribers{at: time.Now(), subs: subs}
			if err != nil {
				r.err = err.Error()
				if last != nil {
					r.subs = last.subs // a failed listing keeps the last one seen
				}
			}
			cluster.replSubscribers.Store(r)
		}()
	}
	if last == nil {
		return nil
	}
	return last.subs
}

// listReplSubscribers lists and reads the subscriber objects of the publish (bounded).
func (cluster *Cluster) listReplSubscribers() ([]wire.S3Subscriber, error) {
	st := cluster.replPublishRoot.Load()
	v, ok := cluster.replStreamKeys.Load(replPublishRootKey)
	if st == nil || !ok {
		return nil, errors.New("the stream's keys are not resolved yet")
	}
	k, err := v.(replStreamKeys)()
	if err != nil {
		return nil, err
	}
	client, err := s3helper.NewClient(k.AccessKey, k.SecretKey, k.SessionToken, st.Region, st.Endpoint)
	if err != nil {
		return nil, err
	}
	// the cluster's streams: the folders beside all (publishers/<plugin>/<uri>/<cluster>/<index>)
	root := strings.TrimSuffix(strings.Trim(st.Prefix, "/"), "/"+config.ReplicationStreamAll) + "/"
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	dirs, err := client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String(st.Bucket), Prefix: aws.String(root), Delimiter: aws.String("/"), MaxKeys: aws.Int32(replStreamMaxSubscribers)})
	if err != nil {
		return nil, err
	}
	var subs []wire.S3Subscriber
	for _, d := range dirs.CommonPrefixes {
		stream := strings.Trim(strings.TrimPrefix(aws.ToString(d.Prefix), root), "/")
		if CheckReplicationStreamName(stream) != nil || stream == "" {
			continue
		}
		// the readers of the stream's current version (its path named in current.json), and those
		// still at the stream's own folder (a stream published before versions)
		folders := []string{root + stream + "/"}
		if g, err := client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(st.Bucket), Key: aws.String(root + stream + "/" + wire.StreamCurrentMark)}); err == nil {
			var cur wire.StreamCurrent
			if json.NewDecoder(io.LimitReader(g.Body, 4<<10)).Decode(&cur) == nil && CheckReplicationStreamName(cur.UUID) == nil && cur.UUID != "" {
				folders = append(folders, root+stream+"/"+cur.UUID+"/")
			}
			g.Body.Close()
		}
		var contents []s3types.Object
		for _, f := range folders {
			out, err := client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String(st.Bucket), Prefix: aws.String(f + wire.S3SubscribersDir + "/"), MaxKeys: aws.Int32(replStreamMaxSubscribers)})
			if err != nil {
				return nil, err
			}
			contents = append(contents, out.Contents...)
		}
		for _, o := range contents {
			if len(subs) >= replStreamMaxSubscribers {
				return subs, nil
			}
			g, err := client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(st.Bucket), Key: o.Key})
			if err != nil {
				continue
			}
			var sub wire.S3Subscriber
			err = json.NewDecoder(io.LimitReader(g.Body, 64<<10)).Decode(&sub)
			g.Body.Close()
			if err == nil && sub.Cluster != "" {
				sub.Stream = stream // where it was found, whatever it says
				subs = append(subs, sub)
			}
		}
	}
	return subs, nil
}

// subscriberReplica is a remote child as an external replica of the master, with the fields of
// a local child read from its subscriber object (its replication row for the link), its
// cluster "<cluster> on <uri>", a link to its replication-manager, when it was last seen; its
// threads and state those of its row as the source sees it (subscriberRow).
func (cluster *Cluster) subscriberReplica(sub wire.S3Subscriber, publishedSeq int64, now time.Time) ExternalReplica {
	e := ExternalReplica{Name: cdcLinkPrefix + "feed", Server: sub.Server, Flavor: sub.Flavor, Cluster: sub.Cluster, URI: sub.URI, Remote: true, Transport: wire.TransportS3, LastSeen: sub.Time, Account: sub.Account, Link: sub.APIPublicURL}
	r := cluster.subscriberRow(sub, now)
	row := r.SlaveStatus
	e.Name = sub.Stream // its channel: the index stream it reads (linkChannel)
	if e.Name == "" {
		e.Name = config.ReplicationStreamAll
	}
	e.Plugin, e.PluginType, e.PluginLabel, e.PluginIcon = r.Plugin, r.PluginType, r.PluginLabel, r.PluginIcon
	if r.Transport != "" {
		e.Transport = r.Transport
	}
	e.CopyRunning, e.ApplyRunning, e.GTID = row.SlaveIORunning.String == "Yes", row.SlaveSQLRunning.String == "Yes", row.GtidSlavePos.String
	if row.SecondsBehindMaster.Valid {
		e.LagSeconds = row.SecondsBehindMaster.Int64
	}
	if row.LastIOError.String != "" {
		e.LastError = row.LastIOError.String
	} else if row.LastSQLError.String != "" {
		e.LastError = row.LastSQLError.String
	}
	e.State = cluster.externalReplicaState(row)
	if e.PluginLabel == "" {
		m := cluster.cdcManifestOf(replStreamPlugin)
		e.Plugin, e.PluginType, e.PluginLabel, e.PluginIcon = m.Name, m.Type, m.Label, m.Icon
	}
	if publishedSeq > sub.AppliedSeq {
		e.LagCheckpoints = publishedSeq - sub.AppliedSeq
	}
	return e
}

// publishReplSubscriber writes this cluster's subscriber object for its S3 feed: its URI, its
// public address, its replication row for the link, at the checkpoint interval, in the
// background (never on the monitor's goroutine). The source lists them (GetRemoteChildClusters).
// A feed switched off still writes it, Stopped: the source reads a STOP SLAVE, not a silence.
func (cluster *Cluster) publishReplSubscriber() {
	if strings.TrimSpace(cluster.Conf.ReplicationPluginFeedS3Provider) == "" {
		return
	}
	uri := cluster.Conf.Cloud18InstanceURI()
	if CheckReplicationStreamName(uri) != nil || uri == "" {
		return // the source shows no remote child without the destination's URI
	}
	interval := time.Duration(cluster.replPluginCheckpointMs()) * time.Millisecond
	last, _ := cluster.replSubscriberWritten.Load().(time.Time)
	if time.Since(last) < interval || !cluster.replSubscriberWriting.CompareAndSwap(false, true) {
		return
	}
	m := cluster.GetMaster()
	if m == nil {
		cluster.replSubscriberWriting.Store(false)
		return
	}
	flavor := ""
	if m.DBVersion != nil {
		flavor = m.DBVersion.Flavor
	}
	ver, _ := json.Marshal(m.DBVersion)
	applied := map[string]int64{}
	for _, s := range cluster.ReplicationStreams() {
		if s.Side == "feed" {
			applied[s.Stream] = s.AppliedSeq
		}
	}
	names, defs := cluster.replFeedIndexes()
	type one struct {
		path string
		sub  wire.S3Subscriber
	}
	var all []one
	for _, index := range names {
		path := cluster.replStreamTOML("feed", index)
		link := strings.TrimSuffix(filepath.Base(path), ".toml")
		row, _ := json.Marshal(m.Replications.Named(cdcLinkPrefix + link))
		all = append(all, one{path, wire.S3Subscriber{URI: uri, Cluster: cluster.Name, Server: m.URL, Flavor: flavor, DBVersion: ver, APIPublicURL: cluster.Conf.APIPublicURL,
			Account: cluster.Conf.ReplicationPluginFeedCloud18User, Replication: row, Stopped: !cluster.Conf.ReplicationPluginFeedEnabled || replStreamResetPending(path) != "",
			AppliedSeq: applied[index], Stream: index, Index: defs[index], Reset: replStreamResetPending(path)}})
	}
	go func() {
		defer cluster.replSubscriberWriting.Store(false)
		for _, o := range all {
			if err := cluster.writeReplSubscriber(o.path, o.sub); err != nil {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlDbg, "S3 CDC feed of %s: subscriber object of stream %s not written: %s", cluster.Name, o.sub.Stream, err)
				return
			}
		}
		cluster.replSubscriberWritten.Store(time.Now())
	}()
}

func (cluster *Cluster) writeReplSubscriber(path string, sub wire.S3Subscriber) error {
	var cfg wire.Config
	if _, err := toml.DecodeFile(path, &cfg); err != nil {
		return err
	}
	v, ok := cluster.replStreamKeys.Load(path)
	if !ok {
		return errors.New("the stream's keys are not resolved yet")
	}
	k, err := v.(replStreamKeys)()
	if err != nil {
		return err
	}
	client, err := s3helper.NewClient(k.AccessKey, k.SecretKey, k.SessionToken, cfg.S3.Region, cfg.S3.Endpoint)
	if err != nil {
		return err
	}
	sub.Time = time.Now().UTC().Format(time.RFC3339)
	b, err := json.Marshal(sub)
	if err != nil {
		return err
	}
	// under the version this reader reads (its feed's applied position), the stream's own folder
	// before its first version
	dir := strings.Trim(cfg.S3.Prefix, "/")
	if a, err := wire.ReadAppliedFile(wire.AppliedPath(path)); err == nil && a.Stream != "" {
		dir += "/" + a.Stream
	}
	key := dir + "/" + wire.S3SubscribersDir + "/" + sub.URI + "/" + sub.Cluster
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_, err = client.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(cfg.S3.Bucket), Key: aws.String(key), Body: bytes.NewReader(b), ContentLength: aws.Int64(int64(len(b)))})
	return err
}

// externalServerName is <uri>/<cluster> (the plugin travels in ReplicationType, which picks the
// logo); the bucket path of an S3 publish no one subscribed to yet.
func externalServerName(e ExternalReplica) string {
	if e.Cluster == "" {
		return e.Destination
	}
	if e.URI == "" {
		return e.Cluster
	}
	return e.URI + "/" + e.Cluster
}

// externalReplicaRow is the replication row of an external replica built from its fields (the
// S3 publish, which has no replica side here), in the JSON of a replication.
func externalReplicaRow(e ExternalReplica) json.RawMessage {
	yes := map[bool]string{true: "Yes", false: "No"}
	row := dbhelper.SlaveStatus{ConnectionName: sql.NullString{String: e.Name, Valid: true}, Kind: string(ReplicationKindCDC), UsingGtid: sql.NullString{String: "Slave_Pos", Valid: true},
		SlaveIORunning: sql.NullString{String: yes[e.CopyRunning], Valid: true}, SlaveSQLRunning: sql.NullString{String: yes[e.ApplyRunning], Valid: true},
		SecondsBehindMaster: sql.NullInt64{Int64: e.LagSeconds, Valid: true}, GtidIOPos: sql.NullString{String: e.GTID, Valid: e.GTID != ""},
		GtidSlavePos: sql.NullString{String: e.GTID, Valid: e.GTID != ""}, LastSQLError: sql.NullString{String: e.LastError, Valid: e.LastError != ""}}
	b, _ := json.Marshal(replicationJSON{SlaveStatus: row, Plugin: e.Plugin, PluginType: e.PluginType, PluginLabel: e.PluginLabel, PluginIcon: e.PluginIcon, Transport: e.Transport})
	return b
}
