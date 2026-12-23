// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/signal18/replication-manager/plugins/replication/wire"
)

// memStore is a kvStore in memory, for the tests.
type memStore struct {
	mu   sync.Mutex
	kv   map[string][]byte
	sets map[string]map[string]bool
	ttl  map[string]int
}

func newMemStore() *memStore {
	return &memStore{kv: map[string][]byte{}, sets: map[string]map[string]bool{}, ttl: map[string]int{}}
}

func (m *memStore) Get(_ context.Context, keys []string) (map[string][]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := map[string][]byte{}
	for _, k := range keys {
		if v, ok := m.kv[k]; ok {
			out[k] = v
		}
	}
	return out, nil
}
func (m *memStore) Set(_ context.Context, items map[string][]byte, ttl int) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for k, v := range items {
		m.kv[k], m.ttl[k] = v, ttl
	}
	return nil
}
func (m *memStore) Delete(_ context.Context, keys []string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, k := range keys {
		delete(m.kv, k)
	}
	return nil
}
func (m *memStore) SetAdd(_ context.Context, sets map[string][]string, _ int) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for k, ms := range sets {
		if m.sets[k] == nil {
			m.sets[k] = map[string]bool{}
		}
		for _, x := range ms {
			m.sets[k][x] = true
		}
	}
	return nil
}
func (m *memStore) SetRemove(_ context.Context, sets map[string][]string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for k, ms := range sets {
		for _, x := range ms {
			delete(m.sets[k], x)
		}
		if len(m.sets[k]) == 0 {
			delete(m.sets, k)
		}
	}
	return nil
}
func (m *memStore) SetMembers(_ context.Context, key string, _ int) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []string
	for x := range m.sets[key] {
		out = append(out, x)
	}
	sort.Strings(out)
	return out, nil
}
func (m *memStore) Clear(_ context.Context, prefix string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for k := range m.kv {
		if strings.HasPrefix(k, prefix) {
			delete(m.kv, k)
		}
	}
	for k := range m.sets {
		if strings.HasPrefix(k, prefix) {
			delete(m.sets, k)
		}
	}
	return true, nil
}
func (m *memStore) Close() error { return nil }

// an index of order lines joined to their item: the key is the order line's (ol_o_id, ol_number),
// the item a joined table (its key i_id is not the index key)
func kvTestIndex(t *testing.T) (*KeyValue, *memStore, []string) {
	t.Helper()
	st := newMemStore()
	k := newKeyValue("valkey", func(wire.Config, string) (kvStore, error) { return st, nil })
	if err := k.OpenStore(wire.Config{TargetTTL: 60}, ""); err != nil {
		t.Fatal(err)
	}
	var reported []string
	k.SetCollisionReport(func(c []string) { reported = append(reported, c...) })
	e := wire.SchemaElement{Mode: wire.IndexModeIndex, Table: "sales",
		Columns: []wire.Column{{Name: "ol_o_id", Type: "int(11)"}, {Name: "ol_number", Type: "int(11)"}, {Name: "i_id", Type: "int(11)"}, {Name: "i_name", Type: "varchar(24)"}, {Name: "amount", Type: "decimal(6,2)"}, {Name: wire.DocIDColumn, Type: "bigint unsigned"}},
		Key:     []string{"ol_o_id", "ol_number"}, DeleteKey: []string{"ol_o_id", "ol_number"},
		SourceKeys: []wire.SourceKeyColumns{{Table: "tpcc.order_line", Columns: []string{"ol_o_id", "ol_number"}}, {Table: "tpcc.item", Columns: []string{"i_id"}}}}
	if err := k.MakeTable(context.Background(), nil, e); err != nil {
		t.Fatal(err)
	}
	return k, st, reported
}

func kvRow(o, n, item int, name, amount string) string {
	id, _ := DocID([]interface{}{[]byte(fmt.Sprint(o)), []byte(fmt.Sprint(n))}, false)
	return fmt.Sprintf("%d\t%d\t%d\t%s\t%s\t%d\n", o, n, item, name, amount, id)
}

func kvDocKey(o, n int) string {
	id, _ := DocID([]interface{}{[]byte(fmt.Sprint(o)), []byte(fmt.Sprint(n))}, false)
	return fmt.Sprintf("sales:%d", id)
}

