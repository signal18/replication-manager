// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package moduleset

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
)

// fakeCollector is the part of a collector's REST API the feed uses, in memory.
type fakeCollector struct {
	mu        sync.Mutex
	next      int
	objs      map[string]map[string]map[string]any // kind -> id -> object
	children  map[string]map[string]bool           // "kind/id/list" -> names
	groups    map[string]map[string]bool           // "kind/id/publications" -> group ids
	vars      map[string]map[string]map[string]any // ruleset id -> var id -> var
	fsetOf    map[string]string                    // ruleset id -> filterset name
	writes    []string
	auth      []string
	failWrite bool
}

func newFake() *fakeCollector {
	f := &fakeCollector{next: 100, objs: map[string]map[string]map[string]any{}, children: map[string]map[string]bool{},
		groups: map[string]map[string]bool{}, vars: map[string]map[string]map[string]any{}, fsetOf: map[string]string{}}
	f.add("modulesets", map[string]any{"modset_name": "model"})
	f.groups["modulesets/100/publications"] = map[string]bool{"7": true}
	f.groups["modulesets/100/responsibles"] = map[string]bool{"8": true}
	return f
}

func (f *fakeCollector) add(kind string, o map[string]any) string {
	id := fmt.Sprint(f.next)
	f.next++
	o["id"] = float64(f.next - 1)
	if f.objs[kind] == nil {
		f.objs[kind] = map[string]map[string]any{}
	}
	f.objs[kind][id] = o
	return id
}

func (f *fakeCollector) nameOf(kind, id string) string {
	o := f.objs[kind][id]
	for _, k := range []string{"ruleset_name", "modset_name", "fset_name"} {
		if s, ok := o[k].(string); ok {
			return s
		}
	}
	return ""
}

func (f *fakeCollector) list(set map[string]bool) []any {
	out := []any{}
	for k := range set {
		out = append(out, k)
	}
	return out
}

var (
	reKindID  = regexp.MustCompile(`^/compliance/(rulesets|modulesets)/(\d+)$`)
	reGroups  = regexp.MustCompile(`^/compliance/(rulesets|modulesets)/(\d+)/(publications|responsibles)(?:/(\d+))?$`)
	reExport  = regexp.MustCompile(`^/compliance/(rulesets|modulesets)/(\d+)/export$`)
	reAttach  = regexp.MustCompile(`^/compliance/(rulesets|modulesets)/(\d+)/(rulesets|modulesets)/(\d+)$`)
	reVars    = regexp.MustCompile(`^/compliance/rulesets/(\d+)/variables(?:/(\d+))?$`)
	reRsFset  = regexp.MustCompile(`^/compliance/rulesets/(\d+)/filtersets/(\d+)$`)
	reFsetFlt = regexp.MustCompile(`^/filtersets/(\d+)/filters/(\d+)$`)
)

func (f *fakeCollector) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.auth = append(f.auth, r.Header.Get("Authorization"))
	p := strings.TrimPrefix(r.URL.Path, "/api")
	var body map[string]any
	json.NewDecoder(r.Body).Decode(&body)
	reply := func(v any) { json.NewEncoder(w).Encode(map[string]any{"data": v}) }
	if r.Method != "GET" {
		f.writes = append(f.writes, r.Method+" "+p)
		if f.failWrite {
			http.Error(w, "refused", 500)
			return
		}
	}
	if r.Method == "DELETE" {
		http.Error(w, "no delete", 400)
		return
	}
	kindOf := map[string]string{"/compliance/rulesets": "rulesets", "/compliance/modulesets": "modulesets", "/filtersets": "filtersets", "/filters": "filters"}
	if kind, ok := kindOf[p]; ok {
		if r.Method == "POST" {
			id := f.add(kind, body)
			reply([]any{f.objs[kind][id]})
			return
		}
		field, value, _ := strings.Cut(r.URL.Query().Get("filters"), " ")
		out := []any{}
		for _, o := range f.objs[kind] {
			if fmt.Sprint(o[field]) == value {
				out = append(out, o)
			}
		}
		reply(out)
		return
	}
	if m := reKindID.FindStringSubmatch(p); m != nil {
		o := f.objs[m[1]][m[2]]
		for k, v := range body {
			o[k] = v
		}
		reply([]any{o})
		return
	}
	if m := reGroups.FindStringSubmatch(p); m != nil {
		key := m[1] + "/" + m[2] + "/" + m[3]
		if r.Method == "POST" {
			if f.groups[key] == nil {
				f.groups[key] = map[string]bool{}
			}
			f.groups[key][m[4]] = true
		}
		out := []any{}
		for g := range f.groups[key] {
			out = append(out, map[string]any{"id": g})
		}
		reply(out)
		return
	}
	if m := reExport.FindStringSubmatch(p); m != nil {
		field := map[string]string{"rulesets": "ruleset_name", "modulesets": "modset_name"}[m[1]]
		o := map[string]any{field: f.nameOf(m[1], m[2]), "rulesets": f.list(f.children[m[1]+"/"+m[2]+"/rulesets"]),
			"modulesets": f.list(f.children[m[1]+"/"+m[2]+"/modulesets"])}
		if fs, ok := f.fsetOf[m[2]]; ok {
			o["fset_name"] = fs
		}
		json.NewEncoder(w).Encode(map[string]any{m[1]: []any{o}})
		return
	}
	if m := reAttach.FindStringSubmatch(p); m != nil {
		key := m[1] + "/" + m[2] + "/" + m[3]
		if f.children[key] == nil {
			f.children[key] = map[string]bool{}
		}
		f.children[key][f.nameOf(m[3], m[4])] = true
		reply([]any{})
		return
	}
	if m := reVars.FindStringSubmatch(p); m != nil {
		if f.vars[m[1]] == nil {
			f.vars[m[1]] = map[string]map[string]any{}
		}
		switch {
		case r.Method == "POST" && m[2] == "":
			id := fmt.Sprint(f.next)
			f.next++
			body["id"] = id
			f.vars[m[1]][id] = body
		case r.Method == "POST":
			for k, v := range body {
				f.vars[m[1]][m[2]][k] = v
			}
		}
		out := []any{}
		for _, v := range f.vars[m[1]] {
			out = append(out, v)
		}
		reply(out)
		return
	}
	if m := reRsFset.FindStringSubmatch(p); m != nil {
		f.fsetOf[m[1]] = f.nameOf("filtersets", m[2])
		reply([]any{})
		return
	}
	if reFsetFlt.MatchString(p) {
		reply([]any{})
		return
	}
	http.Error(w, "unknown "+p, 404)
}

