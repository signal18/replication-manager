// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"sync"
	"time"

	"github.com/signal18/replication-manager/cluster/replplugin/wire"
	"github.com/signal18/replication-manager/utils/resp"
)

// NewValkey is the destination of repl-mariadb-valkey-cdc: an index written into a Valkey (or
// Redis) server as keys (kv.go), over RESP (utils/resp): SET with EX for the TTL
// (target_ttl), UNLINK for a delete, a set (SADD/SREM/SSCAN) for each reverse key, SCAN to clear
// the index at its init. AUTH with the target password when one is set (the app's
// VALKEY_PASSWORD, given by replication-manager in the plugin's environment, never logged).
func NewValkey() *KeyValue {
	return newKeyValue("valkey", func(cfg wire.Config, password string) (kvStore, error) {
		if cfg.Target.Host == "" || cfg.Target.Port == 0 {
			return nil, fmt.Errorf("the Valkey destination has no target (target-app)")
		}
		v := &valkeyStore{addr: net.JoinHostPort(cfg.Target.Host, strconv.Itoa(cfg.Target.Port)), password: password}
		if err := v.connect(); err != nil {
			return nil, err
		}
		return v, nil
	})
}

// valkeyTimeout bounds one call (a pipeline of up to kvBatch commands) to the server.
const valkeyTimeout = 60 * time.Second

// valkeyMaxBulk bounds one value read (a document, the schema).
const valkeyMaxBulk = 64 << 20

// valkeyStore is one connection, its calls serialized; a failed call closes it, the next one
// connects again.
type valkeyStore struct {
	addr, password string
	mu             sync.Mutex
	conn           net.Conn
	r              *bufio.Reader
}

var errValkeyAuth = errors.New("authentication refused by the Valkey server (check the app's VALKEY_PASSWORD)")

func (v *valkeyStore) connect() error {
	c, err := net.DialTimeout("tcp", v.addr, 10*time.Second)
	if err != nil {
		return err
	}
	v.conn, v.r = c, bufio.NewReaderSize(c, 1<<16)
	if v.password != "" {
		if _, err := v.do([][]string{{"AUTH", v.password}}); err != nil {
			v.drop()
			if resp.IsAuthError(err) {
				return errValkeyAuth
			}
			return errors.New("AUTH failed") // never the server's text: it may echo the command
		}
	}
	return nil
}

func (v *valkeyStore) drop() {
	if v.conn != nil {
		v.conn.Close()
	}
	v.conn, v.r = nil, nil
}

// do sends cmds in one write and reads their replies; an error reply of one command fails the
// call (after every reply is read, the connection stays in step).
func (v *valkeyStore) do(cmds [][]string) ([]interface{}, error) {
	var b []byte
	for _, c := range cmds {
		b = resp.AppendCommand(b, c...)
	}
	v.conn.SetDeadline(time.Now().Add(valkeyTimeout))
	if _, err := v.conn.Write(b); err != nil {
		return nil, err
	}
	out := make([]interface{}, len(cmds))
	var first error
	for i := range cmds {
		r, err := resp.ReadReply(v.r, valkeyMaxBulk)
		var se resp.ServerError
		if err != nil && !errors.As(err, &se) {
			return nil, err
		}
		if err != nil && first == nil {
			first = fmt.Errorf("%s: %w", cmds[i][0], err)
		}
		out[i] = r
	}
	return out, first
}

