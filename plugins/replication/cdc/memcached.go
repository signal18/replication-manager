// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"bufio"
	"bytes"
	"context"
	"crypto/md5"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/signal18/replication-manager/plugins/replication/wire"
)

// NewMemcached is the destination of repl-mariadb-memcached-cdc: an index written as keys
// (kv.go) into one Memcached server or a cluster of memcache, its masters (target and
// target_members), each key placed on one master by consistent hashing (target_hash: ketama,
// target_vnodes points per master). The text protocol, pipelined: get for many keys, set with
// the TTL (target_ttl), delete; a reverse key's set is a value of space-separated ids changed
// with gets/cas (add when absent). No persistence is assumed: a key may be evicted. An evicted
// document is written again at its next change; an evicted reverse set misses the delete of the
// documents it held, which then stay until their TTL (so a TTL is the advice on Memcached), and
// the key cannot be listed, so the init does not clear the keys of a former init.
func NewMemcached() *KeyValue {
	k := newKeyValue("memcached", func(cfg wire.Config, _ string) (kvStore, error) {
		members := cfg.TargetMembers
		if len(members) == 0 {
			members = []wire.Endpoint{cfg.Target}
		}
		var addrs []string
		for _, m := range members {
			if m.Host == "" || m.Port == 0 {
				return nil, fmt.Errorf("the Memcached destination has a member without host or port")
			}
			addrs = append(addrs, net.JoinHostPort(m.Host, strconv.Itoa(m.Port)))
		}
		ring, err := newKetamaRing(cfg.TargetHash, addrs, cfg.TargetVnodes)
		if err != nil {
			return nil, err
		}
		s := &memcachedStore{ring: ring, conns: map[string]*mcConn{}}
		for _, a := range addrs {
			if _, err := s.conn(a); err != nil {
				return nil, fmt.Errorf("memcached %s: %w", a, err)
			}
		}
		return s, nil
	})
	k.evicts = true // no key is pinned: the schema key is evicted like any other
	return k
}

// ketamaRing is the consistent hashing of libmemcached's ketama: each member owns vnodes points
// (four per MD5 of "<addr>-<i>"), a key goes to the first point at or after the first 32 bits of
// its MD5. Adding or removing a member moves only the keys of its arcs.
type ketamaRing struct {
	points []uint32
	owner  map[uint32]string
}

// KetamaDefaultVnodes: the points of a member on the ring when target_vnodes is 0.
const KetamaDefaultVnodes = 160

func newKetamaRing(hash string, addrs []string, vnodes int) (*ketamaRing, error) {
	if h := strings.ToLower(strings.TrimSpace(hash)); h != "" && h != "ketama" {
		return nil, fmt.Errorf("target_hash %q: ketama is the consistent hashing of the Memcached destination", hash)
	}
	if vnodes <= 0 {
		vnodes = KetamaDefaultVnodes
	}
	r := &ketamaRing{owner: map[uint32]string{}}
	for _, a := range addrs {
		for i := 0; i < (vnodes+3)/4; i++ {
			d := md5.Sum([]byte(a + "-" + strconv.Itoa(i)))
			for j := 0; j < 4; j++ {
				p := binary.LittleEndian.Uint32(d[j*4:])
				if _, taken := r.owner[p]; !taken {
					r.owner[p] = a
					r.points = append(r.points, p)
				}
			}
		}
	}
	if len(r.points) == 0 {
		return nil, errors.New("the Memcached destination has no member")
	}
	sort.Slice(r.points, func(i, j int) bool { return r.points[i] < r.points[j] })
	return r, nil
}

// pick is the member of key.
func (r *ketamaRing) pick(key string) string {
	d := md5.Sum([]byte(key))
	h := binary.LittleEndian.Uint32(d[:4])
	i := sort.Search(len(r.points), func(i int) bool { return r.points[i] >= h })
	if i == len(r.points) {
		i = 0
	}
	return r.owner[r.points[i]]
}

// memcachedTimeout bounds one call (a pipeline) to one server.
const memcachedTimeout = 60 * time.Second

// memcachedMaxValue: a value read larger than this is refused (memcached's item size is 1 MiB
// by default).
const memcachedMaxValue = 64 << 20

// mcCASRetries: a reverse set changed by another writer between gets and cas is read again.
const mcCASRetries = 16

type memcachedStore struct {
	ring  *ketamaRing
	mu    sync.Mutex
	conns map[string]*mcConn
}

// mcConn is one connection to one server, its calls serialized; a failed call closes it.
type mcConn struct {
	addr string
	mu   sync.Mutex
	c    net.Conn
	r    *bufio.Reader
}

