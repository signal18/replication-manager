// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"context"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/plugins/replication/wire"
	"github.com/signal18/replication-manager/utils/dbhelper"
)

// The apply: every applyEvery, the checkpoints after the last applied one, in order, to the
// destination, stopping at the first failure (retried at the next round). Each one applied
// is recorded in <name>.applied.json and its file removed, which frees the room the capture
// waits for. With merge_interval_ms, they go to the staging instead, merged at that period;
// a merge interval set back to 0 merges what the staging holds first.

const applyEvery = 2 * time.Second

// applyBusyEvery: the pause after a round that applied something
const applyBusyEvery = 50 * time.Millisecond

// appliedTotal: the checkpoints this process applied (live and versions' paths), a round's progress
var appliedTotal atomic.Int64

type applier struct {
	// superseded says whether an init (its InitKey) is being built again as a version beside the
	// live stream (the capture's State.Versions): the live stream's parts of that init, an in-place
	// init a reload superseded, are skipped (initSuperseded)
	superseded func(initKey string) bool
	// pool: the target's pool, kept across the apply rounds (targetPool): reopened each round, an
	// app target opened every connection again each round, and each new one could catch a lost
	// handshake (Manticore 32.1.3, 07/12)
	pool *sqlx.DB
	// initClean: the init tables (InitKey) of which this process applied a part (or a load
	// window) whole, no part failed since: their next parts go without a key delete
	// (initPartDeletes)
	initClean map[string]bool
	// initLaunched: the furthest part of each init (InitKey) this process handed to its writers:
	// after a failed part, the parts up to it may be written already and delete their keys first
	initLaunched map[string]int64
	// initRows: the rows of each init (InitKey) applied since this process made its table
	// (initRowsFrom), told to an InitFinisher at the init's end and checked against the source's
	// (finishInit); initSkipped, the rows left out (older than the purge horizon)
	initRows    map[string]int64
	initSkipped map[string]int64
	dest        Destination
	cfg         wire.Config
	path        string    // the plugin's TOML
	tr          Transport // the checkpoints: what the apply reads of the capture, and nothing else
	// a new initial load from the start (no restore done, no checkpoint): the position a
	// Positioner destination committed belongs to the feed's previous life (a rebuild) and is
	// set back to zero, never taken (its checkpoints 1..N would be skipped as applied)
	fresh bool

	// the denormalize mode: the source the unpack queries, the indexes
	src     *sqlx.DB
	indexes []*indexMeta
	// the table mode: where each source table goes (the config's, no source read)
	copies []copyDest
	// the partitioned destination tables, read on the target once
	parts map[string]*partitionedTable

	mu   sync.Mutex
	done wire.Applied
	// the partition purge: partitions dropped, rows past its horizon not written, the DROP
	// statements run (the last MaxSourceStatements of them) and their count, for the status
	dropped, purgeSkipped int64
	targetStmts           []string
	targetTotal           int64
	err                   string
	last                  *merged
	// lastSourceTime: the source time of the last checkpoint applied (its manifest's)
	lastSourceTime int64
	// firstTimes: the checkpoints this process's capture published and the apply did not yet
	// apply, with the source time of their first transaction (published); bounded by the
	// transport's pending bound, a key removed once applied (progressed)
	firstTimes map[int64]int64
	// staged: the checkpoints go through the InnoDB staging, their position committed there: a
	// merge interval, or an index of a non-transactional engine (Aria), merged every round
	staged bool
	// merging: held by the merge of the staging, which never runs twice at once (mergeWhenDue);
	// mergeFn: the merge itself, a.merge (a test replaces it)
	merging sync.Mutex
	mergeFn func(ctx context.Context, db *sqlx.DB) error
	// collisions: the document id collisions found (docid.go), the newest MaxDocIDCollisions
	collisions []string
	// loadTables: the load tables of a version's partitions made by this process (lower
	// schema.table): made once, before the writers insert (partLoadTables)
	loadTables map[string]bool
	// root: the stream's root, whose version paths hold the live stream and the versions being
	// built (streamAt); tr is the live one's
	root Transport
	// the applier of a version's path (versionApplier): versionUUID is the version it feeds;
	// noPosition, no position in the destination (the live one's); saveFn records its position;
	// deadline ends its turn
	versionUUID string
	noPosition  bool
	saveFn      func(wire.Applied) error
	deadline    time.Time
	// versionNote: the last abort of a version's build, for the status; versionAppliers: the
	// applier of each version's sub-stream (by UUID), kept across turns (its init's counts)
	versionNote     string
	versionWaiting  string
	versionAppliers map[string]*applier
	// storeNotes: the repairs the store destination made of itself (StoreNoter), by table;
	// storeLost: the indexes whose store lost them (StoreNoter, lost), by index name
	storeNotes map[string]storeNote
	storeLost  map[string]string
	// gaps: the gaps of the live stream and the versions replacing them (done.Gaps), for the
	// status; gapScanned: the checkpoints after a gap read for their version elements
	gaps       map[string]wire.StreamGap
	gapScanned map[int64]bool
	// builds: the progress of the versions being built, shared with the versions' appliers
	// (buildprogress.go)
	builds *buildTrack
	// inflight: the micro checkpoints in flight, self-tuned (tuner), shared with the versions'
	// appliers; nil until the first use
	inflight     *tuner
	toldInFlight int
	// bases: the physical base of each destination table whose current version keeps one
	// (VersionKeeper: baseOf)
	bases map[string]string
	// holdLiveUntil: the live apply holds until then, a version about to be switched in catching
	// up with it (applyVersions); zero: no hold
	holdLiveUntil time.Time
	versions      []wire.IndexVersions
	// ahead: checkpoints read ahead, by sequence (none since the init's write pool reads its parts as they come)
	aheadMu sync.Mutex
	ahead   map[int64]*readCheckpoint
	// startedVersions: this process dropped the versions its start found building
	// (dropInterruptedVersions); reloadRequired, what done.ReloadRequired says, for the status
	startedVersions bool
	reloadRequired  map[string]string
}