func TestKeyValueApply(t *testing.T) {
	k, st, _ := kvTestIndex(t)
	ctx := context.Background()
	ins := kvRow(1, 1, 10, "pen", "2.50") + kvRow(1, 2, 11, "ink", "1.00") + kvRow(2, 1, 10, "pen", "5.00")
	if _, err := k.Apply(ctx, nil, "", "sales", wire.TableFiles{Inserts: "i", KeyColumns: []string{"ol_o_id", "ol_number"}}, map[string][]byte{"i": []byte(ins)}, "", nil); err != nil {
		t.Fatal(err)
	}
	var doc map[string]interface{}
	if err := json.Unmarshal(st.kv[kvDocKey(1, 1)], &doc); err != nil {
		t.Fatal(err)
	}
	if doc["i_name"] != "pen" || doc["amount"] != 2.5 || doc["ol_o_id"] != float64(1) {
		t.Fatalf("document %s", st.kv[kvDocKey(1, 1)])
	}
	if st.ttl[kvDocKey(1, 1)] != 60 {
		t.Fatalf("ttl %d", st.ttl[kvDocKey(1, 1)])
	}
	sch, _ := k.schema(ctx, "sales")
	pen := sch.revKey("tpcc.item", []string{"10"})
	if len(st.sets[pen]) != 2 {
		t.Fatalf("reverse set of item 10: %v", st.sets[pen])
	}

	// the item 10 changes: its two order lines re-queried, one of them now gone (deleted on the
	// source); the order line (2,1) is not re-queried, it is deleted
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
	if len(st.sets[pen]) != 1 {
		t.Fatalf("reverse set of item 10 after the change: %v", st.sets[pen])
	}

	// the order line (1,2) deleted on the source: its own key gives its document
	files = map[string][]byte{"k": []byte("1\t2\n")}
	if _, err := k.Apply(ctx, nil, "", "sales", wire.TableFiles{KeyColumns: []string{"ol_o_id", "ol_number"},
		SourceKeys: []wire.SourceKeyFile{{Table: "tpcc.order_line", Columns: []string{"ol_o_id", "ol_number"}, Keys: "k"}}}, files, "", nil); err != nil {
		t.Fatal(err)
	}
	if _, ok := st.kv[kvDocKey(1, 2)]; ok {
		t.Fatal("order line (1,2) not deleted")
	}
	if _, ok := st.sets[sch.revKey("tpcc.item", []string{"11"})]; ok {
		t.Fatal("the reverse set of item 11 kept a deleted document")
	}
}

// a stale member (its document now holds another item) is removed, never followed
func TestKeyValueStaleMember(t *testing.T) {
	k, st, _ := kvTestIndex(t)
	ctx := context.Background()
	if _, err := k.Apply(ctx, nil, "", "sales", wire.TableFiles{Inserts: "i"}, map[string][]byte{"i": []byte(kvRow(1, 1, 10, "pen", "1"))}, "", nil); err != nil {
		t.Fatal(err)
	}
	sch, _ := k.schema(ctx, "sales")
	stale := sch.revKey("tpcc.item", []string{"99"})
	id := strings.TrimPrefix(kvDocKey(1, 1), "sales:")
	st.sets[stale] = map[string]bool{id: true}
	files := map[string][]byte{"k": []byte("99\n")}
	if _, err := k.Apply(ctx, nil, "", "sales", wire.TableFiles{SourceKeys: []wire.SourceKeyFile{{Table: "tpcc.item", Columns: []string{"i_id"}, Keys: "k"}}}, files, "", nil); err != nil {
		t.Fatal(err)
	}
	if _, ok := st.kv[kvDocKey(1, 1)]; !ok {
		t.Fatal("a document deleted through a stale reverse member")
	}
	if _, ok := st.sets[stale]; ok {
		t.Fatal("the stale member was kept")
	}
}

// an id held by another key is reported and the row not written
func TestKeyValueCollision(t *testing.T) {
	k, st, _ := kvTestIndex(t)
	var got []string
	k.SetCollisionReport(func(c []string) { got = append(got, c...) })
	ctx := context.Background()
	key := kvDocKey(1, 1)
	st.kv[key] = []byte(`{"ol_o_id":7,"ol_number":7,"i_id":1,"i_name":"x","amount":1}`)
	if _, err := k.Apply(ctx, nil, "", "sales", wire.TableFiles{Inserts: "i"}, map[string][]byte{"i": []byte(kvRow(1, 1, 10, "pen", "1"))}, "", nil); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || !strings.Contains(string(st.kv[key]), `"x"`) {
		t.Fatalf("collisions %v, document %s", got, st.kv[key])
	}
}

