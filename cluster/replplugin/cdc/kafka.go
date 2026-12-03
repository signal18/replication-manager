// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/cluster/replplugin/wire"
	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"
)

// Kafka is the destination of repl-mariadb-kafka-cdc (CDC_CORE.md "Kafka destination"): an index
// written as a stream of messages on a topic (target_name, "" the slave table), one per row change:
//
//	key   the document id, as decimal text (a single integer key: its value)
//	value the row encoded by the CDC core's encoder (target_format json, msgpack or avro;
//	      target_payload row: the row itself, event: {op, id, table, gtid, ts, row})
//
// A deleted row is a tombstone (a null value: a compacted topic forgets the key); with the event
// payload, a delete event first, then the tombstone. A row deleted and written again in one
// checkpoint is one message, never a tombstone and a value.
//
// Exactly once (StoreTransactor): the plugin produces as a transactional producer (franz-go, the
// idempotent producer underneath), one transaction per checkpoint holding its messages and the
// reader's position, a record on the position topic <transactional id>.position; a consumer that
// reads committed never sees a checkpoint twice nor half of one. A kill -9 at any moment: the
// transaction in flight is aborted by the broker when the next process opens the same
// transactional id (fenced), and the core resumes after the last committed position (Committed,
// past applied.json when the kill fell between the two).
//
// A log cannot be read back by key, so the destination keeps no reverse index: an index whose
// source tables are not all keyed by the index key (a joined table) is refused at its init, with
// the reason; a query over one table (or whose joined tables never change) is what a topic carries.
// Each document id is the key of its row: a collision (two keys, one 64-bit id, only with a
// multi-column or text key) cannot be seen, said in the documentation.
type Kafka struct {
	mu       sync.Mutex
	cl       *kgo.Client
	cfg      wire.Config
	brokers  []string
	txnID    string
	posTopic string
	format   string
	payload  string
	registry string
	ck       checkpointInfo
	// indexes: the index tables written, by lowercased table, kept in the position record so a
	// restart has them without the init
	indexes map[string]*kafkaIndex
	inTx    bool
}

type kafkaIndex struct {
	Schema   *kvSchema `json:"schema"`
	Topic    string    `json:"topic"`
	Registry int32     `json:"registry,omitempty"` // the schema's id in the registry, 0 none
	rc       RowCodec
}

// kafkaPosition is the position record's value.
type kafkaPosition struct {
	Applied wire.Applied           `json:"applied"`
	Indexes map[string]*kafkaIndex `json:"indexes,omitempty"`
}

// The bounds of the Kafka destination (F2, F4).
const (
	kafkaBatch       = 1000             // messages of one synchronous produce
	kafkaTxTimeout   = 10 * time.Minute // the broker aborts a transaction older than this
	kafkaCallTimeout = 60 * time.Second // one admin call, one position read
	kafkaMaxRecord   = 16 << 20         // the producer's largest batch
)

// NewKafka is the Kafka destination.
func NewKafka() *Kafka { return &Kafka{} }

func (*Kafka) Name() string                                        { return "kafka" }
func (*Kafka) Refuse(TableDesc) string                             { return "" }
func (*Kafka) Session() []string                                   { return nil }
func (*Kafka) DeletesBySourceKey() bool                            { return true }
func (*Kafka) Create(context.Context, *sqlx.Conn, TableDesc) error { return nil }
func (k *Kafka) SetCheckpoint(c checkpointInfo)                    { k.mu.Lock(); k.ck = c; k.mu.Unlock() }

// SetCollisionReport is CollisionReporter: a topic is not read back, nothing to report (the core
// then does not look the ids up on a target it cannot query).
func (*Kafka) SetCollisionReport(func([]string)) {}

// DocIDHolders, DocIDCount are DocIDChecker: a topic holds no document to count.
func (*Kafka) DocIDHolders(context.Context, *sqlx.Conn, string, string, []string, []uint64) (map[uint64][]string, error) {
	return map[uint64][]string{}, nil
}
func (*Kafka) DocIDCount(context.Context, *sqlx.Conn, string, string) (int64, int64, error) {
	return 0, 0, nil
}

// RefuseEngine: the Kafka destination takes target_engine kafka (or none).
func (*Kafka) RefuseEngine(engine string) string {
	if engine == "" || strings.EqualFold(engine, "kafka") {
		return ""
	}
	return fmt.Sprintf("target_engine %s: the kafka destination writes Kafka topics only", engine)
}

var kafkaNameChars = regexp.MustCompile(`[^A-Za-z0-9._-]`)

