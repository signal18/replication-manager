// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"fmt"
	"time"

	"github.com/signal18/replication-manager/plugins/replication/wire"
	"github.com/signal18/replication-manager/config"
)

// CDCIndexStatus is one index of an analytic child as the GUI shows it: its definition, where it
// writes, the feed that fills it and where that feed is (its init, then its apply), the CDC work
// tables its destination may use, and the source it reads with which user.
type CDCIndexStatus struct {
	config.ReplicationPluginIndex
	// Destination: the denormalized table, schema.table; Plugin: the plugin whose link writes it;
	// ApplyPlugin: the plugin whose binary applies its engine when that is another one (the
	// enterprise DuckDB plugin for a DuckDB index of the MariaDB destination)
	Destination string `json:"destinationTable"`
	Plugin      string `json:"plugin"`
	ApplyPlugin string `json:"applyPlugin,omitempty"`
	// State: init (its first fill running), applying (filled, the binlog applied), failing (filled,
	// its apply failing and retried: Error says why, WARN0243 on the target server), waiting (the
	// feed holds it, its init not started), stopped (the feed is not running: Error says why)
	State string `json:"state"`
	Error string `json:"error,omitempty"`
	// MergeEvery: the index's merge interval in seconds, its own or the child's (0: live);
	// LastMerge, NextMerge: its last merge and the next one due (RFC 3339); WaitingMB: what its
	// process has not applied yet
	MergeEvery int    `json:"mergeEvery"`
	LastMerge  string `json:"lastMerge,omitempty"`
	NextMerge  string `json:"nextMerge,omitempty"`
	WaitingMB  int64  `json:"waitingMb"`
	// the self-tuned merge period (CDC_CORE.md): MergeEveryMax, the longest period in seconds (its
	// own merge-interval-max or the child's, resolved; equal to MergeEvery: the self-tuning off);
	// from its running process, MergePeriodMs the period the next merge waits from the end of the
	// last one, LastMergeTookMs and MergeAvgMs the last merge's duration and the moving average of
	// the durations, MergeBehind the merges cannot keep up at the maximum (WARN0375)
	MergeEveryMax   int   `json:"mergeEveryMax"`
	MergePeriodMs   int64 `json:"mergePeriodMs,omitempty"`
	LastMergeTookMs int64 `json:"lastMergeTookMs,omitempty"`
	MergeAvgMs      int64 `json:"mergeAvgMs,omitempty"`
	MergeBehind     bool  `json:"mergeBehind,omitempty"`
	// Init: the first fill's rows read against the source's estimate (approximate), its start and end
	Init *wire.InitProgress `json:"initProgress,omitempty"`
	// WorkTables: the CDC tables of the destination (replication_manager_schema), made at the
	// first change after the init as the engine needs them (a staging, a rebuild by partition)
	WorkTables []string `json:"workTables"`
	// the source: its cluster, the server read, the GTID captured and applied, the database
	// user the plugin reads the binlog and runs the SELECT with (its name only, never a
	// secret) and which repman user that is
	SourceCluster string `json:"sourceCluster,omitempty"`
	SourceHost    string `json:"sourceHost,omitempty"`
	CapturedGTID  string `json:"capturedGtid,omitempty"`
	AppliedGTID   string `json:"appliedGtid,omitempty"`
	SourceUser    string `json:"sourceUser,omitempty"`
	SourceUserIs  string `json:"sourceUserIs,omitempty"`
	// Versions: the versions of the index's destination table (current, building, old: UUID,
	// snapshot GTID, date); VersionNote the last version dropped or aborted, VersionWaiting what a
	// build waits for (free space)
	Versions       []wire.IndexVersions `json:"versions,omitempty"`
	VersionNote    string               `json:"versionNote,omitempty"`
	VersionWaiting string               `json:"versionWaiting,omitempty"`
	// InFlight: the micro checkpoints in flight the reader's self-tuning holds now
	InFlight int `json:"inFlight,omitempty"`
	// PushInFlight: the checkpoint uploads its publisher runs at once now (its self-tuning)
	PushInFlight int `json:"pushInFlight,omitempty"`
	// Stages: the time each stage of its feed's builds took (wire.Status.Stages)
	Stages []wire.StageTime `json:"stages,omitempty"`
	// ReloadRequired: why its build was dropped and built again from scratch (a version a stop of
	// its reader interrupted), until a new version starts; "" none
	ReloadRequired string `json:"reloadRequired,omitempty"`
	// SourceReaders, SourceReadNote: the sessions its last init read the source with, and why one
	// only when more were asked
	SourceReaders  int    `json:"sourceReaders,omitempty"`
	SourceReadNote string `json:"sourceReadNote,omitempty"`
	// PkOnlyRefused: why its target keeps one lookup key per joined source table although
	// replication-plugin-index-pk-only is on; "" none (PK-only, or the setting off)
	PkOnlyRefused string `json:"pkOnlyRefused,omitempty"`
	// SortKeyNote: why the parts of its current build are not all sorted whole by its sort-key (a
	// part over replication-plugin-sort-key-memory-mb sorted in runs, a column not in its rows),
	// WARN0385; "" none
	SortKeyNote string `json:"sortKeyNote,omitempty"`
	// SourceLanes: the lanes of the driving key its last init's readers read at once (0: one)
	SourceLanes int `json:"sourceLanes,omitempty"`
	// Build: the version of its table being built (a first build, a reload, a reseed), nil when
	// none: what the GUI shows as the reload's progress (indexBuildOf)
	Build *IndexBuild `json:"build,omitempty"`
}

