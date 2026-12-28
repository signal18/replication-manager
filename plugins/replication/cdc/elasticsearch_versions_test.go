// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/signal18/replication-manager/plugins/replication/wire"
	"github.com/signal18/replication-manager/utils/dbhelper"
)

// fakeES keeps indexes and aliases as Elasticsearch's index and alias APIs show them; an
// _aliases call is applied whole (Elasticsearch's atomicity), and every alias change counted.
type fakeES struct {
	mu      sync.Mutex
	indexes map[string]bool
	aliases map[string][]string // alias -> indexes
	calls   []string
}

func newFakeES() *fakeES { return &fakeES{indexes: map[string]bool{}, aliases: map[string][]string{}} }

func (f *fakeES) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := strings.TrimPrefix(r.URL.Path, "/")
	f.calls = append(f.calls, r.Method+" /"+p)
	switch {
	case r.Method == http.MethodGet && p == "_alias":
		out := map[string]map[string]map[string]interface{}{}
		for i := range f.indexes {
			out[i] = map[string]map[string]interface{}{"aliases": {}}
		}
		for a, is := range f.aliases {
			for _, i := range is {
				out[i]["aliases"][a] = map[string]interface{}{}
			}
		}
		json.NewEncoder(w).Encode(out)
	case r.Method == http.MethodGet && p == "_cat/indices":
		var rows []map[string]string
		for i := range f.indexes {
			rows = append(rows, map[string]string{"index": i})
		}
		json.NewEncoder(w).Encode(rows)
	case r.Method == http.MethodPost && p == "_aliases":
		var body struct {
			Actions []map[string]map[string]string `json:"actions"`
		}
		b, _ := io.ReadAll(r.Body)
		json.Unmarshal(b, &body)
		for _, a := range body.Actions {
			if x, ok := a["remove"]; ok {
				delete(f.aliases, x["alias"])
			}
			if x, ok := a["add"]; ok {
				if !f.indexes[x["index"]] || f.indexes[x["alias"]] {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				f.aliases[x["alias"]] = append(f.aliases[x["alias"]], x["index"])
			}
		}
	case r.Method == http.MethodDelete && strings.HasPrefix(p, "_all/_alias/"):
		delete(f.aliases, strings.TrimPrefix(p, "_all/_alias/"))
	case r.Method == http.MethodDelete:
		if !f.indexes[p] {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		delete(f.indexes, p)
		for a, is := range f.aliases {
			f.aliases[a] = slices.DeleteFunc(is, func(i string) bool { return i == p })
			if len(f.aliases[a]) == 0 {
				delete(f.aliases, a)
			}
		}
	case r.Method == http.MethodHead:
		if !f.indexes[p] && len(f.aliases[p]) == 0 {
			w.WriteHeader(http.StatusNotFound)
		}
	default:
		w.WriteHeader(http.StatusBadRequest)
	}
}

func (f *fakeES) state() (idx []string, al map[string][]string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range f.indexes {
		idx = append(idx, i)
	}
	sort.Strings(idx)
	al = map[string][]string{}
	for a, is := range f.aliases {
		al[a] = append([]string(nil), is...)
	}
	return idx, al
}

// A reload of an Elasticsearch index: the version is its own index beside the live one, the
// switch moves the alias (documents' and meta) in one _aliases call, the old index keeps its
// version's name until the core drops it, then only it goes; the first switch of an index made
// before versions replaces it.
func TestElasticsearchVersions(t *testing.T) {
	ctx := context.Background()
	f := newFakeES()
	srv := httptest.NewServer(f)
	defer srv.Close()
	e := &esStore{base: srv.URL, hc: srv.Client()}
	a, b := "sales_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "sales_bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

	// an index made before versions, and a version made beside it
	f.indexes["sales"], f.indexes["sales-rm-meta"] = true, true
	f.indexes[b], f.indexes[b+"-rm-meta"] = true, true
	if ok, _ := e.TableExists(ctx, "", b); !ok {
		t.Fatal("the version exists")
	}
	if got, _ := e.TablesWithSuffix(ctx, "", "_"+strings.Repeat("b", 32)); !slices.Equal(got, []string{b}) {
		t.Fatalf("suffix: %v", got)
	}
	if q, err := e.RenameTables(ctx, "", []dbhelper.TableRename{{From: "sales", To: a}, {From: b, To: "sales"}}); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	idx, al := f.state()
	if !slices.Equal(idx, []string{b, b + "-rm-meta"}) || !slices.Equal(al["sales"], []string{b}) || !slices.Equal(al["sales-rm-meta"], []string{b + "-rm-meta"}) {
		t.Fatalf("first switch: %v %v", idx, al)
	}

	// the next reload: a new version beside the alias; one _aliases call moves both names
	c := "sales_cccccccccccccccccccccccccccccccc"
	f.indexes[c], f.indexes[c+"-rm-meta"] = true, true
	f.calls = nil
	if q, err := e.RenameTables(ctx, "", []dbhelper.TableRename{{From: "sales", To: b}, {From: c, To: "sales"}}); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	idx, al = f.state()
	if !slices.Equal(al["sales"], []string{c}) || !slices.Equal(al["sales-rm-meta"], []string{c + "-rm-meta"}) || !slices.Contains(idx, b) {
		t.Fatalf("switch: %v %v", idx, al)
	}
	for _, call := range f.calls {
		if strings.HasPrefix(call, "DELETE") {
			t.Fatalf("a switch beside the alias deletes nothing: %v", f.calls)
		}
	}
	// the version switched out dropped: its own indexes, never the front's
	if q, err := e.DropTable(ctx, "", b); err != nil || !strings.Contains(q, "DELETE /"+b) {
		t.Fatalf("%s: %v", q, err)
	}
	idx, al = f.state()
	if !slices.Equal(idx, []string{c, c + "-rm-meta"}) || !slices.Equal(al["sales"], []string{c}) {
		t.Fatalf("drop: %v %v", idx, al)
	}
	// a leftover named like the front's own index is kept while the alias names it
	if _, err := e.DropTable(ctx, "", c); err != nil {
		t.Fatal(err)
	}
	if idx, _ = f.state(); !slices.Contains(idx, c) {
		t.Fatal("the front's index dropped")
	}
}

// Elasticsearch versions its indexes unless the index writes a fixed target_name; Valkey and
// Memcached build in place.
func TestKeyValueVersionsTables(t *testing.T) {
	es := NewElasticsearch()
	es.Configure(wire.Config{})
	if !es.VersionsTables() || (&applier{dest: es}).storeTables() == nil {
		t.Fatal("Elasticsearch versions")
	}
	es.Configure(wire.Config{TargetName: "fixed"})
	if es.VersionsTables() || (&applier{dest: es}).storeTables() != nil {
		t.Fatal("a fixed target_name builds in place")
	}
	mc := NewMemcached()
	mc.Configure(wire.Config{})
	if mc.VersionsTables() || (&applier{dest: mc}).storeTables() != nil {
		t.Fatal("Memcached builds in place")
	}
}
