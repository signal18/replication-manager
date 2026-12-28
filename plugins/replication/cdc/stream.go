// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"

	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/plugins/replication/wire"
	"github.com/signal18/replication-manager/utils/dbhelper"
)

// Stream destinations (CDC_CORE.md "Stream destinations"): an index published as messages, one per
// document changed (key the document id, value the row or event through the CDC core's encoder, a
// delete a tombstone or a delete message), into a log that is never read back: Kafka, RabbitMQ, a
// SQL changelog. One code path for all of them, the Stream destination; a product brings its
// StreamPublisher only.
//
// The CDC keeps its own state of the index, the mirror: the key-value destination (kv.go, T2) over
// the child's database (sqlStore, suffix _rm_mirror: the documents as encoded, the reverse sets of
// the joined keys, the index's description). So a joined table's change finds the documents it
// reaches in the mirror, never in the destination: the core re-queries their rows, the mirror says
// which changed or left the join, and each recomputed document is one message (a category renamed:
// one message per product), a document that left the join a delete.
//
// Exactly once, the transactional outbox: a checkpoint's mirror changes, the messages they make (the
// outbox, one per document, its last change wins) and the mirror's position are committed in one
// transaction of the child's database; then the outbox is published with the position in one
// transaction of the stream (Publish); then emptied. At start (Committed) a mirror ahead of the
// stream publishes its outbox again (a kill between the two commits): no message lost, none twice.

// StreamPublisher is a product of the stream destinations.
type StreamPublisher interface {
	Name() string
	// Open connects to the target with its password
	Open(cfg wire.Config, password string) error
	// Prepare makes the index's topic, exchange or table when missing and publishes its schema
	// when the format has one (at the index's init, idempotent)
	Prepare(ctx context.Context, ix *StreamIndex) error
	// Publish writes, in one transaction of the stream, the messages next returns (until it
	// returns none) and the position
	Publish(ctx context.Context, pos StreamPosition, next func() ([]StreamMessage, error)) error
	// Position is the last position committed (zero when none)
	Position(ctx context.Context) (StreamPosition, error)
	Close()
}

// StreamIndex is an index as a stream publishes it: its description (columns, key, encoder) and
// what the publisher records of it (Registry: a schema id in a registry).
type StreamIndex struct {
	Schema   *kvSchema `json:"schema"`
	Registry int32     `json:"registry,omitempty"`
	rc       RowCodec
}

// Table is the index's table (the slave table).
func (ix *StreamIndex) Table() string { return ix.Schema.Table }

// Codec is the index's encoder (its registry id set).
func (ix *StreamIndex) Codec() (RowCodec, error) {
	if ix.rc != nil {
		return ix.rc, nil
	}
	rc, err := NewRowCodec(ix.Schema.Format, ix.Schema.Payload, ix.Schema.Table, ix.Schema.codecColumns())
	if err != nil {
		return nil, err
	}
	if ix.Registry != 0 {
		rc.SetRegistryID(ix.Registry)
	}
	ix.rc = rc
	return rc, nil
}

// StreamPosition is the position a stream commits with its messages: the reader's (the whole
// wire.Applied) and its indexes, so a restart has them without an init.
type StreamPosition struct {
	Applied wire.Applied            `json:"applied"`
	Indexes map[string]*StreamIndex `json:"indexes,omitempty"`
	// Partial: the checkpoint Applied is published up to the outbox message (Table, After) only (a
	// large checkpoint goes in several transactions of the stream, streamPublishChunk messages each);
	// its next publish resumes after it
	Partial bool   `json:"partial,omitempty"`
	Table   string `json:"table,omitempty"`
	After   int64  `json:"after,omitempty"`
}

// Before says whether p is a position published before q: an earlier checkpoint, or the same one
// published less far (a partial publish before a later partial one, any partial before the whole).
// A publisher writing a checkpoint with several transactions in parallel (one per worker) keeps one
// position per worker: its position is the lowest, and a worker whose own position is not Before a
// publish's has that publish already and skips it.
func (p StreamPosition) Before(q StreamPosition) bool {
	if p.Applied.Seq != q.Applied.Seq {
		return p.Applied.Seq < q.Applied.Seq
	}
	if p.Partial != q.Partial {
		return p.Partial
	}
	if !p.Partial {
		return false
	}
	if p.Table != q.Table {
		return p.Table < q.Table
	}
	return p.After < q.After
}

// StreamWorkerOf is the worker of n (at least 1) that publishes the messages of key: the same
// worker for a key at every checkpoint, so a key's messages keep their order.
func StreamWorkerOf(key uint64, n int) int {
	if n <= 1 {
		return 0
	}
	return int(key % uint64(n))
}

