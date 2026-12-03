// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jmoiron/sqlx"
	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/signal18/replication-manager/cluster/replplugin/wire"
)

// RabbitMQ is the destination of repl-mariadb-rabbitmq-cdc (CDC_CORE.md "RabbitMQ destination"):
// each row change of an index published to an exchange (target_name, "" repman-cdc; a durable topic
// exchange declared when missing), its routing key the slave table or the document id
// (target_routing_key table | id), persistent, the value the row encoded by the CDC core's encoder
// (target_format json, msgpack, avro; target_payload row or event). A delete is published with an
// empty body (with the event payload, the delete event) and the header rm-op = delete.
//
// Exactly once for each checkpoint, as Kafka (StoreTransactor): the channel is in AMQP transaction
// mode, a checkpoint's messages and a position message (on the durable queue
// <transactional id>.position, x-max-length 1: its last position only) are committed together by
// tx.commit, whose commit-ok the broker sends once the persistent messages are written: the
// guarantee of publisher confirms, for the whole checkpoint at once (AMQP forbids confirms and
// transactions on one channel). A kill -9 before the commit: the broker drops the uncommitted
// messages when the connection closes; the core resumes after the last committed position. A
// message whose exchange routes it to no queue is dropped by the broker (bind the queues first).
//
// Like Kafka, an exchange cannot be read back by key: an index with a joined table is refused.
type RabbitMQ struct {
	mu       sync.Mutex
	conn     *amqp.Connection
	ch       *amqp.Channel
	cfg      wire.Config
	addr     string
	user     string
	password string
	exchange string
	byID     bool
	txnID    string
	posQueue string
	format   string
	payload  string
	ck       checkpointInfo
	indexes  map[string]*streamIndex
	inTx     bool
}

// rabbitTimeout bounds one broker call (a commit, a declare, a get).
const rabbitTimeout = 60 * time.Second

// NewRabbitMQ is the RabbitMQ destination.
func NewRabbitMQ() *RabbitMQ { return &RabbitMQ{} }

func (*RabbitMQ) Name() string                                        { return "rabbitmq" }
func (*RabbitMQ) Refuse(TableDesc) string                             { return "" }
func (*RabbitMQ) Session() []string                                   { return nil }
func (*RabbitMQ) DeletesBySourceKey() bool                            { return true }
func (*RabbitMQ) Create(context.Context, *sqlx.Conn, TableDesc) error { return nil }
func (r *RabbitMQ) SetCheckpoint(c checkpointInfo)                    { r.mu.Lock(); r.ck = c; r.mu.Unlock() }
func (*RabbitMQ) SetCollisionReport(func([]string))                   {}
func (*RabbitMQ) DocIDHolders(context.Context, *sqlx.Conn, string, string, []string, []uint64) (map[uint64][]string, error) {
	return map[uint64][]string{}, nil
}
func (*RabbitMQ) DocIDCount(context.Context, *sqlx.Conn, string, string) (int64, int64, error) {
	return 0, 0, nil
}

// RefuseEngine: the RabbitMQ destination takes target_engine rabbitmq (or none).
func (*RabbitMQ) RefuseEngine(engine string) string {
	if engine == "" || strings.EqualFold(engine, "rabbitmq") {
		return ""
	}
	return fmt.Sprintf("target_engine %s: the rabbitmq destination publishes to RabbitMQ only", engine)
}

// timed runs f, closing the connection when it outlives rabbitTimeout (a broker that stopped
// answering: the call returns, the next round connects again).
func (r *RabbitMQ) timed(what string, f func() error) error {
	done := make(chan error, 1)
	go func() { done <- f() }()
	select {
	case err := <-done:
		return err
	case <-time.After(rabbitTimeout):
		if r.conn != nil {
			r.conn.Close()
		}
		return fmt.Errorf("%s: no answer from RabbitMQ in %s", what, rabbitTimeout)
	}
}

// OpenStore is StoreTarget: the AMQP connection (the app's AMQP port, its user and password), a
// channel in transaction mode, the exchange and the position queue declared when missing.
func (r *RabbitMQ) OpenStore(cfg wire.Config, password string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closeLocked()
	if cfg.Target.Host == "" || cfg.Target.Port == 0 {
		return fmt.Errorf("the RabbitMQ destination has no target (target-app)")
	}
	f, err := wire.ResolveTargetFormat(wire.DestinationKindRabbitMQ, cfg.TargetFormat)
	if err != nil {
		return err
	}
	p, err := wire.ResolveTargetPayload(wire.DestinationKindRabbitMQ, cfg.TargetPayload)
	if err != nil {
		return err
	}
	r.cfg, r.format, r.payload, r.password = cfg, f, p, password
	r.addr = net.JoinHostPort(cfg.Target.Host, strconv.Itoa(cfg.Target.Port))
	r.user = cfg.Target.User
	if r.user == "" {
		r.user = "guest"
	}
	r.exchange = cfg.TargetName
	if r.exchange == "" {
		r.exchange = "repman-cdc"
	}
	r.byID = strings.EqualFold(cfg.TargetRoutingKey, wire.TargetRoutingKeyID)
	first := "index"
	if len(cfg.Indexes) > 0 {
		first = cfg.Indexes[0].Table
	}
	r.txnID = kafkaName("repman-cdc." + cfg.SourceCluster + "." + r.exchange + "." + first)
	r.posQueue = r.txnID + ".position"
	if r.indexes == nil {
		r.indexes = map[string]*streamIndex{}
	}
	return r.connectLocked()
}

