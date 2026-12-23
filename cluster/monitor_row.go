// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/signal18/replication-manager/plugins/replication/wire"
	"github.com/signal18/replication-manager/utils/dbhelper"
	"github.com/signal18/replication-manager/utils/gtid"
)

// The row of a monitored object (MONITOR_PLUGIN.md, "The row of a monitored object"): the servers
// table and the cards show one row per monitored object and one per replication link, each described
// here in one shape; the GUI renders it with no per-kind branch. Each kind describes itself once
// (Row on the Monitor interface), each link once (replicationRow); MonitorRows orders them. The row
// is a view: each object keeps its one state and its own JSON.

// MonitorKindReplication is the kind of a link's row (a replication, not a monitored object).
const MonitorKindReplication = "replication"

// The row states: a server state's health, the role apart (rowRoleState).
const (
	RowStateRunning     = "running"
	RowStateLate        = "late"
	RowStateError       = "error"
	RowStateFailed      = "failed"
	RowStateSuspect     = "suspect"
	RowStateMaintenance = "maintenance"
)

// The role suffixes, the form of MASTER-VMaster.
const (
	RowSuffixVMaster = "VMaster"
	RowSuffixIdx     = "Idx"
	RowSuffixCdc     = "Cdc"
)

// The position kinds of the position column (its header): a MariaDB GTID, MySQL's executed set,
// or a binary log file:position.
const (
	RowPositionGTID      = "gtid"
	RowPositionMySQLGTID = "mysql-gtid"
	RowPositionFile      = "file"
)

// The actions a row's menu offers, each one existing endpoint with its ACL rule:
//   - RowActionServer, RowActionApp: the object's own menu (the server's, the app's: their actions);
//   - the parent's actions on a child's master (its cluster's stop-slave, start-slave);
//   - a link's actions (replication-link-actions, by its name; the index reload);
//   - a CDC link's (cdc-links actions on its remote replication-manager, the S3 publish switch);
//   - the status of a link (its JSON, no call).
const (
	RowActionServer             = "server"
	RowActionApp                = "app"
	RowActionChildStop          = "child-stop"
	RowActionChildStart         = "child-start"
	RowActionLinkStop           = "link-stop"
	RowActionLinkStart          = "link-start"
	RowActionLinkSkipEvent      = "link-skip-event"
	RowActionLinkResetPositions = "link-reset-positions"
	RowActionIndexReload        = "index-reload"
	RowActionCDCStart           = "cdc-start"
	RowActionCDCStop            = "cdc-stop"
	RowActionCDCResetStream     = "cdc-reset-stream"
	RowActionOpenInstance       = "open-instance"
	RowActionPublishSwitch      = "publish-switch"
	RowActionStatus             = "status"
)