func TestKeyValueRefusals(t *testing.T) {
	base := wire.SchemaElement{Mode: wire.IndexModeIndex, Table: "sales", Key: []string{"a"},
		Columns: []wire.Column{{Name: "a", Type: "int"}, {Name: wire.DocIDColumn, Type: "bigint unsigned"}}}
	if _, err := kvSchemaOf(base, "json", "row"); err != nil {
		t.Fatal(err)
	}
	for name, e := range map[string]wire.SchemaElement{
		"no doc id":   {Mode: wire.IndexModeIndex, Table: "sales", Key: []string{"a"}, Columns: []wire.Column{{Name: "a", Type: "int"}}},
		"table mode":  {Mode: wire.IndexModeTable, Table: "sales", Key: []string{"a"}, Columns: base.Columns},
		"bad name":    {Mode: wire.IndexModeIndex, Table: "sa les", Key: []string{"a"}, Columns: base.Columns},
		"partitioned": {Mode: wire.IndexModeIndex, Table: "sales", Key: []string{"a"}, Columns: base.Columns, PartitionColumn: "a"},
	} {
		if _, err := kvSchemaOf(e, "json", "row"); err == nil {
			t.Fatalf("%s: accepted", name)
		}
	}
	if k := NewKeyValue("valkey", nil); k.RefuseEngine("InnoDB") == "" || k.RefuseEngine("redis") != "" || k.RefuseEngine("") != "" {
		t.Fatal("valkey engine refusals")
	}
	if k := NewMemcached(); k.RefuseEngine("valkey") == "" || k.RefuseEngine("memcached") != "" {
		t.Fatal("memcached engine refusals")
	}
}

