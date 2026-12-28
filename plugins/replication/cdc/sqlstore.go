// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"sync"

	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/plugins/replication/wire"
	"github.com/signal18/replication-manager/utils/dbhelper"
)

// The shapes of an index on a SQL destination besides its columns (CDC_CORE.md "Payload and
// format"), chosen by the CDC core's settings, never by the plugin: every SQL destination plugin
// (MariaDB, ColumnStore, DuckDB, PostgreSQL) takes them, ShapedDestination swapping its destination
// at start.
//   - target_format json (msgpack, avro with the enterprise formats), row payload: the key-value
//     shape, the KeyValue destination (kv.go, T2) over an sqlStore: <table> (document id, value)
//     and its records <table>_rm_meta, <table>_rm_sets.
//   - target_payload event: the changelog, a stream (stream.go) whose publisher appends one row per
//     change to <table> (changelogPublisher).
// Both need a keyed, transactional engine (wire.RefuseStoreEngine).

// ShapedDestination is the destination a SQL destination plugin runs for its configuration: dest
// itself for the columns shape and the row payload, else the key-value shape or the changelog. A
// destination that is not SQL (a store target) is returned as it is.
func ShapedDestination(dest Destination, cfg wire.Config) (Destination, error) {
	if _, store := dest.(StoreTarget); store || len(cfg.Indexes) == 0 {
		return dest, nil
	}
	f, err := wire.ResolveTargetFormat(wire.DestinationKindSQL, cfg.TargetFormat)
	if err != nil {
		return nil, err
	}
	p, err := wire.ResolveTargetPayload(wire.DestinationKindSQL, cfg.TargetPayload)
	if err != nil {
		return nil, err
	}
	if f == wire.TargetFormatColumns && p == wire.TargetPayloadRow {
		return dest, nil
	}
	if r, ok := dest.(ModeRefuser); ok {
		for _, idx := range cfg.Indexes {
			mode := wire.IndexModeIndex
			if idx.TableMode() {
				mode = wire.IndexModeTable
			}
			if why := r.RefuseMode(mode); why != "" {
				return nil, fmt.Errorf("%s", why)
			}
		}
	}
	for _, idx := range cfg.Indexes {
		if why := wire.RefuseStoreEngine(idx.TargetEngineName()); why != "" {
			return nil, fmt.Errorf("index %s: %s", idx.Name, why)
		}
	}
	if p == wire.TargetPayloadEvent {
		return NewStream(&changelogPublisher{format: f}), nil
	}
	return newKeyValue("sql", func(cfg wire.Config, password string) (kvStore, error) {
		db, err := endpointDB(cfg.Target, password, cfg.IndexStream())
		if err != nil {
			return nil, err
		}
		return newSQLStore(db, cfg, "", f == wire.TargetFormatJSON), nil
	}), nil
}

// storeIndexes: per index table (lowercased), its schema and engine on the target.
func storeIndexes(cfg wire.Config) map[string][2]string {
	out := map[string][2]string{}
	for _, idx := range cfg.Indexes {
		schema := idx.Schema
		if m, ok := cfg.SchemaMap[schema]; ok && m != "" {
			schema = m
		}
		engine := idx.TargetEngineName()
		if strings.EqualFold(engine, "postgresql") {
			engine = ""
		}
		out[strings.ToLower(idx.Table)] = [2]string{schema, engine}
	}
	return out
}

// sqlStore is a kvStore on a SQL server: the key-value shape of an index (suffix ""), or the
// mirror of a stream destination (suffix "_rm_mirror": <table>_rm_mirror and its records, and the
// outbox of the checkpoint). Within a transaction (begin) every call goes to its connection; a
// mirror records each document written or deleted in the outbox (capture).
type sqlStore struct {
	db      *sqlx.DB
	tables  map[string][2]string
	suffix  string
	jsonVal bool

	tx *sqlx.Conn
	// capture: the outbox of a stream (nil: no outbox); n the order of its messages
	capture func(table string, id uint64, del bool, value []byte) ([]byte, error)
	n       int64
	// orig: per table, the value each document had when the checkpoint began (nil: absent), read
	// before its first change: a document written back to it makes no message (the apply re-queries
	// the joined rows from the source, which may already hold a later checkpoint's value: that value
	// is published once, never again with its own checkpoint)
	orig map[string]map[uint64][]byte
}