// call runs cmds, connecting first when needed; a transport error drops the connection.
func (v *valkeyStore) call(ctx context.Context, cmds [][]string) ([]interface{}, error) {
	if len(cmds) == 0 {
		return nil, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.conn == nil {
		if err := v.connect(); err != nil {
			return nil, err
		}
	}
	out, err := v.do(cmds)
	var se resp.ServerError
	if err != nil && !errors.As(err, &se) {
		v.drop()
	}
	return out, err
}

func (v *valkeyStore) Get(ctx context.Context, keys []string) (map[string][]byte, error) {
	out := map[string][]byte{}
	for start := 0; start < len(keys); start += kvBatch {
		part := keys[start:min(start+kvBatch, len(keys))]
		r, err := v.call(ctx, [][]string{append([]string{"MGET"}, part...)})
		if err != nil {
			return nil, err
		}
		arr, _ := r[0].([]interface{})
		for i, x := range arr {
			if s, ok := x.(string); ok && i < len(part) {
				out[part[i]] = []byte(s)
			}
		}
	}
	return out, nil
}

func (v *valkeyStore) Set(ctx context.Context, items map[string][]byte, ttl int) error {
	var cmds [][]string
	for k, b := range items {
		c := []string{"SET", k, string(b)}
		if ttl > 0 {
			c = append(c, "EX", strconv.Itoa(ttl))
		}
		cmds = append(cmds, c)
		if len(cmds) >= kvBatch {
			if _, err := v.call(ctx, cmds); err != nil {
				return err
			}
			cmds = nil
		}
	}
	_, err := v.call(ctx, cmds)
	return err
}

func (v *valkeyStore) Delete(ctx context.Context, keys []string) error {
	for start := 0; start < len(keys); start += kvBatch {
		if _, err := v.call(ctx, [][]string{append([]string{"UNLINK"}, keys[start:min(start+kvBatch, len(keys))]...)}); err != nil {
			return err
		}
	}
	return nil
}

func (v *valkeyStore) SetAdd(ctx context.Context, sets map[string][]string, ttl int) error {
	var cmds [][]string
	for k, m := range sets {
		cmds = append(cmds, append([]string{"SADD", k}, m...))
		if ttl > 0 {
			cmds = append(cmds, []string{"EXPIRE", k, strconv.Itoa(ttl)})
		}
		if len(cmds) >= kvBatch {
			if _, err := v.call(ctx, cmds); err != nil {
				return err
			}
			cmds = nil
		}
	}
	_, err := v.call(ctx, cmds)
	return err
}

func (v *valkeyStore) SetRemove(ctx context.Context, sets map[string][]string) error {
	var cmds [][]string
	for k, m := range sets {
		cmds = append(cmds, append([]string{"SREM", k}, m...))
		if len(cmds) >= kvBatch {
			if _, err := v.call(ctx, cmds); err != nil {
				return err
			}
			cmds = nil
		}
	}
	_, err := v.call(ctx, cmds)
	return err
}

// scanReply reads a SCAN/SSCAN reply: the next cursor and the elements.
func scanReply(r interface{}) (string, []string, error) {
	arr, ok := r.([]interface{})
	if !ok || len(arr) != 2 {
		return "", nil, fmt.Errorf("unexpected SCAN reply %T", r)
	}
	cursor, _ := arr[0].(string)
	elems, _ := arr[1].([]interface{})
	out := make([]string, 0, len(elems))
	for _, e := range elems {
		if s, ok := e.(string); ok {
			out = append(out, s)
		}
	}
	return cursor, out, nil
}

func (v *valkeyStore) SetMembers(ctx context.Context, key string, max int) ([]string, error) {
	var out []string
	cursor := "0"
	for {
		r, err := v.call(ctx, [][]string{{"SSCAN", key, cursor, "COUNT", "1000"}})
		if err != nil {
			return nil, err
		}
		next, members, err := scanReply(r[0])
		if err != nil {
			return nil, err
		}
		out = append(out, members...)
		if len(out) > max {
			return nil, fmt.Errorf("%s reaches more than %d documents", key, max)
		}
		if next == "0" {
			return out, nil
		}
		cursor = next
	}
}

// Clear unlinks every key of prefix, a SCAN page at a time.
func (v *valkeyStore) Clear(ctx context.Context, prefix string) (bool, error) {
	cursor := "0"
	for {
		r, err := v.call(ctx, [][]string{{"SCAN", cursor, "MATCH", prefix + "*", "COUNT", "1000"}})
		if err != nil {
			return true, err
		}
		next, keys, err := scanReply(r[0])
		if err != nil {
			return true, err
		}
		if err := v.Delete(ctx, keys); err != nil {
			return true, err
		}
		if next == "0" {
			return true, nil
		}
		cursor = next
	}
}

func (v *valkeyStore) Close() error {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.drop()
	return nil
}