// MonitorRow is one row of the servers table and of the cards.
type MonitorRow struct {
	Id string `json:"id"`
	// Name: as the table names it (a server by its host alone, unless another server shares it);
	// Title: in full (host:port), its tooltip and its card's title
	Name  string `json:"name"`
	Title string `json:"title"`
	Kind  string `json:"kind"`
	// ObjectId, Cluster: the monitored object the row shows (a link: its target's) and its cluster
	ObjectId string `json:"objectId"`
	Cluster  string `json:"cluster"`
	// Product, Flavor: the logo (mariadb, mysql, postgresql, redis/valkey, memcached, manticore;
	// a link: the product it writes into, its target's)
	Product string `json:"product"`
	Flavor  string `json:"flavor"`
	// Role, RoleSuffix, State: the badge (rowRoleState); OwnRole: its role in its own cluster when
	// the row shows it from another (a child's master in its parent's table)
	Role       string `json:"role"`
	RoleSuffix string `json:"roleSuffix,omitempty"`
	State      string `json:"state"`
	OwnRole    string `json:"ownRole,omitempty"`
	// Status, StatusLevel: its monitor's own status in one word and its level (StatusSummary),
	// internal: the GUI shows repman's one vocabulary (the row's role and state, the WARN/ERR states
	// with their message), never a product's word (GREEN, READY, LOADING...)
	Status      string `json:"-"`
	StatusLevel string `json:"-"`
	// ParentId: the row it hangs from (a link's target, a child master's or CDC link's source master)
	ParentId string `json:"parentId,omitempty"`
	Source   string `json:"source,omitempty"`
	// Link: a link row's channel (its name on its target); Engine: what it writes into (its name's
	// parentheses: InnoDB, ColumnStore, DuckDB, S3, PostgreSQL, Memcached..., replication)
	Link   string `json:"link,omitempty"`
	Engine string `json:"engine,omitempty"`
	// IO, SQL, Delay, Position, PositionKind, UsingGtid: the replication columns, its link's or the
	// server's first channel's
	IO           string `json:"io"`
	SQL          string `json:"sql"`
	Delay        *int64 `json:"delay,omitempty"`
	Position     string `json:"position"`
	PositionKind string `json:"positionKind,omitempty"`
	UsingGtid    string `json:"usingGtid,omitempty"`
	// Signal: the replication signal after the logo (a link between two clusters); SignalStopped:
	// why it is stopped, "" running
	Signal        bool   `json:"signal,omitempty"`
	SignalStopped string `json:"signalStopped,omitempty"`
	// the server columns
	FailCount      string   `json:"failCount"`
	Maintenance    bool     `json:"maintenance"`
	ConfigDiff     bool     `json:"configDiff"`
	Preferred      bool     `json:"preferred"`
	Ignored        bool     `json:"ignored"`
	ReadOnly       bool     `json:"readOnly"`
	IgnoredRO      bool     `json:"ignoredRO"`
	EventScheduler bool     `json:"eventScheduler"`
	SemiSyncMaster bool     `json:"semiSyncMaster"`
	SemiSyncSlave  bool     `json:"semiSyncSlave"`
	Actions        []string `json:"actions"`
	// the details of the expanded row and the card: a link's, a CDC link's, an app's product monitor
	Details *RowLinkDetails `json:"details,omitempty"`
	// Loading: an index link whose index is being loaded (its first init in place) or reloaded (a
	// version built beside the live one), the badge its row shows instead of its role; nil none
	Loading *RowLoading       `json:"loading,omitempty"`
	CDCInfo *CDCInfo          `json:"cdcInfo,omitempty"`
	Remote  *CDCRemote        `json:"remote,omitempty"`
	Monitor *AppProductStatus `json:"monitor,omitempty"`
	// External: a link between this cluster and another as the cluster lists it (externalReplicas),
	// what the actions on a child's master and a CDC link act on
	External *ExternalReplica `json:"external,omitempty"`
	// Siblings: every link of the row's target from its parent (the stop of a child's master acts
	// on all of them)
	Siblings []string `json:"siblings,omitempty"`
}

// RowLinkDetails are a link's details: its plugin, its ends, its positions, its error.
type RowLinkDetails struct {
	Link    string `json:"link"`
	Plugin  string `json:"plugin"`
	Engine  string `json:"engine,omitempty"`
	From    string `json:"from"`
	Into    string `json:"into"`
	Applied string `json:"applied"`
	Read    string `json:"read"`
	// LagTransactions: the transactions read and not applied yet (read minus applied, domain by
	// domain); its delay in seconds is the row's
	LagTransactions int64  `json:"lagTransactions"`
	Error           string `json:"error,omitempty"`
	// Build, Init: an index link's version being built beside the live one (its phase, rows,
	// partitions, rate, its UUID) and its init's read (rows read, the source's estimate, the wait for
	// the source query), as the index card of the analytic child's settings shows them; nil none
	Build *IndexBuild        `json:"build,omitempty"`
	Init  *wire.InitProgress `json:"initProgress,omitempty"`
}

// RowLoading is the badge of an index link row while its index loads: Kind "reload" (a version
// built beside the live one) or "load" (an init in place, the index not serving yet), Percent of
// its phase (-1 unknown), Phase the build's (reading, loading, finishing, catching-up, waiting) or
// "waiting for the source" while its source query has sent no row, Note what it waits for.
type RowLoading struct {
	Kind    string `json:"kind"`
	Phase   string `json:"phase"`
	Percent int    `json:"percent"`
	Note    string `json:"note,omitempty"`
}