// StreamMessage is one message: a document written (Value its encoded row or event) or deleted
// (Delete; Value the delete event with the event payload, else nil).
type StreamMessage struct {
	Index  *StreamIndex
	ID     uint64
	Delete bool
	Value  []byte
	n      int64 // its order in the outbox
}

// streamMirrorSuffix names the mirror's tables in the child's database.
const streamMirrorSuffix = "_rm_mirror"

// streamOutboxPage: the messages of one outbox read; streamPublishChunk: the messages of one
// transaction of the stream (a broker holds a transaction's messages in memory until its commit:
// RabbitMQ raised its memory alarm on a 170000-message init part)
const (
	streamOutboxPage   = 1000
	streamPublishChunk = 10000
)

// Stream is the destination of every stream publisher.
type Stream struct {
	pub     StreamPublisher
	mu      sync.Mutex
	kv      *KeyValue
	mirror  *sqlStore
	indexes map[string]*StreamIndex
	ck      checkpointInfo
	posKey  string
	schema  string
	report  func([]string)
	// mirrorSeq: the checkpoint the mirror committed last; a checkpoint at or before it is applied
	// again by the core (its publish failed): the mirror is not changed again, its outbox is
	// published from where the stream stopped (replay)
	mirrorSeq int64
	replay    bool
}

// NewStream is the stream destination of pub.
func NewStream(pub StreamPublisher) *Stream {
	return &Stream{pub: pub, indexes: map[string]*StreamIndex{}}
}

func (s *Stream) Name() string                                      { return s.pub.Name() }
func (*Stream) Refuse(TableDesc) string                             { return "" }
func (*Stream) Session() []string                                   { return nil }
func (*Stream) DeletesBySourceKey() bool                            { return true }
func (*Stream) Create(context.Context, *sqlx.Conn, TableDesc) error { return nil }
func (s *Stream) SetCollisionReport(f func([]string))               { s.report = f }
func (s *Stream) DocIDCount(ctx context.Context, c *sqlx.Conn, sc, t string) (int64, int64, error) {
	return s.kv.DocIDCount(ctx, c, sc, t)
}
func (s *Stream) DocIDHolders(ctx context.Context, c *sqlx.Conn, sc, t string, k []string, ids []uint64) (map[uint64][]string, error) {
	return s.kv.DocIDHolders(ctx, c, sc, t, k, ids)
}

// RefuseEngine: a stream takes its product's target_engine (or none; a changelog a SQL engine).
func (s *Stream) RefuseEngine(engine string) string {
	if engine == "" || strings.EqualFold(engine, s.pub.Name()) || (s.pub.Name() == "changelog" && wire.RefuseStoreEngine(engine) == "") {
		return ""
	}
	return fmt.Sprintf("target_engine %s: the %s destination writes %s only", engine, s.pub.Name(), s.pub.Name())
}

func (s *Stream) SetCheckpoint(c checkpointInfo) {
	s.mu.Lock()
	s.ck = c
	s.replay = c.Seq > 0 && c.Seq <= s.mirrorSeq
	s.mu.Unlock()
	if s.kv != nil {
		s.kv.SetCheckpoint(c)
	}
}