// kafkaName is a valid topic or transactional id: [A-Za-z0-9._-], at most 200 characters.
func kafkaName(s string) string {
	s = kafkaNameChars.ReplaceAllString(s, "_")
	if len(s) > 200 {
		s = s[:200]
	}
	return s
}

// topicOf is the topic of an index table.
func (k *Kafka) topicOf(table string) string {
	if k.cfg.TargetName != "" {
		return kafkaName(k.cfg.TargetName)
	}
	return kafkaName(table)
}

// OpenStore is StoreTarget: the transactional producer on the app's broker (Target and the other
// members as seed brokers), its transactional id the source cluster and the first index's topic.
// PLAINTEXT, no SASL: the app template's listener is on the cluster network only.
func (k *Kafka) OpenStore(cfg wire.Config, _ string) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.cl != nil {
		k.cl.Close()
		k.cl = nil
	}
	if cfg.Target.Host == "" || cfg.Target.Port == 0 {
		return fmt.Errorf("the Kafka destination has no target (target-app)")
	}
	f, err := wire.ResolveTargetFormat(wire.DestinationKindKafka, cfg.TargetFormat)
	if err != nil {
		return err
	}
	p, err := wire.ResolveTargetPayload(wire.DestinationKindKafka, cfg.TargetPayload)
	if err != nil {
		return err
	}
	k.cfg, k.format, k.payload, k.registry = cfg, f, p, strings.TrimRight(cfg.TargetSchemaRegistry, "/")
	k.brokers = []string{net.JoinHostPort(cfg.Target.Host, strconv.Itoa(cfg.Target.Port))}
	for _, m := range cfg.TargetMembers {
		if a := net.JoinHostPort(m.Host, strconv.Itoa(m.Port)); a != k.brokers[0] {
			k.brokers = append(k.brokers, a)
		}
	}
	first := "index"
	if len(cfg.Indexes) > 0 {
		first = k.topicOf(cfg.Indexes[0].Table)
	}
	k.txnID = kafkaName("repman-cdc." + cfg.SourceCluster + "." + first)
	k.posTopic = k.txnID + ".position"
	cl, err := kgo.NewClient(
		kgo.SeedBrokers(k.brokers...),
		kgo.TransactionalID(k.txnID),
		kgo.TransactionTimeout(kafkaTxTimeout),
		kgo.RequiredAcks(kgo.AllISRAcks()),
		kgo.ProducerBatchMaxBytes(kafkaMaxRecord),
		kgo.RecordPartitioner(kgo.StickyKeyPartitioner(nil)),
		kgo.DialTimeout(10*time.Second),
		kgo.RequestTimeoutOverhead(30*time.Second),
	)
	if err != nil {
		return err
	}
	k.cl = cl
	ctx, cancel := context.WithTimeout(context.Background(), kafkaCallTimeout)
	defer cancel()
	if err := cl.Ping(ctx); err != nil {
		return fmt.Errorf("the Kafka broker %s: %w", k.brokers[0], err)
	}
	if err := k.ensureTopic(ctx, k.posTopic, 1, true); err != nil {
		return err
	}
	if k.indexes == nil {
		k.indexes = map[string]*kafkaIndex{}
	}
	return nil
}

// ensureTopic creates a topic when missing (the broker's default partitions and replication
// factor, -1; one partition for the position), compacted when asked.
func (k *Kafka) ensureTopic(ctx context.Context, topic string, partitions int32, compact bool) error {
	req := kmsg.NewPtrCreateTopicsRequest()
	t := kmsg.NewCreateTopicsRequestTopic()
	t.Topic, t.NumPartitions, t.ReplicationFactor = topic, partitions, -1
	if compact {
		c := kmsg.NewCreateTopicsRequestTopicConfig()
		v := "compact"
		c.Name, c.Value = "cleanup.policy", &v
		t.Configs = append(t.Configs, c)
	}
	req.Topics = append(req.Topics, t)
	req.TimeoutMillis = int32(kafkaCallTimeout / time.Millisecond)
	resp, err := req.RequestWith(ctx, k.cl)
	if err != nil {
		return fmt.Errorf("create topic %s: %w", topic, err)
	}
	for _, r := range resp.Topics {
		if err := kerr.ErrorForCode(r.ErrorCode); err != nil && !errors.Is(err, kerr.TopicAlreadyExists) {
			return fmt.Errorf("create topic %s: %w", topic, err)
		}
	}
	return nil
}