// IndexBuild is the progress of the version of an index being built, as its reader and its source
// read say it:
//   - Phase: reading (the source read and the load at once), loading (the source read done, the
//     rows still being loaded), finishing (its init's end: count, assembly, its partitions packed or
//     published), catching-up (loaded, the changes since its snapshot applied, switched in once
//     caught up), waiting (for room on the target: Waiting says);
//   - Percent: of the phase: the rows loaded against the rows expected (the rows read once the read
//     is done, else the source's estimate) while reading and loading; the partitions done against
//     the partitions given while finishing (when the destination works per partition); 100 when
//     catching up; -1 unknown;
//   - RowsRead, RowsExpected (the rows read once the read is done; before, the source read's
//     estimate (the driving table's statistics on the source), else the rows of the version it
//     replaces; 0 only when none is known), RowsLoaded (RowsKnown false: a process restarted during
//     the build and cannot tell them), PartsDone and PartsTotal, CheckpointsApplied and
//     CheckpointsWaiting (its stream's), StartedAt and ReadDoneAt (RFC 3339), RowsPerSecond loaded
//     since its start, ETASeconds the phase's end at that rate (0 unknown).
type IndexBuild struct {
	Version            string `json:"version"`
	Phase              string `json:"phase"`
	Percent            int    `json:"percent"`
	RowsRead           int64  `json:"rowsRead"`
	RowsExpected       int64  `json:"rowsExpected"`
	RowsLoaded         int64  `json:"rowsLoaded"`
	RowsKnown          bool   `json:"rowsKnown"`
	PartsDone          int64  `json:"partsDone,omitempty"`
	PartsTotal         int64  `json:"partsTotal,omitempty"`
	CheckpointsApplied int64  `json:"checkpointsApplied"`
	CheckpointsWaiting int64  `json:"checkpointsWaiting"`
	StartedAt          string `json:"startedAt,omitempty"`
	ReadDoneAt         string `json:"readDoneAt,omitempty"`
	RowsPerSecond      int64  `json:"rowsPerSecond,omitempty"`
	ETASeconds         int64  `json:"etaSeconds,omitempty"`
	Waiting            string `json:"waiting,omitempty"`
}

// The phases of IndexBuild: the reader's (wire.Build*), and reading, its loading while the source
// read is not done.
const IndexBuildReading = "reading"