// fill puts what the apply did into a status line.
func (a *applier) fill(st *wire.Status) {
	a.mu.Lock()
	defer a.mu.Unlock()
	st.AppliedSeq, st.AppliedGTID, st.ApplyError = a.done.Seq, a.done.GTID, a.err
	st.IndexesReady = nil
	for _, id := range a.done.Indexes {
		st.IndexesReady = append(st.IndexesReady, strings.SplitN(id, "@", 2)[0])
	}
	// a table-mode index is ready once each of its tables' init is applied
	pending := map[string]bool{}
	for _, d := range a.copies {
		if _, ok := a.done.Inits[d.initKey()]; !ok {
			pending[d.idx.Name] = true
		}
	}
	for _, d := range a.copies {
		if !pending[d.idx.Name] && !slices.Contains(st.IndexesReady, d.idx.Name) {
			st.IndexesReady = append(st.IndexesReady, d.idx.Name)
		}
	}
	st.PendingMB = a.tr.PendingBytes() >> 20
	st.CpimportRequests = cpimports.requests()
	waiting := a.tr.Pending(a.done.Seq)
	st.LagSeconds = a.lagSeconds(waiting, time.Now())
	if a.cfg.Role == wire.RoleApply {
		// the apply end of a stream: what was published and not applied yet
		st.LagCheckpoints = int64(len(waiting))
		if len(waiting) > 0 {
			st.PublishedSeq = waiting[len(waiting)-1]
		} else {
			st.PublishedSeq = a.done.Seq
		}
	}
	st.Versions, st.VersionNote, st.VersionWaiting = a.versions, a.versionNote, a.versionWaiting
	if a.builds != nil {
		st.Builds = a.builds.progress(a.versions, int64(len(waiting)))
	}
	st.ReloadRequired = a.reloadRequired
	st.PkOnlyRefused = pkOnlyRefusals(a.indexes)
	if a.inflight != nil {
		st.InFlight = a.inflight.N()
	}
	st.PartitionsDropped, st.PurgedRowsSkipped = a.dropped, a.purgeSkipped
	st.DocIDCollisions = append([]string(nil), a.collisions...)
	st.TargetStatements, st.TargetStatementsTotal = append([]string(nil), a.targetStmts...), a.targetTotal
	if a.last != nil && a.cfg.MergeIntervalMs > 0 {
		st.MergedSeq, st.MergedGTID, st.MergeTookMs = a.last.Seq, a.last.GTID, a.last.TookMs
		if a.last.Seq > 0 {
			st.MergedAt = a.last.At.UTC().Format(time.RFC3339)
		}
		period, behind := a.mergePeriod(a.last)
		st.NextMergeAt = a.last.At.Add(period).UTC().Format(time.RFC3339)
		st.MergeAvgMs, st.MergePeriodMs, st.MergeBehind = a.last.AvgMs, period.Milliseconds(), behind
		st.MergeIntervalMaxMs = wire.MergeIntervalMaxMs(a.cfg.MergeIntervalMs, a.cfg.MergeIntervalMaxMs)
	}
	st.StoreNotes = a.storeNotesNow(time.Now())
	st.StreamGaps = streamGapNotes(a.gaps, time.Now())
	if len(a.storeLost) > 0 {
		st.StoreLost = maps.Clone(a.storeLost)
	}
}

// hookDest gives the destination the core's functions it reports through: the document id
// collisions it finds (CollisionReporter), the repairs it makes of its store (StoreNoter).
func (a *applier) hookDest() {
	if r, ok := a.dest.(CollisionReporter); ok {
		r.SetCollisionReport(a.addDocIDCollisions)
	}
	if n, ok := a.dest.(StoreNoter); ok {
		n.SetStoreNote(a.noteStore)
	}
}

// storeNote is a repair a store destination made of itself (StoreNoter), when.
type storeNote struct {
	why string
	at  time.Time
}

// noteStore records the store's repair of table (one per table: bounded by the index's tables), or
// its loss of the index of table (lost: by the index's name, until the process ends: the reload
// replication-manager runs on it restarts the process).
func (a *applier) noteStore(table, why string, lost bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if lost {
		name := table
		for _, idx := range a.cfg.Indexes {
			if strings.EqualFold(idx.Table, table) {
				name = idx.Name
			}
		}
		if a.storeLost == nil {
			a.storeLost = map[string]string{}
		}
		a.storeLost[name] = why
		return
	}
	if a.storeNotes == nil {
		a.storeNotes = map[string]storeNote{}
	}
	a.storeNotes[strings.ToLower(table)] = storeNote{why: why, at: time.Now()}
}

// storeNotesNow are the store's repairs of the last wire.StoreNoteHold, by table; older ones are
// forgotten. Called under a.mu (fill).
func (a *applier) storeNotesNow(now time.Time) map[string]string {
	var out map[string]string
	for t, n := range a.storeNotes {
		if now.Sub(n.at) > wire.StoreNoteHold {
			delete(a.storeNotes, t)
			continue
		}
		if out == nil {
			out = map[string]string{}
		}
		out[t] = n.why
	}
	return out
}

// lagSeconds is the link's delay, as a native replica's Seconds_Behind_Master, for every
// destination: 0 when no checkpoint waits (an idle source is not late), else now minus the
// source time of the oldest transaction not applied: the first transaction of the oldest
// checkpoint waiting when this process published it (firstTimes), else the last transaction
// applied (after a restart, or at the apply end of a stream: the transactions waiting are
// younger, so the delay is at most overstated by the source's idle time before them). 0 when
// neither is known: the first checkpoint applied sets it. Called under a.mu.
func (a *applier) lagSeconds(waiting []int64, now time.Time) int64 {
	if len(waiting) == 0 {
		return 0
	}
	since := a.firstTimes[waiting[0]]
	if since == 0 {
		since = a.lastSourceTime
	}
	if since <= 0 || now.Unix() < since {
		return 0
	}
	return now.Unix() - since
}

