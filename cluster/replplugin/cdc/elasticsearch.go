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
	"sync"
	"time"

	"github.com/signal18/replication-manager/cluster/replplugin/wire"
)

// NewElasticsearch is the destination of repl-mariadb-elasticsearch-cdc: an index written into an
// Elasticsearch app, one document per row, its _id the index's document id, its fields the row's
// columns (target_format columns: the JSON codec's object), through the KeyValue destination (kv.go,
// T2: the same deletes by source key, collision checks and re-init) over an esStore:
//   - the documents in the Elasticsearch index target_name ("" the slave table, lowercased),
//     written by the _bulk API (index, delete), read by _mget (real time, no refresh needed);
//   - the destination's own records (the index's description) in <index>-rm-meta, mapped with
//     dynamic false (none of its fields indexed);
//   - no reverse set of the joined keys: the documents a changed key reaches are found by a search
//     on their fields (kvSearcher, Reach), as Manticore's DELETE ... WHERE does. An index written
//     before kept its sets in the meta index; they are no longer read nor written;
//   - the fields typed from the columns' MariaDB types at the init (kvMapper): integers long,
//     decimals and floats double, datetime and date date, strings keyword (an exact match, a terms
//     aggregation) with a .text full-text subfield;
//   - an init written without the id lookup in 10,000-document _bulk calls, refresh off and no
//     replica during the load, the count checked at its end (kvIniter, kvBatcher).
//
// HTTP on the app's port (9200), basic authentication as elastic with the target password (the
// app's ELASTIC_PASSWORD secret, given by replication-manager in the plugin's environment, never
// logged). Plain HTTP: the app template keeps TLS off on its HTTP layer, inside the cluster network.
func NewElasticsearch() *KeyValue {
	kv := newKeyValue("elasticsearch", func(cfg wire.Config, password string) (kvStore, error) {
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
			ddl:      esOptionsOf(cfg.TargetTags),
		}
		if err := e.ping(context.Background()); err != nil {
			return nil, err
		}
		return e, nil
	})
	kv.ddl = func(tags []string) string { return esOptionsOf(tags).signature() }
	return kv
}

// The Elasticsearch DDL tags (prov-elasticsearch-tags, CONFIGURATOR_TYPES.md step 3), applied to the
// documents' index of a new version: nosource (synthetic _source, index.mapping.source.mode: the
// document rebuilt from doc values, never stored; the CDC still reads its documents back),
// keywordonly (strings keyword only, no full-text subfield), noindexnumerics (numeric fields not
// indexed, their doc values kept: aggregations and sorts work, a range filter reads the doc values;
// the partition column and the key columns stay indexed, filterColumnsOf), bestcompression
// (index.codec best_compression).
const (
	ESTagNoSource        = "nosource"
	ESTagKeywordOnly     = "keywordonly"
	ESTagNoIndexNumerics = "noindexnumerics"
	ESTagBestCompression = "bestcompression"
)

type esOptions struct {
	synthetic, keywordOnly, noIndexNumerics, bestCompression bool
}

func esOptionsOf(tags []string) esOptions {
	return esOptions{
		synthetic:       hasTag(tags, ESTagNoSource),
		keywordOnly:     hasTag(tags, ESTagKeywordOnly),
		noIndexNumerics: hasTag(tags, ESTagNoIndexNumerics),
		bestCompression: hasTag(tags, ESTagBestCompression),
	}
}

func (o esOptions) signature() string {
	v := func(on bool, yes, no string) string {
		if on {
			return yes
		}
		return no
	}
	return ddlSigOf(v(o.synthetic, "source=synthetic", "source=stored"), v(o.keywordOnly, "strings=keyword", "strings=keyword+text"),
		v(o.noIndexNumerics, "numerics=doc_values", "numerics=indexed"), v(o.bestCompression, "codec=best_compression", "codec=default"))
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
	ddl                  esOptions // the target's DDL tags

	mu sync.Mutex
	// fields: what the store knows of each documents' index's fields (set by Map, or read from
	// its mapping once after a restart)
	fields map[string]*esFields
}

// esFields: the fields of an index whose exact value is their .keyword subfield (text), the
// DECIMAL columns stored as integers scaled by 10^scale, and the rows up to which a sum of them
// stays exact (maxRows, 0 no bound).
type esFields struct {
	text    map[string]bool
	scale   map[string]int
	maxRows int64
}

