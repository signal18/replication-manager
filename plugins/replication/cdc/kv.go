// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/plugins/replication/wire"
)

// KeyValue is the destination of an index into a key-value store: Valkey/Redis
// (repl-mariadb-valkey-cdc, valkey.go) and Memcached (repl-mariadb-memcached-cdc, memcached.go),
// one implementation over a kvStore, the store's client (T7). Each row of the index is one key:
//
//	<slave_table>:<document id>  ->  the row as a JSON object {"column": value, ...}
//
// (CDC_CORE.md "Valkey and Memcached destinations"). The document id is the index's
// replication_manager_doc_id (docid.go), so an index without it is refused. Numbers are JSON
// numbers, NULL is null, everything else a string. A deleted row deletes its key.
//
// A store has no query: the rows a changed source key reaches cannot be found by their columns,
// as Manticore's DELETE ... WHERE does. So the destination keeps its own reverse index in the store,
// for each source table whose key is not the whole index key (a joined table):
//
//	<slave_table>:_sk:<md5 of the source table and its key>  ->  the set of the document ids it reaches
//
// A member is checked against the document before its delete (a stale member, left by a key that
// expired or was evicted, is removed, never followed). A source table whose key is the index key
// (the driving table) needs none: its key gives the document id. The index's description (its
// columns, key, source tables) is kept under <slave_table>:_schema, written at the init.
//
// The position is the reader's applied record (no Positioner): a checkpoint applied twice gives
// the same keys. A document id already held by another key is a collision, reported (WARN0376)
// and not written, the key already there kept, as on Manticore.
type KeyValue struct {
	name  string
	open  func(cfg wire.Config, password string) (kvStore, error)
	store kvStore
	ttl   int
	// ddl: the DDL signature of the target tags (DDLTagged), nil for a store without DDL tags
	ddl func(tags []string) string
	// versions: the store versions its tables (Configure: Elasticsearch without target_name)
	versions bool
	// format, payload: the index's target_format and target_payload, resolved (OpenStore)
	format, payload string
	ck              checkpointInfo
	// workers: the documents of a checkpoint's apply spread over this many workers by document id
	// (replication-plugin-threads; a key always on the same worker, its order kept); 1 for a
	// stream's mirror, written in one transaction
	workers int

	mu      sync.Mutex
	schemas map[string]*kvSchema
	report  func([]string)
	// fresh: the tables this process made (MakeTable) for an init into a kvIniter and not finished
	// yet: their rows are written without the id lookup, InitFinished checks the count
	fresh map[string]bool
	// evicts: the store drops keys under memory pressure, the schema key too (Memcached: no key
	// is pinned); schemaCopy: the reader's copy of the schema keys it wrote (SetSchemaCopy), the
	// key written again from it when the store evicted it; evicted: the note of that rewrite, or of
	// a store that lost the index (lost: the index is to be loaded again) (StoreNoter), nil none
	evicts     bool
	schemaCopy string
	evicted    func(table, why string, lost bool)
}

func (k *KeyValue) isFresh(table string) bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.fresh[strings.ToLower(table)]
}

func (k *KeyValue) setFresh(table string, on bool) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.fresh == nil {
		k.fresh = map[string]bool{}
	}
	if on {
		k.fresh[strings.ToLower(table)] = true
	} else {
		delete(k.fresh, strings.ToLower(table))
	}
}

// sets says whether the destination keeps reverse sets in its store (not in a kvSearcher).
func (k *KeyValue) sets() bool {
	_, ok := k.store.(kvSearcher)
	return !ok
}

// writeBatch is the rows of one write call: the store's own (kvBatcher), else kvBatch.
func (k *KeyValue) writeBatch() int {
	if b, ok := k.store.(kvBatcher); ok && b.WriteBatch() > 0 {
		return b.WriteBatch()
	}
	return kvBatch
}

// InitFinished is InitFinisher: the init's end told to a kvIniter (Elasticsearch's refresh and
// replicas back), then, for an init written without the id lookup, one document per row it
// applied; fewer is two keys under one id (a collision): reported (WARN0376) and an error, the
// index fails with its state. Unknown rows (the process restarted during the init, its batches
// since looked up one by one) leave the core's distinct-id check alone.
func (k *KeyValue) InitFinished(ctx context.Context, _ *sqlx.Conn, table string, rows int64, known bool) error {
	fresh := k.isFresh(table)
	k.setFresh(table, false)
	in, ok := k.store.(kvIniter)
	if !ok {
		return nil
	}
	r := rows
	if !known {
		r = -1
	}
	if err := in.InitEnd(ctx, table, r); err != nil {
		return fmt.Errorf("the end of the init of %s: %w", table, err)
	}
	if !fresh || !known {
		return nil
	}
	n, err := in.Count(ctx, table)
	if err != nil {
		return fmt.Errorf("the documents of %s after its init: %w", table, err)
	}
	if n != rows {
		msg := fmt.Sprintf("index table %s: its init applied %d rows and holds %d documents: %d rows share a document id with another key (a collision), written over", table, rows, n, rows-n)
		if k.report != nil {
			k.report([]string{msg})
		}
		return fmt.Errorf("%s", msg)
	}
	return nil
}