// BeginCheckpoint is StoreTransactor: a producer transaction.
func (k *Kafka) BeginCheckpoint(ctx context.Context) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.cl == nil {
		return fmt.Errorf("the Kafka destination is not connected")
	}
	if k.inTx {
		k.abortLocked()
	}
	if err := k.cl.BeginTransaction(); err != nil {
		return err
	}
	k.inTx = true
	return nil
}

// CommitCheckpoint is StoreTransactor: the position record (the whole position and the indexes'
// descriptions), then the commit.
func (k *Kafka) CommitCheckpoint(ctx context.Context, done wire.Applied) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	if !k.inTx {
		return fmt.Errorf("no transaction open")
	}
	v, err := json.Marshal(kafkaPosition{Applied: done, Indexes: k.indexes})
	if err != nil {
		return err
	}
	if err := k.cl.ProduceSync(ctx, &kgo.Record{Topic: k.posTopic, Key: []byte(k.txnID), Value: v, Partition: 0}).FirstErr(); err != nil {
		return fmt.Errorf("the position record: %w", err)
	}
	if err := k.cl.Flush(ctx); err != nil {
		return err
	}
	err = k.cl.EndTransaction(ctx, kgo.TryCommit)
	k.inTx = false
	return err
}

// AbortCheckpoint is StoreTransactor: the transaction in flight aborted (its messages never seen
// by a reader of committed records).
func (k *Kafka) AbortCheckpoint() {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.abortLocked()
}

func (k *Kafka) abortLocked() {
	if !k.inTx || k.cl == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), kafkaCallTimeout)
	defer cancel()
	k.cl.AbortBufferedRecords(ctx)
	k.cl.EndTransaction(ctx, kgo.TryAbort)
	k.inTx = false
}

// Committed is StoreTransactor: the last position record committed, read with a reader of
// committed records from the partition's last stable offset back.
func (k *Kafka) Committed(ctx context.Context) (wire.Applied, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, kafkaCallTimeout)
	defer cancel()
	end, err := k.lastStableOffset(ctx, k.posTopic)
	if err != nil || end == 0 {
		return wire.Applied{}, err
	}
	// a commit is a record and its marker: the last record is within the last few offsets; a
	// wider window when aborted transactions sit at the end
	for back := int64(16); ; back *= 8 {
		start := max(end-back, 0)
		rec, err := k.lastRecord(ctx, k.posTopic, start, end)
		if err != nil {
			return wire.Applied{}, err
		}
		if rec != nil {
			var p kafkaPosition
			if err := json.Unmarshal(rec.Value, &p); err != nil {
				return wire.Applied{}, fmt.Errorf("the position record: %w", err)
			}
			for t, ix := range p.Indexes {
				if ix != nil && ix.Schema != nil {
					k.indexes[t] = ix
				}
			}
			return p.Applied, nil
		}
		if start == 0 {
			return wire.Applied{}, nil
		}
	}
}

// lastStableOffset is the end of partition 0 of topic for a reader of committed records.
func (k *Kafka) lastStableOffset(ctx context.Context, topic string) (int64, error) {
	req := kmsg.NewPtrListOffsetsRequest()
	req.IsolationLevel = 1 // read committed
	t := kmsg.NewListOffsetsRequestTopic()
	t.Topic = topic
	p := kmsg.NewListOffsetsRequestTopicPartition()
	p.Partition, p.Timestamp = 0, -1
	t.Partitions = append(t.Partitions, p)
	req.Topics = append(req.Topics, t)
	resp, err := req.RequestWith(ctx, k.cl)
	if err != nil {
		return 0, err
	}
	for _, rt := range resp.Topics {
		for _, rp := range rt.Partitions {
			if err := kerr.ErrorForCode(rp.ErrorCode); err != nil {
				return 0, fmt.Errorf("the end of %s: %w", topic, err)
			}
			return rp.Offset, nil
		}
	}
	return 0, nil
}

// lastRecord reads partition 0 of topic from start to end (read committed) and returns its last
// record, nil when none (only aborted ones or markers).
func (k *Kafka) lastRecord(ctx context.Context, topic string, start, end int64) (*kgo.Record, error) {
	c, err := kgo.NewClient(
		kgo.SeedBrokers(k.brokers...),
		kgo.FetchIsolationLevel(kgo.ReadCommitted()),
		kgo.ConsumePartitions(map[string]map[int32]kgo.Offset{topic: {0: kgo.NewOffset().At(start)}}),
		kgo.DialTimeout(10*time.Second),
	)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	var last *kgo.Record
	for {
		// a window of aborted records only gives no fetch at all: a quiet poll ends it
		pctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		fs := c.PollFetches(pctx)
		cancel()
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("the position record of %s: %w", topic, err)
		}
		if pctx.Err() != nil && fs.NumRecords() == 0 {
			return last, nil
		}
		for _, e := range fs.Errors() {
			if errors.Is(e.Err, context.DeadlineExceeded) || errors.Is(e.Err, context.Canceled) {
				continue
			}
			return nil, fmt.Errorf("the position record of %s: %w", topic, e.Err)
		}
		reached := false
		fs.EachRecord(func(r *kgo.Record) {
			if r.Offset < end {
				last = r
			}
			if r.Offset >= end-1 {
				reached = true
			}
		})
		if reached {
			return last, nil
		}
	}
}