// one integer key: the document id is the key's value
func TestKeyValueIntegerKey(t *testing.T) {
	s, err := kvSchemaOf(wire.SchemaElement{Mode: wire.IndexModeIndex, Table: "t", Key: []string{"id"},
		Columns: []wire.Column{{Name: "id", Type: "bigint(20)"}, {Name: "v", Type: "text"}, {Name: wire.DocIDColumn, Type: "bigint unsigned"}}}, "json", "row")
	if err != nil {
		t.Fatal(err)
	}
	id, err := s.idOf([]string{"id"}, [][]byte{[]byte("42")})
	if err != nil || id != 42 {
		t.Fatalf("id %d %v", id, err)
	}
	if got, _ := s.encodeRow([][]byte{[]byte("42"), nil}, 42, checkpointInfo{}); string(got) != `{"id":42,"v":null}` {
		t.Fatalf("row %s", got)
	}
}
func TestKetamaRing(t *testing.T) {
	if _, err := newKetamaRing("crc32", []string{"a:1"}, 0); err == nil {
		t.Fatal("crc32 accepted")
	}
	three, err := newKetamaRing("", []string{"m1:11211", "m2:11211", "m3:11211"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	two, _ := newKetamaRing("ketama", []string{"m1:11211", "m2:11211"}, 0)
	count := map[string]int{}
	moved := 0
	for i := 0; i < 30000; i++ {
		key := fmt.Sprintf("sales:%d", i)
		a := three.pick(key)
		count[a]++
		if b := two.pick(key); a != "m3:11211" && a != b {
			moved++
		}
	}
	for a, n := range count {
		if n < 7000 || n > 13000 {
			t.Fatalf("%s holds %d of 30000 keys: %v", a, n, count)
		}
	}
	// removing m3 moves only m3's keys
	if moved != 0 {
		t.Fatalf("%d keys of m1/m2 moved when m3 left", moved)
	}
}

// TestKeyValueStoreRestartDetected: a store that comes back empty (a Valkey without persistence
// restarted) is told at the next apply, never a silent divergence.
func TestKeyValueStoreRestartDetected(t *testing.T) {
	k, st, _ := kvTestIndex(t)
	ctx := context.Background()
	tf := wire.TableFiles{Inserts: "i", KeyColumns: []string{"ol_o_id", "ol_number"}}
	if _, err := k.Apply(ctx, nil, "", "sales", tf, map[string][]byte{"i": []byte(kvRow(1, 1, 10, "pen", "2.50"))}, "", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Clear(ctx, ""); err != nil { // the restart: every key gone
		t.Fatal(err)
	}
	_, err := k.Apply(ctx, nil, "", "sales", tf, map[string][]byte{"i": []byte(kvRow(2, 1, 10, "pen", "5.00"))}, "", nil)
	if err == nil || !strings.Contains(err.Error(), "lost the index") {
		t.Fatalf("apply after the store restarted empty: %v", err)
	}
	if _, ok := st.kv[kvDocKey(2, 1)]; ok {
		t.Fatal("a document written into a store that lost the index")
	}
}

// an init part applied by several workers (InitRowsSplitter) writes every document once and joins
// every reverse set, as one worker does
func TestKeyValueParallelInit(t *testing.T) {
	k, st, _ := kvTestIndex(t)
	ctx := context.Background()
	var rows []string
	for o := 1; o <= 400; o++ {
		for n := 1; n <= 5; n++ {
			rows = append(rows, kvRow(o, n, 10+(o+n)%7, fmt.Sprintf("item %d", (o+n)%7), "1.00"))
		}
	}
	var wg sync.WaitGroup
	errs := make(chan error, 4)
	for w := 0; w < 4; w++ {
		part := strings.Join(rows[w*500:(w+1)*500], "")
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := k.Apply(ctx, nil, "", "sales", wire.TableFiles{Inserts: "i", KeyColumns: []string{"ol_o_id", "ol_number"}}, map[string][]byte{"i": []byte(part)}, "", nil)
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	docs, members := 0, 0
	for key := range st.kv {
		if !strings.Contains(key, ":_") {
			docs++
		}
	}
	for key, set := range st.sets {
		if strings.Contains(key, ":_sk:") {
			members += len(set)
		}
	}
	// 2000 documents; each in its item's set
	if docs != 2000 || members != 2000 {
		t.Fatalf("documents %d, set members %d", docs, members)
	}
	if !(&KeyValue{}).SplitsInitRows() {
		t.Fatal("the key-value destination splits its init rows")
	}
}

// a checkpoint applied by several workers (by document id) leaves the store as one worker does
func TestKeyValueParallelApply(t *testing.T) {
	ctx := context.Background()
	state := func(workers int) map[string]string {
		k, st, _ := kvTestIndex(t)
		k.workers = workers
		var rows strings.Builder
		for o := 1; o <= 300; o++ {
			rows.WriteString(kvRow(o, 1, 10+o%5, fmt.Sprintf("item %d", o%5), "1.00"))
		}
		if _, err := k.Apply(ctx, nil, "", "sales", wire.TableFiles{Inserts: "i", KeyColumns: []string{"ol_o_id", "ol_number"}}, map[string][]byte{"i": []byte(rows.String())}, "", nil); err != nil {
			t.Fatal(err)
		}
		// item 12 renamed (its lines re-queried), order 7 deleted
		var upd strings.Builder
		for o := 1; o <= 300; o++ {
			if 10+o%5 == 12 && o != 7 {
				upd.WriteString(kvRow(o, 1, 12, "renamed", "1.00"))
			}
		}
		if _, err := k.Apply(ctx, nil, "", "sales", wire.TableFiles{Inserts: "i", Deletes: "d", KeyColumns: []string{"ol_o_id", "ol_number"},
			SourceKeys: []wire.SourceKeyFile{{Table: "tpcc.item", Columns: []string{"i_id"}, Keys: "k"}}}, map[string][]byte{"i": []byte(upd.String()), "d": []byte("7\t1\n"), "k": []byte("12\n")}, "", nil); err != nil {
			t.Fatal(err)
		}
		out := map[string]string{}
		for key, v := range st.kv {
			out[key] = string(v)
		}
		for key, set := range st.sets {
			out[key] = fmt.Sprint(len(set))
		}
		return out
	}
	one, four := state(1), state(4)
	if len(one) != len(four) {
		t.Fatalf("%d keys with one worker, %d with four", len(one), len(four))
	}
	for key, v := range one {
		if four[key] != v {
			t.Fatalf("%s: %q with one worker, %q with four", key, v, four[key])
		}
	}
}

// TestKeyValueEvictedSchemaRewritten: Memcached evicts the schema key under memory pressure (no key
// is pinned): the apply writes it again from the reader's copy and goes on, the rewrite noted
// (WARN0386), in the same process (the schema kept in memory) and after a restart (the copy on
// disk); the RapidSpace Memcached link stayed failed on "no schema in the store" (09/12).
func TestKeyValueEvictedSchemaRewritten(t *testing.T) {
	ctx := context.Background()
	st := newMemStore()
	copyPath := filepath.Join(t.TempDir(), "idx.storeschema.json")
	open := func() *KeyValue {
		k := newKeyValue("memcached", func(wire.Config, string) (kvStore, error) { return st, nil })
		k.evicts = true
		k.SetSchemaCopy(copyPath)
		if err := k.OpenStore(wire.Config{}, ""); err != nil {
			t.Fatal(err)
		}
		return k
	}
	k := open()
	var notes []string
	k.SetStoreNote(func(table, why string, lost bool) {
		if !lost {
			notes = append(notes, table+": "+why)
		}
	})
	e := wire.SchemaElement{Mode: wire.IndexModeIndex, Table: "sales",
		Columns: []wire.Column{{Name: "ol_o_id", Type: "int(11)"}, {Name: "ol_number", Type: "int(11)"}, {Name: "i_id", Type: "int(11)"}, {Name: "i_name", Type: "varchar(24)"}, {Name: "amount", Type: "decimal(6,2)"}, {Name: wire.DocIDColumn, Type: "bigint unsigned"}},
		Key:     []string{"ol_o_id", "ol_number"}, DeleteKey: []string{"ol_o_id", "ol_number"},
		SourceKeys: []wire.SourceKeyColumns{{Table: "tpcc.order_line", Columns: []string{"ol_o_id", "ol_number"}}, {Table: "tpcc.item", Columns: []string{"i_id"}}}}
	if err := k.MakeTable(ctx, nil, e); err != nil {
		t.Fatal(err)
	}
	tf := wire.TableFiles{Inserts: "i", KeyColumns: []string{"ol_o_id", "ol_number"}}
	delete(st.kv, kvSchemaKey("sales")) // evicted
	if _, err := k.Apply(ctx, nil, "", "sales", tf, map[string][]byte{"i": []byte(kvRow(1, 1, 10, "pen", "2.50"))}, "", nil); err != nil {
		t.Fatalf("apply after the schema key was evicted: %v", err)
	}
	if _, ok := st.kv[kvSchemaKey("sales")]; !ok || len(notes) != 1 {
		t.Fatalf("schema key not written again, or not noted: %v", notes)
	}
	// a restart: nothing in memory, the key evicted again, the copy on disk gives it
	delete(st.kv, kvSchemaKey("sales"))
	k2 := open()
	k2.SetStoreNote(func(table, why string, lost bool) {
		if !lost {
			notes = append(notes, table+": "+why)
		}
	})
	if _, err := k2.Apply(ctx, nil, "", "sales", tf, map[string][]byte{"i": []byte(kvRow(2, 1, 10, "pen", "5.00"))}, "", nil); err != nil {
		t.Fatalf("apply after a restart with the schema key evicted: %v", err)
	}
	if _, ok := st.kv[kvDocKey(2, 1)]; !ok || len(notes) != 2 {
		t.Fatalf("document not written after the rewrite: %v", notes)
	}
	// a store that does not evict (Valkey) keeps the error, its key missing is a store flushed: the
	// index is noted lost (replication-manager reloads it, WARN0387)
	vk, vst, _ := kvTestIndex(t)
	var lost []string
	vk.SetStoreNote(func(table, why string, l bool) {
		if l {
			lost = append(lost, table)
		}
	})
	delete(vst.kv, kvSchemaKey("sales"))
	if _, err := vk.Apply(ctx, nil, "", "sales", tf, map[string][]byte{"i": []byte(kvRow(3, 1, 10, "pen", "1"))}, "", nil); err == nil || len(lost) != 1 {
		t.Fatalf("a Valkey without its schema key: %v, lost %v", err, lost)
	}
	// a Memcached reader with no copy (an index made before the copy existed) after a restart: lost
	k3 := newKeyValue("memcached", func(wire.Config, string) (kvStore, error) { return st, nil })
	k3.evicts = true
	k3.SetSchemaCopy(filepath.Join(t.TempDir(), "none.storeschema.json"))
	if err := k3.OpenStore(wire.Config{}, ""); err != nil {
		t.Fatal(err)
	}
	k3.SetStoreNote(func(table, why string, l bool) {
		if l {
			lost = append(lost, table)
		}
	})
	delete(st.kv, kvSchemaKey("sales"))
	if _, err := k3.Apply(ctx, nil, "", "sales", tf, map[string][]byte{"i": []byte(kvRow(4, 1, 10, "pen", "1"))}, "", nil); err == nil || len(lost) != 2 {
		t.Fatalf("a Memcached with no copy of its evicted schema key: %v, lost %v", err, lost)
	}
}