// published records the source time of the first transaction of checkpoint seq, which the
// capture of this process just published (lagSeconds); none for an unknown time.
func (a *applier) published(seq, firstSourceTime int64) {
	if firstSourceTime <= 0 {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.firstTimes == nil {
		a.firstTimes = map[int64]int64{}
	}
	a.firstTimes[seq] = firstSourceTime
}

// showVersions puts done's versions and reload-required states into the status.
func (a *applier) showVersions(done wire.Applied) {
	versions, reload, gaps := versionsList(done.Versions), maps.Clone(done.ReloadRequired), maps.Clone(done.Gaps)
	a.mu.Lock()
	a.versions, a.reloadRequired, a.gaps = versions, reload, gaps
	a.mu.Unlock()
}

// progressed records a checkpoint applied. It also clears the error of an earlier round: a round
// applies every checkpoint waiting before it sets its own outcome, and a backlog takes minutes
// (an S3 index applied one checkpoint per 80 s after its target's restart). Until then, the
// last failure (the target's "connection refused" while it was down) stayed the link's error,
// its SQL thread shown stopped while it applied.
func (a *applier) progressed(done wire.Applied) {
	appliedTotal.Add(1)
	versions := versionsList(done.Versions) // a copy: the apply goes on changing its own
	reload := maps.Clone(done.ReloadRequired)
	a.mu.Lock()
	defer a.mu.Unlock()
	a.done = done
	a.versions, a.reloadRequired = versions, reload
	a.err = ""
	for seq := range a.firstTimes {
		if seq <= done.Seq {
			delete(a.firstTimes, seq)
		}
	}
}

func (a *applier) setErr(err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if err == nil {
		a.err = ""
		return
	}
	a.err = err.Error()
}

// targetPool is the target's pool, opened once and kept across the rounds (a.pool, closed when
// run ends); a StoreTarget's own client opened each round as before (openTarget, a nil pool).
func (a *applier) targetPool() (*sqlx.DB, error) {
	if _, store := a.dest.(StoreTarget); store {
		return a.openTarget()
	}
	if a.pool != nil {
		return a.pool, nil
	}
	db, err := a.openTarget()
	if err != nil {
		return nil, err
	}
	a.pool = db
	return db, nil
}

// openTarget opens the target: a SQL target's pool, or, for a StoreTarget, its own client
// (OpenStore) and a nil pool: the core then runs none of its SQL on the target.
func (a *applier) openTarget() (*sqlx.DB, error) {
	if st, ok := a.dest.(StoreTarget); ok {
		if sc, ok := a.dest.(SchemaCopier); ok && a.path != "" {
			sc.SetSchemaCopy(wire.SchemaCopyPath(a.path))
		}
		if a.cfg.MergeIntervalMs > 0 {
			return nil, fmt.Errorf("a merge interval on the %s destination: it has no staging (its target is not SQL), set the merge interval to 0", a.dest.Name())
		}
		return nil, st.OpenStore(a.cfg, os.Getenv(wire.EnvTargetPassword))
	}
	return TargetDB(a.cfg)
}

// closeConn closes a target connection, none for a store target (StoreTarget).
func closeConn(c *sqlx.Conn) {
	if c != nil {
		c.Close()
	}
}

// dropConn drops c from its pool (driver.ErrBadConn from Raw closes it): a session left in a state
// nobody could give back (a lock, a setting) never serves another statement.
func dropConn(c *sqlx.Conn) {
	if c != nil {
		_ = c.Raw(func(any) error { return driver.ErrBadConn })
	}
}

// sessionRestoreTimeout bounds the statement that gives a session back its settings, run whatever
// the context of the work it followed (ended or not): past it, the session is dropped (dropConn)
var sessionRestoreTimeout = 30 * time.Second

// TargetDB opens the plugin's target with the password of its environment; every connection of
// an index's link writes out of the target's binary log (wire.Config.IndexStream).
func TargetDB(cfg wire.Config) (*sqlx.DB, error) {
	if cfg.Target.Kind == wire.EndpointKindPostgreSQL {
		db, err := endpointDB(cfg.Target, os.Getenv(wire.EnvTargetPassword), false)
		if err != nil {
			return nil, err
		}
		db.SetMaxOpenConns(targetPoolSize(cfg))
		return db, nil
	}
	if cfg.TargetIsApp() {
		return appTargetDB(cfg)
	}
	// a MariaDB or MySQL target: its statements bounded by their context (the part's, the DDL's, the
	// switch's deadline), never by a driver read timeout: a pack ALTER, an S3 ALTER, a RENAME
	// waiting for a metadata lock legitimately send nothing for long (ALTER FORCE: over 11 min);
	// its connect bounded by connectBounded; its connections never kept idle (endpointDB)
	db, err := sqlx.Open("mysql", sqlTargetDSN(cfg))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(targetPoolSize(cfg))
	db.SetMaxIdleConns(0)
	return db, nil
}

// targetPoolSize is the sessions the target's pool opens at most: the writers of a load window
// (replication-plugin-threads, or the parts in flight when more: each part one writer at least)
// and the apply's own sessions. Four, as every other pool, capped the writers at four: a window
// of parts of a gigabyte loaded four at a time whatever the threads (dev3 04/12).
func targetPoolSize(cfg wire.Config) int {
	_, hi := inFlightBounds(cfg.Threads, cfg.ThreadsMax)
	return max(threadsOf(cfg.Threads), hi) + sourcePoolBase
}

// SourceDB opens the plugin's source with the password of its environment (the denormalize
// mode's queries).
func SourceDB(cfg wire.Config) (*sqlx.DB, error) {
	return endpointDB(cfg.Source, os.Getenv(wire.EnvSourcePassword), false)
}

// endpointDB opens e. noBinlog (a MariaDB or MySQL endpoint, the target of an index's link): every
// connection of the pool runs dbhelper.SessionNoBinlog when it opens, the driver's DSN parameter,
// so no write of the link reaches the target's binary log, whichever path opens the connection
// (the apply sessions, the create, the key-value and changelog stores, a stream's mirror). It needs
// SUPER or BINLOG ADMIN: refused, every connection fails with the server's error. A PostgreSQL
// endpoint has no binary log: noBinlog changes nothing, its writes go to the WAL as any other.
func endpointDB(e wire.Endpoint, password string, noBinlog bool) (*sqlx.DB, error) {
	if e.Kind == wire.EndpointKindPostgreSQL {
		return postgresDB(e, password)
	}
	db, err := sqlx.Open("mysql", mysqlConfig(e, password, noBinlog).FormatDSN())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(4)
	// never a pooled connection: each one leaves with its session (sql_log_bin=0, MIXED) and,
	// after a cancellation, maybe a transaction
	db.SetMaxIdleConns(0)
	return db, nil
}

// appTargetIOTimeout bounds every read and write of an app target's connection (Manticore over
// the MySQL protocol): an init part's own deadline, so no call outlives it (F2). A MariaDB or
// MySQL target's statements are bounded by their context instead (TargetDB).
const appTargetIOTimeout = initPartDeadline

// appTargetDB makes db, an app target's pool (cfg.TargetIsApp), safe for its writers: its
// connections kept idle and reused (an app holds no session of the link: no sql_log_bin), and each
// read and write bounded. Each writer of an init part opened a new connection, never kept: 16 at
// once per part, while Manticore saved its disk chunks (up to 47 s), and 9 of them waited for their
// handshake's answer with no timeout: the part, its index and the publisher behind it stalled for
// good (a test host, 07/12, read in a goroutine dump: readAuthResult, IO wait). F2: no blocking call
// without a deadline.
func appTargetDB(cfg wire.Config) (*sqlx.DB, error) {
	mc := appTargetConfig(cfg)
	db, err := sqlx.Open("mysql", mc.FormatDSN())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(targetPoolSize(cfg))
	db.SetMaxIdleConns(targetPoolSize(cfg))
	db.SetConnMaxIdleTime(time.Minute)
	return db, nil
}

// sqlTargetDSN is a MariaDB or MySQL target's DSN: its session variable, no read or write timeout.
func sqlTargetDSN(cfg wire.Config) string {
	return mysqlConfig(cfg.Target, os.Getenv(wire.EnvTargetPassword), cfg.TargetNoBinlog()).FormatDSN()
}

// appTargetConfig is the driver's configuration of an app target: no session variable, and its
// reads and writes bounded.
func appTargetConfig(cfg wire.Config) *mysql.Config {
	mc := mysqlConfig(cfg.Target, os.Getenv(wire.EnvTargetPassword), false)
	mc.ReadTimeout = appTargetIOTimeout
	mc.WriteTimeout = appTargetIOTimeout
	return mc
}

// mysqlConfig is the driver's configuration of a MariaDB or MySQL endpoint (endpointDB).
func mysqlConfig(e wire.Endpoint, password string, noBinlog bool) *mysql.Config {
	mc := mysql.NewConfig()
	mc.User = e.User
	mc.Passwd = password
	mc.Net = "tcp"
	mc.Addr = fmt.Sprintf("%s:%d", e.Host, e.Port)
	mc.Timeout = 10 * time.Second
	mc.AllowNativePasswords = true
	mc.ParseTime = false
	if noBinlog {
		mc.Params = map[string]string{dbhelper.SessionNoBinlogVariable: dbhelper.SessionNoBinlogValue}
	}
	return mc
}

// session opens a connection to the target with the destination's session set; nil, and no
// error, for a store target (StoreTarget: db is nil), whose hooks take a nil connection.
func (a *applier) session(ctx context.Context, db *sqlx.DB) (*sqlx.Conn, error) {
	if db == nil {
		if _, ok := a.dest.(StoreTarget); ok {
			return nil, nil
		}
		return nil, fmt.Errorf("no connection to the target")
	}
	conn, err := connectBounded(ctx, db)
	if err != nil {
		return nil, err
	}
	for _, q := range a.dest.Session() {
		if _, err := conn.ExecContext(ctx, q); err != nil {
			conn.Close()
			return nil, fmt.Errorf("%s: %w", q, err)
		}
	}
	return conn, nil
}

// sessionConnectTimeout bounds one attempt at a target connection: its dial, its handshake (the
// driver closes the connection when the context of its Connect ends) and its wait for a free one.
var sessionConnectTimeout = 30 * time.Second

// connectBounded is a connection of db, each attempt bounded by sessionConnectTimeout and tried
// again until ctx ends: one handshake in eight from the Go driver to Manticore 32.1.3 never got its
// answer (a test host, 07/12, reproduced with a bare client: the server queued it and never ran it,
// workers idle), so a part's writer waited for it to its deadline, failed, and waited again. A hung
// attempt is dropped and another connection opened at once.
func connectBounded(ctx context.Context, db *sqlx.DB) (*sqlx.Conn, error) {
	for {
		actx, cancel := context.WithTimeout(ctx, sessionConnectTimeout)
		conn, err := db.Connx(actx)
		timedOut := actx.Err() != nil
		cancel()
		if err == nil {
			return conn, nil
		}
		if ctx.Err() != nil || !timedOut {
			return nil, err
		}
	}
}

// run applies until ctx ends; a panic is said and the apply starts again a round later.
func (a *applier) run(ctx context.Context) {
	defer func() {
		if a.pool != nil {
			a.pool.Close()
			a.pool = nil
		}
	}()
	for ctx.Err() == nil {
		a.runOnce(ctx)
		select {
		case <-ctx.Done():
		case <-time.After(applyEvery):
		}
	}
}

func (a *applier) runOnce(ctx context.Context) {
	defer func() {
		if p := recover(); p != nil {
			a.setErr(fmt.Errorf("panic in the apply: %v", p))
		}
	}()
	db, err := a.targetPool()
	if err != nil {
		a.setErr(err)
		return
	}
	appliedPath, mergedPath := wire.AppliedPath(a.path), wire.MergedPath(a.path)
	done, err := readApplied(appliedPath)
	if err != nil {
		a.setErr(err)
		return
	}
	// a pause of an index no longer configured (removed, or changed: a new id) is forgotten: it
	// kept the feed in error and the indexes that replaced it not ready (dev4-dwh 30/11)
	if a.prunePaused(&done) {
		if err := writeApplied(appliedPath, done); err != nil {
			a.setErr(err)
			return
		}
	}
	a.staged = stagedApply(a.dest, a.cfg.MergeIntervalMs, func() bool { return a.nonTransactionalIndex(ctx, db) })
	if a.staged && dbhelper.IsPostgresConn(db) {
		// the staging is MariaDB SQL (InnoDB tables): a PostgreSQL target applies directly
		a.setErr(fmt.Errorf("a merge interval on a PostgreSQL destination: its accumulation is not built yet, set the merge interval to 0"))
		return
	}
	tx, transacted := a.dest.(StoreTransactor)
	if transacted && a.fresh {
		// a new initial load: the position committed belongs to the feed's previous life
		if err := tx.BeginCheckpoint(ctx); err != nil {
			a.setErr(err)
			return
		}
		if err := tx.CommitCheckpoint(ctx, wire.Applied{}); err != nil {
			a.setErr(fmt.Errorf("the position in the destination, set back for a new initial load: %w", err))
			return
		}
		a.fresh = false
	} else if transacted {
		pos, err := tx.Committed(ctx)
		if err != nil {
			a.setErr(fmt.Errorf("the position in the destination: %w", err))
			return
		}
		if pos.Seq > done.Seq && pos.Stream == done.Stream && a.positionOfStream(done, pos) {
			// committed with the messages, applied.json not written yet (a kill in between). Only
			// a position of the stream this reader reads: a sequence of another path is another
			// numbering. A store kept the old stream's position past a version's switch (a binary
			// before the switch committed its own, 07/12): taken whole, the switch was forgotten,
			// the switched version dropped as interrupted and its path marked abandoned while its
			// publisher wrote the live stream there (adoptRecordedSwitch repairs that state)
			done = pos
			if err := writeApplied(appliedPath, done); err != nil {
				a.setErr(err)
				return
			}
		}
	}
	if p, ok := a.positioner(); ok && a.fresh {
		if err := a.resetPosition(ctx, db, p); err != nil {
			a.setErr(err)
			return
		}
		a.fresh = false
	} else if ok {
		// committed with the rows: past applied.json after a crash between the two
		if pos, err := a.position(ctx, db, p); err != nil {
			a.setErr(err)
			return
		} else if pos.Seq > done.Seq && a.positionOfStream(done, pos) {
			done.Seq, done.GTID = pos.Seq, pos.GTID
			if err := writeApplied(appliedPath, done); err != nil {
				a.setErr(err)
				return
			}
		}
	}
	// a switch the target ran and done does not record: the version is the live one
	if _, err := a.adoptRecordedSwitch(&done, appliedPath); err != nil {
		a.setErr(err)
		return
	}
	// the live stream: the path of the version this reader reads (a new reader: the publisher's
	// current one)
	if err := a.adoptStream(&done, appliedPath); err != nil {
		a.setErr(err)
		return
	}
	// a version's switch a stop cut after its RENAME: recorded before anything is applied
	if switched, err := a.recoverSwitches(ctx, db, &done, appliedPath); err != nil {
		a.setErr(err)
		return
	} else if switched {
		if err := writeApplied(appliedPath, done); err != nil {
			a.setErr(err)
			return
		}
	}
	// a version a stop of this reader interrupted: dropped, never resumed, built again from scratch
	// (once per process: a pass after an error within this process goes on with its versions)
	if !a.startedVersions {
		if err := a.dropInterruptedVersions(ctx, db, &done, appliedPath); err != nil {
			a.setErr(err)
			return
		}
		// an index built with other DDL tags than its target's now: reload required
		if a.checkDDLTags(&done) {
			if err := writeApplied(appliedPath, done); err != nil {
				a.setErr(err)
				return
			}
		}
		a.startedVersions = true
	}
	a.setBases(&done)
	if k := a.keeper(); k != nil {
		k.SetVersionBase(a.baseOf)
	}
	reload := maps.Clone(done.ReloadRequired)
	a.mu.Lock()
	a.done, a.reloadRequired = done, reload
	if a.lastSourceTime == 0 {
		a.lastSourceTime = done.SourceTime // the delay after a restart (lagSeconds)
	}
	a.mu.Unlock()
	for applied := appliedTotal.Load(); ; {
		// a round that applied something is followed at once by the next (its publisher cut more
		// meanwhile): a pause of applyEvery after each load window left the reader idle while its
		// publisher waited for room, the two taking turns instead of overlapping (04/12)
		wait := applyEvery
		if n := appliedTotal.Load(); n != applied {
			applied, wait = n, applyBusyEvery
		}
		idle := timeStage(stageIdle)
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		idle()
		// a merge interval set back to 0: the staging merged once, it would be lost otherwise
		if a.cfg.MergeIntervalMs == 0 && !a.staged {
			if _, err := os.Stat(mergedPath); err == nil {
				if err := a.merge(ctx, db); err != nil {
					a.setErr(fmt.Errorf("last merge of the staging before the merge interval 0: %w", err))
					continue
				}
				os.Remove(mergedPath)
			}
		}
		if err := a.maintainPartitions(ctx, db, &done); err != nil {
			a.setErr(err)
			continue
		}
		if done.Stream == "" && done.Seq == 0 {
			if err := a.adoptStream(&done, appliedPath); err != nil {
				a.setErr(err)
				continue
			}
		}
		var failed error
		var stop bool
		if a.holdLiveUntil.IsZero() || time.Now().After(a.holdLiveUntil) {
			a.holdLiveUntil = time.Time{}
			failed, stop = a.applyPending(ctx, db, &done, appliedPath, tx, transacted)
		}
		if stop {
			return
		}
		var gap *MissingCheckpointError
		if errors.As(failed, &gap) {
			// a gap in the live stream: never jumped, but a version loaded beside replaces the
			// stream at its switch (replaceGapByVersion); until then the live version waits
			if covered, err := a.replaceGapByVersion(ctx, db, &done, appliedPath, gap.Seq); err != nil {
				failed = err
			} else if covered {
				failed = nil
			}
		}
		if failed == nil {
			// the versions built beside the live stream: a turn each, then switched in once
			// caught up with the live position
			failed = a.applyVersions(ctx, db, &done, appliedPath)
		}
		if failed == nil {
			// the versions switched out, dropped once a live checkpoint after the switch applied
			if dropped, err := a.dropOldVersions(ctx, db, &done); err != nil {
				failed = err
			} else if dropped {
				failed = writeApplied(appliedPath, done)
			}
		}
		if failed == nil && a.staged {
			if err := a.mergeWhenDue(ctx, db, done); err != nil {
				failed = fmt.Errorf("merge of the staging: %w", err)
			}
		}
		if failed == nil {
			if err := a.maintainDestination(ctx, db, &done); err != nil {
				failed = fmt.Errorf("the destination's partition work: %w", err)
			}
		}
		if failed == nil {
			failed = pausedError(done)
		}
		// the status shows the versions as this round left them: a switch, a drop, an abandon
		// change them without a live checkpoint (a switched version stayed "building" in the
		// status until the next checkpoint of an idle source)
		a.showVersions(done)
		a.docIDChecksInBackground(ctx, db, done)
		a.setErr(failed)
	}
}

// applyPending applies the checkpoints waiting after done, in order, until the first failure
// (returned, retried at the next round): a checkpoint of a stale range skipped, the init parts
// of a load window at once, any other checkpoint alone. stop: ctx ended.
func (a *applier) applyPending(ctx context.Context, db *sqlx.DB, done *wire.Applied, appliedPath string, tx StoreTransactor, transacted bool) (failed error, stop bool) {
	run, missing := continuous(done.Seq, a.tr.Pending(done.Seq), func() (int64, bool) { return publishedMark(a.tr) })
	if missing > 0 {
		failed = &MissingCheckpointError{Seq: missing}
	}
	var next *readCheckpoint // a checkpoint read ahead by a load window, applied next
	defer a.dropAhead()
	defer func() {
		if next != nil {
			releaseSpool(next.files) // read ahead, not applied this round: read again next one
		}
	}()
	for i := 0; i < len(run); i++ {
		seq := run[i]
		if ctx.Err() != nil {
			return failed, true
		}
		if !a.deadline.IsZero() && time.Now().After(a.deadline) {
			break // a version's turn is over: the live apply runs again (applyVersions)
		}
		if stale, err := a.tr.Stale(); err != nil {
			failed = fmt.Errorf("checkpoint %d: %w", seq, err)
			break
		} else if wire.InStaleRanges(stale, seq) {
			// a checkpoint of an init its publisher interrupted and publishes again: skipped,
			// never applied (markInterruptedInit)
			if next != nil {
				releaseSpool(next.files)
			}
			next = nil
			done.Seq = seq
			if err := a.save(appliedPath, *done); err != nil {
				failed = err
				break
			}
			a.tr.Ack(seq)
			a.progressed(*done)
			continue
		}
		cp := next
		next = nil
		if cp == nil || cp.seq != seq {
			m, files, err := a.readCached(seq)
			if err != nil {
				failed = fmt.Errorf("checkpoint %d: %w", seq, err)
				break
			}
			cp = &readCheckpoint{seq: seq, m: m, files: files}
		}
		if !transacted && threadsOf(a.cfg.Threads) > 1 && a.loadsConcurrently(cp.m) {
			// the load mode: the init's parts written by one pool of writers as the publisher cuts
			// them (applyInitStream), the position the highest part with every earlier one written;
			// the run read before is stale once it returns: the queue is read again
			n, err := a.applyInitStream(ctx, db, cp, done, appliedPath)
			next = n
			if err != nil {
				failed = err
				break
			}
			// the queue as it is now, from the position the pool reached
			run, _ = continuous(done.Seq, a.tr.Pending(done.Seq), func() (int64, bool) { return publishedMark(a.tr) })
			i = -1
			continue
		}
		var before wire.Applied
		if transacted {
			before = copyApplied(*done)
			if err := tx.BeginCheckpoint(ctx); err != nil {
				failed = fmt.Errorf("checkpoint %d: %w", seq, err)
				break
			}
		}
		applied := timeStage(stageApplyOne)
		gtid, err := a.applyRead(ctx, db, cp.m, cp.files, done)
		applied()
		releaseSpool(cp.files)
		if err != nil {
			if transacted {
				tx.AbortCheckpoint()
				*done = before
			}
			failed = fmt.Errorf("checkpoint %d: %w", seq, err)
			break
		}
		done.Seq = seq
		if gtid != "" {
			done.GTID = gtid
		}
		a.mu.Lock()
		if a.lastSourceTime > 0 {
			done.SourceTime = a.lastSourceTime
		}
		a.mu.Unlock()
		if transacted {
			if err := tx.CommitCheckpoint(ctx, *done); err != nil {
				tx.AbortCheckpoint()
				*done = before
				failed = fmt.Errorf("checkpoint %d: commit in the destination: %w", seq, err)
				break
			}
		}
		if err := a.save(appliedPath, *done); err != nil {
			failed = err
			break
		}
		a.tr.Ack(seq)
		a.progressed(*done)
	}
	return failed, false
}

// inFlight is the applier's self-tuned count of checkpoints in flight: from
// replication-plugin-threads, at most threads_max (0: 4 x threads).
func (a *applier) inFlight() *tuner {
	if a.inflight == nil {
		a.inflight = newTuner(inFlightBounds(a.cfg.Threads, a.cfg.ThreadsMax))
	}
	return a.inflight
}

// tellInFlight writes the count in flight into the stream for its publisher, when it changed.
func (a *applier) tellInFlight() {
	n := a.inFlight().N()
	if n == a.toldInFlight {
		return
	}
	if s, ok := a.tr.(interface{ SetInFlight(int) error }); ok && s.SetInFlight(n) == nil {
		a.toldInFlight = n
	}
}

// save records a position: the applier's own file, or, for a version's sub-stream, its saveFn
// (the version's position is in the live position's versions).
func (a *applier) save(appliedPath string, done wire.Applied) error {
	if a.saveFn != nil {
		return a.saveFn(done)
	}
	return writeApplied(appliedPath, done)
}

// appliesSourceKeys: the destination deletes the rows of a table's SourceKeys itself.
func appliesSourceKeys(dest Destination) bool {
	if sk, ok := dest.(SourceKeyDeleter); ok && sk.DeletesBySourceKey() {
		return true
	}
	sa, ok := dest.(SourceKeyApplier)
	return ok && sa.AppliesSourceKeys()
}

// copyApplied is a deep copy of a position (its maps and lists), what a transaction aborted
// restores.
func copyApplied(a wire.Applied) wire.Applied {
	b, _ := json.Marshal(a)
	var c wire.Applied
	json.Unmarshal(b, &c)
	return c
}

// positioner is where the reader's position commits with the rows: the destination's own
// (InnoDB), or, through the staging, the staging's InnoDB (the destination may be Aria,
// DuckDB...); none for a direct apply into a destination without one.
func (a *applier) positioner() (Positioner, bool) {
	if a.noPosition {
		return nil, false
	}
	if p, ok := a.dest.(Positioner); ok {
		return p, true
	}
	if a.staged {
		return InnoDB{}, true
	}
	return nil, false
}

// nonTransactionalIndex: an index's engine the target supports without transactions (Aria,
// its checkpoints go through the staging.
func (a *applier) nonTransactionalIndex(ctx context.Context, db *sqlx.DB) bool {
	ck := engineChecker(a.dest)
	if ck == nil {
		return false
	}
	conn, err := a.session(ctx, db)
	if err != nil {
		return false
	}
	defer closeConn(conn)
	for _, idx := range a.cfg.Indexes {
		if e := idx.TargetEngineName(); e != "" && !strings.EqualFold(e, "InnoDB") {
			if tx, why := ck.CheckEngine(ctx, conn, e); why == "" && !tx {
				return true
			}
		}
	}
	return false
}

// emptyForTruncate empties schema.table for a source's TRUNCATE: every row deleted in the
// checkpoint's transaction on a transactional destination, else the destination's own way
// (Truncater) or every row deleted. The statement run is returned (F11).
func emptyForTruncate(ctx context.Context, conn *sqlx.Conn, dest Destination, transactional bool, schema, table string) (string, error) {
	if tr, ok := dest.(Truncater); ok && !transactional {
		q, _ := dbhelper.QuoteMySQLTableIdentifier(schema + "." + table)
		return "TRUNCATE TABLE " + q, tr.Truncate(ctx, conn, schema, table)
	}
	return dbhelper.DeleteAllRows(ctx, conn, schema, table)
}

// MissingCheckpointError: the reader's next checkpoint is gone while later ones are there (the
// publisher's cap deleted it, or another reader applied it): the reader stops, it never jumps
// over a checkpoint (CDC_S3_STREAM.md, the continuity check). Its text is the link's last error.
type MissingCheckpointError struct{ Seq int64 }

func (e *MissingCheckpointError) Error() string {
	return fmt.Sprintf("checkpoint %d missing, needs reseed", e.Seq)
}

// continuous is the continuity check of a reader whose last applied checkpoint is done, on
// the checkpoints waiting (ascending): run, the ones it applies now, done+1, done+2, ... up to
// the first gap; missing, done+1 when it is absent and a later one is there (stop, never jump),
// 0 otherwise (nothing waiting: the reader waits). A reader that never applied one (done 0)
// starts at the first one waiting (the stream's first element). mark reads the stream's published
// mark (nil or none: as before, CDC_S3_STREAM.md "Concurrent uploads at the publisher"): a gap above
// it is an upload in flight, waited for, never missing; a reader at 0 starts only at a checkpoint
// at most one above it.
func continuous(done int64, pending []int64, mark func() (int64, bool)) (run []int64, missing int64) {
	if len(pending) == 0 {
		return nil, 0
	}
	next := done + 1
	if done == 0 {
		next = pending[0]
		if mark != nil {
			if m, ok := mark(); ok && next > m+1 {
				return nil, 0 // the stream's first checkpoints are still uploading
			}
		}
	}
	for _, seq := range pending {
		if seq < next {
			continue
		}
		if seq != next {
			break
		}
		run = append(run, seq)
		next++
	}
	if len(run) == 0 {
		if mark != nil {
			if m, ok := mark(); ok && done+1 > m {
				return nil, 0 // above the published mark: still uploading
			}
		}
		return nil, done + 1
	}
	return run, 0
}

// readCheckpoint is a checkpoint read from the transport, not applied yet.
type readCheckpoint struct {
	seq   int64
	m     wire.Manifest
	files map[string][]byte
}

// readCached is checkpoint seq read ahead, else read now.
func (a *applier) readCached(seq int64) (wire.Manifest, map[string][]byte, error) {
	a.aheadMu.Lock()
	c := a.ahead[seq]
	delete(a.ahead, seq)
	a.aheadMu.Unlock()
	if c != nil {
		return c.m, c.files, nil
	}
	return readSeq(a.tr, seq)
}

// dropAhead releases what was read ahead and not taken (an apply round's end).
func (a *applier) dropAhead() {
	a.aheadMu.Lock()
	defer a.aheadMu.Unlock()
	for seq, c := range a.ahead {
		releaseSpool(c.files)
		delete(a.ahead, seq)
	}
}

// applyRead applies one checkpoint read from the transport and returns its GTID: to the
// destination, or to the staging in one InnoDB transaction.
func (a *applier) applyRead(ctx context.Context, db *sqlx.DB, m wire.Manifest, files map[string][]byte, done *wire.Applied) (string, error) {
	var err error
	// the destination's databases: a source schema written into another one (schema_map)
	wire.MapManifestSchemas(&m, a.cfg.SchemaMap)
	if m.SourceTime > 0 {
		a.mu.Lock()
		a.lastSourceTime = m.SourceTime
		a.mu.Unlock()
	}
	if ct, ok := a.dest.(CheckpointTeller); ok {
		gtid := m.GTID
		if gtid == "" && m.Init != nil {
			gtid = m.Init.GTID
		}
		ct.SetCheckpoint(checkpointInfo{Seq: m.Seq, GTID: gtid, SourceTime: m.SourceTime})
	}
	switch {
	case m.Version != nil:
		return m.GTID, a.applyVersionElement(ctx, db, *m.Version, done)
	case m.Schema != nil:
		return m.GTID, a.applySchema(ctx, db, *m.Schema, done)
	case m.Init != nil:
		if a.initSuperseded(m.Init) {
			return m.GTID, nil
		}
		return m.GTID, a.applyInitPart(ctx, db, m, files, done)
	case m.DDL != nil:
		return m.GTID, a.applyDDL(ctx, db, *m.DDL, done)
	}
	m.Tables = a.routeDelta(m, done)
	if len(m.Tables) == 0 && len(m.Packs) == 0 {
		return m.GTID, nil
	}
	conn, err := a.session(ctx, db)
	if err != nil {
		return "", err
	}
	defer closeConn(conn)
	if len(m.Packs) > 0 {
		// the unpack: the micro checkpoints of each index whose init is done join the
		// checkpoint's tables (an index not initialized yet: its init holds these keys)
		for _, meta := range a.indexes {
			id := indexID(meta.idx)
			if !slices.Contains(done.Indexes, id) || done.Paused[id] != "" {
				continue
			}
			var tables []wire.TableFiles
			var f map[string][]byte
			sk, deleter := a.dest.(SourceKeyDeleter)
			sa, applier := a.dest.(SourceKeyApplier)
			if !(deleter && sk.DeletesBySourceKey()) && applier && sa.AppliesSourceKeys() {
				meta.setBased = true
			}
			if meta.pkOnly {
				// resolved on the source: deletes by primary key (prefix); a destination that takes no
				// source keys has its leading table's keys looked up on its primary key prefix
				var target *sqlx.Conn
				if !appliesSourceKeys(a.dest) {
					target = conn
				}
				tables, f, err = unpackOnSource(ctx, a.src, target, a.cfg.MergeIntervalMs > 0, meta, m, files)
			} else if deleter && sk.DeletesBySourceKey() {
				tables, f, err = unpackBySourceKey(ctx, a.src, meta, m, files)
			} else if meta.setBased {
				tables, f, err = unpackBySourceKey(ctx, a.src, meta, m, files)
			} else {
				tables, f, err = unpack(ctx, a.src, conn, meta, m, files, a.cfg.MergeIntervalMs > 0)
			}
			if err != nil {
				return "", err
			}
			m.Tables = append(m.Tables, tables...)
			for k, v := range f {
				files[k] = v
			}
		}
		if len(m.Tables) == 0 {
			return m.GTID, nil
		}
	}
	// a version's catch-up writes its version's table; the live apply skips what a version
	// switched in already holds
	m.Tables = a.versionTables(m, done)
	if len(m.Tables) == 0 {
		return m.GTID, nil
	}
	if m.Tables, err = a.ensureDeltaPartitions(ctx, conn, m.Tables, files); err != nil {
		return "", err
	}
	name := func(t wire.TableFiles) string {
		return fmt.Sprintf("replplugin-%d-%d-%s.%s", os.Getpid(), m.Seq, t.Schema, t.Table)
	}
	if a.staged {
		for _, t := range m.Tables {
			if t.Truncate {
				// the staging merges keys, it has no "empty the table first": never applied as
				// if the source had not emptied it
				return "", fmt.Errorf("checkpoint %d: a TRUNCATE of %s.%s on the source, which a staged destination cannot apply: rebuild the feed (a new initial load)", m.Seq, t.Schema, t.Table)
			}
		}
		// the checkpoint and its position in one InnoDB transaction (the staging's)
		p, _ := a.positioner()
		return m.GTID, stage(ctx, conn, a.dest, m, files, name, func(c *sqlx.Conn) error {
			return p.SavePosition(ctx, c, a.plugin(), wire.Applied{Seq: m.Seq, GTID: m.GTID})
		})
	}
	p, transactional := a.dest.(Positioner)
	if transactional {
		if _, err := conn.ExecContext(ctx, "START TRANSACTION"); err != nil {
			return "", err
		}
	}
	for _, t := range m.Tables {
		if t.Truncate {
			// the source's TRUNCATE: in the checkpoint's transaction on a transactional
			// destination (a DELETE, never TRUNCATE TABLE, which would commit it)
			if q, err := emptyForTruncate(ctx, conn, a.dest, transactional, t.Schema, t.Table); err != nil {
				if transactional {
					conn.ExecContext(context.Background(), "ROLLBACK")
				}
				return "", fmt.Errorf("the source's TRUNCATE of %s.%s: %w (%s)", t.Schema, t.Table, err, q)
			}
		}
		if t.Truncate && t.DeleteRows == 0 && t.InsertRows == 0 && len(t.SourceKeys) == 0 {
			continue // emptied, nothing written after it in the period
		}
		if len(t.SourceKeys) > 0 && !appliesSourceKeys(a.dest) {
			// the rows the changed source keys reach, deleted first (a destination that does not
			// take them itself: the publisher's unpack)
			var q string
			var err error
			if t, q, err = ApplySourceKeys(ctx, conn, t.Schema, t.Table, t, files); err != nil {
				if transactional {
					conn.ExecContext(context.Background(), "ROLLBACK")
				}
				return "", fmt.Errorf("%w (%s)", err, q)
			}
		}
		if q, err := a.dest.Apply(ctx, conn, t.Schema, t.Table, t, files, name(t), nil); err != nil {
			if transactional {
				conn.ExecContext(context.Background(), "ROLLBACK")
			}
			return "", fmt.Errorf("%w (%s)", err, q)
		}
		if a.cfg.SourceKind != "" && t.InsertRows > 0 {
			// a capture source converted every value to the destination's type: a warning of the
			// load is a value the column changed (LOAD DATA LOCAL warns where an INSERT would
			// fail), never applied silently
			if w, q, err := dbhelper.SessionWarnings(ctx, conn, 3); err != nil || len(w) > 0 {
				if transactional {
					conn.ExecContext(context.Background(), "ROLLBACK")
				}
				if err != nil {
					return "", fmt.Errorf("%w (%s)", err, q)
				}
				return "", fmt.Errorf("the rows of %s.%s were changed by the destination on load, never applied so: %s", t.Schema, t.Table, strings.Join(w, "; "))
			}
		}
		if err := a.checkDocIDsWritten(ctx, conn, t, files); err != nil {
			if transactional {
				conn.ExecContext(context.Background(), "ROLLBACK")
			}
			return "", err
		}
	}
	if transactional {
		// a version's sub-stream keeps its position in the live one's versions, not here: its
		// rows are committed all the same (dev3 04/12: a COMMIT skipped with the position left
		// every catch-up delta rolled back, the switched version short of them)
		if !a.noPosition {
			if err := p.SavePosition(ctx, conn, a.plugin(), wire.Applied{Seq: m.Seq, GTID: m.GTID}); err != nil {
				conn.ExecContext(context.Background(), "ROLLBACK")
				return "", fmt.Errorf("the position in the destination: %w", err)
			}
		}
		if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
			return "", err
		}
	}
	return m.GTID, nil
}