// KVStore is the client of a key-value target (a public destination's: Elasticsearch, the key-value
// shape of a SQL target, a stream's mirror; an enterprise plugin's: Valkey, Memcached). Every call
// takes a batch, so a store pipelines it.
type KVStore = kvStore

type kvStore interface {
	// Get returns the keys found among keys (an absent key is not in the map)
	Get(ctx context.Context, keys []string) (map[string][]byte, error)
	// Set writes the items, each living ttl seconds (0: no expiry)
	Set(ctx context.Context, items map[string][]byte, ttl int) error
	Delete(ctx context.Context, keys []string) error
	// SetAdd adds members to each set; SetRemove removes them; SetMembers lists a set, more than
	// max members is an error
	SetAdd(ctx context.Context, sets map[string][]string, ttl int) error
	SetRemove(ctx context.Context, sets map[string][]string) error
	SetMembers(ctx context.Context, key string, max int) ([]string, error)
	// Clear deletes every key starting with prefix; false when the store cannot list its keys
	// (Memcached): the keys then stay until they expire or are overwritten
	Clear(ctx context.Context, prefix string) (bool, error)
	Close() error
}

// kvSearcher is a store that finds the documents a source key reaches by their columns
// (Elasticsearch: a search on the key's fields), as Manticore's DELETE ... WHERE does: the
// destination then keeps no reverse set in it (no set written at the init nor at any apply, no
// painless update per document). Reach returns, for each of vals (the values of cols, kvNull for a
// NULL), the ids of the documents holding them, more than max an error; the writes applied before
// it are visible to it.
type kvSearcher interface {
	Reach(ctx context.Context, table string, cols []string, vals [][]string, max int) ([][]uint64, error)
}

// kvIniter is a store told an init's start and end, and that counts an index's documents: the
// destination then writes an init into the index it made without looking each batch's ids up
// (the count is checked at the end, InitFinished, as on Manticore). Elasticsearch turns its
// refresh and replicas off for the load and back on after it.
type kvIniter interface {
	InitStart(ctx context.Context, table string) error
	// InitEnd: rows the init applied, -1 unknown (a process restarted during it)
	InitEnd(ctx context.Context, table string, rows int64) error
	Count(ctx context.Context, table string) (int64, error)
}

// kvMapper is a store that types the index's fields from the columns' MariaDB types before the
// first document (Elasticsearch: an explicit mapping, so a datetime is a date and a decimal a
// double rather than what dynamic mapping guesses from the first value).
// keep: the columns the index definition knows a reader filters on (its partition column and its
// key columns), kept indexed whatever the tags (Elasticsearch's noindexnumerics).
type kvMapper interface {
	Map(ctx context.Context, table string, cols, types []string, keep map[string]bool) error
}

// kvBatcher is a store with its own write batch (documents per call): Elasticsearch's _bulk is
// efficient at 10,000 documents, a Valkey pipeline at the default kvBatch.
type kvBatcher interface {
	WriteBatch() int
}

// kvSchema is the index as the destination writes it, kept in the store under <table>:_schema.
type kvSchema struct {
	Table   string   `json:"table"`
	Columns []string `json:"columns"` // the row's columns, the document id excluded
	Numeric []bool   `json:"numeric"` // written as a JSON number
	// Types: the columns' MariaDB types (a schema written before 04/12 has none: its numeric
	// columns are then decimals); Format, Payload: the value's target_format and target_payload
	// ("" json and row, the values written before they existed); Avro: the Avro schema of the
	// values (the encoder's, its canonical form) when the format is avro
	Types   []string `json:"types,omitempty"`
	Format  string   `json:"format,omitempty"`
	Payload string   `json:"payload,omitempty"`
	Avro    string   `json:"avro,omitempty"`
	// Key: the index key's columns (the document id's), KeyInteger: one integer column, whose
	// value is the document id
	Key        []string                `json:"key"`
	KeyInteger bool                    `json:"keyInteger"`
	Sources    []wire.SourceKeyColumns `json:"sources"`

	rc RowCodec // the encoder of the values (codecOf)
}

// codecColumns are the schema's columns as the encoder types them.
func (s *kvSchema) codecColumns() []CodecColumn {
	types := s.Types
	if len(types) != len(s.Columns) {
		types = make([]string, len(s.Columns))
		for i := range types {
			if i < len(s.Numeric) && s.Numeric[i] {
				types[i] = "decimal"
			}
		}
	}
	return NewCodecColumns(s.Columns, types)
}

// codec is the encoder of the schema's values, made once.
func (s *kvSchema) codec() (RowCodec, error) {
	if s.rc != nil {
		return s.rc, nil
	}
	rc, err := NewRowCodec(s.Format, s.Payload, s.Table, s.codecColumns())
	if err != nil {
		return nil, err
	}
	s.rc = rc
	return rc, nil
}

// kvMaxMembers bounds the documents one source key may reach (one set read whole).
const kvMaxMembers = 1000000

// kvBatch: the keys of one store call.
const kvBatch = 1000

