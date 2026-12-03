// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/signal18/replication-manager/cluster/replplugin/wire"
)

// NewElasticsearch is the destination of repl-mariadb-elasticsearch-cdc: an index written into an
// Elasticsearch app, one document per row, its _id the index's document id, its fields the row's
// columns (target_format columns: the JSON codec's object), through the KeyValue destination (kv.go,
// T2: the same deletes by source key, collision checks and re-init) over an esStore:
//   - the documents in the Elasticsearch index target_name ("" the slave table, lowercased),
//     written by the _bulk API (index, delete), read by _mget (real time, no refresh needed);
//   - the destination's own records (the index's description, the reverse sets of the joined keys)
//     in <index>-rm-meta, mapped with dynamic false (none of its fields indexed), a set a document
//     {"m": [ids]} changed by a painless script in a _bulk update.
//
// HTTP on the app's port (9200), basic authentication as elastic with the target password (the
// app's ELASTIC_PASSWORD secret, given by replication-manager in the plugin's environment, never
// logged). Plain HTTP: the app template keeps TLS off on its HTTP layer, inside the cluster network.
func NewElasticsearch() *KeyValue {
	return newKeyValue("elasticsearch", func(cfg wire.Config, password string) (kvStore, error) {
		if cfg.Target.Host == "" || cfg.Target.Port == 0 {
			return nil, fmt.Errorf("the Elasticsearch destination has no target (target-app)")
		}
		user := cfg.Target.User
		if user == "" {
			user = "elastic"
		}
		e := &esStore{
			base:     "http://" + net.JoinHostPort(cfg.Target.Host, strconv.Itoa(cfg.Target.Port)),
			user:     user,
			password: password,
			name:     strings.ToLower(cfg.TargetName),
			hc:       &http.Client{Timeout: esTimeout},
		}
		if err := e.ping(context.Background()); err != nil {
			return nil, err
		}
		return e, nil
	})
}

// esTimeout bounds one HTTP call (a bulk of up to kvBatch actions); esMaxBody one response read.
const (
	esTimeout = 60 * time.Second
	esMaxBody = 64 << 20
)

type esStore struct {
	base, user, password string
	name                 string // target_name, "" the table's
	hc                   *http.Client
}

// index is the Elasticsearch index of a store key's table, meta its records' index.
func (e *esStore) index(table string) string {
	if e.name != "" {
		return e.name
	}
	return strings.ToLower(table)
}

func (e *esStore) meta(table string) string { return e.index(table) + "-rm-meta" }

// locate maps a kvStore key to (index, _id): <table>:<id> to the documents' index, <table>:_schema
// and <table>:_sk:<md5> to the meta index.
func (e *esStore) locate(key string) (string, string) {
	i := strings.IndexByte(key, ':')
	if i < 0 {
		return e.index(key), key
	}
	table, rest := key[:i], key[i+1:]
	if strings.HasPrefix(rest, "_") {
		return e.meta(table), rest
	}
	return e.index(table), rest
}

// do sends one request; a status other than ok (and 404 when allow404) is an error with the
// server's reason (never the request: it may carry a document).
func (e *esStore) do(ctx context.Context, method, path, ctype string, body []byte, ok ...int) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, e.base+path, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	if ctype != "" {
		req.Header.Set("Content-Type", ctype)
	}
	if e.password != "" {
		req.SetBasicAuth(e.user, e.password)
	}
	resp, err := e.hc.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("%s %s: %w", method, strings.SplitN(path, "?", 2)[0], err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, esMaxBody))
	if err != nil {
		return resp.StatusCode, nil, err
	}
	if resp.StatusCode == http.StatusUnauthorized {
		return resp.StatusCode, nil, fmt.Errorf("authentication refused by Elasticsearch (check the app's ELASTIC_PASSWORD)")
	}
	good := resp.StatusCode/100 == 2
	for _, s := range ok {
		good = good || resp.StatusCode == s
	}
	if !good {
		return resp.StatusCode, b, fmt.Errorf("%s %s: %d %s", method, strings.SplitN(path, "?", 2)[0], resp.StatusCode, esReason(b))
	}
	return resp.StatusCode, b, nil
}