func (r *RabbitMQ) connectLocked() error {
	conn, err := amqp.DialConfig("amqp://"+r.addr+"/", amqp.Config{
		SASL:      []amqp.Authentication{&amqp.PlainAuth{Username: r.user, Password: r.password}},
		Heartbeat: 10 * time.Second,
		Dial:      amqp.DefaultDial(10 * time.Second),
	})
	if err != nil {
		var ae *amqp.Error
		if errors.As(err, &ae) && ae.Code == amqp.AccessRefused {
			return fmt.Errorf("authentication refused by RabbitMQ %s (check the app's RABBITMQ_DEFAULT_PASS)", r.addr)
		}
		return fmt.Errorf("RabbitMQ %s: %s", r.addr, strings.ReplaceAll(err.Error(), r.password, "****"))
	}
	r.conn = conn
	if err := r.declareLocked(); err != nil {
		r.closeLocked()
		return err
	}
	ch, err := conn.Channel()
	if err != nil {
		r.closeLocked()
		return err
	}
	if err := ch.Tx(); err != nil {
		r.closeLocked()
		return fmt.Errorf("the transaction mode of the channel: %w", err)
	}
	r.ch = ch
	return nil
}

// declareLocked: the exchange (a durable topic exchange when missing; an existing one kept as it
// is) and the position queue, on a channel of their own (a failed passive declare closes it).
func (r *RabbitMQ) declareLocked() error {
	ch, err := r.conn.Channel()
	if err != nil {
		return err
	}
	if err := ch.ExchangeDeclarePassive(r.exchange, "topic", true, false, false, false, nil); err != nil {
		if ch, err = r.conn.Channel(); err != nil {
			return err
		}
		if err := ch.ExchangeDeclare(r.exchange, "topic", true, false, false, false, nil); err != nil {
			return fmt.Errorf("declare the exchange %s: %w", r.exchange, err)
		}
	}
	defer ch.Close()
	if _, err := ch.QueueDeclare(r.posQueue, true, false, false, false, amqp.Table{"x-max-length": int32(1)}); err != nil {
		return fmt.Errorf("declare the position queue %s: %w", r.posQueue, err)
	}
	return nil
}

func (r *RabbitMQ) closeLocked() {
	if r.conn != nil {
		r.conn.Close()
	}
	r.conn, r.ch, r.inTx = nil, nil, false
}

// ensureLocked connects again after a lost connection.
func (r *RabbitMQ) ensureLocked() error {
	if r.conn != nil && !r.conn.IsClosed() && r.ch != nil && !r.ch.IsClosed() {
		return nil
	}
	r.closeLocked()
	return r.connectLocked()
}

// BeginCheckpoint is StoreTransactor: a channel in transaction mode is always in a transaction;
// whatever a failed round left uncommitted is rolled back first.
func (r *RabbitMQ) BeginCheckpoint(context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.ensureLocked(); err != nil {
		return err
	}
	if r.inTx {
		r.timed("tx.rollback", r.ch.TxRollback)
	}
	r.inTx = true
	return nil
}

// CommitCheckpoint is StoreTransactor: the position message, then tx.commit.
func (r *RabbitMQ) CommitCheckpoint(ctx context.Context, done wire.Applied) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.inTx || r.ch == nil {
		return fmt.Errorf("no transaction open")
	}
	v, err := json.Marshal(streamPosition{Applied: done, Indexes: r.indexes})
	if err != nil {
		return err
	}
	if err := r.ch.PublishWithContext(ctx, "", r.posQueue, true, false, amqp.Publishing{DeliveryMode: amqp.Persistent, ContentType: "application/json", Body: v}); err != nil {
		return fmt.Errorf("the position message: %w", err)
	}
	err = r.timed("tx.commit", r.ch.TxCommit)
	r.inTx = false
	return err
}

// AbortCheckpoint is StoreTransactor: tx.rollback.
func (r *RabbitMQ) AbortCheckpoint() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.inTx && r.ch != nil {
		r.timed("tx.rollback", r.ch.TxRollback)
	}
	r.inTx = false
}