// NewKeyValue is the key-value destination of a store: name the destination's (its kind in the
// capability table: valkey, memcached, elasticsearch...), open its client.
func NewKeyValue(name string, open func(wire.Config, string) (KVStore, error)) *KeyValue {
	return newKeyValue(name, open)
}

// KVBatch: the keys of one store call.
const KVBatch = kvBatch

func newKeyValue(name string, open func(wire.Config, string) (kvStore, error)) *KeyValue {
	return &KeyValue{name: name, open: open}
}

func (k *KeyValue) Name() string { return k.name }

// DDLSignature is DDLTagged: the store's, "" for a store without DDL tags.
func (k *KeyValue) DDLSignature(tags []string) string {
	if k.ddl == nil {
		return ""
	}
	return k.ddl(tags)
}
func (k *KeyValue) SetCheckpoint(c checkpointInfo) { k.ck = c }
func (*KeyValue) Refuse(TableDesc) string          { return "" }
func (*KeyValue) Session() []string                { return nil }
func (*KeyValue) DeletesBySourceKey() bool         { return true }

// SplitsInitRows is InitRowsSplitter: an init's documents are distinct, each written by id, and the
// reverse sets they join take concurrent adds (Valkey SADD, Memcached cas retries, Elasticsearch
// retry_on_conflict, SQL INSERT IGNORE): an init part is applied by replication-plugin-threads
// workers. A stream's mirror is written in one transaction: the Stream destination does not split.
func (*KeyValue) SplitsInitRows() bool                  { return true }
func (k *KeyValue) SetCollisionReport(f func([]string)) { k.report = f }
func (*KeyValue) Create(context.Context, *sqlx.Conn, TableDesc) error {
	return nil
}

// OpenStore is StoreTarget: the store's client, from the plugin's configuration.
func (k *KeyValue) OpenStore(cfg wire.Config, password string) error {
	if k.store != nil {
		k.store.Close()
		k.store = nil
	}
	s, err := k.open(cfg, password)
	if err != nil {
		return err
	}
	kind := wire.DestinationKindOf(k.name)
	f, err := wire.ResolveTargetFormat(kind, cfg.TargetFormat)
	if err != nil {
		s.Close()
		return err
	}
	p, err := wire.ResolveTargetPayload(kind, cfg.TargetPayload)
	if err != nil {
		s.Close()
		return err
	}
	k.store, k.ttl, k.format, k.payload = s, cfg.TargetTTL, f, p
	if k.workers == 0 {
		k.workers = max(cfg.Threads, 1)
	}
	return nil
}

// RefuseEngine: the store writes its own keys, target_engine its name (or none).
func (k *KeyValue) RefuseEngine(engine string) string {
	if engine == "" || strings.EqualFold(engine, k.name) || (k.name == "valkey" && strings.EqualFold(engine, "redis")) ||
		(k.name == "sql" && wire.RefuseStoreEngine(engine) == "") {
		return ""
	}
	return fmt.Sprintf("target_engine %s: the %s destination writes %s keys only", engine, k.name, k.name)
}

var kvName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// kvNumeric: a column of this MariaDB type is written as a JSON number.
func kvNumeric(mariadb string) bool {
	t := strings.ToLower(strings.TrimSpace(mariadb))
	if i := strings.IndexAny(t, "( "); i >= 0 {
		t = t[:i]
	}
	switch t {
	case "tinyint", "smallint", "mediumint", "int", "integer", "bigint", "year", "decimal", "numeric", "float", "double", "real":
		return true
	}
	return false
}

func kvInteger(mariadb string) bool {
	t := strings.ToLower(strings.TrimSpace(mariadb))
	if i := strings.IndexAny(t, "( "); i >= 0 {
		t = t[:i]
	}
	switch t {
	case "tinyint", "smallint", "mediumint", "int", "integer", "bigint":
		return true
	}
	return false
}

// kvSchemaOf is the schema of a -schema element, or why the store cannot hold it.
func kvSchemaOf(e wire.SchemaElement, format, payload string) (*kvSchema, error) {
	if !kvName.MatchString(e.Table) {
		return nil, fmt.Errorf("table %q: the key prefix of a store is letters, digits and _", e.Table)
	}
	if e.Mode == wire.IndexModeTable {
		return nil, fmt.Errorf("a key-value destination takes an index of a query, not a table copy")
	}
	if e.PartitionColumn != "" {
		return nil, fmt.Errorf("a key-value destination is not partitioned: remove partition_column")
	}
	if len(e.Columns) == 0 || e.Columns[len(e.Columns)-1].Name != wire.DocIDColumn {
		return nil, fmt.Errorf("the index has no document id (doc_id off): it is the key of each row, set doc_id on")
	}
	s := &kvSchema{Table: e.Table, Key: append([]string(nil), e.Key...), Sources: append([]wire.SourceKeyColumns(nil), e.SourceKeys...)}
	if len(e.DeleteKey) > 0 {
		s.Key = append([]string(nil), e.DeleteKey...)
	}
	types := map[string]string{}
	for _, c := range e.Columns[:len(e.Columns)-1] {
		s.Columns = append(s.Columns, c.Name)
		s.Numeric = append(s.Numeric, kvNumeric(c.Type))
		types[strings.ToLower(c.Name)] = c.Type
		if format != "" && format != wire.TargetFormatJSON || payload == wire.TargetPayloadEvent {
			s.Types = append(s.Types, c.Type)
		}
	}
	if format != wire.TargetFormatJSON {
		s.Format = format
	}
	if payload != wire.TargetPayloadRow {
		s.Payload = payload
	}
	rc, err := s.codec()
	if err != nil {
		return nil, err
	}
	s.Avro = rc.SchemaText()
	if len(s.Key) == 0 {
		return nil, fmt.Errorf("the index has no key")
	}
	s.KeyInteger = len(s.Key) == 1 && kvInteger(types[strings.ToLower(s.Key[0])])
	return s, nil
}