// MakeTable is TableMaker: the index's topic made when missing (compacted with the row payload: a
// topic of the latest row per key; deleted with the event payload: a stream of events kept by
// the broker's retention), its schema published (avro: on the registry, or on <topic>-schema keyed
// by its fingerprint), its description kept for the position record. The topic is never emptied:
// its consumers own what they read; a new init writes every row again.
func (k *Kafka) MakeTable(ctx context.Context, _ *sqlx.Conn, e wire.SchemaElement) error {
	s, err := kvSchemaOf(e, k.format, k.payload)
	if err != nil {
		return err
	}
	if j := s.joined(); len(j) > 0 {
		return fmt.Errorf("a Kafka index carries rows keyed by the index key: the source table %s is joined (its key %s is not the index's), and a topic cannot be looked up to find the rows its change reaches: write this index into Elasticsearch or Valkey, or index the driving table alone", j[0].Table, strings.Join(j[0].Columns, ","))
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.cl == nil {
		return fmt.Errorf("the Kafka destination is not connected")
	}
	ix := &kafkaIndex{Schema: s, Topic: k.topicOf(e.Table)}
	if err := k.ensureTopic(ctx, ix.Topic, -1, k.payload == wire.TargetPayloadRow); err != nil {
		return err
	}
	rc, err := s.codec()
	if err != nil {
		return err
	}
	if text := rc.SchemaText(); text != "" {
		if k.registry != "" {
			id, err := registerSchema(ctx, k.registry, ix.Topic+"-value", text)
			if err != nil {
				return err
			}
			ix.Registry = id
		} else {
			st := ix.Topic + "-schema"
			if err := k.ensureTopic(ctx, st, 1, true); err != nil {
				return err
			}
			fp := make([]byte, 8)
			binary.LittleEndian.PutUint64(fp, rc.Fingerprint())
			rec := &kgo.Record{Topic: st, Key: []byte(fmt.Sprintf("%016x", rc.Fingerprint())), Value: []byte(text),
				Headers: []kgo.RecordHeader{{Key: "rm-format", Value: []byte(rc.Format())}}}
			if err := k.cl.ProduceSync(ctx, rec).FirstErr(); err != nil {
				return fmt.Errorf("the schema of %s: %w", ix.Topic, err)
			}
		}
	}
	k.indexes[strings.ToLower(e.Table)] = ix
	return nil
}

// codecOf is the encoder of an index, its registry id set.
func (ix *kafkaIndex) codecOf() (RowCodec, error) {
	if ix.rc != nil {
		return ix.rc, nil
	}
	rc, err := ix.Schema.codec()
	if err != nil {
		return nil, err
	}
	if ix.Registry != 0 {
		rc.SetRegistryID(ix.Registry)
	}
	ix.rc = rc
	return rc, nil
}

// Apply: the keys deleted and the driving keys changed are tombstones (unless their row is written
// again in the same checkpoint), the rows are messages; synchronous, in the open transaction.
func (k *Kafka) Apply(ctx context.Context, _ *sqlx.Conn, _, table string, t wire.TableFiles, files map[string][]byte, _ string, _ func([][]interface{}) error) (string, error) {
	k.mu.Lock()
	ix := k.indexes[strings.ToLower(table)]
	cl, ck, inTx := k.cl, k.ck, k.inTx
	if ix != nil {
		if err := ix.Schema.sameEncoding(k.format, k.payload); err != nil {
			k.mu.Unlock()
			return "", err
		}
	}
	k.mu.Unlock()
	if ix == nil {
		return "", fmt.Errorf("the Kafka index of %s has no description (no init seen, no position record): rebuild the index", table)
	}
	if cl == nil || !inTx {
		return "", fmt.Errorf("the Kafka destination has no transaction open")
	}
	s := ix.Schema
	rc, err := ix.codecOf()
	if err != nil {
		return "", err
	}
	del := map[uint64]bool{}
	var ferr error
	if t.Deletes != "" {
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
		if !s.direct(sk.Columns) {
			return "", fmt.Errorf("a changed key of the joined table %s: a Kafka index takes no joined table", sk.Table)
		}
		forEachTSV(files[sk.Keys], func(f [][]byte) {
			if ferr != nil || len(f) != len(sk.Columns) {
				return
			}
			id, err := s.idOf(sk.Columns, f)
			if err != nil {
				ferr = fmt.Errorf("a changed key of %s: %w", sk.Table, err)
				return
			}
			del[id] = true
		})
	}
	if ferr != nil {
		return "", ferr
	}
	var recs []*kgo.Record
	flush := func() error {
		if len(recs) == 0 {
			return nil
		}
		err := cl.ProduceSync(ctx, recs...).FirstErr()
		recs = recs[:0]
		return err
	}
	add := func(r *kgo.Record) error {
		r.Topic = ix.Topic
		recs = append(recs, r)
		if len(recs) >= kafkaBatch {
			return flush()
		}
		return nil
	}
	var rows [][][]byte
	written := map[uint64]bool{}
	if t.Inserts != "" {
		forEachTSV(files[t.Inserts], func(f [][]byte) {
			if ferr != nil {
				return
			}
			if len(f) != len(s.Columns)+1 {
				ferr = fmt.Errorf("a row of %d values for the %d columns and the id of %s", len(f), len(s.Columns), table)
				return
			}
			id, err := strconv.ParseUint(string(f[len(f)-1]), 10, 64)
			if err != nil {
				ferr = fmt.Errorf("document id %q: %w", f[len(f)-1], err)
				return
			}
			written[id] = true
			rows = append(rows, f)
		})
	}
	if ferr != nil {
		return "", ferr
	}
	for id := range del {
		if written[id] {
			continue
		}
		key := []byte(strconv.FormatUint(id, 10))
		if rc.Payload() == wire.TargetPayloadEvent {
			v, err := rc.Encode(RowEvent{Op: EventDelete, ID: id, Table: s.Table, GTID: ck.GTID, TS: ck.SourceTime})
			if err != nil {
				return "", err
			}
			if err := add(&kgo.Record{Key: key, Value: v, Headers: k.headers(rc)}); err != nil {
				return "", err
			}
		}
		if err := add(&kgo.Record{Key: key, Value: nil}); err != nil {
			return "", err
		}
	}
	for _, f := range rows {
		id, _ := strconv.ParseUint(string(f[len(f)-1]), 10, 64)
		v, err := rc.Encode(RowEvent{Op: EventUpsert, ID: id, Table: s.Table, GTID: ck.GTID, TS: ck.SourceTime, Values: f[:len(s.Columns)]})
		if err != nil {
			return "", fmt.Errorf("document %d: %w", id, err)
		}
		if err := add(&kgo.Record{Key: []byte(strconv.FormatUint(id, 10)), Value: v, Headers: k.headers(rc)}); err != nil {
			return "", err
		}
	}
	return "", flush()
}

// headers say the value's format and, without a registry, its schema's fingerprint.
func (k *Kafka) headers(rc RowCodec) []kgo.RecordHeader {
	h := []kgo.RecordHeader{{Key: "rm-format", Value: []byte(rc.Format())}, {Key: "rm-payload", Value: []byte(rc.Payload())}}
	if fp := rc.Fingerprint(); fp != 0 && k.registry == "" {
		h = append(h, kgo.RecordHeader{Key: "rm-schema", Value: []byte(fmt.Sprintf("%016x", fp))})
	}
	return h
}

// registerSchema registers an Avro schema under subject on a Confluent schema registry and returns
// its id (the same schema registered again returns the same id).
func registerSchema(ctx context.Context, registry, subject, schema string) (int32, error) {
	body, _ := json.Marshal(map[string]string{"schema": schema, "schemaType": "AVRO"})
	ctx, cancel := context.WithTimeout(ctx, kafkaCallTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, registry+"/subjects/"+subject+"/versions", bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/vnd.schemaregistry.v1+json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, fmt.Errorf("the schema registry: %w", err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode/100 != 2 {
		if len(b) > 300 {
			b = b[:300]
		}
		return 0, fmt.Errorf("the schema registry: subject %s: %d %s", subject, resp.StatusCode, b)
	}
	var r struct {
		ID int32 `json:"id"`
	}
	if err := json.Unmarshal(b, &r); err != nil || r.ID == 0 {
		return 0, fmt.Errorf("the schema registry: subject %s: no id in %s", subject, b)
	}
	return r.ID, nil
}
