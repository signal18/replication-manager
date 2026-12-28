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

	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/signal18/replication-manager/plugins/replication/wire"
)

// rabbitPublisher is the RabbitMQ product of the stream destinations (stream.go;
// repl-mariadb-rabbitmq-cdc, CDC_CORE.md "RabbitMQ destination"): each document changed published,
// persistent, to an exchange (target_name, "" repman-cdc; a durable topic exchange declared when
// missing), its routing key the slave table or the document id (target_routing_key table | id), the
// body the row encoded by the CDC core (target_format json; msgpack and avro with the enterprise
// formats; target_payload row or event), headers rm-op, rm-id, rm-table, rm-format, rm-payload. A
// delete is an empty body (the delete event with the event payload) with rm-op = delete.
//
// Publish is one AMQP transaction (the channel in transaction mode): the checkpoint's messages and
// a position message on the durable queue <id>.position (x-max-length 1) committed by tx.commit,
// whose commit-ok is the broker's confirm for the whole checkpoint (confirms and transactions
// cannot share a channel). A message the exchange routes to no queue is dropped by the broker.
type RabbitMQ = rabbitPublisher

type rabbitPublisher struct {
	mu       sync.Mutex
	conn     *amqp.Connection
	ch       *amqp.Channel   // channel 0
	chs      []*amqp.Channel // one per worker (chs[0] = ch), each in transaction mode
	workers  int
	progress []StreamPosition // what each worker committed last (Position, Publish)
	addr     string
	user     string
	password string
	exchange string
	byID     bool
	posQueue string
}

// rabbitTimeout bounds one broker call (a commit, a declare, a get).
const rabbitTimeout = 60 * time.Second

// NewRabbitMQ is the destination of repl-mariadb-rabbitmq-cdc.
func NewRabbitMQ() *Stream { return NewStream(&rabbitPublisher{}) }

func (*rabbitPublisher) Name() string { return "rabbitmq" }

// rabbitName is a queue name: [A-Za-z0-9._-], at most 200 characters.
func rabbitName(s string) string {
	b := []byte(s)
	for i, c := range b {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '.' || c == '_' || c == '-') {
			b[i] = '_'
		}
	}
	if len(b) > 200 {
		b = b[:200]
	}
	return string(b)
}

// timed runs f, closing the connection when it outlives rabbitTimeout (a broker that stopped
// answering: the call returns, the next round connects again).
func (r *rabbitPublisher) timed(what string, f func() error) error {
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

// Open is StreamPublisher: the AMQP connection (the app's AMQP port, its user and password), a
// channel in transaction mode, the exchange and the position queue declared when missing.
func (r *rabbitPublisher) Open(cfg wire.Config, password string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closeLocked()
	if cfg.Target.Host == "" || cfg.Target.Port == 0 {
		return fmt.Errorf("the RabbitMQ destination has no target (target-app)")
	}
	r.password = password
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
	r.posQueue = rabbitName("repman-cdc."+cfg.SourceCluster+"."+r.exchange+"."+first) + ".position"
	r.workers = max(cfg.Threads, 1)
	return r.connectLocked()
}

func (r *rabbitPublisher) Close() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closeLocked()
}

func (r *rabbitPublisher) connectLocked() error {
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
	r.chs = nil
	for i := 0; i < max(r.workers, 1); i++ {
		ch, err := conn.Channel()
		if err != nil {
			r.closeLocked()
			return err
		}
		if err := ch.Tx(); err != nil {
			r.closeLocked()
			return fmt.Errorf("the transaction mode of the channel: %w", err)
		}
		r.chs = append(r.chs, ch)
	}
	r.ch = r.chs[0]
	return nil
}

// posQueueOf is worker i's position queue (worker 0's the one of a single channel before).
func (r *rabbitPublisher) posQueueOf(i int) string {
	if i == 0 {
		return r.posQueue
	}
	return r.posQueue + "." + strconv.Itoa(i)
}

// declareLocked: the exchange (a durable topic exchange when missing; an existing one kept as it
// is) and the position queue, on a channel of their own (a failed passive declare closes it).
func (r *rabbitPublisher) declareLocked() error {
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
	for i := 0; i < max(r.workers, 1); i++ {
		if _, err := ch.QueueDeclare(r.posQueueOf(i), true, false, false, false, amqp.Table{"x-max-length": int32(1)}); err != nil {
			return fmt.Errorf("declare the position queue %s: %w", r.posQueueOf(i), err)
		}
	}
	return nil
}

func (r *rabbitPublisher) closeLocked() {
	if r.conn != nil {
		r.conn.Close()
	}
	r.conn, r.ch, r.chs = nil, nil, nil
}

// ensureLocked connects again after a lost connection.
func (r *rabbitPublisher) ensureLocked() error {
	if r.conn != nil && !r.conn.IsClosed() && r.ch != nil && !r.ch.IsClosed() {
		return nil
	}
	r.closeLocked()
	return r.connectLocked()
}

