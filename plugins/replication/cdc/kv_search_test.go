// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/signal18/replication-manager/plugins/replication/wire"
)

// searchStore is a memStore that finds documents by their fields (kvSearcher), is told an init's
// start and end (kvIniter), types its fields (kvMapper) and writes 3 documents per call
// (kvBatcher): the shape of the Elasticsearch store, for the tests.
type searchStore struct {
	*memStore
	gets, sets, sets3     atomic.Int64
	started, ended, typed bool
}

func (s *searchStore) Get(ctx context.Context, keys []string) (map[string][]byte, error) {
	for _, k := range keys {
		if !strings.Contains(k, ":_") {
			s.gets.Add(1)
		}
	}
	return s.memStore.Get(ctx, keys)
}
func (s *searchStore) Set(ctx context.Context, items map[string][]byte, ttl int) error {
	if len(items) > 3 {
		s.sets3.Add(1)
	}
	return s.memStore.Set(ctx, items, ttl)
}
func (s *searchStore) SetAdd(ctx context.Context, sets map[string][]string, ttl int) error {
	s.sets.Add(1)
	return s.memStore.SetAdd(ctx, sets, ttl)
}
func (s *searchStore) WriteBatch() int { return 3 }
func (s *searchStore) Map(context.Context, string, []string, []string, map[string]bool) error {
	s.typed = true
	return nil
}
func (s *searchStore) InitStart(context.Context, string) error      { s.started = true; return nil }
func (s *searchStore) InitEnd(context.Context, string, int64) error { s.ended = true; return nil }
func (s *searchStore) Count(_ context.Context, table string) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var n int64
	for k := range s.kv {
		if strings.HasPrefix(k, table+":") && !strings.Contains(k, ":_") {
			n++
		}
	}
	return n, nil
}
func (s *searchStore) Reach(_ context.Context, table string, cols []string, vals [][]string, _ int) ([][]uint64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([][]uint64, len(vals))
	for k, b := range s.kv {
		if !strings.HasPrefix(k, table+":") || strings.Contains(k, ":_") {
			continue
		}
		var d map[string]interface{}
		if json.Unmarshal(b, &d) != nil {
			continue
		}
		id, _ := strconv.ParseUint(strings.TrimPrefix(k, table+":"), 10, 64)
		for i, v := range vals {
			match := true
			for j, c := range cols {
				if strings.TrimSuffix(strings.TrimSuffix(jsonText(d[c]), ".0"), ".00") != v[j] {
					match = false
				}
			}
			if match {
				out[i] = append(out[i], id)
			}
		}
	}
	return out, nil
}

func jsonText(v interface{}) string {
	switch x := v.(type) {
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	case string:
		return x
	}
	return ""
}

func searchTestIndex(t *testing.T) (*KeyValue, *searchStore, *[]string) {
	t.Helper()
	st := &searchStore{memStore: newMemStore()}
	k := newKeyValue("elasticsearch", func(wire.Config, string) (kvStore, error) { return st, nil })
	if err := k.OpenStore(wire.Config{Threads: 4}, ""); err != nil {
		t.Fatal(err)
	}
	reported := &[]string{}
	k.SetCollisionReport(func(c []string) { *reported = append(*reported, c...) })
	e := wire.SchemaElement{Mode: wire.IndexModeIndex, Table: "sales",
		Columns: []wire.Column{{Name: "ol_o_id", Type: "int(11)"}, {Name: "ol_number", Type: "int(11)"}, {Name: "i_id", Type: "int(11)"}, {Name: "i_name", Type: "varchar(24)"}, {Name: "amount", Type: "decimal(6,2)"}, {Name: wire.DocIDColumn, Type: "bigint unsigned"}},
		Key:     []string{"ol_o_id", "ol_number"}, DeleteKey: []string{"ol_o_id", "ol_number"},
		SourceKeys: []wire.SourceKeyColumns{{Table: "tpcc.order_line", Columns: []string{"ol_o_id", "ol_number"}}, {Table: "tpcc.item", Columns: []string{"i_id"}}}}
	if err := k.MakeTable(context.Background(), nil, e); err != nil {
		t.Fatal(err)
	}
	return k, st, reported
}