// esReason is the reason of an error response, bounded.
func esReason(b []byte) string {
	var r struct {
		Error struct {
			Type   string `json:"type"`
			Reason string `json:"reason"`
		} `json:"error"`
	}
	if json.Unmarshal(b, &r) == nil && r.Error.Type != "" {
		return r.Error.Type + ": " + r.Error.Reason
	}
	if len(b) > 300 {
		b = b[:300]
	}
	return string(b)
}

func (e *esStore) ping(ctx context.Context) error {
	_, _, err := e.do(ctx, http.MethodGet, "/", "", nil)
	return err
}

// Get is _mget over every key's index.
func (e *esStore) Get(ctx context.Context, keys []string) (map[string][]byte, error) {
	out := map[string][]byte{}
	if len(keys) == 0 {
		return out, nil
	}
	type doc struct {
		Index string `json:"_index"`
		ID    string `json:"_id"`
	}
	req := struct {
		Docs []doc `json:"docs"`
	}{}
	for _, k := range keys {
		i, id := e.locate(k)
		req.Docs = append(req.Docs, doc{i, id})
	}
	body, _ := json.Marshal(req)
	_, b, err := e.do(ctx, http.MethodPost, "/_mget", "application/json", body)
	if err != nil {
		return nil, err
	}
	var resp struct {
		Docs []struct {
			Found  bool            `json:"found"`
			Source json.RawMessage `json:"_source"`
			Error  json.RawMessage `json:"error"`
		} `json:"docs"`
	}
	if err := json.Unmarshal(b, &resp); err != nil {
		return nil, fmt.Errorf("_mget: %w", err)
	}
	for i, d := range resp.Docs {
		if i >= len(keys) || !d.Found {
			continue // an index not made yet answers an error per doc: absent
		}
		src := []byte(d.Source)
		if _, id := e.locate(keys[i]); id == "_schema" {
			// the description is kept as {"v": <its JSON>}
			var w struct {
				V json.RawMessage `json:"v"`
			}
			if json.Unmarshal(src, &w) == nil {
				src = w.V
			}
		}
		out[keys[i]] = src
	}
	return out, nil
}

// bulk sends NDJSON actions and fails on the first item in error (a 404 of a delete, or of any
// action when ignore404, excepted).
func (e *esStore) bulk(ctx context.Context, nd []byte, ignore404 bool) error {
	if len(nd) == 0 {
		return nil
	}
	_, b, err := e.do(ctx, http.MethodPost, "/_bulk", "application/x-ndjson", nd)
	if err != nil {
		return err
	}
	var resp struct {
		Errors bool `json:"errors"`
		Items  []map[string]struct {
			Status int             `json:"status"`
			Error  json.RawMessage `json:"error"`
		} `json:"items"`
	}
	if err := json.Unmarshal(b, &resp); err != nil {
		return fmt.Errorf("_bulk: %w", err)
	}
	if !resp.Errors {
		return nil
	}
	for _, it := range resp.Items {
		for op, r := range it {
			if r.Status == 404 && (op == "delete" || ignore404) {
				continue
			}
			if r.Status/100 != 2 {
				return fmt.Errorf("_bulk %s: %d %s", op, r.Status, esReason([]byte(`{"error":`+string(r.Error)+`}`)))
			}
		}
	}
	return nil
}

func esAction(op, index, id string) []byte {
	b, _ := json.Marshal(map[string]map[string]string{op: {"_index": index, "_id": id}})
	return append(b, '\n')
}