// plugin is the plugin's name, its TOML's: what a Positioner keys its position by.
func (a *applier) plugin() string {
	return strings.TrimSuffix(filepath.Base(a.path), filepath.Ext(a.path))
}

// resetPosition sets the position a Positioner destination committed back to zero, at the
// start of a new initial load.
func (a *applier) resetPosition(ctx context.Context, db *sqlx.DB, p Positioner) error {
	conn, err := a.session(ctx, db)
	if err != nil {
		return err
	}
	defer closeConn(conn)
	// read first: it makes the position table on a destination that never had one (a feed's
	// first initial load into a new cluster), which SavePosition does not
	if _, err := p.Position(ctx, conn, a.plugin()); err != nil {
		return fmt.Errorf("the position in the destination: %w", err)
	}
	if err := p.SavePosition(ctx, conn, a.plugin(), wire.Applied{}); err != nil {
		return fmt.Errorf("the position in the destination, set back for a new initial load: %w", err)
	}
	return nil
}

// positionOfStream: the position committed in the destination (a sequence and a GTID, no stream)
// can be one of done's stream. Once a version switched in, the reader reads that version's path,
// numbered from its own start: a position committed in the stream before it (a larger sequence,
// nothing applied since the switch) is past everything the path ever published, and taking it skipped
// every checkpoint of the path, the next build's announce included (its publisher then waited for
// room forever, 08/12). The switch commits its own position (moveStream); this guards what an older
// switch left.
func (a *applier) positionOfStream(done wire.Applied, pos wire.Applied) bool {
	if done.Stream == "" {
		return true
	}
	tr, err := a.streamAt(done.Stream)
	if err != nil {
		return false
	}
	published, ok := publishedMark(tr)
	if !ok {
		published = done.Seq
		for _, s := range tr.Pending(done.Seq) {
			published = max(published, s)
		}
	}
	return pos.Seq <= published
}