func newSQLStore(db *sqlx.DB, cfg wire.Config, suffix string, jsonVal bool) *sqlStore {
	return &sqlStore{db: db, tables: storeIndexes(cfg), suffix: suffix, jsonVal: jsonVal}
}

func (s *sqlStore) where(table string) (string, string, error) {
	t, ok := s.tables[strings.ToLower(table)]
	if !ok {
		return "", "", fmt.Errorf("table %s is not an index of this plugin", table)
	}
	return t[0], t[1], nil
}

// conn is the transaction's connection, or one of the pool released by the returned function.
func (s *sqlStore) conn(ctx context.Context) (*sqlx.Conn, func(), error) {
	if s.tx != nil {
		return s.tx, func() {}, nil
	}
	c, err := s.db.Connx(ctx)
	if err != nil {
		return nil, nil, err
	}
	return c, func() { c.Close() }, nil
}

// begin opens the transaction every call then joins.
func (s *sqlStore) begin(ctx context.Context) error {
	s.rollback()
	c, err := s.db.Connx(ctx)
	if err != nil {
		return err
	}
	if _, err := c.ExecContext(ctx, "BEGIN"); err != nil {
		c.Close()
		return err
	}
	s.tx, s.n, s.orig = c, 0, map[string]map[uint64][]byte{}
	return nil
}

func (s *sqlStore) commit(ctx context.Context) error {
	if s.tx == nil {
		return fmt.Errorf("no transaction open")
	}
	_, err := s.tx.ExecContext(ctx, "COMMIT")
	s.tx.Close()
	s.tx = nil
	return err
}

func (s *sqlStore) rollback() {
	if s.tx != nil {
		s.tx.ExecContext(context.Background(), "ROLLBACK")
		s.tx.Close()
		s.tx = nil
	}
}

// splitStoreKeys maps kvStore keys to the documents' ids and the records' keys, per table.
func splitStoreKeys(keys []string) (map[string][]uint64, map[string][]string, map[string]string) {
	docs, meta := map[string][]uint64{}, map[string][]string{}
	back := map[string]string{}
	for _, k := range keys {
		i := strings.IndexByte(k, ':')
		if i < 0 {
			continue
		}
		table, rest := k[:i], k[i+1:]
		if id, err := strconv.ParseUint(rest, 10, 64); err == nil {
			docs[table] = append(docs[table], id)
			continue
		}
		meta[table] = append(meta[table], rest)
		back[table+"\x00"+rest] = k
	}
	return docs, meta, back
}