func (s *memcachedStore) conn(addr string) (*mcConn, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.conns[addr]
	if !ok {
		c = &mcConn{addr: addr}
		s.conns[addr] = c
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c, c.dial()
}

func (c *mcConn) dial() error {
	if c.c != nil {
		return nil
	}
	nc, err := net.DialTimeout("tcp", c.addr, 10*time.Second)
	if err != nil {
		return err
	}
	c.c, c.r = nc, bufio.NewReaderSize(nc, 1<<16)
	return nil
}

func (c *mcConn) drop() {
	if c.c != nil {
		c.c.Close()
	}
	c.c, c.r = nil, nil
}

// run writes req and reads its replies with read, under the connection's lock.
func (c *mcConn) run(ctx context.Context, req []byte, read func(r *bufio.Reader) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.dial(); err != nil {
		return err
	}
	c.c.SetDeadline(time.Now().Add(memcachedTimeout))
	if _, err := c.c.Write(req); err != nil {
		c.drop()
		return err
	}
	if err := read(c.r); err != nil {
		var se mcServerError
		if !errors.As(err, &se) {
			c.drop()
		}
		return err
	}
	return nil
}

// mcServerError: a CLIENT_ERROR, SERVER_ERROR or ERROR reply (the connection stays in step).
type mcServerError string

func (e mcServerError) Error() string { return "memcached: " + string(e) }

func mcLine(r *bufio.Reader) (string, error) {
	l, err := r.ReadString('\n')
	if err != nil {
		return "", err
	}
	return strings.TrimRight(l, "\r\n"), nil
}

// byServer groups keys by their member.
func (s *memcachedStore) byServer(keys []string) map[string][]string {
	out := map[string][]string{}
	for _, k := range keys {
		a := s.ring.pick(k)
		out[a] = append(out[a], k)
	}
	return out
}

// mcValue is a value read with its cas id.
type mcValue struct {
	data []byte
	cas  uint64
}

// getMany reads keys from one server ("gets": each value with its cas id).
func (s *memcachedStore) getMany(ctx context.Context, addr string, keys []string) (map[string]mcValue, error) {
	out := map[string]mcValue{}
	c, err := s.conn(addr)
	if err != nil {
		return nil, err
	}
	for start := 0; start < len(keys); start += kvBatch {
		part := keys[start:min(start+kvBatch, len(keys))]
		req := []byte("gets " + strings.Join(part, " ") + "\r\n")
		err := c.run(ctx, req, func(r *bufio.Reader) error {
			for {
				l, err := mcLine(r)
				if err != nil {
					return err
				}
				if l == "END" {
					return nil
				}
				f := strings.Fields(l)
				if len(f) < 4 || f[0] != "VALUE" {
					if strings.Contains(l, "ERROR") {
						return mcServerError(l)
					}
					return fmt.Errorf("unexpected reply %q", l)
				}
				n, err := strconv.Atoi(f[3])
				if err != nil || n < 0 || n > memcachedMaxValue {
					return fmt.Errorf("bad value length in %q", l)
				}
				var cas uint64
				if len(f) >= 5 {
					cas, _ = strconv.ParseUint(f[4], 10, 64)
				}
				buf := make([]byte, n+2)
				if _, err := io.ReadFull(r, buf); err != nil {
					return err
				}
				out[f[1]] = mcValue{data: buf[:n], cas: cas}
			}
		})
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (s *memcachedStore) Get(ctx context.Context, keys []string) (map[string][]byte, error) {
	out := map[string][]byte{}
	for addr, ks := range s.byServer(keys) {
		got, err := s.getMany(ctx, addr, ks)
		if err != nil {
			return nil, err
		}
		for k, v := range got {
			out[k] = v.data
		}
	}
	return out, nil
}

// store sends one storage command per item to one server and checks each reply; verb set or
// add (cas carries the cas id); the result per key: "STORED", "NOT_STORED", "EXISTS", "NOT_FOUND".
func (s *memcachedStore) store(ctx context.Context, addr, verb string, keys []string, vals [][]byte, cas []uint64, ttl int) (map[string]string, error) {
	c, err := s.conn(addr)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for start := 0; start < len(keys); start += kvBatch {
		end := min(start+kvBatch, len(keys))
		var req bytes.Buffer
		for i := start; i < end; i++ {
			fmt.Fprintf(&req, "%s %s 0 %d %d", verb, keys[i], ttl, len(vals[i]))
			if verb == "cas" {
				fmt.Fprintf(&req, " %d", cas[i])
			}
			req.WriteString("\r\n")
			req.Write(vals[i])
			req.WriteString("\r\n")
		}
		err := c.run(ctx, req.Bytes(), func(r *bufio.Reader) error {
			var first error
			for i := start; i < end; i++ {
				l, err := mcLine(r)
				if err != nil {
					return err
				}
				switch l {
				case "STORED", "NOT_STORED", "EXISTS", "NOT_FOUND":
					out[keys[i]] = l
				default:
					if first == nil {
						first = mcServerError(l + " (" + verb + " " + keys[i] + ")")
					}
				}
			}
			return first
		})
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (s *memcachedStore) Set(ctx context.Context, items map[string][]byte, ttl int) error {
	keys := make([]string, 0, len(items))
	for k := range items {
		keys = append(keys, k)
	}
	for addr, ks := range s.byServer(keys) {
		vals := make([][]byte, len(ks))
		for i, k := range ks {
			vals[i] = items[k]
		}
		if _, err := s.store(ctx, addr, "set", ks, vals, nil, ttl); err != nil {
			return err
		}
	}
	return nil
}

func (s *memcachedStore) Delete(ctx context.Context, keys []string) error {
	for addr, ks := range s.byServer(keys) {
		c, err := s.conn(addr)
		if err != nil {
			return err
		}
		for start := 0; start < len(ks); start += kvBatch {
			part := ks[start:min(start+kvBatch, len(ks))]
			var req bytes.Buffer
			for _, k := range part {
				req.WriteString("delete " + k + "\r\n")
			}
			err := c.run(ctx, req.Bytes(), func(r *bufio.Reader) error {
				for range part {
					l, err := mcLine(r)
					if err != nil {
						return err
					}
					if l != "DELETED" && l != "NOT_FOUND" {
						return mcServerError(l)
					}
				}
				return nil
			})
			if err != nil {
				return err
			}
		}
	}
	return nil
}

// changeSets applies change to the member list of each set, with gets then cas (add when the set
// is absent), again for the sets another writer changed in between.
func (s *memcachedStore) changeSets(ctx context.Context, sets map[string][]string, ttl int, change func(old []string, delta []string) []string) error {
	todo := sets
	for attempt := 0; len(todo) > 0; attempt++ {
		if attempt >= mcCASRetries {
			return fmt.Errorf("%d reverse sets kept changing under %d attempts", len(todo), mcCASRetries)
		}
		keys := make([]string, 0, len(todo))
		for k := range todo {
			keys = append(keys, k)
		}
		next := map[string][]string{}
		for addr, ks := range s.byServer(keys) {
			cur, err := s.getMany(ctx, addr, ks)
			if err != nil {
				return err
			}
			var addKeys, casKeys, delKeys []string
			var addVals, casVals [][]byte
			var casIDs []uint64
			for _, k := range ks {
				v, exists := cur[k]
				var old []string
				if exists {
					old = strings.Fields(string(v.data))
				}
				members := change(old, todo[k])
				switch {
				case len(members) == 0 && exists:
					delKeys = append(delKeys, k)
				case len(members) == 0:
				case exists:
					casKeys, casVals, casIDs = append(casKeys, k), append(casVals, []byte(strings.Join(members, " "))), append(casIDs, v.cas)
				default:
					addKeys, addVals = append(addKeys, k), append(addVals, []byte(strings.Join(members, " ")))
				}
			}
			for verb, kv := range map[string]struct {
				keys []string
				vals [][]byte
			}{"add": {addKeys, addVals}, "cas": {casKeys, casVals}} {
				if len(kv.keys) == 0 {
					continue
				}
				res, err := s.store(ctx, addr, verb, kv.keys, kv.vals, casIDs, ttl)
				if err != nil {
					return err
				}
				for _, k := range kv.keys {
					if res[k] != "STORED" {
						next[k] = todo[k] // changed or created in between: read again
					}
				}
			}
			// an emptied set is deleted (a race with an add only costs a lost member, checked
			// against its document before any delete)
			if err := s.Delete(ctx, delKeys); err != nil {
				return err
			}
		}
		todo = next
	}
	return nil
}

func (s *memcachedStore) SetAdd(ctx context.Context, sets map[string][]string, ttl int) error {
	return s.changeSets(ctx, sets, ttl, func(old, add []string) []string {
		seen := map[string]bool{}
		out := make([]string, 0, len(old)+len(add))
		for _, m := range append(old, add...) {
			if !seen[m] {
				seen[m] = true
				out = append(out, m)
			}
		}
		return out
	})
}

func (s *memcachedStore) SetRemove(ctx context.Context, sets map[string][]string) error {
	return s.changeSets(ctx, sets, 0, func(old, rm []string) []string {
		drop := map[string]bool{}
		for _, m := range rm {
			drop[m] = true
		}
		out := make([]string, 0, len(old))
		for _, m := range old {
			if !drop[m] {
				out = append(out, m)
			}
		}
		return out
	})
}

func (s *memcachedStore) SetMembers(ctx context.Context, key string, max int) ([]string, error) {
	got, err := s.getMany(ctx, s.ring.pick(key), []string{key})
	if err != nil {
		return nil, err
	}
	m := strings.Fields(string(got[key].data))
	if len(m) > max {
		return nil, fmt.Errorf("%s reaches more than %d documents", key, max)
	}
	return m, nil
}

// Clear: Memcached cannot list its keys; the keys of a former init stay until they expire or
// are overwritten (flush_all would empty every other user of the servers).
func (s *memcachedStore) Clear(context.Context, string) (bool, error) { return false, nil }

func (s *memcachedStore) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range s.conns {
		c.mu.Lock()
		c.drop()
		c.mu.Unlock()
	}
	return nil
}