func (f *fakeCollector) writesNow() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string{}, f.writes...)
}

const secret = "s3cr3t-pass"

func feedFixture(t *testing.T) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(exports, "moduleset_memcached.svc.mrm.db.json"))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func testCollector(srv *httptest.Server, dry bool, logs *[]string) *Collector {
	return &Collector{Base: srv.URL + "/api", User: "u", Password: secret, Dry: dry, HTTP: srv.Client(),
		Log: func(s string) { *logs = append(*logs, s) }}
}

// An apply creates what is missing, with its groups, filtersets and attachments; a second one
// writes nothing; nothing is ever deleted.
func TestFeedApplyIsAdditiveAndIdempotent(t *testing.T) {
	f := newFake()
	srv := httptest.NewServer(f)
	defer srv.Close()
	var logs []string
	c := testCollector(srv, false, &logs)
	if err := c.Feed(feedFixture(t), "model"); err != nil {
		t.Fatal(err)
	}
	first := f.writesNow()
	if len(first) == 0 {
		t.Fatal("nothing written on an empty collector")
	}
	for _, w := range first {
		if strings.HasPrefix(w, "DELETE") {
			t.Errorf("a delete: %s", w)
		}
	}
	if len(f.objs["rulesets"]) != 4 || len(f.objs["filtersets"]) != 2 {
		t.Errorf("rulesets %d, filtersets %d, want 4 and 2", len(f.objs["rulesets"]), len(f.objs["filtersets"]))
	}
	if err := c.Feed(feedFixture(t), "model"); err != nil {
		t.Fatal(err)
	}
	if again := f.writesNow()[len(first):]; len(again) > 0 {
		t.Errorf("the second feed wrote %v", again)
	}
}

// A dry run reads only.
func TestFeedDryRunWritesNothing(t *testing.T) {
	f := newFake()
	srv := httptest.NewServer(f)
	defer srv.Close()
	var logs []string
	if err := testCollector(srv, true, &logs).Feed(feedFixture(t), "model"); err != nil {
		t.Fatal(err)
	}
	if w := f.writesNow(); len(w) > 0 {
		t.Errorf("a dry run wrote %v", w)
	}
	if !strings.Contains(strings.Join(logs, "\n"), "dry run: POST /compliance/rulesets") {
		t.Errorf("the dry run does not say what it would create: %v", logs)
	}
}

// The password and the Authorization header reach neither a log line nor an error.
func TestFeedNeverPrintsTheCredentials(t *testing.T) {
	f := newFake()
	f.failWrite = true
	srv := httptest.NewServer(f)
	defer srv.Close()
	var logs []string
	err := testCollector(srv, false, &logs).Feed(feedFixture(t), "model")
	if err == nil {
		t.Fatal("a refused write is no error")
	}
	auth := f.auth[0]
	for _, s := range append(logs, err.Error()) {
		if strings.Contains(s, secret) || strings.Contains(s, strings.TrimPrefix(auth, "Basic ")) {
			t.Errorf("a credential in %q", s)
		}
	}
}

// The connection comes from the environment, with no default address.
func TestCollectorFromEnv(t *testing.T) {
	t.Setenv("COLLECTOR_API", "")
	t.Setenv("COLLECTOR_USER", "u")
	t.Setenv("COLLECTOR_PASSWORD", "p")
	if _, err := CollectorFromEnv(nil); !errors.Is(err, ErrNoCollector) {
		t.Errorf("no COLLECTOR_API: %v", err)
	}
	t.Setenv("COLLECTOR_API", "http://collector.test/api/")
	t.Setenv("BO_DRY_RUN", "1")
	c, err := CollectorFromEnv(nil)
	if err != nil || c.Base != "http://collector.test/api" || !c.Dry {
		t.Errorf("%+v %v", c, err)
	}
}