// indexLoading is the loading of an index link row from its index's build and init, nil when the
// index is neither being built beside nor loaded in place.
func indexLoading(state string, b *IndexBuild, in *wire.InitProgress) *RowLoading {
	switch {
	case b != nil:
		l := &RowLoading{Kind: "reload", Phase: b.Phase, Percent: b.Percent, Note: b.Waiting}
		if in != nil && in.Waiting != "" && b.RowsRead == 0 {
			l.Phase, l.Note = "waiting for the source", in.Waiting
		}
		return l
	case state == "init" && in != nil && in.DoneAt == "":
		l := &RowLoading{Kind: "load", Phase: "loading", Percent: -1, Note: in.Waiting}
		if in.Waiting != "" {
			l.Phase = "waiting for the source"
		} else if in.Estimate > 0 {
			l.Percent = int(min(100, in.Rows*100/in.Estimate))
		}
		return l
	}
	return nil
}

// rowRoleState splits a server state word into the row's role and state; rowStateWord joins them
// back (the GUI's badge words): Master, Slave, SlaveLate, SlaveErr, Relay..., Failed, Suspect,
// Maintenance. An index link's states (SlaveIdx...) are a Slave's, its suffix apart.
func rowRoleState(st string) (role, state string) {
	switch st {
	case stateSlave, stateSlaveIdx:
		return stateSlave, RowStateRunning
	case stateSlaveLate, stateSlaveIdxLate:
		return stateSlave, RowStateLate
	case stateSlaveErr, stateSlaveIdxErr:
		return stateSlave, RowStateError
	case stateRelay:
		return stateRelay, RowStateRunning
	case stateRelayLate:
		return stateRelay, RowStateLate
	case stateRelayErr:
		return stateRelay, RowStateError
	case stateFailed:
		return "", RowStateFailed
	case stateSuspect:
		return "", RowStateSuspect
	case stateMaintenance:
		return "", RowStateMaintenance
	}
	return st, RowStateRunning
}

// rowProduct is the logo's product of an engine or flavor name, lower case.
func rowProduct(name string) string {
	return strings.ToLower(strings.TrimSpace(name))
}

// rowChannel: the first replication of a list, a native channel before a CDC feed (the GUI's
// linksOf order), nil when none.
func rowChannel(l ReplicationList) Replication {
	for _, r := range l {
		if KindOf(r) == ReplicationKindNative {
			return r
		}
	}
	if len(l) > 0 {
		return l[0]
	}
	return nil
}

// setRowLink fills the replication columns from r's row.
func setRowLink(row *MonitorRow, r Replication) {
	if r == nil {
		return
	}
	ss := r.Row()
	row.IO, row.SQL = ss.SlaveIORunning.String, ss.SlaveSQLRunning.String
	d := ss.SecondsBehindMaster.Int64
	row.Delay = &d
	if row.UsingGtid == "" {
		row.UsingGtid = ss.UsingGtid.String
	}
}

// linkStoppedByOperator is the reason of a link stopped by its operator ("stopped by operator at
// <time>"), "" otherwise.
func linkStoppedByOperator(ss dbhelper.SlaveStatus) string {
	if ss.LastIOError.String == "" && ss.LastSQLError.String == "" && strings.HasPrefix(ss.SlaveSQLRunningState.String, cdcStoppedByOperatorPrefix) {
		return ss.SlaveSQLRunningState.String
	}
	return ""
}

// linkPosition is the position a link applied: its GTID, else its file:position.
func linkPosition(ss dbhelper.SlaveStatus) string {
	if ss.GtidSlavePos.String != "" {
		return ss.GtidSlavePos.String
	}
	if ss.RelayMasterLogFile.String == "" && ss.ExecMasterLogPos.String == "" {
		return ""
	}
	return ss.RelayMasterLogFile.String + ":" + ss.ExecMasterLogPos.String
}

// linkDisplayName is a link's channel as a row names it: an index link its index, a feed or a
// publish its stream (linkChannel), a native channel its name, "default" for the unnamed one.
func linkDisplayName(ss dbhelper.SlaveStatus) string {
	name := ss.ConnectionName.String
	if strings.HasPrefix(name, cdcLinkPrefix) {
		name = linkChannel(ss)
	}
	if name == "" {
		return "default"
	}
	return name
}

// isIndexLink: a CDC index link of a child (cdc:index-<index>).
func isIndexLink(name string) bool {
	return strings.HasPrefix(name, cdcLinkPrefix+replPluginIndexDestPrefix)
}

// clusterPositionKind is the position column's kind for the cluster's servers.
func (cluster *Cluster) clusterPositionKind() string {
	mysql := false
	for _, s := range cluster.Servers {
		if s == nil {
			continue
		}
		if s.HaveMariaDBGTID {
			return RowPositionGTID
		}
		if s.HaveMySQLGTID {
			mysql = true
		}
	}
	if mysql {
		return RowPositionMySQLGTID
	}
	return RowPositionFile
}