func (s *kvSchema) docKey(id uint64) string { return s.Table + ":" + strconv.FormatUint(id, 10) }
func kvSchemaKey(table string) string       { return table + ":_schema" }

// direct: the columns are the index key (in any order): their values give the document id.
func (s *kvSchema) direct(cols []string) bool {
	if len(cols) != len(s.Key) {
		return false
	}
	for _, k := range s.Key {
		found := false
		for _, c := range cols {
			if strings.EqualFold(c, k) {
				found = true
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// idOf is the document id of a key whose columns are cols (the index key, in any order).
func (s *kvSchema) idOf(cols []string, vals [][]byte) (uint64, error) {
	key := make([]interface{}, len(s.Key))
	for i, k := range s.Key {
		for j, c := range cols {
			if strings.EqualFold(c, k) && j < len(vals) {
				if vals[j] != nil {
					key[i] = vals[j]
				}
			}
		}
	}
	return DocID(key, s.KeyInteger)
}

// kvNull is the text of a NULL in a reverse key (a value never holds a NUL byte this way).
const kvNull = "\x00N"

// revKey is the key of the reverse set of a source key: the documents it reaches.
func (s *kvSchema) revKey(source string, vals []string) string {
	h := md5.Sum([]byte(source + "\x00" + strings.Join(vals, "|")))
	return s.Table + ":_sk:" + hex.EncodeToString(h[:])
}

// joined: the source tables that need a reverse set (their key is not the index key).
func (s *kvSchema) joined() []wire.SourceKeyColumns {
	var out []wire.SourceKeyColumns
	for _, src := range s.Sources {
		if !s.direct(src.Columns) {
			out = append(out, src)
		}
	}
	return out
}

// kvDoc is a document read back: its values as text (numbers as written), nil for null.
// Doc is a document read back: its values as text by lowercased column (a number as it was
// written), nil for NULL; what a RowCodec's Decode returns.
type Doc map[string]*string

type kvDoc = Doc

// decodeDoc reads a document the schema's encoder wrote; an event of a delete is no document.
func (s *kvSchema) decodeDoc(b []byte) (kvDoc, error) {
	rc, err := s.codec()
	if err != nil {
		return nil, err
	}
	d, err := rc.Decode(b)
	if err == nil && d == nil {
		err = fmt.Errorf("a delete event where a document was expected")
	}
	return d, err
}

func (d kvDoc) text(col string) string {
	v, ok := d[strings.ToLower(col)]
	if !ok || v == nil {
		return kvNull
	}
	return *v
}

func (d kvDoc) values(cols []string) []string {
	out := make([]string, len(cols))
	for i, c := range cols {
		out[i] = d.text(c)
	}
	return out
}

// memberships are the reverse sets a document belongs to.
func (s *kvSchema) memberships(d kvDoc) []string {
	var out []string
	for _, src := range s.joined() {
		out = append(out, s.revKey(src.Table, d.values(src.Columns)))
	}
	return out
}

// encodeRow is the value of a row (the values of the schema's columns, in order, its document id
// id) through the schema's encoder: the row's JSON object by default.
func (s *kvSchema) encodeRow(f [][]byte, id uint64, ck checkpointInfo) ([]byte, error) {
	rc, err := s.codec()
	if err != nil {
		return nil, err
	}
	return rc.Encode(RowEvent{Op: EventUpsert, ID: id, Table: s.Table, GTID: ck.GTID, TS: ck.SourceTime, Values: f[:len(s.Columns)]})
}

// rowText: a row's value of each of cols as the reverse key and the collision check read it.
func (s *kvSchema) rowText(f [][]byte, cols []string) []string {
	out := make([]string, len(cols))
	for i, c := range cols {
		out[i] = kvNull
		for j, n := range s.Columns {
			if strings.EqualFold(n, c) && f[j] != nil {
				out[i] = string(f[j])
			}
		}
	}
	return out
}

// MakeTable is TableMaker: the index's keys cleared (when the store can list them), its schema
// written.
func (k *KeyValue) MakeTable(ctx context.Context, _ *sqlx.Conn, e wire.SchemaElement) error {
	if k.store == nil {
		return fmt.Errorf("the %s store is not connected", k.name)
	}
	s, err := kvSchemaOf(e, k.format, k.payload)
	if err != nil {
		return err
	}
	if k.store == nil {
		return fmt.Errorf("the %s store is not connected", k.name)
	}
	if _, err := k.store.Clear(ctx, e.Table+":"); err != nil {
		return fmt.Errorf("clear %s:*: %w", e.Table, err)
	}
	if m, ok := k.store.(kvMapper); ok {
		var cols, types []string
		for _, c := range e.Columns[:len(e.Columns)-1] {
			cols, types = append(cols, c.Name), append(types, c.Type)
		}
		if err := m.Map(ctx, e.Table, cols, types, filterColumnsOf(e)); err != nil {
			return fmt.Errorf("the fields of %s: %w", e.Table, err)
		}
	}
	b, _ := json.Marshal(s)
	if err := k.store.Set(ctx, map[string][]byte{kvSchemaKey(e.Table): b}, 0); err != nil {
		return fmt.Errorf("the schema of %s: %w", e.Table, err)
	}
	if err := k.keepSchemaCopy(e.Table, b); err != nil {
		return err
	}
	if in, ok := k.store.(kvIniter); ok {
		// made for an init: its rows go without the id lookup until InitFinished
		if err := in.InitStart(ctx, e.Table); err != nil {
			return fmt.Errorf("the init of %s: %w", e.Table, err)
		}
		k.setFresh(e.Table, true)
	}
	k.mu.Lock()
	if k.schemas == nil {
		k.schemas = map[string]*kvSchema{}
	}
	k.schemas[strings.ToLower(e.Table)] = s
	k.mu.Unlock()
	return nil
}

// schema of table: kept, or read back from the store (a restart).
func (k *KeyValue) schema(ctx context.Context, table string) (*kvSchema, error) {
	k.mu.Lock()
	s := k.schemas[strings.ToLower(table)]
	k.mu.Unlock()
	if s != nil {
		return s, nil
	}
	if k.store == nil {
		return nil, fmt.Errorf("the %s store is not connected", k.name)
	}
	got, err := k.store.Get(ctx, []string{kvSchemaKey(table)})
	if err != nil {
		return nil, err
	}
	b, ok := got[kvSchemaKey(table)]
	if !ok {
		if b, ok = k.rewriteEvictedSchema(ctx, table, nil); !ok {
			err := fmt.Errorf("%s: no schema in the store (evicted, or flushed) and no copy of it: the index is loaded again", kvSchemaKey(table))
			k.noteLost(table, err.Error())
			return nil, err
		}
	}
	s = &kvSchema{}
	if err := json.Unmarshal(b, s); err != nil {
		return nil, fmt.Errorf("%s: %w", kvSchemaKey(table), err)
	}
	if err := s.sameEncoding(k.format, k.payload); err != nil {
		return nil, err
	}
	k.mu.Lock()
	if k.schemas == nil {
		k.schemas = map[string]*kvSchema{}
	}
	k.schemas[strings.ToLower(table)] = s
	k.mu.Unlock()
	return s, nil
}

// storeStillHolds checks, before each apply, that the store still holds the index's schema key
// (written with no expiry when the table was made): an in-memory store that restarted (Memcached,
// Valkey without persistence) or was flushed comes back empty, and the documents written before
// are gone while the position says they are applied. The apply then stops with an error (the
// plugin's apply error, WARN0243 on the cluster) instead of diverging silently: the index is to be
// reloaded (replication-plugin-index-actions/reload).
func (k *KeyValue) storeStillHolds(ctx context.Context, table string) error {
	got, err := k.store.Get(ctx, []string{kvSchemaKey(table)})
	if err != nil {
		return fmt.Errorf("%s: %w", kvSchemaKey(table), err)
	}
	if _, ok := got[kvSchemaKey(table)]; !ok {
		k.mu.Lock()
		kept := k.schemas[strings.ToLower(table)]
		k.mu.Unlock()
		if _, ok := k.rewriteEvictedSchema(ctx, table, kept); ok {
			return nil
		}
		k.mu.Lock()
		delete(k.schemas, strings.ToLower(table))
		k.mu.Unlock()
		err := fmt.Errorf("%s: the %s store lost the index (its schema key is gone: the store restarted empty, was flushed or evicted it); the documents applied before are gone: the index is loaded again", kvSchemaKey(table), k.name)
		k.noteLost(table, err.Error())
		return err
	}
	return nil
}

// SetSchemaCopy is SchemaCopier: the file the reader keeps its copy of the schema keys in.
func (k *KeyValue) SetSchemaCopy(path string) { k.schemaCopy = path }

// SetStoreNote is StoreNoter: the function the rewrite of an evicted schema key, or the loss of
// the index, is noted with.
func (k *KeyValue) SetStoreNote(f func(table, why string, lost bool)) { k.evicted = f }

// noteLost: the store lost the index of table and this reader cannot repair it (a store that does
// not evict, or no copy of the schema key): its index is to be loaded again (StoreNoter, lost).
func (k *KeyValue) noteLost(table, why string) {
	if k.evicted != nil {
		k.evicted(table, why, true)
	}
}

// readSchemaCopy is the reader's copy of the schema keys, by table (lower case); none: empty.
func (k *KeyValue) readSchemaCopy() (map[string]json.RawMessage, error) {
	m := map[string]json.RawMessage{}
	if k.schemaCopy == "" {
		return m, nil
	}
	b, err := os.ReadFile(k.schemaCopy)
	if os.IsNotExist(err) {
		return m, nil
	}
	if err != nil {
		return nil, err
	}
	return m, json.Unmarshal(b, &m)
}

// keepSchemaCopy records the schema key of table in the reader's copy (one entry per table of the
// index: bounded), for a store that evicts it (evicts); nothing for another store.
func (k *KeyValue) keepSchemaCopy(table string, b []byte) error {
	if !k.evicts || k.schemaCopy == "" {
		return nil
	}
	m, err := k.readSchemaCopy()
	if err != nil {
		m = map[string]json.RawMessage{} // a copy that does not parse is written again whole
	}
	m[strings.ToLower(table)] = b
	out, _ := json.Marshal(m)
	if err := os.WriteFile(k.schemaCopy+".tmp", out, 0640); err != nil {
		return fmt.Errorf("the copy of the schema of %s: %w", table, err)
	}
	if err := os.Rename(k.schemaCopy+".tmp", k.schemaCopy); err != nil {
		return fmt.Errorf("the copy of the schema of %s: %w", table, err)
	}
	return nil
}

// rewriteEvictedSchema: a store that evicts keys (Memcached) dropped the schema key of table under
// memory pressure; its documents are a cache (an evicted one is a miss, never a wrong value), so
// the key is written again, with no expiry, from what this reader knows of it: kept (the schema in
// memory) or its copy on disk (keepSchemaCopy). The rewrite is noted (StoreNoter: a tracked state
// on the cluster, the store short of memory). It returns the key's value, false when the store does
// not evict (Valkey: a missing key is a store flushed or restarted empty, the index reloaded) or
// the reader has no copy (a schema written before the copy existed: the index re-initialized).
func (k *KeyValue) rewriteEvictedSchema(ctx context.Context, table string, kept *kvSchema) ([]byte, bool) {
	if !k.evicts {
		return nil, false
	}
	var b []byte
	if kept != nil {
		b, _ = json.Marshal(kept)
	} else if m, err := k.readSchemaCopy(); err == nil {
		b = m[strings.ToLower(table)]
	}
	if len(b) == 0 {
		return nil, false
	}
	if err := k.store.Set(ctx, map[string][]byte{kvSchemaKey(table): b}, 0); err != nil {
		return nil, false
	}
	if k.evicted != nil {
		k.evicted(table, fmt.Sprintf("the %s store evicted %s (memory full), written again from the reader's copy at %s; its documents evicted are cache misses", k.name, kvSchemaKey(table), time.Now().UTC().Format(time.RFC3339)), false)
	}
	return b, true
}

// sameEncoding: the values in the store were written in format and payload; a change of either
// takes effect at the index's next init (rebuild), never half the keys in one and half in another.
func (s *kvSchema) sameEncoding(format, payload string) error {
	f, p := s.Format, s.Payload
	if f == "" {
		f = wire.TargetFormatJSON
	}
	if p == "" {
		p = wire.TargetPayloadRow
	}
	if (format != "" && f != format) || (payload != "" && p != payload) {
		return fmt.Errorf("%s: its values are %s/%s, the index now asks %s/%s: rebuild the index (a new init) to change its target-format or target-payload", kvSchemaKey(s.Table), f, p, format, payload)
	}
	return nil
}

// kvCheck: a document reached through a reverse set is deleted only when it still holds the
// source key (cols = vals); otherwise its membership is stale and removed.
type kvCheck struct {
	rev  string
	cols []string
	vals []string
}

// Apply: the documents the deleted keys and the changed source keys reach are deleted, then the
// rows written by id, each id looked up first (a collision is reported, its row not written).
func (k *KeyValue) Apply(ctx context.Context, _ *sqlx.Conn, _, table string, t wire.TableFiles, files map[string][]byte, _ string, _ func([][]interface{}) error) (string, error) {
	s, err := k.schema(ctx, table)
	if err != nil {
		return "", err
	}
	if err := k.storeStillHolds(ctx, table); err != nil {
		return "", err
	}
	// an init into the index this process made (fresh): the index held none of its keys, no delete
	// nor lookup; the core splits the init's rows over its threads already, one worker here
	fresh := k.isFresh(table)
	del := map[uint64]bool{}
	checks := map[uint64][]kvCheck{}
	var ferr error
	if t.Deletes != "" && !fresh {
		forEachTSV(files[t.Deletes], func(f [][]byte) {
			if ferr != nil {
				return
			}
			id, err := s.idOf(t.KeyColumns, f)
			if err != nil {
				ferr = fmt.Errorf("a deleted key of %s: %w", table, err)
				return
			}
			del[id] = true
		})
	}
	for _, sk := range t.SourceKeys {
		direct := s.direct(sk.Columns)
		var revs []string
		var vals [][]string
		forEachTSV(files[sk.Keys], func(f [][]byte) {
			if ferr != nil || len(f) != len(sk.Columns) {
				return
			}
			if direct {
				id, err := s.idOf(sk.Columns, f)
				if err != nil {
					ferr = fmt.Errorf("a changed key of %s: %w", sk.Table, err)
					return
				}
				del[id] = true
				return
			}
			v := make([]string, len(f))
			for i, b := range f {
				v[i] = kvNull
				if b != nil {
					v[i] = string(b)
				}
			}
			revs = append(revs, s.revKey(sk.Table, v))
			vals = append(vals, v)
		})
		if sr, ok := k.store.(kvSearcher); ok && len(vals) > 0 {
			// the documents found by their columns, no reverse set
			reach, err := sr.Reach(ctx, table, sk.Columns, vals, kvMaxMembers)
			if err != nil {
				return "", fmt.Errorf("the documents a key of %s reaches: %w", sk.Table, err)
			}
			for i, ids := range reach {
				for _, id := range ids {
					checks[id] = append(checks[id], kvCheck{cols: sk.Columns, vals: vals[i]})
				}
			}
			continue
		}
		for i, rev := range revs {
			members, err := k.store.SetMembers(ctx, rev, kvMaxMembers)
			if err != nil {
				return "", fmt.Errorf("the documents a key of %s reaches: %w", sk.Table, err)
			}
			for _, m := range members {
				id, err := strconv.ParseUint(m, 10, 64)
				if err != nil {
					continue
				}
				checks[id] = append(checks[id], kvCheck{rev: rev, cols: sk.Columns, vals: vals[i]})
			}
		}
	}
	if ferr != nil {
		return "", ferr
	}
	// the deletes, then the writes, each phase spread over the workers by document id
	n := max(k.workers, 1)
	if fresh {
		n = 1
	}
	if n == 1 {
		if err := k.deleteDocs(ctx, s, del, checks); err != nil {
			return "", err
		}
	} else {
		dels, chks := make([]map[uint64]bool, n), make([]map[uint64][]kvCheck, n)
		for i := range dels {
			dels[i], chks[i] = map[uint64]bool{}, map[uint64][]kvCheck{}
		}
		for id := range del {
			dels[StreamWorkerOf(id, n)][id] = true
		}
		for id, c := range checks {
			chks[StreamWorkerOf(id, n)][id] = c
		}
		if err := k.parallel(n, func(i int) error { return k.deleteDocs(ctx, s, dels[i], chks[i]) }); err != nil {
			return "", err
		}
	}
	if t.Inserts == "" {
		return "", nil
	}
	parts := make([][][][]byte, n)
	forEachTSV(files[t.Inserts], func(f [][]byte) {
		if ferr != nil {
			return
		}
		if len(f) != len(s.Columns)+1 {
			ferr = fmt.Errorf("a row of %d values for the %d columns and the id of %s", len(f), len(s.Columns), table)
			return
		}
		w := 0
		if n > 1 {
			id, err := strconv.ParseUint(string(f[len(f)-1]), 10, 64)
			if err != nil {
				ferr = fmt.Errorf("document id %q: %w", f[len(f)-1], err)
				return
			}
			w = StreamWorkerOf(id, n)
		}
		parts[w] = append(parts[w], f)
	})
	if ferr != nil {
		return "", ferr
	}
	batch := k.writeBatch()
	return "", k.parallel(n, func(i int) error {
		for start := 0; start < len(parts[i]); start += batch {
			if err := k.writeRows(ctx, s, parts[i][start:min(start+batch, len(parts[i]))], fresh); err != nil {
				return err
			}
		}
		return nil
	})
}

// parallel runs f for each worker, the first error returned.
func (k *KeyValue) parallel(n int, f func(i int) error) error {
	if n <= 1 {
		return f(0)
	}
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) { defer wg.Done(); errs[i] = f(i) }(i)
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

// deleteDocs deletes the documents of del and those of checks that still hold their source key,
// with every reverse membership they have; a stale membership of checks is removed alone.
func (k *KeyValue) deleteDocs(ctx context.Context, s *kvSchema, del map[uint64]bool, checks map[uint64][]kvCheck) error {
	ids := make([]uint64, 0, len(del)+len(checks))
	for id := range del {
		ids = append(ids, id)
	}
	for id := range checks {
		if !del[id] {
			ids = append(ids, id)
		}
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	for start := 0; start < len(ids); start += kvBatch {
		part := ids[start:min(start+kvBatch, len(ids))]
		keys := make([]string, len(part))
		for i, id := range part {
			keys[i] = s.docKey(id)
		}
		got, err := k.store.Get(ctx, keys)
		if err != nil {
			return err
		}
		var gone []string
		unlink := map[string][]string{}
		for i, id := range part {
			m := strconv.FormatUint(id, 10)
			b, ok := got[keys[i]]
			if !ok {
				for _, c := range checks[id] {
					if c.rev != "" {
						unlink[c.rev] = append(unlink[c.rev], m)
					}
				}
				continue
			}
			d, err := s.decodeDoc(b)
			if err != nil {
				return fmt.Errorf("document %s: %w", keys[i], err)
			}
			remove := del[id]
			for _, c := range checks[id] {
				if strings.Join(d.values(c.cols), "|") == strings.Join(c.vals, "|") {
					remove = true
				} else if c.rev != "" {
					unlink[c.rev] = append(unlink[c.rev], m)
				}
			}
			if !remove {
				continue
			}
			gone = append(gone, keys[i])
			if k.sets() {
				for _, rev := range s.memberships(d) {
					unlink[rev] = append(unlink[rev], m)
				}
			}
		}
		if len(gone) > 0 {
			if err := k.store.Delete(ctx, gone); err != nil {
				return err
			}
		}
		if len(unlink) > 0 {
			if err := k.store.SetRemove(ctx, unlink); err != nil {
				return err
			}
		}
	}
	return nil
}

// writeRows writes rows by id after a look at the ids: one held by another key is a collision
// (reported, its row not written); one held by the same key (its delete missed it: a reverse set
// lost to an eviction) leaves its old memberships first.
// fresh: an init into the index this process made, written without the look (InitFinished checks
// the count); a kvSearcher keeps no reverse set.
func (k *KeyValue) writeRows(ctx context.Context, s *kvSchema, rows [][][]byte, fresh bool) error {
	if len(rows) == 0 {
		return nil
	}
	ids := make([]uint64, len(rows))
	keys := make([]string, len(rows))
	for i, f := range rows {
		id, err := strconv.ParseUint(string(f[len(f)-1]), 10, 64)
		if err != nil {
			return fmt.Errorf("document id %q: %w", f[len(f)-1], err)
		}
		ids[i], keys[i] = id, s.docKey(id)
	}
	held := map[string][]byte{}
	if !fresh {
		var err error
		if held, err = k.store.Get(ctx, keys); err != nil {
			return err
		}
	}
	sets := k.sets()
	items := map[string][]byte{}
	join := map[string][]string{}
	unlink := map[string][]string{}
	var collisions []string
	joined := s.joined()
	for i, f := range rows {
		m := strconv.FormatUint(ids[i], 10)
		written := strings.Join(s.rowText(f, s.Key), "|")
		if b, ok := held[keys[i]]; ok {
			d, err := s.decodeDoc(b)
			if err == nil {
				if got := strings.Join(d.values(s.Key), "|"); got != written {
					collisions = append(collisions, fmt.Sprintf("index table %s: document id %d is held by key (%s), the row of key (%s) is not written", s.Table, ids[i], got, written))
					continue
				}
				if sets {
					for _, rev := range s.memberships(d) {
						unlink[rev] = append(unlink[rev], m)
					}
				}
			}
		}
		v, err := s.encodeRow(f, ids[i], k.ck)
		if err != nil {
			return fmt.Errorf("document %s: %w", keys[i], err)
		}
		items[keys[i]] = v
		if !sets {
			continue
		}
		for _, src := range joined {
			rev := s.revKey(src.Table, s.rowText(f, src.Columns))
			join[rev] = append(join[rev], m)
		}
	}
	if len(collisions) > 0 && k.report != nil {
		k.report(collisions)
	}
	if len(unlink) > 0 {
		if err := k.store.SetRemove(ctx, unlink); err != nil {
			return err
		}
	}
	if err := k.store.Set(ctx, items, k.ttl); err != nil {
		return err
	}
	if len(join) > 0 {
		return k.store.SetAdd(ctx, join, k.ttl)
	}
	return nil
}

// DocIDHolders is DocIDChecker: the key of the document of each id of ids.
func (k *KeyValue) DocIDHolders(ctx context.Context, _ *sqlx.Conn, _ string, table string, keyCols []string, ids []uint64) (map[uint64][]string, error) {
	s, err := k.schema(ctx, table)
	if err != nil {
		return nil, err
	}
	out := map[uint64][]string{}
	for start := 0; start < len(ids); start += kvBatch {
		part := ids[start:min(start+kvBatch, len(ids))]
		keys := make([]string, len(part))
		for i, id := range part {
			keys[i] = s.docKey(id)
		}
		got, err := k.store.Get(ctx, keys)
		if err != nil {
			return nil, err
		}
		for i, id := range part {
			if b, ok := got[keys[i]]; ok {
				if d, err := s.decodeDoc(b); err == nil {
					out[id] = d.values(keyCols)
				}
			}
		}
	}
	return out, nil
}

// DocIDCount is DocIDChecker: a store does not count its keys (Memcached cannot list them): each
// id is checked before its write (writeRows), so the count reports nothing.
func (*KeyValue) DocIDCount(context.Context, *sqlx.Conn, string, string) (int64, int64, error) {
	return 0, 0, nil
}

// filterColumnsOf: the columns the index definition knows a reader filters on: its partition
// column, its key and the key columns of its source tables (the driving key), lower-cased.
func filterColumnsOf(e wire.SchemaElement) map[string]bool {
	keep := map[string]bool{}
	if e.PartitionColumn != "" {
		keep[strings.ToLower(e.PartitionColumn)] = true
	}
	for _, c := range e.Key {
		keep[strings.ToLower(c)] = true
	}
	for _, sk := range e.SourceKeys {
		for _, c := range sk.Columns {
			keep[strings.ToLower(c)] = true
		}
	}
	return keep
}