// indexBuildOf is the IndexBuild of index name from its feed's status at now, nil when no version
// of it is being built.
func indexBuildOf(name string, st *wire.Status, now time.Time) *IndexBuild {
	if st == nil {
		return nil
	}
	var p *wire.BuildProgress
	for i := range st.Builds {
		if st.Builds[i].Index == name {
			p = &st.Builds[i]
			break
		}
	}
	if p == nil {
		return nil
	}
	b := &IndexBuild{Version: p.UUID, Phase: p.Phase, Percent: -1, RowsLoaded: p.RowsLoaded, RowsKnown: p.RowsKnown, PartsDone: p.PartsDone, PartsTotal: p.PartsTotal,
		CheckpointsApplied: p.AppliedSeq, CheckpointsWaiting: p.Waiting, StartedAt: p.StartedAt, Waiting: p.WaitingFor}
	for _, in := range st.Inits {
		if in.Index == name {
			b.RowsRead, b.ReadDoneAt = in.Rows, in.DoneAt
			b.RowsExpected = in.Estimate
			if in.DoneAt != "" {
				b.RowsExpected = in.Rows
			}
			if in.StartedAt != "" {
				b.StartedAt = in.StartedAt
			}
		}
	}
	if b.RowsExpected == 0 {
		// no estimate from the source read: the rows of the version it replaces (the live index's)
		b.RowsExpected = p.PreviousRows
	}
	if b.Phase == wire.BuildLoading && b.ReadDoneAt == "" && b.RowsRead > 0 {
		b.Phase = IndexBuildReading
	}
	elapsed := int64(0)
	if t, err := time.Parse(time.RFC3339, b.StartedAt); err == nil && now.After(t) {
		elapsed = int64(now.Sub(t).Seconds())
	}
	if b.RowsKnown && elapsed > 0 {
		b.RowsPerSecond = b.RowsLoaded / elapsed
	}
	switch b.Phase {
	case IndexBuildReading, wire.BuildLoading:
		if b.RowsKnown && b.RowsExpected > 0 {
			b.Percent = int(min(100, b.RowsLoaded*100/b.RowsExpected))
			if b.RowsPerSecond > 0 && b.RowsExpected > b.RowsLoaded {
				b.ETASeconds = (b.RowsExpected - b.RowsLoaded) / b.RowsPerSecond
			}
		}
	case wire.BuildFinishing:
		if b.PartsTotal > 0 {
			b.Percent = int(b.PartsDone * 100 / b.PartsTotal)
			// the partitions left at the pace of the ones done since the version's end began
			if t, err := time.Parse(time.RFC3339, p.FinishingAt); err == nil && b.PartsDone > 0 && now.After(t) {
				b.ETASeconds = int64(now.Sub(t).Seconds()) * (b.PartsTotal - b.PartsDone) / b.PartsDone
			}
		}
	case wire.BuildCatchingUp:
		b.Percent = 100
	}
	return b
}

// ReplicationPluginIndexStatus is every index of the cluster (replication-plugin-index) with what
// its feed says of it, in the indexes' order.
func (cluster *Cluster) ReplicationPluginIndexStatus() []CDCIndexStatus {
	// each index is read from the feed that holds it: the child's own plugin, or its index's own
	// destination's or its engine's apply provider's (S3, DuckDB: a process of their own)
	feeds := map[string]*CDCFeedState{}
	for _, r := range cluster.CDCReplications() {
		if c, ok := r.(CDCReplication); ok {
			if s, err := c.Feed(); err == nil {
				s := s
				for _, i := range s.Config.Indexes {
					feeds[i.Name] = &s
				}
			}
		}
	}
	out := []CDCIndexStatus{}
	for _, idx := range cluster.Conf.ReplicationPluginIndexList() {
		feed := feeds[idx.Name]
		s := CDCIndexStatus{ReplicationPluginIndex: idx, Destination: idx.SlaveSchema + "." + idx.SlaveTable,
			WorkTables: wire.CDCWorkTables(idx.Name, idx.SlaveSchema, idx.SlaveTable), State: "stopped", MergeEvery: cluster.indexMergeInterval(idx)}
		if s.MergeEvery > 0 {
			s.MergeEveryMax = cluster.indexMergeIntervalMax(idx)
		}
		s.Plugin, s.ApplyPlugin = cluster.analyticIndexLink(idx)
		if feed != nil {
			s.SourceCluster, s.SourceHost, s.SourceUser = feed.Config.SourceCluster, feed.Config.Source.Host, feed.Config.Source.User
			s.SourceUserIs = cluster.cdcSourceUserIs(feed.Config.Source.User)
			switch {
			case !feed.Running:
				s.Error = feed.StoppedReason
			case feed.Status != nil:
				f := indexStateOf(idx.Name, feed.Status)
				s.CapturedGTID, s.AppliedGTID, s.Error, s.Init, s.State = f.CapturedGTID, f.AppliedGTID, f.Error, f.Init, f.State
				s.LastMerge, s.NextMerge, s.WaitingMB = f.LastMerge, f.NextMerge, f.WaitingMB
				s.MergePeriodMs, s.LastMergeTookMs, s.MergeAvgMs, s.MergeBehind = f.MergePeriodMs, f.LastMergeTookMs, f.MergeAvgMs, f.MergeBehind
				s.Versions, s.VersionNote, s.VersionWaiting, s.InFlight, s.PushInFlight = f.Versions, f.VersionNote, f.VersionWaiting, f.InFlight, f.PushInFlight
				s.Stages, s.ReloadRequired, s.PkOnlyRefused, s.SortKeyNote = f.Stages, f.ReloadRequired, f.PkOnlyRefused, f.SortKeyNote
				s.SourceReaders, s.SourceReadNote, s.SourceLanes = f.SourceReaders, f.SourceReadNote, f.SourceLanes
				s.Build = indexBuildOf(idx.Name, feed.Status, time.Now())
			}
		}
		if (s.State == "waiting" || s.State == "stopped") && s.Error == "" {
			// an index waits on its child's master (its position and work tables live there):
			// the status says so, never a bare "waiting"
			s.Error = cluster.childMasterDownReason()
		}
		out = append(out, s)
	}
	return out
}