// serverTableName: a server as the servers table names it, by its host alone, unless another
// server of its cluster shares the host or repman monitors it on another port; serverTitle in full.
func serverTableName(server *ServerMonitor) string {
	shared := 0
	if server.ClusterGroup != nil {
		for _, s := range server.ClusterGroup.Servers {
			if s != nil && s.Host == server.Host {
				shared++
			}
		}
	}
	if shared > 1 || server.Port == "" {
		return serverTitle(server)
	}
	if server.MonitorPort != "" && server.MonitorPort != server.Port {
		return server.Host + " (monitored on :" + server.MonitorPort + ")"
	}
	return server.Host
}

func serverTitle(server *ServerMonitor) string {
	if server.Port == "" {
		return server.Host
	}
	t := server.Host + ":" + server.Port
	if server.MonitorPort != "" && server.MonitorPort != server.Port {
		t += " (monitored on :" + server.MonitorPort + ")"
	}
	return t
}

// Row is the server as cluster c's table shows it: one of c's servers, or the master of a child
// cluster of c (a replica of c's master there: its links from c say its state).
func (server *ServerMonitor) Row(c *Cluster) MonitorRow {
	own := server.ClusterGroup
	row := MonitorRow{Id: server.Id, Name: serverTableName(server), Title: serverTitle(server), Kind: MonitorKindRDBMS, ObjectId: server.Id,
		FailCount: fmt.Sprintf("%d/%d", server.FailCount, server.FailSuspectHeartbeat), Maintenance: server.IsMaintenance,
		ConfigDiff: server.HasConfigDiff, Preferred: server.Prefered, Ignored: server.Ignored, ReadOnly: server.ReadOnly == "ON",
		IgnoredRO: server.IgnoredRO, EventScheduler: server.HaveEventScheduler, SemiSyncMaster: server.SemiSyncMasterStatus,
		SemiSyncSlave: server.SemiSyncSlaveStatus, Signal: server.CrossClusterLink, Actions: []string{}}
	if own != nil {
		row.Cluster = own.Name
	}
	if server.DBVersion != nil {
		row.Product, row.Flavor = rowProduct(server.DBVersion.Flavor), rowProduct(server.DBVersion.Flavor)
	}
	if c != nil && own != nil && own != c {
		return server.childRow(c, row)
	}
	row.Role, row.State = rowRoleState(server.State)
	if server.IsVirtualMaster {
		row.RoleSuffix = RowSuffixVMaster
	}
	row.Actions = append(row.Actions, RowActionServer)
	setRowLink(&row, rowChannel(server.Replications))
	row.PositionKind = RowPositionFile
	if c != nil {
		row.PositionKind = c.clusterPositionKind()
	}
	switch row.PositionKind {
	case RowPositionGTID:
		if server.IsSlave && server.SlaveGtid != nil {
			row.Position = server.SlaveGtid.Sprint()
		} else if server.CurrentGtid != nil {
			row.Position = server.CurrentGtid.Sprint()
		}
	case RowPositionMySQLGTID:
		row.UsingGtid = server.GTIDExecuted
	default:
		file, pos := server.BinaryLogFile, server.BinaryLogPos
		if ch := rowChannel(server.NativeReplications()); server.IsSlave && ch != nil {
			file, pos = ch.Row().MasterLogFile.String, ch.Row().ExecMasterLogPos.String
		}
		row.Position = file + ":" + pos
	}
	if row.Signal {
		row.SignalStopped = server.ParentLinkStopped
		if row.SignalStopped == "" && server.State == stateSlaveErr {
			row.SignalStopped = "Replication of " + server.URL + " from its parent cluster stopped"
		}
	}
	return row
}