// esWriteBatch: the documents of one _bulk (Elasticsearch's own guidance: 5-15 MB per bulk; a
// 14-column row is about 250 bytes). esPage: the hits of one search page.
const (
	esWriteBatch = 10000
	esPage       = 10000
)

// WriteBatch is kvBatcher.
func (e *esStore) WriteBatch() int { return esWriteBatch }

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
		if ix, id := e.locate(keys[i]); id != "_schema" && !strings.HasSuffix(ix, "-rm-meta") {
			f, err := e.fieldsOf(ctx, ix)
			if err != nil {
				return nil, err
			}
			if len(f.scale) > 0 {
				if src, err = esScaleDoc(src, f.scale, true); err != nil {
					return nil, fmt.Errorf("document %s: %w", keys[i], err)
				}
			}
		}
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
		} else if !strings.HasSuffix(i, "-rm-meta") {
			f, err := e.fieldsOf(ctx, i)
			if err != nil {
				return err
			}
			if len(f.scale) > 0 {
				if v, err = esScaleDoc(v, f.scale, false); err != nil {
					return fmt.Errorf("document %s: %w", id, err)
				}
			}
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
	index := map[string]interface{}{"auto_expand_replicas": "0-1", "number_of_shards": e.shards(ctx)}
	if e.ddl.bestCompression {
		index["codec"] = "best_compression"
	}
	if e.ddl.synthetic {
		index["mapping.source.mode"] = "synthetic"
	}
	settings, _ := json.Marshal(map[string]interface{}{"settings": map[string]interface{}{"index": index}})
	if _, _, err := e.do(ctx, http.MethodPut, "/"+url.PathEscape(e.index(table)), "application/json", settings); err != nil {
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

// esReachQuery: the documents holding vals in fields (a NULL: no value).
func esReachQuery(fields, vals []string) map[string]interface{} {
	var filter, mustNot []interface{}
	for i, f := range fields {
		if vals[i] == kvNull {
			mustNot = append(mustNot, map[string]interface{}{"exists": map[string]string{"field": f}})
			continue
		}
		filter = append(filter, map[string]interface{}{"term": map[string]interface{}{f: vals[i]}})
	}
	b := map[string]interface{}{"filter": filter}
	if len(mustNot) > 0 {
		b["must_not"] = mustNot
	}
	return map[string]interface{}{"bool": b}
}

type esHits struct {
	Hits struct {
		Total struct {
			Value    int64  `json:"value"`
			Relation string `json:"relation"`
		} `json:"total"`
		Hits []struct {
			ID   string        `json:"_id"`
			Sort []interface{} `json:"sort"`
		} `json:"hits"`
	} `json:"hits"`
	Error json.RawMessage `json:"error"`
}

// Reach is kvSearcher: one refresh (the writes of the apply before visible), one _msearch of the
// keys, a key past one page read whole by a point in time.
func (e *esStore) Reach(ctx context.Context, table string, cols []string, vals [][]string, max int) ([][]uint64, error) {
	out := make([][]uint64, len(vals))
	if len(vals) == 0 {
		return out, nil
	}
	idx := e.index(table)
	f, err := e.fieldsOf(ctx, idx)
	if err != nil {
		return nil, err
	}
	fields := make([]string, len(cols))
	for i, c := range cols {
		fields[i] = c
		if f.text[c] {
			fields[i] += ".keyword"
		}
	}
	// a DECIMAL key is held scaled: its term too
	for _, c := range cols {
		if _, ok := f.scale[c]; ok {
			scaled := make([][]string, len(vals))
			for i, v := range vals {
				scaled[i] = append([]string(nil), v...)
				for j, cc := range cols {
					if sc, ok := f.scale[cc]; ok && v[j] != kvNull {
						t, err := esScaleNumber(v[j], sc, false)
						if err != nil {
							return nil, err
						}
						scaled[i][j] = t
					}
				}
			}
			vals = scaled
			break
		}
	}
	if _, _, err := e.do(ctx, http.MethodPost, "/"+url.PathEscape(idx)+"/_refresh", "", nil); err != nil {
		return nil, err
	}
	head, _ := json.Marshal(map[string]string{"index": idx})
	for start := 0; start < len(vals); start += 100 {
		part := vals[start:min(start+100, len(vals))]
		var nd []byte
		for _, v := range part {
			q, _ := json.Marshal(map[string]interface{}{"size": esPage, "_source": false, "track_total_hits": true, "query": esReachQuery(fields, v)})
			nd = append(append(append(nd, head...), '\n'), append(q, '\n')...)
		}
		_, b, err := e.do(ctx, http.MethodPost, "/_msearch", "application/x-ndjson", nd)
		if err != nil {
			return nil, err
		}
		var resp struct {
			Responses []esHits `json:"responses"`
		}
		if err := json.Unmarshal(b, &resp); err != nil {
			return nil, fmt.Errorf("_msearch: %w", err)
		}
		if len(resp.Responses) != len(part) {
			return nil, fmt.Errorf("_msearch: %d answers for %d keys", len(resp.Responses), len(part))
		}
		for i, r := range resp.Responses {
			if len(r.Error) > 0 {
				return nil, fmt.Errorf("_msearch: %s", esReason([]byte(`{"error":`+string(r.Error)+`}`)))
			}
			if r.Hits.Total.Value > int64(max) {
				return nil, fmt.Errorf("a key reaches more than %d documents", max)
			}
			if int64(len(r.Hits.Hits)) < r.Hits.Total.Value {
				ids, err := e.reachAll(ctx, idx, esReachQuery(fields, part[i]), max)
				if err != nil {
					return nil, err
				}
				out[start+i] = ids
				continue
			}
			for _, h := range r.Hits.Hits {
				if id, err := strconv.ParseUint(h.ID, 10, 64); err == nil {
					out[start+i] = append(out[start+i], id)
				}
			}
		}
	}
	return out, nil
}

// reachAll reads every document of query by pages of a point in time.
func (e *esStore) reachAll(ctx context.Context, idx string, query map[string]interface{}, max int) ([]uint64, error) {
	_, b, err := e.do(ctx, http.MethodPost, "/"+url.PathEscape(idx)+"/_pit?keep_alive=1m", "", nil)
	if err != nil {
		return nil, err
	}
	var pit struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(b, &pit); err != nil || pit.ID == "" {
		return nil, fmt.Errorf("point in time of %s: %v", idx, err)
	}
	defer func() {
		body, _ := json.Marshal(map[string]string{"id": pit.ID})
		e.do(context.Background(), http.MethodDelete, "/_pit", "application/json", body, http.StatusNotFound)
	}()
	var ids []uint64
	var after []interface{}
	for {
		req := map[string]interface{}{"size": esPage, "_source": false, "query": query, "pit": map[string]string{"id": pit.ID, "keep_alive": "1m"}, "sort": []interface{}{map[string]string{"_shard_doc": "asc"}}}
		if after != nil {
			req["search_after"] = after
		}
		body, _ := json.Marshal(req)
		_, b, err := e.do(ctx, http.MethodPost, "/_search", "application/json", body)
		if err != nil {
			return nil, err
		}
		var r esHits
		if err := json.Unmarshal(b, &r); err != nil {
			return nil, fmt.Errorf("_search: %w", err)
		}
		for _, h := range r.Hits.Hits {
			if id, err := strconv.ParseUint(h.ID, 10, 64); err == nil {
				ids = append(ids, id)
			}
		}
		if len(ids) > max {
			return nil, fmt.Errorf("a key reaches more than %d documents", max)
		}
		if len(r.Hits.Hits) < esPage {
			return ids, nil
		}
		after = r.Hits.Hits[len(r.Hits.Hits)-1].Sort
	}
}

// InitStart is kvIniter: no refresh and no replica while the init loads (Elasticsearch's own
// guidance for a bulk load); InitEnd gives them back (refresh every second, replicas following the
// nodes) and refreshes once.
func (e *esStore) InitStart(ctx context.Context, table string) error {
	_, _, err := e.do(ctx, http.MethodPut, "/"+url.PathEscape(e.index(table))+"/_settings", "application/json",
		[]byte(`{"index":{"refresh_interval":"-1","auto_expand_replicas":"false","number_of_replicas":0}}`))
	return err
}

func (e *esStore) InitEnd(ctx context.Context, table string, rows int64) error {
	f, err := e.fieldsOf(ctx, e.index(table))
	if err != nil {
		return err
	}
	if f.maxRows > 0 && rows > f.maxRows {
		return fmt.Errorf("%d rows: a sum of a DECIMAL column of %s may pass 2^53 and lose its exactness past %d rows (its precision): not exact", rows, table, f.maxRows)
	}
	idx := "/" + url.PathEscape(e.index(table))
	if _, _, err := e.do(ctx, http.MethodPut, idx+"/_settings", "application/json",
		[]byte(`{"index":{"refresh_interval":null,"auto_expand_replicas":"0-1"}}`)); err != nil {
		return err
	}
	_, _, err = e.do(ctx, http.MethodPost, idx+"/_refresh", "", nil)
	return err
}

// Count is kvIniter: the documents of the index (refreshed).
func (e *esStore) Count(ctx context.Context, table string) (int64, error) {
	idx := "/" + url.PathEscape(e.index(table))
	if _, _, err := e.do(ctx, http.MethodPost, idx+"/_refresh", "", nil); err != nil {
		return 0, err
	}
	_, b, err := e.do(ctx, http.MethodGet, idx+"/_count", "", nil)
	if err != nil {
		return 0, err
	}
	var c struct {
		Count int64 `json:"count"`
	}
	if err := json.Unmarshal(b, &c); err != nil {
		return 0, fmt.Errorf("_count: %w", err)
	}
	return c.Count, nil
}

// esMaxShards bounds the primary shards of an index.
const esMaxShards = 32

// shards is the primary shards of a documents' index: the processors of the busiest data node
// (its allocated_processors, the app's cores), between 1 and esMaxShards. An aggregation runs one
// thread per shard (a composite aggregation never splits within one): with one shard the 212M-row
// bench's cubes used under 2 of the app's 16 cores. 1 when the nodes cannot be read.
func (e *esStore) shards(ctx context.Context) int {
	_, b, err := e.do(ctx, http.MethodGet, "/_nodes/data:true/os?filter_path=nodes.*.os.allocated_processors", "", nil)
	if err != nil {
		return 1
	}
	return esShardsOf(b)
}

func esShardsOf(b []byte) int {
	var r struct {
		Nodes map[string]struct {
			OS struct {
				Allocated int `json:"allocated_processors"`
			} `json:"os"`
		} `json:"nodes"`
	}
	if json.Unmarshal(b, &r) != nil {
		return 1
	}
	n := 1
	for _, v := range r.Nodes {
		n = max(n, v.OS.Allocated)
	}
	return min(n, esMaxShards)
}

// esExact is 2^53: every integer up to it is a double, so a sum of integers that stays under it,
// as Elasticsearch's sum aggregation computes it (in double), is exact.
const esExact = int64(1) << 53

// esFieldType is the mapping of a column of MariaDB type t, whether its exact value is a .keyword
// subfield (a text field), and for a DECIMAL(p,s) its scale and its largest scaled value
// (10^p - 1): the value is stored as the integer value x 10^s in a long, so a sum of it is an
// exact integer while under 2^53 (a double or a scaled_float would sum in binary fractions and
// drift by cents over millions of rows). A DECIMAL whose one value cannot be exact (p > 15) is an
// error: the index is refused rather than summed approximately.
func esFieldType(t string) (map[string]interface{}, bool, int, int64, error) {
	return esFieldTypeWith(t, esOptions{}, false)
}

// esFieldTypeWith is esFieldType with the DDL tags: keyword-only strings, numerics not indexed
// unless keep (a column a reader filters on).
func esFieldTypeWith(t string, o esOptions, keep bool) (map[string]interface{}, bool, int, int64, error) {
	m, kw, sc, maxv, err := esFieldTypeDefault(t)
	if err != nil {
		return m, kw, sc, maxv, err
	}
	switch m["type"] {
	case "keyword":
		if o.keywordOnly {
			m = map[string]interface{}{"type": "keyword"}
		}
	case "text":
		if o.keywordOnly {
			m, kw = map[string]interface{}{"type": "keyword", "ignore_above": 8191}, false
		}
	case "long", "unsigned_long", "double":
		if o.noIndexNumerics && !keep {
			m["index"] = false
		}
	}
	return m, kw, sc, maxv, nil
}

// esFieldTypeDefault is the mapping without tags (esFieldType's).
func esFieldTypeDefault(t string) (map[string]interface{}, bool, int, int64, error) {
	l := strings.ToLower(strings.TrimSpace(t))
	base := l
	if i := strings.IndexAny(base, "( "); i >= 0 {
		base = base[:i]
	}
	switch base {
	case "tinyint", "smallint", "mediumint", "int", "integer", "bigint":
		if base == "bigint" && strings.Contains(l, "unsigned") {
			return map[string]interface{}{"type": "unsigned_long"}, false, 0, 0, nil
		}
		return map[string]interface{}{"type": "long"}, false, 0, 0, nil
	case "decimal", "numeric", "dec", "fixed":
		p, sc := 10, 0
		if i := strings.IndexByte(l, '('); i >= 0 {
			args := strings.SplitN(strings.TrimSuffix(strings.SplitN(l[i+1:], ")", 2)[0], " "), ",", 2)
			if v, err := strconv.Atoi(strings.TrimSpace(args[0])); err == nil {
				p = v
			}
			if len(args) == 2 {
				if v, err := strconv.Atoi(strings.TrimSpace(args[1])); err == nil {
					sc = v
				}
			}
		}
		if p > 15 {
			return nil, false, 0, 0, fmt.Errorf("%s: Elasticsearch sums in double, exact for integers up to 2^53: a DECIMAL of more than 15 digits cannot be summed exactly", t)
		}
		maxv := int64(1)
		for i := 0; i < p; i++ {
			maxv *= 10
		}
		return map[string]interface{}{"type": "long"}, false, sc, maxv - 1, nil
	case "float", "double", "real":
		return map[string]interface{}{"type": "double"}, false, 0, 0, nil
	case "datetime", "timestamp":
		// a zero date or one out of the format is kept in _source, not indexed
		return map[string]interface{}{"type": "date", "format": "yyyy-MM-dd HH:mm:ss||yyyy-MM-dd HH:mm:ss.SSSSSS||yyyy-MM-dd HH:mm:ss.SSS||yyyy-MM-dd", "ignore_malformed": true}, false, 0, 0, nil
	case "date":
		return map[string]interface{}{"type": "date", "format": "yyyy-MM-dd", "ignore_malformed": true}, false, 0, 0, nil
	case "char", "varchar", "enum", "set", "binary", "varbinary", "time", "year", "bit", "uuid", "inet4", "inet6":
		return map[string]interface{}{"type": "keyword", "fields": map[string]interface{}{"text": map[string]string{"type": "text"}}}, false, 0, 0, nil
	}
	// text, blob, json, geometry: full text, the exact value up to 8191 characters
	return map[string]interface{}{"type": "text", "fields": map[string]interface{}{"keyword": map[string]interface{}{"type": "keyword", "ignore_above": 8191}}}, true, 0, 0, nil
}

// esMeta is the mapping's _meta the store writes: the scaled DECIMAL columns (so a reader knows
// ol_amount 123456 is 1234.56) and the rows up to which their sums stay exact.
type esMeta struct {
	ScaledDecimals map[string]int `json:"scaled_decimals,omitempty"`
	MaxExactRows   int64          `json:"max_exact_rows,omitempty"`
}

// Map is kvMapper: the documents' index typed from the columns (made by Clear just before, empty).
func (e *esStore) Map(ctx context.Context, table string, cols, types []string, keep map[string]bool) error {
	props := map[string]interface{}{}
	f := &esFields{text: map[string]bool{}, scale: map[string]int{}}
	for i, c := range cols {
		t := ""
		if i < len(types) {
			t = types[i]
		}
		m, kw, sc, maxv, err := esFieldTypeWith(t, e.ddl, keep[strings.ToLower(c)])
		if err != nil {
			return fmt.Errorf("column %s: %w", c, err)
		}
		props[c] = m
		f.text[c] = kw
		if maxv > 0 {
			f.scale[c] = sc
			if r := esExact / maxv; f.maxRows == 0 || r < f.maxRows {
				f.maxRows = r
			}
		}
	}
	body := map[string]interface{}{"properties": props}
	if len(f.scale) > 0 {
		body["_meta"] = map[string]interface{}{"replication_manager": esMeta{ScaledDecimals: f.scale, MaxExactRows: f.maxRows}}
	}
	b, _ := json.Marshal(body)
	if _, _, err := e.do(ctx, http.MethodPut, "/"+url.PathEscape(e.index(table))+"/_mapping", "application/json", b); err != nil {
		return err
	}
	e.mu.Lock()
	if e.fields == nil {
		e.fields = map[string]*esFields{}
	}
	e.fields[e.index(table)] = f
	e.mu.Unlock()
	return nil
}

// fieldsOf is the fields of the documents' index idx: kept, or read from its mapping once.
func (e *esStore) fieldsOf(ctx context.Context, idx string) (*esFields, error) {
	e.mu.Lock()
	f, ok := e.fields[idx]
	e.mu.Unlock()
	if ok {
		return f, nil
	}
	_, b, err := e.do(ctx, http.MethodGet, "/"+url.PathEscape(idx)+"/_mapping", "", nil, http.StatusNotFound)
	if err != nil {
		return nil, err
	}
	var m map[string]struct {
		Mappings struct {
			Meta struct {
				RM esMeta `json:"replication_manager"`
			} `json:"_meta"`
			Properties map[string]struct {
				Type string `json:"type"`
			} `json:"properties"`
		} `json:"mappings"`
	}
	f = &esFields{text: map[string]bool{}, scale: map[string]int{}}
	if json.Unmarshal(b, &m) == nil {
		for _, v := range m {
			for name, p := range v.Mappings.Properties {
				f.text[name] = p.Type == "text"
			}
			for name, sc := range v.Mappings.Meta.RM.ScaledDecimals {
				f.scale[name] = sc
			}
			f.maxRows = v.Mappings.Meta.RM.MaxExactRows
		}
	}
	e.mu.Lock()
	if e.fields == nil {
		e.fields = map[string]*esFields{}
	}
	e.fields[idx] = f
	e.mu.Unlock()
	return f, nil
}

// esScaleNumber is the decimal text v as the integer v x 10^scale (unscale: the reverse), by
// digits, never through a float. A value with more decimals than the scale is an error.
func esScaleNumber(v string, scale int, unscale bool) (string, error) {
	neg := strings.HasPrefix(v, "-")
	d := strings.TrimPrefix(v, "-")
	if d == "" {
		return "", fmt.Errorf("decimal %q", v)
	}
	var out string
	if !unscale {
		ip, fp, _ := strings.Cut(d, ".")
		if len(fp) > scale {
			if strings.Trim(fp[scale:], "0") != "" {
				return "", fmt.Errorf("decimal %q has more than %d decimals", v, scale)
			}
			fp = fp[:scale]
		}
		out = strings.TrimLeft(ip+fp+strings.Repeat("0", scale-len(fp)), "0")
		if out == "" {
			out = "0"
		}
	} else {
		if strings.ContainsAny(d, ".eE") {
			return "", fmt.Errorf("scaled decimal %q is not an integer", v)
		}
		if len(d) <= scale {
			d = strings.Repeat("0", scale-len(d)+1) + d
		}
		out = d
		if scale > 0 {
			out = d[:len(d)-scale] + "." + d[len(d)-scale:]
		}
	}
	for _, c := range strings.ReplaceAll(out, ".", "") {
		if c < '0' || c > '9' {
			return "", fmt.Errorf("decimal %q", v)
		}
	}
	if neg && strings.Trim(out, "0.") != "" {
		out = "-" + out
	}
	return out, nil
}

// esScaleDoc rewrites the scaled fields of a document's JSON (the CDC encoder's object, or its
// event's "row"): each "<field>":<number> becomes the scaled integer (unscale: back), null stays.
// A field name is matched only where a key starts (after { or ,): never inside a string value.
func esScaleDoc(doc []byte, scale map[string]int, unscale bool) ([]byte, error) {
	out := doc
	for name, sc := range scale {
		key := []byte(`"` + name + `":`)
		for from := 0; ; {
			i := bytes.Index(out[from:], key)
			if i < 0 {
				break
			}
			i += from
			from = i + len(key)
			if i == 0 || (out[i-1] != '{' && out[i-1] != ',') {
				continue
			}
			j := from
			for j < len(out) && out[j] != ',' && out[j] != '}' {
				j++
			}
			val := string(out[from:j])
			if val == "null" {
				continue
			}
			t, err := esScaleNumber(val, sc, unscale)
			if err != nil {
				return nil, fmt.Errorf("field %s: %w", name, err)
			}
			rest := append([]byte(t), out[j:]...)
			out = append(out[:from:from], rest...)
			from += len(t)
		}
	}
	return out, nil
}