// OpenStore is StoreTarget: the publisher on the target, the mirror on the child's database
// (state_target; a changelog's target itself).
func (s *Stream) OpenStore(cfg wire.Config, password string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.pub.Open(cfg, password); err != nil {
		return err
	}
	state, statePass := cfg.Target, password
	if cfg.StateTarget != nil && cfg.StateTarget.Host != "" {
		state, statePass = *cfg.StateTarget, os.Getenv(wire.EnvStatePassword)
	}
	if s.mirror != nil {
		s.mirror.Close()
	}
	db, err := endpointDB(state, statePass, cfg.IndexStream())
	if err != nil {
		return err
	}
	s.mirror = newSQLStore(db, cfg, streamMirrorSuffix, false)
	for t, v := range s.mirror.tables {
		// the mirror is the CDC's own: the child's default engine, never the index's target engine
		// (kafka, rabbitmq), which names the product
		s.mirror.tables[t] = [2]string{v[0], ""}
	}
	s.mirror.capture = s.deleteValue
	s.kv = newKeyValue(s.pub.Name(), func(wire.Config, string) (kvStore, error) { return s.mirror, nil })
	s.kv.ck, s.kv.report = s.ck, s.report
	s.kv.workers = 1 // the mirror is written in one transaction
	if err := s.kv.OpenStore(cfg, ""); err != nil {
		return err
	}
	first := "index"
	if len(cfg.Indexes) > 0 {
		first = cfg.Indexes[0].Table
	}
	s.posKey = "mirror." + s.pub.Name() + "." + cfg.SourceCluster + "." + first
	for _, t := range s.mirror.tables {
		s.schema = t[0]
	}
	ctx := context.Background()
	conn, err := db.Connx(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if q, err := dbhelper.CDCStoreEnsureSchema(ctx, conn, s.schema); err != nil {
		return fmt.Errorf("the mirror's schema: %w (%s)", err, q)
	}
	if q, err := dbhelper.CDCStorePositionEnsure(ctx, conn, s.schema); err != nil {
		return fmt.Errorf("the mirror's position: %w (%s)", err, q)
	}
	return nil
}

// deleteValue is the outbox value of a document deleted: its delete event with the event payload.
func (s *Stream) deleteValue(table string, id uint64, _ bool, _ []byte) ([]byte, error) {
	ix := s.indexes[strings.ToLower(table)]
	if ix == nil {
		return nil, nil
	}
	rc, err := ix.Codec()
	if err != nil || rc.Payload() != wire.TargetPayloadEvent {
		return nil, err
	}
	return rc.Encode(RowEvent{Op: EventDelete, ID: id, Table: ix.Schema.Table, GTID: s.ck.GTID, TS: s.ck.SourceTime})
}

// MakeTable is TableMaker: the mirror made again (an init), the publisher's object prepared.
func (s *Stream) MakeTable(ctx context.Context, conn *sqlx.Conn, e wire.SchemaElement) error {
	if s.replay {
		return nil
	}
	if err := s.kv.MakeTable(ctx, conn, e); err != nil {
		return err
	}
	sc, err := s.kv.schema(ctx, e.Table)
	if err != nil {
		return err
	}
	ix := &StreamIndex{Schema: sc}
	if err := s.pub.Prepare(ctx, ix); err != nil {
		return err
	}
	s.mu.Lock()
	s.indexes[strings.ToLower(e.Table)] = ix
	s.mu.Unlock()
	return nil
}

// Apply is the key-value destination's apply on the mirror: its documents' changes go to the outbox.
func (s *Stream) Apply(ctx context.Context, conn *sqlx.Conn, schema, table string, t wire.TableFiles, files map[string][]byte, name string, keys func([][]interface{}) error) (string, error) {
	s.mu.Lock()
	ix := s.indexes[strings.ToLower(table)]
	s.mu.Unlock()
	if ix == nil {
		return "", fmt.Errorf("the %s index of %s has no description (no init seen, no position): rebuild the index", s.pub.Name(), table)
	}
	if s.replay {
		return "", nil // the mirror holds it already: its outbox is published at the commit
	}
	return s.kv.Apply(ctx, conn, schema, table, t, files, name, keys)
}

// BeginCheckpoint is StoreTransactor: the mirror's transaction.
func (s *Stream) BeginCheckpoint(ctx context.Context) error {
	return s.mirror.begin(ctx)
}

func (s *Stream) AbortCheckpoint() { s.mirror.rollback() }

// CommitCheckpoint is StoreTransactor: the mirror's position, its commit, the outbox published
// with the position, the outbox emptied.
func (s *Stream) CommitCheckpoint(ctx context.Context, done wire.Applied) error {
	if s.replay {
		// the mirror committed this checkpoint before: finish its publish
		s.mirror.rollback()
		return s.resume(ctx, StreamPosition{Applied: done, Indexes: s.indexes})
	}
	pos := StreamPosition{Applied: done, Indexes: s.indexes}
	v, err := json.Marshal(pos)
	if err != nil {
		return err
	}
	if q, err := dbhelper.CDCStorePositionSet(ctx, s.mirror.tx, s.schema, s.posKey, string(v)); err != nil {
		return fmt.Errorf("the mirror's position: %w (%s)", err, q)
	}
	if err := s.mirror.commit(ctx); err != nil {
		return fmt.Errorf("the mirror's commit: %w", err)
	}
	s.mu.Lock()
	s.mirrorSeq = done.Seq
	s.mu.Unlock()
	return s.publishOutbox(ctx, pos, "", 0)
}

// publishOutbox publishes the outbox with pos, in transactions of streamPublishChunk messages (each
// committing its progress, the last one the position itself), after the message (fromTable,
// fromAfter) when a former publish stopped there; then empties it.
func (s *Stream) publishOutbox(ctx context.Context, pos StreamPosition, fromTable string, fromAfter int64) error {
	conn, err := s.mirror.db.Connx(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	var tables []*StreamIndex
	for _, ix := range pos.Indexes {
		tables = append(tables, ix)
	}
	sort.Slice(tables, func(i, j int) bool { return tables[i].Table() < tables[j].Table() })
	var chunk []StreamMessage
	flush := func(final bool) error {
		p := pos
		if !final {
			last := chunk[len(chunk)-1]
			p.Partial, p.Table, p.After = true, last.Index.Table(), last.n
		}
		sent := false
		next := func() ([]StreamMessage, error) {
			if sent {
				return nil, nil
			}
			sent = true
			return chunk, nil
		}
		if err := s.pub.Publish(ctx, p, next); err != nil {
			return fmt.Errorf("publish: %w", err)
		}
		chunk = nil
		return nil
	}
	for _, ix := range tables {
		after := int64(0)
		if fromTable != "" {
			if ix.Table() < fromTable {
				continue
			}
			if ix.Table() == fromTable {
				after = fromAfter
			}
		}
		schema, _, err := s.mirror.where(ix.Table())
		if err != nil {
			return err
		}
		for {
			got, q, err := dbhelper.CDCOutboxRead(ctx, conn, schema, ix.Table()+streamMirrorSuffix, after, streamOutboxPage)
			if err != nil {
				return fmt.Errorf("the outbox of %s: %w (%s)", ix.Table(), err, q)
			}
			if len(got) == 0 {
				break
			}
			after = got[len(got)-1].N
			for _, m := range got {
				chunk = append(chunk, StreamMessage{Index: ix, ID: m.ID, Delete: m.Op == EventDelete, Value: m.Value, n: m.N})
			}
			if len(chunk) >= streamPublishChunk {
				if err := flush(false); err != nil {
					return err
				}
			}
		}
	}
	if err := flush(true); err != nil {
		return err
	}
	return s.clearOutbox(ctx, pos)
}

// resume publishes what the mirror committed at mp and the stream did not: from where a partial
// publish of the same checkpoint stopped, or the whole outbox; nothing when the stream has it.
func (s *Stream) resume(ctx context.Context, mp StreamPosition) error {
	pp, err := s.pub.Position(ctx)
	if err != nil {
		return fmt.Errorf("the %s position: %w", s.pub.Name(), err)
	}
	switch {
	case pp.Applied.Seq == mp.Applied.Seq && pp.Partial:
		return s.publishOutbox(ctx, mp, pp.Table, pp.After)
	case mp.Applied.Seq > pp.Applied.Seq:
		return s.publishOutbox(ctx, mp, "", 0)
	}
	return s.clearOutbox(ctx, mp)
}

// Committed is StoreTransactor: the stream's position; a mirror committed past it (a kill between
// the two commits) publishes its outbox first.
func (s *Stream) Committed(ctx context.Context) (wire.Applied, error) {
	pp, err := s.pub.Position(ctx)
	if err != nil {
		return wire.Applied{}, fmt.Errorf("the %s position: %w", s.pub.Name(), err)
	}
	conn, err := s.mirror.db.Connx(ctx)
	if err != nil {
		return wire.Applied{}, err
	}
	v, q, err := dbhelper.CDCStorePositionGet(ctx, conn, s.schema, s.posKey)
	conn.Close()
	if err != nil {
		return wire.Applied{}, fmt.Errorf("the mirror's position: %w (%s)", err, q)
	}
	var mp StreamPosition
	if v != "" {
		if err := json.Unmarshal([]byte(v), &mp); err != nil {
			return wire.Applied{}, fmt.Errorf("the mirror's position: %w", err)
		}
	}
	use := pp
	if mp.Applied.Seq >= pp.Applied.Seq {
		use = mp
	}
	s.mu.Lock()
	for t, ix := range use.Indexes {
		if ix != nil && ix.Schema != nil {
			s.indexes[t] = ix
		}
	}
	s.mirrorSeq = mp.Applied.Seq
	s.mu.Unlock()
	if len(mp.Indexes) > 0 {
		// the stream publishes what the mirror committed and it did not (or empties an outbox it
		// already published)
		if err := s.resume(ctx, mp); err != nil {
			return wire.Applied{}, err
		}
	}
	use.Partial, use.Table, use.After = false, "", 0
	return use.Applied, nil
}

func (s *Stream) clearOutbox(ctx context.Context, pos StreamPosition) error {
	conn, err := s.mirror.db.Connx(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	for _, ix := range pos.Indexes {
		schema, _, err := s.mirror.where(ix.Schema.Table)
		if err != nil {
			return err
		}
		if q, err := dbhelper.CDCOutboxClear(ctx, conn, schema, ix.Schema.Table+streamMirrorSuffix); err != nil && !strings.Contains(err.Error(), "doesn't exist") && !strings.Contains(err.Error(), "does not exist") {
			return fmt.Errorf("the outbox of %s: %w (%s)", ix.Schema.Table, err, q)
		}
	}
	return nil
}