// childRow: a child cluster's master in its parent c's table, a replica of c's master (anything
// parent to child is a Slave): its state the worst of its links from c as c words its replicas
// (externalReplicas), its own Failed / Suspect / Maintenance first; its columns its first link
// from c; its actions the parent's stop and start of its links (its cluster's stop-slave).
func (server *ServerMonitor) childRow(c *Cluster, row MonitorRow) MonitorRow {
	row.OwnRole = server.State
	row.Actions = []string{RowActionChildStop, RowActionChildStart, RowActionStatus}
	if m := c.GetMaster(); m != nil {
		row.ParentId = m.Id
	}
	worst := ""
	rank := map[string]int{stateFailed: 0, stateSuspect: 1, stateMaintenance: 2, stateSlaveErr: 3, stateSlaveLate: 4, stateSlave: 5}
	consider := func(st string) {
		r, ok := rank[st]
		if !ok {
			return
		}
		if w, wok := rank[worst]; worst == "" || !wok || r < w {
			worst = st
		}
	}
	for _, e := range c.ExternalReplicas {
		if e.ServerID == server.Id {
			if row.External == nil {
				e := e
				row.External = &e
			}
			row.Siblings = append(row.Siblings, e.Name)
			consider(e.State)
		}
	}
	switch server.State {
	case stateFailed, stateSuspect, stateMaintenance:
		consider(server.State)
	}
	if worst == "" {
		worst = server.State
	}
	row.Role, row.State = rowRoleState(worst)
	var first Replication
	for _, r := range server.Replications {
		if c.isSourceOf(r) {
			first = r
			break
		}
	}
	setRowLink(&row, first)
	row.PositionKind = c.clusterPositionKind()
	if first != nil {
		row.Position = linkPosition(first.Row())
		row.Source = c.Name
	}
	if row.External == nil {
		row.External = &ExternalReplica{Cluster: server.ClusterGroup.Name, Server: server.URL, ServerID: server.Id}
	}
	if row.Signal && row.State == RowStateError {
		row.SignalStopped = server.ParentLinkStopped
		if row.SignalStopped == "" {
			row.SignalStopped = "Replication of " + server.URL + " from this cluster stopped"
		}
	}
	return row
}

// Row is the CDC link as its source cluster c's table shows it: a replica of c's master.
func (l *CDCLink) Row(c *Cluster) MonitorRow {
	e := l.Link
	row := MonitorRow{Id: l.Id, Name: l.Name, Title: l.Name, Kind: MonitorKindCDC, ObjectId: l.Id, Product: rowProduct(e.Flavor), Flavor: rowProduct(e.Flavor),
		RoleSuffix: RowSuffixCdc, Signal: l.CrossClusterLink, FailCount: fmt.Sprintf("%d/%d", l.FailCount, l.FailSuspectHeartbeat),
		ReadOnly: l.ReadOnly == "ON", Ignored: l.Ignored, CDCInfo: l.CDCInfo, Remote: l.Remote, External: &e}
	if c != nil {
		row.Cluster = c.Name
		if m := c.GetMaster(); m != nil {
			row.ParentId = m.Id
		}
		row.PositionKind = c.clusterPositionKind()
	}
	row.Role, row.State = rowRoleState(l.State)
	if row.State == RowStateError {
		row.SignalStopped = fmt.Sprintf("Replication of %s from this cluster stopped", e.Server)
		if e.LastError != "" {
			row.SignalStopped += ": " + e.LastError
		}
	}
	setRowLink(&row, rowChannel(l.ReplicationLinks()))
	row.Position = e.GTID
	switch {
	case e.Remote && l.Id != "":
		row.Actions = []string{RowActionCDCStart, RowActionCDCStop, RowActionCDCResetStream}
		if e.Link != "" {
			row.Actions = append(row.Actions, RowActionOpenInstance)
		}
	case e.Server == "" && e.Destination != "":
		row.Actions = []string{RowActionPublishSwitch}
	default:
		row.Actions = []string{}
	}
	row.Actions = append(row.Actions, RowActionStatus)
	return row
}

// Row is the app as cluster c's table shows it: a master in its own right (appRowState), its
// product monitor's status in its details, its own menu.
func (app *App) Row(c *Cluster) MonitorRow {
	r := app.monitorRow()
	if r == nil {
		return MonitorRow{Id: app.Id, Name: app.Name, Title: app.Name, Kind: MonitorKindApp, ObjectId: app.Id, Actions: []string{RowActionApp}}
	}
	row := MonitorRow{Id: r.Id, Name: r.Host, Title: r.URL, Kind: MonitorKindApp, ObjectId: r.AppId, Ignored: true, Monitor: r.Monitor,
		FailCount: fmt.Sprintf("%d/%d", r.FailCount, r.FailSuspectHeartbeat), Actions: []string{RowActionApp}}
	if c != nil {
		row.Cluster = c.Name
	}
	if r.Monitor != nil {
		row.Product, row.Flavor = rowProduct(r.Monitor.Product), rowProduct(r.Monitor.Flavor)
	}
	row.Role, row.State = rowRoleState(r.State)
	row.Status, row.StatusLevel = app.StatusSummary()
	row.Position = r.BinaryLogPos
	return row
}