// Committed is StoreTransactor: the position queue's message, read and given back (requeued).
func (r *RabbitMQ) Committed(context.Context) (wire.Applied, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.ensureLocked(); err != nil {
		return wire.Applied{}, err
	}
	ch, err := r.conn.Channel()
	if err != nil {
		return wire.Applied{}, err
	}
	defer ch.Close()
	var msg amqp.Delivery
	var ok bool
	if err := r.timed("the position", func() error {
		var e error
		msg, ok, e = ch.Get(r.posQueue, false)
		return e
	}); err != nil {
		return wire.Applied{}, err
	}
	if !ok {
		return wire.Applied{}, nil
	}
	defer msg.Nack(false, true)
	var p streamPosition
	if err := json.Unmarshal(msg.Body, &p); err != nil {
		return wire.Applied{}, fmt.Errorf("the position message: %w", err)
	}
	for t, ix := range p.Indexes {
		if ix != nil && ix.Schema != nil {
			r.indexes[t] = ix
		}
	}
	return p.Applied, nil
}

// MakeTable is TableMaker: the index's description kept for the position message, its Avro schema
// published once on the exchange with the routing key _schema.<slave table> (header rm-schema, the
// fingerprint).
func (r *RabbitMQ) MakeTable(ctx context.Context, _ *sqlx.Conn, e wire.SchemaElement) error {
	s, err := streamSchemaOf("RabbitMQ", e, r.format, r.payload)
	if err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.ensureLocked(); err != nil {
		return err
	}
	ix := &streamIndex{Schema: s, Topic: e.Table}
	rc, err := s.codec()
	if err != nil {
		return err
	}
	if text := rc.SchemaText(); text != "" {
		fp := fmt.Sprintf("%016x", rc.Fingerprint())
		if err := r.ch.PublishWithContext(ctx, r.exchange, "_schema."+e.Table, false, false, amqp.Publishing{DeliveryMode: amqp.Persistent,
			ContentType: "application/json", Headers: amqp.Table{"rm-schema": fp, "rm-format": rc.Format()}, Body: []byte(text)}); err != nil {
			return fmt.Errorf("the schema of %s: %w", e.Table, err)
		}
	}
	r.indexes[strings.ToLower(e.Table)] = ix
	return nil
}

// contentType of a format's values.
func contentType(format string) string {
	switch format {
	case wire.TargetFormatMsgpack:
		return "application/msgpack"
	case wire.TargetFormatAvro:
		return "application/avro"
	}
	return "application/json"
}

// Apply publishes one table of a checkpoint in the open transaction: a message per document
// deleted (empty body, or the delete event; header rm-op delete) and per row written.
func (r *RabbitMQ) Apply(ctx context.Context, _ *sqlx.Conn, _, table string, t wire.TableFiles, files map[string][]byte, _ string, _ func([][]interface{}) error) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	ix := r.indexes[strings.ToLower(table)]
	if ix == nil {
		return "", fmt.Errorf("the RabbitMQ index of %s has no description (no init seen, no position message): rebuild the index", table)
	}
	if err := ix.Schema.sameEncoding(r.format, r.payload); err != nil {
		return "", err
	}
	if !r.inTx || r.ch == nil {
		return "", fmt.Errorf("the RabbitMQ destination has no transaction open")
	}
	s := ix.Schema
	rc, err := ix.codecOf()
	if err != nil {
		return "", err
	}
	dels, rows, err := streamChanges(s, table, t, files)
	if err != nil {
		return "", err
	}
	publish := func(id uint64, op string, body []byte) error {
		key := s.Table
		if r.byID {
			key = strconv.FormatUint(id, 10)
		}
		h := amqp.Table{"rm-op": op, "rm-id": strconv.FormatUint(id, 10), "rm-table": s.Table, "rm-format": rc.Format(), "rm-payload": rc.Payload()}
		if fp := rc.Fingerprint(); fp != 0 {
			h["rm-schema"] = fmt.Sprintf("%016x", fp)
		}
		return r.ch.PublishWithContext(ctx, r.exchange, key, false, false, amqp.Publishing{DeliveryMode: amqp.Persistent,
			ContentType: contentType(rc.Format()), MessageId: strconv.FormatUint(id, 10), Headers: h, Body: body})
	}
	ck := r.ck
	for _, id := range dels {
		var body []byte
		if rc.Payload() == wire.TargetPayloadEvent {
			if body, err = rc.Encode(RowEvent{Op: EventDelete, ID: id, Table: s.Table, GTID: ck.GTID, TS: ck.SourceTime}); err != nil {
				return "", err
			}
		}
		if err := publish(id, EventDelete, body); err != nil {
			return "", err
		}
	}
	for _, row := range rows {
		v, err := rc.Encode(RowEvent{Op: EventUpsert, ID: row.ID, Table: s.Table, GTID: ck.GTID, TS: ck.SourceTime, Values: row.Values})
		if err != nil {
			return "", fmt.Errorf("document %d: %w", row.ID, err)
		}
		if err := publish(row.ID, EventUpsert, v); err != nil {
			return "", err
		}
	}
	return "", nil
}