// position reads the position a Positioner destination committed.
func (a *applier) position(ctx context.Context, db *sqlx.DB, p Positioner) (wire.Applied, error) {
	conn, err := a.session(ctx, db)
	if err != nil {
		return wire.Applied{}, err
	}
	defer closeConn(conn)
	pos, err := p.Position(ctx, conn, a.plugin())
	if err != nil {
		return pos, fmt.Errorf("the position in the destination: %w", err)
	}
	return pos, nil
}

// mergeWhenDue merges the staging once the merge period passed since the end of the last merge
// (the first counted from the first call); done is what the staging holds. The period is the
// merge interval, or longer when the merges take long (wire.MergePeriodMs: twice their moving
// average, up to merge_interval_max_ms). A merge never overlaps another: the apply loop runs them
// one after the other in its goroutine, and merging is held across one so that no other caller
// starts a second (it skips its round instead).
func (a *applier) mergeWhenDue(ctx context.Context, db *sqlx.DB, done wire.Applied) error {
	if !a.merging.TryLock() {
		return nil
	}
	defer a.merging.Unlock()
	path := wire.MergedPath(a.path)
	last, err := readMerged(path)
	if err != nil {
		return err
	}
	if last == nil {
		last = &merged{At: time.Now()}
		if err := writeMerged(path, *last); err != nil {
			return err
		}
	}
	a.mu.Lock()
	a.last = last
	a.mu.Unlock()
	if period, _ := a.mergePeriod(last); time.Since(last.At) < period {
		return nil
	}
	// a round with nothing staged since: the last merge's duration and average kept
	next := merged{Seq: last.Seq, GTID: last.GTID, At: time.Now(), TookMs: last.TookMs, AvgMs: last.AvgMs}
	if done.Seq != last.Seq {
		merge := a.mergeFn
		if merge == nil {
			merge = a.merge
		}
		start := time.Now()
		if err := merge(ctx, db); err != nil {
			return err
		}
		took := time.Since(start).Milliseconds()
		a.checkDocIDCounts(ctx, db)
		// At: the end of the merge, from which the next one is scheduled
		next = merged{Seq: done.Seq, GTID: done.GTID, At: time.Now(), TookMs: took, AvgMs: wire.MergeAvgMs(last.AvgMs, took)}
	}
	a.mu.Lock()
	a.last = &next
	a.mu.Unlock()
	return writeMerged(path, next)
}