// childMasterDownReason says why a CDC index or feed of this (child) cluster cannot start or go on
// when its master is missing or down: its position and its CDC work tables live on that master;
// "" when the master is up.
func (cluster *Cluster) childMasterDownReason() string {
	m := cluster.GetMaster()
	if m == nil {
		return fmt.Sprintf("child master of %s unknown: the index's position and work tables live on it; it starts once the cluster has a master", cluster.Name)
	}
	if m.IsDown() {
		return fmt.Sprintf("child master %s is down (%s): the index's position and work tables live on it; it starts once the master is back", m.URL, m.State)
	}
	return ""
}

// cdcSourceUserIs names which repman user the feed's source user is: the monitoring user
// (db-servers-credential), the replication user (replication-credential), or "" another one.
func (cluster *Cluster) cdcSourceUserIs(user string) string {
	switch user {
	case "":
		return ""
	case cluster.GetDbUser():
		return "the monitoring user (db-servers-credential)"
	case cluster.GetRplUser():
		return "the replication user (replication-credential)"
	}
	return ""
}

// indexStateOf is what the running feed's status says of index name: its positions, its init, and
// its state (waiting, init, applying, failing).
func indexStateOf(name string, st *wire.Status) CDCIndexStatus {
	var s CDCIndexStatus
	s.CapturedGTID, s.AppliedGTID, s.Error = st.GTID, st.AppliedGTID, st.Error
	s.LastMerge, s.NextMerge, s.WaitingMB = st.MergedAt, st.NextMergeAt, st.PendingMB
	s.MergePeriodMs, s.LastMergeTookMs, s.MergeAvgMs, s.MergeBehind = st.MergePeriodMs, st.MergeTookMs, st.MergeAvgMs, st.MergeBehind
	s.Versions, s.VersionNote, s.VersionWaiting, s.InFlight, s.PushInFlight = st.Versions, st.VersionNote, st.VersionWaiting, st.InFlight, st.PushInFlight
	s.Stages, s.ReloadRequired, s.PkOnlyRefused, s.SortKeyNote = st.Stages, st.ReloadRequired[name], st.PkOnlyRefused[name], st.SortKeyNotes[name]
	s.SourceReaders, s.SourceReadNote, s.SourceLanes = st.SourceReaders, st.SourceReadNote, st.SourceLanes
	s.State = "waiting"
	for i := range st.Inits {
		if st.Inits[i].Index == name {
			p := st.Inits[i]
			s.Init = &p
			if p.DoneAt == "" && p.StartedAt != "" {
				s.State = "init"
			}
		}
	}
	for _, n := range st.IndexesReady {
		if n == name {
			s.State = "applying"
		}
	}
	// an apply that fails is retried as is: never shown as applying (a ColumnStore index sat
	// "applying" while each checkpoint failed)
	if st.ApplyError != "" {
		s.Error = st.ApplyError
		if s.State == "applying" {
			s.State = "failing"
		}
	}
	return s
}