func (s *sqlStore) Get(ctx context.Context, keys []string) (map[string][]byte, error) {
	out := map[string][]byte{}
	c, release, err := s.conn(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	docs, meta, back := splitStoreKeys(keys)
	for table, ids := range docs {
		schema, _, err := s.where(table)
		if err != nil {
			return nil, err
		}
		got, q, err := dbhelper.CDCKVGet(ctx, c, schema, table+s.suffix, ids)
		if err != nil {
			return nil, fmt.Errorf("%w (%.300s)", err, q)
		}
		for id, v := range got {
			out[table+":"+strconv.FormatUint(id, 10)] = v
		}
	}
	for table, ks := range meta {
		schema, _, err := s.where(table)
		if err != nil {
			return nil, err
		}
		got, q, err := dbhelper.CDCKVMetaGet(ctx, c, schema, table+s.suffix, ks)
		if err != nil {
			return nil, fmt.Errorf("%w (%.300s)", err, q)
		}
		for k, v := range got {
			out[back[table+"\x00"+k]] = v
		}
	}
	return out, nil
}

// outbox records the stream messages of documents written or deleted.
func (s *sqlStore) outbox(ctx context.Context, c *sqlx.Conn, table, schema string, msgs []dbhelper.CDCOutboxMsg) error {
	if s.capture == nil || len(msgs) == 0 {
		return nil
	}
	if q, err := dbhelper.CDCOutboxPut(ctx, c, schema, table+s.suffix, msgs); err != nil {
		return fmt.Errorf("the outbox of %s: %w (%.300s)", table, err, q)
	}
	return nil
}

func (s *sqlStore) Set(ctx context.Context, items map[string][]byte, _ int) error {
	c, release, err := s.conn(ctx)
	if err != nil {
		return err
	}
	defer release()
	docs := map[string]map[uint64][]byte{}
	meta := map[string]map[string][]byte{}
	for k, v := range items {
		i := strings.IndexByte(k, ':')
		if i < 0 {
			continue
		}
		table, rest := k[:i], k[i+1:]
		if id, err := strconv.ParseUint(rest, 10, 64); err == nil {
			if docs[table] == nil {
				docs[table] = map[uint64][]byte{}
			}
			docs[table][id] = v
			continue
		}
		if meta[table] == nil {
			meta[table] = map[string][]byte{}
		}
		meta[table][rest] = v
	}
	for table, items := range docs {
		schema, _, err := s.where(table)
		if err != nil {
			return err
		}
		if s.capture != nil {
			if err := s.remember(ctx, c, schema, table, sortedIDs(items)); err != nil {
				return err
			}
		}
		if q, err := dbhelper.CDCKVUpsert(ctx, c, schema, table+s.suffix, items); err != nil {
			return fmt.Errorf("%w (%.300s)", err, q)
		}
		if s.capture != nil {
			msgs := make([]dbhelper.CDCOutboxMsg, 0, len(items))
			var same []uint64
			for _, id := range sortedIDs(items) {
				if o, ok := s.orig[table][id]; ok && o != nil && bytes.Equal(o, items[id]) {
					same = append(same, id) // back to its value before the checkpoint: no message
					continue
				}
				s.n++
				msgs = append(msgs, dbhelper.CDCOutboxMsg{ID: id, N: s.n, Op: EventUpsert, Value: items[id]})
			}
			if len(same) > 0 {
				if q, err := dbhelper.CDCOutboxDelete(ctx, c, schema, table+s.suffix, same); err != nil {
					return fmt.Errorf("the outbox of %s: %w (%s)", table, err, q)
				}
			}
			if err := s.outbox(ctx, c, table, schema, msgs); err != nil {
				return err
			}
		}
	}
	for table, items := range meta {
		schema, _, err := s.where(table)
		if err != nil {
			return err
		}
		if q, err := dbhelper.CDCKVMetaSet(ctx, c, schema, table+s.suffix, items); err != nil {
			return fmt.Errorf("%w (%s)", err, q)
		}
	}
	return nil
}

func sortedIDs(items map[uint64][]byte) []uint64 {
	ids := make([]uint64, 0, len(items))
	for id := range items {
		ids = append(ids, id)
	}
	for i := 1; i < len(ids); i++ {
		for j := i; j > 0 && ids[j] < ids[j-1]; j-- {
			ids[j], ids[j-1] = ids[j-1], ids[j]
		}
	}
	return ids
}

func (s *sqlStore) Delete(ctx context.Context, keys []string) error {
	c, release, err := s.conn(ctx)
	if err != nil {
		return err
	}
	defer release()
	docs, _, _ := splitStoreKeys(keys)
	for table, ids := range docs {
		schema, _, err := s.where(table)
		if err != nil {
			return err
		}
		if s.capture != nil {
			if err := s.remember(ctx, c, schema, table, ids); err != nil {
				return err
			}
		}
		if q, err := dbhelper.CDCKVDelete(ctx, c, schema, table+s.suffix, ids); err != nil {
			return fmt.Errorf("%w (%s)", err, q)
		}
		if s.capture != nil {
			msgs := make([]dbhelper.CDCOutboxMsg, 0, len(ids))
			for _, id := range ids {
				v, err := s.capture(table, id, true, nil)
				if err != nil {
					return err
				}
				s.n++
				msgs = append(msgs, dbhelper.CDCOutboxMsg{ID: id, N: s.n, Op: EventDelete, Value: v})
			}
			if err := s.outbox(ctx, c, table, schema, msgs); err != nil {
				return err
			}
		}
	}
	return nil
}

// remember records the values ids hold before their first change of the checkpoint.
func (s *sqlStore) remember(ctx context.Context, c *sqlx.Conn, schema, table string, ids []uint64) error {
	if s.orig == nil {
		s.orig = map[string]map[uint64][]byte{}
	}
	if s.orig[table] == nil {
		s.orig[table] = map[uint64][]byte{}
	}
	var unseen []uint64
	for _, id := range ids {
		if _, ok := s.orig[table][id]; !ok {
			unseen = append(unseen, id)
		}
	}
	if len(unseen) == 0 {
		return nil
	}
	got, q, err := dbhelper.CDCKVGet(ctx, c, schema, table+s.suffix, unseen)
	if err != nil {
		return fmt.Errorf("%w (%.300s)", err, q)
	}
	for _, id := range unseen {
		s.orig[table][id] = got[id] // nil when absent
	}
	return nil
}

// setsByTable groups reverse sets (<table>:_sk:<md5>) by table, their members as ids.
func setsByTable(sets map[string][]string) (map[string]map[string][]uint64, error) {
	out := map[string]map[string][]uint64{}
	for k, members := range sets {
		i := strings.IndexByte(k, ':')
		if i < 0 {
			continue
		}
		table := k[:i]
		if out[table] == nil {
			out[table] = map[string][]uint64{}
		}
		for _, m := range members {
			id, err := strconv.ParseUint(m, 10, 64)
			if err != nil {
				return nil, fmt.Errorf("set member %q: %w", m, err)
			}
			out[table][k[i+1:]] = append(out[table][k[i+1:]], id)
		}
	}
	return out, nil
}

func (s *sqlStore) SetAdd(ctx context.Context, sets map[string][]string, _ int) error {
	return s.sets(ctx, sets, dbhelper.CDCKVSetAdd)
}

func (s *sqlStore) SetRemove(ctx context.Context, sets map[string][]string) error {
	return s.sets(ctx, sets, dbhelper.CDCKVSetRemove)
}

func (s *sqlStore) sets(ctx context.Context, sets map[string][]string, f func(context.Context, *sqlx.Conn, string, string, map[string][]uint64) (string, error)) error {
	byTable, err := setsByTable(sets)
	if err != nil {
		return err
	}
	c, release, err := s.conn(ctx)
	if err != nil {
		return err
	}
	defer release()
	for table, sets := range byTable {
		schema, _, err := s.where(table)
		if err != nil {
			return err
		}
		if q, err := f(ctx, c, schema, table+s.suffix, sets); err != nil {
			return fmt.Errorf("%w (%.300s)", err, q)
		}
	}
	return nil
}

func (s *sqlStore) SetMembers(ctx context.Context, key string, max int) ([]string, error) {
	i := strings.IndexByte(key, ':')
	if i < 0 {
		return nil, fmt.Errorf("set %s", key)
	}
	schema, _, err := s.where(key[:i])
	if err != nil {
		return nil, err
	}
	c, release, err := s.conn(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	ids, q, err := dbhelper.CDCKVSetMembers(ctx, c, schema, key[:i]+s.suffix, key[i+1:], max)
	if err != nil {
		return nil, fmt.Errorf("%w (%s)", err, q)
	}
	out := make([]string, len(ids))
	for j, id := range ids {
		out[j] = strconv.FormatUint(id, 10)
	}
	return out, nil
}

// Clear makes the table's tables again, empty (an init): the documents, the records, and for a
// mirror its outbox. MariaDB commits a DDL: within a transaction, it is opened again after.
func (s *sqlStore) Clear(ctx context.Context, prefix string) (bool, error) {
	table := strings.TrimSuffix(prefix, ":")
	schema, engine, err := s.where(table)
	if err != nil {
		return false, err
	}
	c, release, err := s.conn(ctx)
	if err != nil {
		return false, err
	}
	defer release()
	if q, err := dbhelper.CDCStoreEnsureSchema(ctx, c, schema); err != nil {
		return false, fmt.Errorf("%w (%s)", err, q)
	}
	if q, err := dbhelper.CDCKVCreateTables(ctx, c, schema, table+s.suffix, engine, s.jsonVal); err != nil {
		return false, fmt.Errorf("%w (%s)", err, q)
	}
	if s.capture != nil {
		if q, err := dbhelper.CDCOutboxCreate(ctx, c, schema, table+s.suffix, engine); err != nil {
			return false, fmt.Errorf("%w (%s)", err, q)
		}
	}
	if s.tx != nil && !dbhelper.IsPostgresConn(c) {
		if _, err := c.ExecContext(ctx, "BEGIN"); err != nil {
			return false, err
		}
	}
	return true, nil
}

func (s *sqlStore) Close() error {
	s.rollback()
	return s.db.Close()
}

// changelogPublisher is the stream publisher of the changelog of an index on a SQL target
// (target_payload event): one row per change appended to <table>, rm_seq the checkpoint and rm_n
// the change's order in it (the primary key), op (upsert or delete), the document id, gtid, ts, then
// the row's columns (format columns, NULL on a delete) or one value column holding the event
// encoded (json; msgpack, avro with the enterprise formats). A checkpoint's rows and the position
// (rm_cdc_store_position) are committed in one transaction.
type changelogPublisher struct {
	mu     sync.Mutex
	format string
	db     *sqlx.DB
	tables map[string][2]string
	key    string
}

func (*changelogPublisher) Name() string { return "changelog" }

func (c *changelogPublisher) Open(cfg wire.Config, password string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.db != nil {
		c.db.Close()
	}
	db, err := endpointDB(cfg.Target, password, cfg.IndexStream())
	if err != nil {
		return err
	}
	c.db, c.tables = db, storeIndexes(cfg)
	first := "index"
	if len(cfg.Indexes) > 0 {
		first = cfg.Indexes[0].Table
	}
	c.key = "changelog." + cfg.SourceCluster + "." + first
	ctx := context.Background()
	conn, err := db.Connx(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if q, err := dbhelper.CDCStoreEnsureSchema(ctx, conn, c.schema()); err != nil {
		return fmt.Errorf("%w (%s)", err, q)
	}
	if q, err := dbhelper.CDCStorePositionEnsure(ctx, conn, c.schema()); err != nil {
		return fmt.Errorf("%w (%s)", err, q)
	}
	return nil
}

func (c *changelogPublisher) schema() string {
	for _, t := range c.tables {
		return t[0]
	}
	return ""
}

func (c *changelogPublisher) Close() {
	if c.db != nil {
		c.db.Close()
	}
}

// columns are the changelog's columns after its head: the row's (their source types on MariaDB; on
// PostgreSQL by kind: bigint, numeric, double precision, text) or one value column.
func (c *changelogPublisher) columns(pg bool, s *kvSchema) []dbhelper.CDCChangelogColumn {
	if c.format != wire.TargetFormatColumns {
		t := "LONGBLOB"
		switch {
		case pg && c.format == wire.TargetFormatJSON:
			t = "jsonb"
		case pg:
			t = "bytea"
		case c.format == wire.TargetFormatJSON:
			t = "JSON"
		}
		return []dbhelper.CDCChangelogColumn{{Name: "value", Type: t}}
	}
	out := make([]dbhelper.CDCChangelogColumn, len(s.Columns))
	for i, name := range s.Columns {
		t := "TEXT"
		if i < len(s.Types) {
			t = s.Types[i]
		}
		if pg {
			switch ColumnKind(t) {
			case KindInt:
				t = "bigint"
			case KindUint:
				t = "numeric(20,0)"
			case KindFloat:
				t = "double precision"
			case KindDecimal:
				t = "numeric"
			default:
				t = "text"
			}
		}
		out[i] = dbhelper.CDCChangelogColumn{Name: name, Type: t}
	}
	return out
}

// Prepare makes the changelog of the index again, empty (an init: its checkpoints start again).
func (c *changelogPublisher) Prepare(ctx context.Context, ix *StreamIndex) error {
	schema, engine := "", ""
	if t, ok := c.tables[strings.ToLower(ix.Schema.Table)]; ok {
		schema, engine = t[0], t[1]
	}
	conn, err := c.db.Connx(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if q, err := dbhelper.CDCChangelogCreate(ctx, conn, schema, ix.Schema.Table, engine, c.columns(dbhelper.IsPostgresConn(conn), ix.Schema)); err != nil {
		return fmt.Errorf("%w (%s)", err, q)
	}
	return nil
}

// Publish appends the messages to their changelogs and records the position, one transaction.
func (c *changelogPublisher) Publish(ctx context.Context, pos StreamPosition, next func() ([]StreamMessage, error)) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	conn, err := c.db.Connx(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "BEGIN"); err != nil {
		return err
	}
	ok := false
	defer func() {
		if !ok {
			conn.ExecContext(context.Background(), "ROLLBACK")
		}
	}()
	pg := dbhelper.IsPostgresConn(conn)
	n := 0
	for {
		msgs, err := next()
		if err != nil {
			return err
		}
		if len(msgs) == 0 {
			break
		}
		byTable := map[*StreamIndex][][]interface{}{}
		var order []*StreamIndex
		for _, m := range msgs {
			n++
			if m.n > 0 {
				n = int(m.n) // its order in the outbox: the same across the transactions of one checkpoint
			}
			s := m.Index.Schema
			op := EventUpsert
			if m.Delete {
				op = EventDelete
			}
			r := []interface{}{pos.Applied.Seq, n, op, strconv.FormatUint(m.ID, 10), pos.Applied.GTID, pos.Applied.SourceTime}
			if c.format == wire.TargetFormatColumns {
				var d Doc
				if !m.Delete {
					rc, err := m.Index.Codec()
					if err != nil {
						return err
					}
					if d, err = rc.Decode(m.Value); err != nil {
						return fmt.Errorf("document %d: %w", m.ID, err)
					}
					if row, ok := d["row"]; ok && row != nil && strings.HasPrefix(*row, "{") {
						d, _ = decodeJSONDoc([]byte(*row))
					}
				}
				for _, col := range s.Columns {
					var v interface{}
					if d != nil {
						if x := d[strings.ToLower(col)]; x != nil {
							v = *x
						}
					}
					r = append(r, v)
				}
			} else if pg && c.format == wire.TargetFormatJSON {
				r = append(r, string(m.Value))
			} else {
				r = append(r, m.Value)
			}
			if _, seen := byTable[m.Index]; !seen {
				order = append(order, m.Index)
			}
			byTable[m.Index] = append(byTable[m.Index], r)
		}
		for _, ix := range order {
			schema := c.schema()
			if t, ok := c.tables[strings.ToLower(ix.Schema.Table)]; ok {
				schema = t[0]
			}
			cols := ix.Schema.Columns
			if c.format != wire.TargetFormatColumns {
				cols = []string{"value"}
			}
			rows := byTable[ix]
			for start := 0; start < len(rows); start += insertRowsBatch {
				if q, err := dbhelper.CDCChangelogInsert(ctx, conn, schema, ix.Schema.Table, cols, rows[start:min(start+insertRowsBatch, len(rows))]); err != nil {
					return fmt.Errorf("%w (%.300s)", err, q)
				}
			}
		}
	}
	v, err := json.Marshal(pos)
	if err != nil {
		return err
	}
	if q, err := dbhelper.CDCStorePositionSet(ctx, conn, c.schema(), c.key, string(v)); err != nil {
		return fmt.Errorf("%w (%s)", err, q)
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return err
	}
	ok = true
	return nil
}

func (c *changelogPublisher) Position(ctx context.Context) (StreamPosition, error) {
	conn, err := c.db.Connx(ctx)
	if err != nil {
		return StreamPosition{}, err
	}
	defer conn.Close()
	v, q, err := dbhelper.CDCStorePositionGet(ctx, conn, c.schema(), c.key)
	if err != nil {
		return StreamPosition{}, fmt.Errorf("%w (%s)", err, q)
	}
	var p StreamPosition
	if v != "" {
		if err := json.Unmarshal([]byte(v), &p); err != nil {
			return p, fmt.Errorf("the position: %w", err)
		}
	}
	return p, nil
}