// mergePeriod is the merge period after the last merge m (wire.MergePeriodMs) and whether the
// merges cannot keep up at the maximum.
func (a *applier) mergePeriod(m *merged) (time.Duration, bool) {
	p, behind := wire.MergePeriodMs(a.cfg.MergeIntervalMs, a.cfg.MergeIntervalMaxMs, m.AvgMs)
	return time.Duration(p) * time.Millisecond, behind
}

// merge merges the staging of every carried table into the destination: the tables of the
// rules and every table the staging holds (never the capture's State: the apply knows the
// capture only through the transport).
func (a *applier) merge(ctx context.Context, db *sqlx.DB) error {
	carried, _ := a.cfg.Tables()
	conn, err := a.session(ctx, db)
	if err != nil {
		return err
	}
	defer closeConn(conn)
	reader, err := db.Connx(ctx)
	if err != nil {
		return err
	}
	defer reader.Close()
	// the carried tables and every table the staging holds (a table no longer carried keeps
	// its staged rows until they are merged)
	tables, err := stagedTables(ctx, reader, carried, a.indexNames())
	if err != nil {
		return err
	}
	return mergeAll(ctx, conn, reader, tables)
}

// indexNames are this reader's indexes, and the default stream all: whose staging it merges.
func (a *applier) indexNames() map[string]bool {
	out := map[string]bool{wire.StreamAll: true}
	for _, idx := range a.cfg.Indexes {
		out[idx.Name] = true
	}
	return out
}