// replicationRow is the row of the link r into the object of the row target, under it: a replica
// row, its state the link's (replicationLinkState), its suffix Idx for an index link, Cdc for a CDC
// link into an app; its logo the product it writes into (the target's); its actions those of its
// plugin's manifest that an endpoint carries.
func (cluster *Cluster) replicationRow(target MonitorRow, r Replication, siblings []string) MonitorRow {
	ss := r.Row()
	m := r.Plugin()
	name := ss.ConnectionName.String
	label := linkDisplayName(ss)
	source := ""
	if sc := r.SourceCluster(); sc != nil {
		source = sc.Name
	}
	from := r.SourceServer().URL()
	if from == "" {
		from = strings.Trim(ss.MasterHost.String+":"+ss.MasterPort.String, ":")
	}
	// its name: the host it reads from, without its port as the server rows show theirs, then in
	// parentheses what carries it (linkKind: the plugin, "replication" for a native channel); the
	// link itself (its index, its channel) is in its title and its details
	engine := cluster.linkEngine(target, r, name)
	host := linkSourceHost(r, ss)
	if host == "" {
		host = label
	}
	// its name: <source host>/<link> (an index link's index, a channel's name; the host alone for
	// the default native channel): what carries it (its plugin, its engine) is the row's logo and its
	// details' Plugin line, never repeated in the name (Stéphane, 10/12); its title the same, with
	// the source's port
	rowName, title := host, label
	if label != "default" {
		rowName = host + "/" + label
	}
	if from != "" {
		title = from + "/" + label
	}
	row := MonitorRow{Id: target.Id + ":" + name, Name: rowName, Title: title, Engine: engine, Kind: MonitorKindReplication, ObjectId: target.ObjectId, Cluster: target.Cluster,
		ParentId: target.Id, Source: source, Link: name, Product: target.Product, Flavor: target.Flavor, FailCount: "0/0",
		PositionKind: target.PositionKind, Siblings: siblings, Actions: []string{}}
	st := cluster.replicationLinkState(ss)
	if st == "" {
		st = stateSlave
		if ss.SlaveIORunning.String != "Yes" || ss.SlaveSQLRunning.String != "Yes" {
			st = stateSlaveErr
		}
	}
	stopped := linkStoppedByOperator(ss)
	if stopped != "" {
		// a link its operator stopped is a stopped replica, as a native channel stopped by hand:
		// SLAVE with its threads No and the reason, the red arrow; SLAVE_ERROR is for an error
		st = stateSlave
		if isIndexLink(name) {
			st = stateSlaveIdx
		}
	}
	row.Role, row.State = rowRoleState(st)
	row.SignalStopped = stopped
	// its logo is the product of the object it writes into (where the data lands: an index into a
	// MariaDB table is MariaDB's, whatever its engine), the target's
	if isIndexLink(name) {
		row.RoleSuffix = RowSuffixIdx
	} else if target.Kind == MonitorKindApp && KindOf(r) == ReplicationKindCDC {
		row.RoleSuffix = RowSuffixCdc
	}
	setRowLink(&row, r)
	row.Position = linkPosition(ss)
	plugin := r.Plugin().Label
	if t, ok := r.(interface{ transportName() string }); ok && t.transportName() != "" {
		plugin += ", " + t.transportName()
	}
	into := ss.ConnectionName.String
	if ts := r.TargetServer(); ts != nil {
		into = ts.URL
	}
	row.Details = &RowLinkDetails{Link: name, Plugin: m.Name, Engine: plugin, From: from, Into: into, Applied: row.Position, Read: ss.GtidIOPos.String,
		LagTransactions: gtid.TransactionsBehind(ss.GtidIOPos.String, ss.GtidSlavePos.String)}
	if ss.LastIOError.String != "" {
		row.Details.Error = ss.LastIOError.String
	} else if ss.LastSQLError.String != "" {
		row.Details.Error = ss.LastSQLError.String
	}
	// an index (re)loading: its progress in the details and the row's badge, from its feed's status
	// as the index card shows it (indexStateOf, indexBuildOf), read at each poll of the table
	if isIndexLink(name) {
		if c, ok := r.(CDCReplication); ok {
			if feed, err := c.Feed(); err == nil && feed.Running && feed.Status != nil {
				idx := strings.TrimPrefix(name, cdcLinkPrefix+replPluginIndexDestPrefix)
				f := indexStateOf(idx, feed.Status)
				row.Details.Build = indexBuildOf(idx, feed.Status, time.Now())
				if f.Init != nil && f.Init.DoneAt == "" {
					row.Details.Init = f.Init
				}
				row.Loading = indexLoading(f.State, row.Details.Build, row.Details.Init)
			}
		}
	}
	// a CDC link into an app (ClickHouse, Elasticsearch, Manticore, Memcached, Valkey) is stopped,
	// started and its index reloaded as one into a server: the link actions find its feed through
	// the cluster (appFeedLink), the reload is the index's
	if target.Kind == MonitorKindRDBMS || (target.Kind == MonitorKindApp && KindOf(r) == ReplicationKindCDC) {
		has := map[string]bool{}
		for _, a := range m.Actions {
			has[a] = true
		}
		if has[ReplicationActionStop] || KindOf(r) == ReplicationKindCDC {
			row.Actions = append(row.Actions, RowActionLinkStop, RowActionLinkStart)
		}
		if has[ReplicationActionSkipEvent] {
			row.Actions = append(row.Actions, RowActionLinkSkipEvent)
		}
		if has[ReplicationActionResetPositions] {
			row.Actions = append(row.Actions, RowActionLinkResetPositions)
		}
		if isIndexLink(name) {
			row.Actions = append(row.Actions, RowActionIndexReload)
		}
	}
	row.Actions = append(row.Actions, RowActionStatus)
	return row
}