// an init into the index the process made: no id lookup, no reverse set, the store's batch, its
// init told to the store, the count checked at the end
func TestKeyValueFreshInitNoLookupNoSets(t *testing.T) {
	k, st, _ := searchTestIndex(t)
	ctx := context.Background()
	if !st.typed || !st.started || !k.isFresh("sales") {
		t.Fatalf("typed %v, init started %v, fresh %v", st.typed, st.started, k.isFresh("sales"))
	}
	var rows []string
	for o := 1; o <= 10; o++ {
		rows = append(rows, kvRow(o, 1, 10+o%3, "pen", "1.00"))
	}
	if _, err := k.Apply(ctx, nil, "", "sales", wire.TableFiles{Inserts: "i", Deletes: "d", KeyColumns: []string{"ol_o_id", "ol_number"}},
		map[string][]byte{"i": []byte(strings.Join(rows, "")), "d": []byte("1\t1\n")}, "", nil); err != nil {
		t.Fatal(err)
	}
	if st.gets.Load() != 0 || st.sets.Load() != 0 || st.sets3.Load() != 0 {
		t.Fatalf("document lookups %d, set writes %d, writes over the batch %d", st.gets.Load(), st.sets.Load(), st.sets3.Load())
	}
	if err := k.InitFinished(ctx, nil, "sales", 10, true); err != nil {
		t.Fatal(err)
	}
	if !st.ended || k.isFresh("sales") {
		t.Fatalf("init ended %v, still fresh %v", st.ended, k.isFresh("sales"))
	}
	// after the init the writes look their ids up again
	if _, err := k.Apply(ctx, nil, "", "sales", wire.TableFiles{Inserts: "i"}, map[string][]byte{"i": []byte(kvRow(11, 1, 10, "pen", "1.00"))}, "", nil); err != nil {
		t.Fatal(err)
	}
	if st.gets.Load() == 0 {
		t.Fatal("no lookup after the init")
	}
}

// fewer documents than the init's rows: a collision, reported and an error
func TestKeyValueFreshInitCountMismatch(t *testing.T) {
	k, _, reported := searchTestIndex(t)
	ctx := context.Background()
	if _, err := k.Apply(ctx, nil, "", "sales", wire.TableFiles{Inserts: "i"}, map[string][]byte{"i": []byte(kvRow(1, 1, 10, "pen", "1.00"))}, "", nil); err != nil {
		t.Fatal(err)
	}
	if err := k.InitFinished(ctx, nil, "sales", 2, true); err == nil || len(*reported) != 1 {
		t.Fatalf("err %v, reported %v", err, *reported)
	}
	// unknown rows (a process restarted during the init): no check
	k2, _, _ := searchTestIndex(t)
	if err := k2.InitFinished(ctx, nil, "sales", 0, false); err != nil {
		t.Fatal(err)
	}
}

// a joined key's change finds its documents by a search, no reverse set
func TestKeyValueSearcherApply(t *testing.T) {
	k, st, _ := searchTestIndex(t)
	ctx := context.Background()
	ins := kvRow(1, 1, 10, "pen", "2.50") + kvRow(1, 2, 11, "ink", "1.00") + kvRow(2, 1, 10, "pen", "5.00")
	if _, err := k.Apply(ctx, nil, "", "sales", wire.TableFiles{Inserts: "i"}, map[string][]byte{"i": []byte(ins)}, "", nil); err != nil {
		t.Fatal(err)
	}
	if err := k.InitFinished(ctx, nil, "sales", 3, true); err != nil {
		t.Fatal(err)
	}
	// the item 10 changes: (1,1) re-queried, (2,1) no longer in the join: deleted
	files := map[string][]byte{"k": []byte("10\n"), "i": []byte(kvRow(1, 1, 10, "pencil", "2.50"))}
	if _, err := k.Apply(ctx, nil, "", "sales", wire.TableFiles{Inserts: "i", KeyColumns: []string{"ol_o_id", "ol_number"},
		SourceKeys: []wire.SourceKeyFile{{Table: "tpcc.item", Columns: []string{"i_id"}, Keys: "k"}}}, files, "", nil); err != nil {
		t.Fatal(err)
	}
	if _, ok := st.kv[kvDocKey(2, 1)]; ok {
		t.Fatal("order line (2,1) not deleted")
	}
	if !strings.Contains(string(st.kv[kvDocKey(1, 1)]), `"pencil"`) {
		t.Fatalf("order line (1,1) not rewritten: %s", st.kv[kvDocKey(1, 1)])
	}
	if _, ok := st.kv[kvDocKey(1, 2)]; !ok {
		t.Fatal("order line (1,2) of item 11 deleted")
	}
	if st.sets.Load() != 0 || len(st.memStore.sets) != 0 {
		t.Fatalf("reverse sets written: %d calls, %v", st.sets.Load(), st.memStore.sets)
	}
}