func readApplied(path string) (wire.Applied, error) { return wire.ReadAppliedFile(path) }

func writeApplied(path string, a wire.Applied) error {
	b, err := json.Marshal(a)
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0640); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// nextSeqBase is the last checkpoint number used: the State's, the applied one's, or a file's
// still waiting, the highest.
func nextSeqBase(stateSeq int64, appliedPath string, tr Transport) int64 {
	seq := stateSeq
	if a, err := readApplied(appliedPath); err == nil && a.Seq > seq {
		seq = a.Seq
	}
	for _, s := range tr.Pending(seq) {
		if s > seq {
			seq = s
		}
	}
	return seq
}

// prunePaused drops from done what it records of the indexes this applier does not hold (their id:
// a removed index, or a changed one, whose new definition has a new id): their pauses, their done
// inits and their ready marks (the ready list named an index once per definition it ever had);
// true when one was dropped.
func (a *applier) prunePaused(done *wire.Applied) bool {
	if len(done.Paused) == 0 && len(done.Indexes) == 0 && len(done.Inits) == 0 {
		return false
	}
	known := map[string]bool{}
	for _, m := range a.indexes {
		known[indexID(m.idx)] = true
	}
	for _, d := range a.copies {
		known[d.id] = true
	}
	pruned := false
	for id := range done.Paused {
		if !known[id] && !isTablePause(id) {
			delete(done.Paused, id)
			pruned = true
		}
	}
	kept := done.Indexes[:0:0]
	for _, id := range done.Indexes {
		if known[id] {
			kept = append(kept, id)
		}
	}
	if len(kept) != len(done.Indexes) {
		done.Indexes, pruned = kept, true
	}
	for k := range done.Inits {
		if id, _, _ := strings.Cut(k, "|"); !known[id] {
			delete(done.Inits, k)
			pruned = true
		}
	}
	return pruned
}