// linkSourceHost is the host a link reads from, without its port: its source server's, else the
// address its channel reports.
func linkSourceHost(r Replication, ss dbhelper.SlaveStatus) string {
	if e := r.SourceServer(); e.Server != nil && e.Server.Host != "" {
		return e.Server.Host
	} else if e.Host != "" {
		return e.Host
	}
	return ss.MasterHost.String
}

// feedSourceEngine is the source engine of a capture-source plugin (repl-<engine>-<target>-cdc
// whose source is not MariaDB: postgresql for repl-postgresql-mariadb-cdc), "" for any other.
func feedSourceEngine(plugin string) string {
	rest, ok := strings.CutPrefix(plugin, "repl-")
	if !ok || !strings.HasSuffix(rest, "-cdc") {
		return ""
	}
	src, _, ok := strings.Cut(rest, "-")
	if !ok || src == "mariadb" || src == "" {
		return ""
	}
	return src
}

// engineNames: an index's target-engine in its product's own spelling, whatever its case in the
// configuration
var engineNames = map[string]string{"innodb": "InnoDB", "columnstore": "ColumnStore", "duckdb": "DuckDB", "s3": "S3",
	"aria": "Aria", "myisam": "MyISAM", "rocksdb": "RocksDB"}

// productNames: the names of the products a row's logo stands for, as a link row's engine says them
var productNames = map[string]string{"mariadb": "MariaDB", "mysql": "MySQL", "postgresql": "PostgreSQL", "redis": "Redis",
	"valkey": "Valkey", "memcached": "Memcached", "manticore": "Manticore", "elasticsearch": "Elasticsearch", "kafka": "Kafka", "rabbitmq": "RabbitMQ", "clickhouse": "ClickHouse"}

// linkEngine is what a link writes into, as its row's name says it: an index's engine on a database
// (its target-engine, InnoDB by default; PostgreSQL on a PostgreSQL server), the product of an app it
// feeds, "replication" for a native channel.
func (cluster *Cluster) linkEngine(target MonitorRow, r Replication, name string) string {
	product := productNames[target.Flavor]
	if product == "" {
		product = productNames[target.Product]
	}
	switch {
	case target.Kind == MonitorKindApp && product != "":
		return product
	case KindOf(r) == ReplicationKindNative:
		return "replication"
	case target.Product == "postgresql":
		return "PostgreSQL"
	case isIndexLink(name):
		index := strings.TrimPrefix(name, cdcLinkPrefix+replPluginIndexDestPrefix)
		for _, e := range cluster.Conf.ReplicationPluginIndexList() {
			if e.Name == index && strings.TrimSpace(e.TargetEngine) != "" {
				if n, ok := engineNames[strings.ToLower(strings.TrimSpace(e.TargetEngine))]; ok {
					return n
				}
				return e.TargetEngine
			}
		}
		return "InnoDB"
	}
	if product != "" {
		return product
	}
	return "replication"
}