func TestElasticsearchFieldTypes(t *testing.T) {
	for typ, want := range map[string]string{"int(11)": "long", "tinyint(4)": "long", "bigint unsigned": "unsigned_long", "decimal(6,2)": "long",
		"double": "double", "datetime": "date", "date": "date", "varchar(24)": "keyword", "char(2)": "keyword", "text": "text", "longblob": "text"} {
		m, text, _, _, err := esFieldType(typ)
		if err != nil || m["type"] != want || text != (want == "text") {
			t.Fatalf("%s: %v (text %v, %v), want %s", typ, m, text, err, want)
		}
	}
	// DECIMAL(6,2): cents in a long, at most 999999 cents a value
	if _, _, sc, maxv, _ := esFieldType("decimal(6,2)"); sc != 2 || maxv != 999999 {
		t.Fatalf("decimal(6,2): scale %d, max %d", sc, maxv)
	}
	if _, _, sc, maxv, _ := esFieldType("decimal"); sc != 0 || maxv != 9999999999 {
		t.Fatalf("decimal: scale %d, max %d", sc, maxv)
	}
	// more than 15 digits: one value is past 2^53, refused
	if _, _, _, _, err := esFieldType("decimal(20,4)"); err == nil {
		t.Fatal("decimal(20,4) accepted")
	}
	q, _ := json.Marshal(esReachQuery([]string{"i_id", "c_last"}, []string{"10", kvNull}))
	if string(q) != `{"bool":{"filter":[{"term":{"i_id":"10"}}],"must_not":[{"exists":{"field":"c_last"}}]}}` {
		t.Fatalf("query %s", q)
	}
}

func TestElasticsearchShards(t *testing.T) {
	for body, want := range map[string]int{`{"nodes":{"a":{"os":{"allocated_processors":16}}}}`: 16, `{"nodes":{"a":{"os":{"allocated_processors":64}}}}`: esMaxShards, `{}`: 1, `x`: 1} {
		if got := esShardsOf([]byte(body)); got != want {
			t.Fatalf("%s: %d shards, want %d", body, got, want)
		}
	}
}

// a DECIMAL is written as its integer x 10^scale, by digits, and read back as written
func TestElasticsearchDecimalScaled(t *testing.T) {
	for in, want := range map[string]string{"12.34": "1234", "0.00": "0", "-0.05": "-5", "9999.99": "999999", "7": "700", "7.5": "750", "-12.30": "-1230"} {
		got, err := esScaleNumber(in, 2, false)
		if err != nil || got != want {
			t.Fatalf("scale %s: %s %v, want %s", in, got, err, want)
		}
	}
	for in, want := range map[string]string{"1234": "12.34", "0": "0.00", "-5": "-0.05", "5": "0.05", "999999": "9999.99"} {
		got, err := esScaleNumber(in, 2, true)
		if err != nil || got != want {
			t.Fatalf("unscale %s: %s %v, want %s", in, got, err, want)
		}
	}
	if _, err := esScaleNumber("1.234", 2, false); err == nil {
		t.Fatal("a third decimal accepted")
	}
	doc := []byte(`{"ol_w_id":1,"note":"x\",\"ol_amount\":5","ol_amount":12.34,"i_price":null,"amount_x":1.5}`)
	out, err := esScaleDoc(doc, map[string]int{"ol_amount": 2, "i_price": 2}, false)
	if err != nil || string(out) != `{"ol_w_id":1,"note":"x\",\"ol_amount\":5","ol_amount":1234,"i_price":null,"amount_x":1.5}` {
		t.Fatalf("scaled %s %v", out, err)
	}
	back, err := esScaleDoc(out, map[string]int{"ol_amount": 2, "i_price": 2}, true)
	if err != nil || string(back) != string(doc) {
		t.Fatalf("unscaled %s %v", back, err)
	}
	// the sum of 212M of the largest DECIMAL(6,2) stays exact: under 2^53
	if 212000000*int64(999999) >= esExact || esExact/999999 < 212000000 {
		t.Fatal("212M rows of DECIMAL(6,2) past 2^53")
	}
}