// checkDocIDCounts: after a merge, each index with a document id whose init is done counts its
// rows against its distinct ids (a column store has no index to look an id up per checkpoint).
// A failing count is the next merge's to retry: it never fails the merge.
func (a *applier) checkDocIDCounts(ctx context.Context, db *sqlx.DB) {
	a.mu.Lock()
	ready := append([]string(nil), a.done.Indexes...)
	a.mu.Unlock()
	var check []wire.Index
	for _, idx := range a.cfg.Indexes {
		if idx.DocIDOn() && slices.Contains(ready, indexID(idx)) {
			check = append(check, idx)
		}
	}
	if len(check) == 0 {
		return
	}
	conn, err := a.session(ctx, db)
	if err != nil {
		return
	}
	defer closeConn(conn)
	for _, idx := range check {
		a.checkDocIDCount(ctx, conn, idx, idx.Schema, idx.Table)
	}
}

// stagedApply: the checkpoints go through the InnoDB staging, merged into the destination every
// merge interval (or always for a non-transactional index engine), except for a destination that
// accumulates in its own delta (a PartitionMaintainer, S3): its delta tables are its staging,
// rebuilt into the destination by partition; a staging made LIKE its S3 table is refused (an S3
// partitioned table cannot be copied: the CREATE left an orphan .par, error 29 on every
// checkpoint after, a test child 03/12).
func stagedApply(dest Destination, mergeIntervalMs int, nonTransactional func() bool) bool {
	if _, rebuilds := dest.(PartitionMaintainer); rebuilds {
		return false
	}
	return mergeIntervalMs > 0 || nonTransactional()
}