// Prepare is StreamPublisher: with Avro, the schema published once with the routing key
// _schema.<slave table> (header rm-schema, the fingerprint).
func (r *rabbitPublisher) Prepare(ctx context.Context, ix *StreamIndex) error {
	rc, err := ix.Codec()
	if err != nil {
		return err
	}
	text := rc.SchemaText()
	if text == "" {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.ensureLocked(); err != nil {
		return err
	}
	// its own channel: the transaction's is the checkpoint's
	ch, err := r.conn.Channel()
	if err != nil {
		return err
	}
	defer ch.Close()
	return ch.PublishWithContext(ctx, r.exchange, "_schema."+ix.Table(), false, false, amqp.Publishing{DeliveryMode: amqp.Persistent,
		ContentType: "application/json", Headers: amqp.Table{"rm-schema": fmt.Sprintf("%016x", rc.Fingerprint()), "rm-format": rc.Format()}, Body: []byte(text)})
}

// Publish is StreamPublisher: the messages and the position message, one tx.commit.
func (r *rabbitPublisher) Publish(ctx context.Context, pos StreamPosition, next func() ([]StreamMessage, error)) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.ensureLocked(); err != nil {
		return err
	}
	if len(r.progress) != len(r.chs) {
		r.progress = make([]StreamPosition, len(r.chs))
	}
	// the messages of each worker: a key always on the same channel, its order kept
	slices := make([][]StreamMessage, len(r.chs))
	for {
		msgs, err := next()
		if err != nil {
			return err
		}
		if len(msgs) == 0 {
			break
		}
		for _, m := range msgs {
			w := StreamWorkerOf(m.ID, len(r.chs))
			slices[w] = append(slices[w], m)
		}
	}
	v, err := json.Marshal(pos)
	if err != nil {
		return err
	}
	errs := make([]error, len(r.chs))
	var wg sync.WaitGroup
	for i := range r.chs {
		if !r.progress[i].Before(pos) && r.progress[i].Applied.Seq != 0 {
			continue // this worker committed this publish before (a replay after another worker failed)
		}
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if errs[i] = r.publishOn(ctx, r.chs[i], slices[i], r.posQueueOf(i), v); errs[i] == nil {
				r.progress[i] = pos
			}
		}(i)
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

// publishOn publishes msgs and the position v on ch, one AMQP transaction.
func (r *rabbitPublisher) publishOn(ctx context.Context, ch *amqp.Channel, msgs []StreamMessage, posQueue string, v []byte) error {
	committed := false
	defer func() {
		if !committed {
			r.timed("tx.rollback", ch.TxRollback)
		}
	}()
	for _, m := range msgs {
		rc, err := m.Index.Codec()
		if err != nil {
			return err
		}
		key := m.Index.Table()
		if r.byID {
			key = strconv.FormatUint(m.ID, 10)
		}
		op := EventUpsert
		if m.Delete {
			op = EventDelete
		}
		h := amqp.Table{"rm-op": op, "rm-id": strconv.FormatUint(m.ID, 10), "rm-table": m.Index.Table(), "rm-format": rc.Format(), "rm-payload": rc.Payload()}
		if fp := rc.Fingerprint(); fp != 0 {
			h["rm-schema"] = fmt.Sprintf("%016x", fp)
		}
		if err := ch.PublishWithContext(ctx, r.exchange, key, false, false, amqp.Publishing{DeliveryMode: amqp.Persistent,
			ContentType: contentType(rc.Format()), MessageId: strconv.FormatUint(m.ID, 10), Headers: h, Body: m.Value}); err != nil {
			return err
		}
	}
	if err := ch.PublishWithContext(ctx, "", posQueue, true, false, amqp.Publishing{DeliveryMode: amqp.Persistent, ContentType: "application/json", Body: v}); err != nil {
		return fmt.Errorf("the position message: %w", err)
	}
	if err := r.timed("tx.commit", ch.TxCommit); err != nil {
		return err
	}
	committed = true
	return nil
}

// Position is StreamPublisher: each worker's position message, read and given back (requeued); the
// stream's position is the lowest of them (a worker without one: none).
func (r *rabbitPublisher) Position(context.Context) (StreamPosition, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.ensureLocked(); err != nil {
		return StreamPosition{}, err
	}
	r.progress = make([]StreamPosition, len(r.chs))
	var low StreamPosition
	for i := range r.chs {
		p, err := r.positionOf(r.posQueueOf(i))
		if err != nil {
			return StreamPosition{}, err
		}
		r.progress[i] = p
		if i == 0 || p.Before(low) {
			low = p
		}
	}
	return low, nil
}

func (r *rabbitPublisher) positionOf(queue string) (StreamPosition, error) {
	ch, err := r.conn.Channel()
	if err != nil {
		return StreamPosition{}, err
	}
	defer ch.Close()
	var msg amqp.Delivery
	var ok bool
	if err := r.timed("the position", func() error {
		var e error
		msg, ok, e = ch.Get(queue, false)
		return e
	}); err != nil {
		return StreamPosition{}, err
	}
	if !ok {
		return StreamPosition{}, nil
	}
	defer msg.Nack(false, true)
	var p StreamPosition
	if err := json.Unmarshal(msg.Body, &p); err != nil {
		return StreamPosition{}, fmt.Errorf("the position message: %w", err)
	}
	return p, nil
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
