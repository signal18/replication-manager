// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"encoding/json"
	"hash/crc64"
	"strconv"
	"sync"

	"github.com/signal18/replication-manager/utils/gtid"
	"github.com/signal18/replication-manager/utils/version"
)

// CDCLink is monitor_cdc (MONITOR_PLUGIN.md): a CDC link of this cluster's master as a monitored
// object of its own: a remote destination (an S3 subscriber), or the stream of a publish no one reads
// yet. Its check reads the stream (the publish status, the subscriber object: position, lag,
// continuity, liveness); it is listed with the servers because it is a monitored object, with the
// same replication view as a native replication and a CDC info section.
type CDCLink struct {
	MonitorBase
	IsSlave      bool              `json:"isSlave"`
	Ignored      bool              `json:"ignored"`
	DBVersion    json.RawMessage   `json:"dbVersion"`
	Replications []json.RawMessage `json:"replications"`
	CurrentGtid  *gtid.List        `json:"currentGtid"`
	SlaveGtid    *gtid.List        `json:"slaveGtid"`
	// ReadOnly: a CDC copy is always read only
	ReadOnly string `json:"readOnly"`
	// ReplicationType: the plugin type of the link (cdc), what chooses its logo
	ReplicationType  string          `json:"replicationType"`
	CrossClusterLink bool            `json:"crossClusterLink"`
	Link             ExternalReplica `json:"link"`
	CDCInfo          *CDCInfo        `json:"cdcInfo,omitempty"`
	// Remote: the link's other side as its replication-manager answers (monitor_cdc_remote.go);
	// nil before its first read, or for a publish no one reads
	Remote *CDCRemote `json:"remote,omitempty"`
	mu     sync.Mutex
}

// CDCInfo is the CDC info section of a link (its card and its table row's details).
type CDCInfo struct {
	Index           string                  `json:"index"`
	Path            string                  `json:"path,omitempty"` // the stream in the bucket, s3://bucket/prefix
	Provider        string                  `json:"provider,omitempty"`
	RunsAs          string                  `json:"runsAs,omitempty"`
	StartedBy       string                  `json:"startedBy,omitempty"`
	PublishedSeq    int64                   `json:"publishedSeq"`
	AppliedSeq      int64                   `json:"appliedSeq"`
	LagSeconds      int64                   `json:"lagSeconds"`
	LagCheckpoints  int64                   `json:"lagCheckpoints"`
	LastCheckpoint  string                  `json:"lastCheckpoint,omitempty"` // RFC 3339: the status time (publish) or the subscriber's last-seen time
	CheckpointBytes int64                   `json:"checkpointBytes,omitempty"`
	PublishedBytes  int64                   `json:"publishedBytes,omitempty"`
	Usage           *ReplicationStreamUsage `json:"usage,omitempty"`
	DestSchema      string                  `json:"destSchema,omitempty"`
	TargetEngine    string                  `json:"targetEngine,omitempty"`
	PendingReset    string                  `json:"pendingReset,omitempty"`
}

var _ Monitor = (*CDCLink)(nil)

// newCDCLink is the monitored object of the link e, from its replication row (the JSON of a
// replication) and its engine version (nil: its flavour only).
func newCDCLink(cluster *Cluster, e ExternalReplica, row json.RawMessage, dbVersion json.RawMessage, info *CDCInfo) *CDCLink {
	name := externalServerName(e)
	l := &CDCLink{MonitorBase: MonitorBase{MonitorKind: MonitorKindCDC, Id: "cdc-" + strconv.FormatUint(crc64.Checksum([]byte(name), crc64.MakeTable(crc64.ISO)), 10),
		Name: name, URL: name, Host: name, State: e.State, PrevState: e.State, ClusterGroup: cluster},
		IsSlave: true, Ignored: true, Link: e, DBVersion: dbVersion, ReplicationType: e.PluginType, ReadOnly: "ON", CrossClusterLink: true, CDCInfo: info}
	if len(l.DBVersion) == 0 {
		l.DBVersion, _ = json.Marshal(map[string]string{"flavor": e.Flavor})
	}
	l.Replications = []json.RawMessage{}
	if len(row) > 0 {
		l.Replications = []json.RawMessage{row}
	}
	if e.GTID != "" {
		l.SlaveGtid = gtid.NewList(e.GTID)
		l.CurrentGtid = gtid.NewList(e.GTID)
	}
	return l
}

// Check is the link's per-tick check: its state from its replication row by the replicas' rule
// (externalReplicaState), its previous state kept. The link itself is read from the stream by the
// cluster's refresh (refreshExternalReplicas), which builds it again every tick.
func (l *CDCLink) Check(wg *sync.WaitGroup) {
	if wg != nil {
		defer wg.Done()
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.setState(l.Link.State)
}

func (l *CDCLink) IsDown() bool    { return l.State == stateFailed || l.State == stateSuspect }
func (l *CDCLink) IsRunning() bool { return l.Link.CopyRunning && l.Link.ApplyRunning }

// GetVersion: the destination's engine version, nil when only its flavour is known.
func (l *CDCLink) GetVersion() *version.Version {
	var v version.Version
	if json.Unmarshal(l.DBVersion, &v) != nil || v.Major == 0 {
		return nil
	}
	return &v
}

// Role: a link is always a replica of this cluster's master.
func (l *CDCLink) Role() string { return MonitorRoleReplica }

// StatusSummary: none, a link's state is its status.
func (l *CDCLink) StatusSummary() (string, string) { return "", "" }

// StatusValues are the CDC info's numbers as key/values.
func (l *CDCLink) StatusValues() map[string]string {
	out := map[string]string{}
	if i := l.CDCInfo; i != nil {
		out["PUBLISHED_SEQ"], out["APPLIED_SEQ"] = strconv.FormatInt(i.PublishedSeq, 10), strconv.FormatInt(i.AppliedSeq, 10)
		out["LAG_SECONDS"], out["LAG_CHECKPOINTS"] = strconv.FormatInt(i.LagSeconds, 10), strconv.FormatInt(i.LagCheckpoints, 10)
		out["CHECKPOINT_BYTES"], out["PUBLISHED_BYTES"] = strconv.FormatInt(i.CheckpointBytes, 10), strconv.FormatInt(i.PublishedBytes, 10)
		if i.Usage != nil {
			out["STREAM_OBJECTS"], out["STREAM_BYTES"] = strconv.FormatInt(i.Usage.Objects, 10), strconv.FormatInt(i.Usage.Bytes, 10)
		}
	}
	return out
}

// VariableValues: a link has no variables of its own.
func (l *CDCLink) VariableValues() map[string]string { return map[string]string{} }

// ProvisionSections: a link is not provisioned by this replication-manager.
func (l *CDCLink) ProvisionSections() map[string]map[string]string { return nil }

var _ Replicator = (*CDCLink)(nil)

// ReplicationLinks: the link's one replication, decoded from its row as a detached object (its
// verbs answer an error: acting on the link goes to its remote replication-manager, api_cdc_link.go).
func (l *CDCLink) ReplicationLinks() ReplicationList {
	var out ReplicationList
	b, err := json.Marshal(l.Replications)
	if err != nil || json.Unmarshal(b, &out) != nil {
		return nil
	}
	return out
}