// Set indexes each item (a document, or the description wrapped as {"v": ...}); Elasticsearch has
// no per-document TTL: target_ttl is refused for it (config).
func (e *esStore) Set(ctx context.Context, items map[string][]byte, _ int) error {
	var nd []byte
	for k, v := range items {
		i, id := e.locate(k)
		nd = append(nd, esAction("index", i, id)...)
		if id == "_schema" {
			v = append(append([]byte(`{"v":`), v...), '}')
		}
		nd = append(nd, v...)
		nd = append(nd, '\n')
	}
	return e.bulk(ctx, nd, false)
}

func (e *esStore) Delete(ctx context.Context, keys []string) error {
	var nd []byte
	for _, k := range keys {
		i, id := e.locate(k)
		nd = append(nd, esAction("delete", i, id)...)
	}
	return e.bulk(ctx, nd, true)
}

const (
	esSetAdd    = `Set s = new HashSet(ctx._source.m); s.addAll(params.m); ctx._source.m = new ArrayList(s);`
	esSetRemove = `ctx._source.m.removeAll(params.m); if (ctx._source.m.isEmpty()) { ctx.op = 'delete' }`
)

func (e *esStore) setScript(ctx context.Context, sets map[string][]string, script string, upsert bool) error {
	var nd []byte
	for k, members := range sets {
		i, id := e.locate(k)
		// parallel init workers add to one set at once: Elasticsearch retries the script on a
		// version conflict
		a, _ := json.Marshal(map[string]map[string]interface{}{"update": {"_index": i, "_id": id, "retry_on_conflict": 20}})
		nd = append(nd, append(a, '\n')...)
		body := map[string]interface{}{"script": map[string]interface{}{"lang": "painless", "source": script, "params": map[string]interface{}{"m": members}}}
		if upsert {
			body["upsert"] = map[string]interface{}{"m": members}
		}
		b, _ := json.Marshal(body)
		nd = append(nd, b...)
		nd = append(nd, '\n')
	}
	return e.bulk(ctx, nd, !upsert)
}

func (e *esStore) SetAdd(ctx context.Context, sets map[string][]string, _ int) error {
	return e.setScript(ctx, sets, esSetAdd, true)
}

func (e *esStore) SetRemove(ctx context.Context, sets map[string][]string) error {
	return e.setScript(ctx, sets, esSetRemove, false)
}

func (e *esStore) SetMembers(ctx context.Context, key string, max int) ([]string, error) {
	got, err := e.Get(ctx, []string{key})
	if err != nil {
		return nil, err
	}
	b, ok := got[key]
	if !ok {
		return nil, nil
	}
	var d struct {
		M []string `json:"m"`
	}
	if err := json.Unmarshal(b, &d); err != nil {
		return nil, fmt.Errorf("set %s: %w", key, err)
	}
	if len(d.M) > max {
		return nil, fmt.Errorf("set %s: more than %d members", key, max)
	}
	return d.M, nil
}

// Clear drops the documents' index and the meta index of the table (prefix "<table>:") and makes
// them again: the meta index with dynamic false, the documents' index with its replicas following
// the nodes (auto_expand_replicas 0-1: green on a single node, one replica when there are two).
func (e *esStore) Clear(ctx context.Context, prefix string) (bool, error) {
	table := strings.TrimSuffix(prefix, ":")
	for _, i := range []string{e.index(table), e.meta(table)} {
		if _, _, err := e.do(ctx, http.MethodDelete, "/"+url.PathEscape(i), "", nil, http.StatusNotFound); err != nil {
			return false, err
		}
	}
	settings := `{"settings":{"index":{"auto_expand_replicas":"0-1"}}}`
	if _, _, err := e.do(ctx, http.MethodPut, "/"+url.PathEscape(e.index(table)), "application/json", []byte(settings)); err != nil {
		return false, err
	}
	meta := `{"settings":{"index":{"auto_expand_replicas":"0-1"}},"mappings":{"dynamic":false}}`
	if _, _, err := e.do(ctx, http.MethodPut, "/"+url.PathEscape(e.meta(table)), "application/json", []byte(meta)); err != nil {
		return false, err
	}
	return true, nil
}

func (e *esStore) Close() error {
	e.hc.CloseIdleConnections()
	return nil
}