// linkRowsOf are the rows of the links into the object of row target from another cluster (a
// parent: isParentLinkOf), under it.
func (cluster *Cluster) linkRowsOf(target MonitorRow, links ReplicationList) []MonitorRow {
	var from ReplicationList
	for _, r := range links {
		if cluster.isParentLinkOf(r) {
			from = append(from, r)
		}
	}
	var siblings []string
	for _, r := range from {
		siblings = append(siblings, linkDisplayName(r.Row()))
	}
	out := make([]MonitorRow, 0, len(from))
	for _, r := range from {
		out = append(out, cluster.replicationRow(target, r, siblings))
	}
	return out
}

// isParentLinkOf: r runs into this cluster from another (a parent of this instance, a remote
// source through S3).
func (cluster *Cluster) isParentLinkOf(r Replication) bool {
	if t, ok := r.(interface{ transportName() string }); ok && t.transportName() != "" {
		return true
	}
	sc := r.SourceCluster()
	return sc != nil && sc != cluster && sc.Name != cluster.Name
}

// MonitorRows are the rows of the cluster's servers table, in one order on every call (the
// table is polled: a row never moves between two refreshes unless its role does):
//   - the cluster's own servers: the master first, with the links into it from a parent under it,
//     then the others by name, whatever their state (a replica in error, a standalone server);
//   - then the rows of other clusters' objects it feeds: its children's masters and its CDC links,
//     by name (the child clusters come from a map, their order changed at each tick);
//   - then the apps of data products by name (Redis/Valkey, Memcached, Manticore...: the
//     Replicator capability), each followed by the links into it; an application (php) is no row
//     of this table, it keeps its place among the apps.
//
// A child's master the cluster also lists among its servers for its failovers is shown once, as
// the child's row.
func (cluster *Cluster) MonitorRows() []MonitorRow {
	children := cluster.ChildServers
	childURL := map[string]bool{}
	for _, s := range children {
		if s != nil {
			childURL[s.URL] = true
		}
	}
	var linked []MonitorRow
	for _, s := range children {
		if s != nil {
			linked = append(linked, s.Row(cluster))
		}
	}
	for _, l := range cluster.CDCLinks {
		if l != nil {
			linked = append(linked, l.Row(cluster))
		}
	}
	sortRowsByName(linked)
	master := cluster.GetMaster()
	var head, own []MonitorRow
	for _, s := range cluster.Servers {
		if s == nil || (s.SourceClusterName != "" && s.SourceClusterName != cluster.Name && childURL[s.URL]) {
			continue
		}
		row := s.Row(cluster)
		if master != nil && s.Id == master.Id {
			head = append(append(head, row), cluster.linkRowsOf(row, s.Replications)...)
			continue
		}
		own = append(own, row)
	}
	sortRowsByName(own)
	rows := make([]MonitorRow, 0, len(head)+len(own)+len(linked))
	rows = append(append(append(rows, head...), own...), linked...)
	apps := cluster.GetAppsCopy()
	sort.SliceStable(apps, func(i, j int) bool {
		if apps[i] == nil || apps[j] == nil {
			return apps[j] == nil && apps[i] != nil
		}
		return apps[i].Name < apps[j].Name
	})
	for _, a := range apps {
		if a == nil || a.monitorRow() == nil {
			continue
		}
		row := a.Row(cluster)
		rows = append(rows, row)
		if r, ok := ReplicatorOf(a); ok {
			rows = append(rows, cluster.linkRowsOf(row, r.ReplicationLinks())...)
		}
	}
	return rows
}

// sortRowsByName orders rows by their full name (Title, host:port), then their id: the same
// order on every call.
func sortRowsByName(rows []MonitorRow) {
	sort.SliceStable(rows, func(i, j int) bool {
		if rows[i].Title != rows[j].Title {
			return rows[i].Title < rows[j].Title
		}
		return rows[i].Id < rows[j].Id
	})
}
