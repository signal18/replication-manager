// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/plugins/replication/wire"
	"github.com/signal18/replication-manager/utils/dbhelper"
)

// storeDest is a store target with versions (VersionTables): its tables in memory, the
// operations it ran recorded.
type storeDest struct {
	tables map[string]bool // schema.table
	made   []string
	ran    []string
	space  string
}

func newStoreDest(tables ...string) *storeDest {
	s := &storeDest{tables: map[string]bool{}}
	for _, t := range tables {
		s.tables[t] = true
	}
	return s
}

func (*storeDest) Name() string                                        { return "store" }
func (*storeDest) Refuse(TableDesc) string                             { return "" }
func (*storeDest) Create(context.Context, *sqlx.Conn, TableDesc) error { return nil }
func (*storeDest) Session() []string                                   { return nil }
func (*storeDest) OpenStore(wire.Config, string) error                 { return nil }
func (*storeDest) Apply(context.Context, *sqlx.Conn, string, string, wire.TableFiles, map[string][]byte, string, func([][]interface{}) error) (string, error) {
	return "", nil
}
func (s *storeDest) MakeTable(_ context.Context, _ *sqlx.Conn, e wire.SchemaElement) error {
	s.made = append(s.made, e.Schema+"."+e.Table)
	s.tables[e.Schema+"."+e.Table] = true
	return nil
}
func (s *storeDest) TableExists(_ context.Context, schema, table string) (bool, error) {
	return s.tables[schema+"."+table], nil
}
func (s *storeDest) TablesWithSuffix(_ context.Context, schema, suffix string) ([]string, error) {
	var out []string
	for k := range s.tables {
		if sch, t, _ := strings.Cut(k, "."); sch == schema && strings.HasSuffix(t, suffix) {
			out = append(out, t)
		}
	}
	slices.Sort(out)
	return out, nil
}
func (s *storeDest) DropTable(_ context.Context, schema, table string) (string, error) {
	q := "drop " + schema + "." + table
	s.ran = append(s.ran, q)
	delete(s.tables, schema+"."+table)
	return q, nil
}
func (s *storeDest) RenameTables(_ context.Context, schema string, renames []dbhelper.TableRename) (string, error) {
	var parts []string
	for _, r := range renames {
		parts = append(parts, r.From+">"+r.To)
		delete(s.tables, schema+"."+r.From)
		s.tables[schema+"."+r.To] = true
	}
	q := "rename " + strings.Join(parts, ",")
	s.ran = append(s.ran, q)
	return q, nil
}
func (s *storeDest) SpaceForVersion(context.Context, string, string) string { return s.space }

// A store target with VersionTables takes the core's versions, built beside the live stream; one
// without builds in place, as before.
func TestStoreVersioned(t *testing.T) {
	a := &applier{dest: newStoreDest()}
	if !a.versioned(nil, wire.Index{}) {
		t.Fatal("a store with VersionTables: versions")
	}
	a.cfg.NoShadow = true
	if a.versioned(nil, wire.Index{}) {
		t.Fatal("switched off")
	}
	// Manticore versions its tables too: a version is its own distributed table beside the live one
	if !(&applier{dest: &Manticore{}}).versioned(nil, wire.Index{}) {
		t.Fatal("Manticore: a version beside the live index (VersionTables)")
	}
	c := &capture{root: &diskQueue{dir: t.TempDir()}}
	c.state.GTID = "0-1-5"
	jobs := []*initJob{{elem: wire.SchemaElement{Index: "x"}}}
	if !c.versionBuildsBeside(&applier{dest: newStoreDest()}, jobs) {
		t.Fatal("a store with VersionTables builds beside the live stream")
	}
	if !c.versionBuildsBeside(&applier{dest: &Manticore{}}, jobs) {
		t.Fatal("Manticore builds beside the live stream")
	}
}

// The -schema element of a reload makes the version's table (the live one kept), its init loads
// it, the switch renames the front away and the version into its place, the old version dropped
// after a live checkpoint; a stop before the switch drops the version by its UUID.
func TestStoreVersionLifecycle(t *testing.T) {
	ctx := context.Background()
	s := newStoreDest("dwh.t", "dwh.t_"+uuidB) // the live table, a build a stop left
	idx := wire.Index{Name: "i", Schema: "dwh", Table: "t"}
	a := &applier{dest: s, cfg: wire.Config{Indexes: []wire.Index{idx}}, path: filepath.Join(t.TempDir(), "index-i.toml")}
	id := indexID(idx)
	done := &wire.Applied{Versions: map[string]*wire.IndexVersions{"dwh.t": {Schema: "dwh", Table: "t", Building: &wire.IndexVersion{UUID: uuidB, Table: "t_" + uuidB}}}}
	e := wire.SchemaElement{Index: id, Schema: "dwh", Table: "t", Version: uuidA, Key: []string{"id"}, Columns: []wire.Column{{Name: "id", Type: "int"}}}
	if err := a.applySchema(ctx, nil, e, done); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(s.made, []string{"dwh.t_" + uuidA}) || !slices.Contains(s.ran, "drop dwh.t_"+uuidB) || !s.tables["dwh.t"] {
		t.Fatalf("made %v ran %v tables %v", s.made, s.ran, s.tables)
	}
	vs := done.Versions["dwh.t"]
	if vs.Building == nil || vs.Building.UUID != uuidA || vs.Building.Table != "t_"+uuidA || vs.Current == nil || vs.Current.Table != "t" {
		t.Fatalf("%+v %+v", vs.Building, vs.Current)
	}
	if buildTable(done, "dwh", "t") != "t_"+uuidA {
		t.Fatal("the init loads the version")
	}
	old := vs.Current.UUID
	if err := a.switchVersion(ctx, nil, vs, 4); err != nil {
		t.Fatal(err)
	}
	if want := "rename t>t_" + old + ",t_" + uuidA + ">t"; s.ran[len(s.ran)-1] != want {
		t.Fatalf("%v, want %s", s.ran, want)
	}
	if vs.Building != nil || vs.Current.UUID != uuidA || vs.Old != "t_"+old {
		t.Fatalf("%+v", vs)
	}
	done.Seq = 5
	if dropped, err := a.dropOldVersions(ctx, nil, done); err != nil || !dropped || s.tables["dwh.t_"+old] {
		t.Fatal(dropped, err, s.tables)
	}
	// a version waits for room
	s.space = "no room"
	e.Version = uuidB
	if err := a.applySchema(ctx, nil, e, done); err == nil || !strings.Contains(err.Error(), "no room") {
		t.Fatal(err)
	}
}

// A stop between the switch and its position: at the start the version is recorded switched.
func TestStoreRecoverSwitch(t *testing.T) {
	ctx := context.Background()
	s := newStoreDest("dwh.t", "dwh.t_"+uuidB) // renamed: the front holds the version, the old one under its name
	dir := t.TempDir()
	root := &diskQueue{dir: filepath.Join(dir, "q"), maxPending: 1 << 30}
	a := &applier{dest: s, tr: root, root: root}
	done := &wire.Applied{Versions: map[string]*wire.IndexVersions{"dwh.t": {Schema: "dwh", Table: "t",
		Current:  &wire.IndexVersion{UUID: uuidB, Table: "t"},
		Building: &wire.IndexVersion{UUID: uuidA, Table: "t_" + uuidA, Seq: 3}}}}
	changed, err := a.recoverSwitches(ctx, nil, done, filepath.Join(dir, "applied.json"))
	if err != nil || !changed {
		t.Fatal(changed, err)
	}
	if vs := done.Versions["dwh.t"]; vs.Current.UUID != uuidA || vs.Old != "t_"+uuidB || vs.Building != nil {
		t.Fatalf("%+v", vs)
	}
}

// A store target's version built beside the live stream (an app: Elasticsearch, Manticore) whose
// init is done and which caught up with the live position is switched in by the reader's turn
// (applyVersions): the front is the version, the reader reads its path, its publisher told. A
// restart after it rebuilds nothing: the reader has no building version left to drop, and the
// publisher, finding the switched mark, moves to the version's path instead of aborting it.
func TestStoreVersionReachesCurrentAndSurvivesRestart(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s := newStoreDest("dwh.t_" + uuidA) // the version's table; no front yet (its first build)
	idx := wire.Index{Name: "i", Schema: "dwh", Table: "t"}
	id := indexID(idx)
	root := &diskQueue{dir: filepath.Join(dir, "q"), maxPending: 1 << 30}
	applied := filepath.Join(dir, "index-i.applied.json")
	a := &applier{dest: s, tr: root, root: root, cfg: wire.Config{Indexes: []wire.Index{idx}}, path: filepath.Join(dir, "index-i.toml")}
	vs := &wire.IndexVersions{Schema: "dwh", Table: "t", Building: &wire.IndexVersion{UUID: uuidA, Index: id, Sub: true, InitDone: true, Table: "t_" + uuidA, Seq: 3, Applied: "0-1-9", GTID: "0-1-5"}}
	done := &wire.Applied{Stream: uuidB, Seq: 7, GTID: "0-1-9", Versions: map[string]*wire.IndexVersions{"dwh.t": vs}}
	if err := writeApplied(applied, *done); err != nil {
		t.Fatal(err)
	}
	if err := a.applyVersions(ctx, nil, done, applied); err != nil {
		t.Fatal(err)
	}
	if vs.Building != nil || vs.Current == nil || vs.Current.UUID != uuidA || !s.tables["dwh.t"] || s.tables["dwh.t_"+uuidA] {
		t.Fatalf("not switched in: %+v %+v %v", vs.Building, vs.Current, s.tables)
	}
	if done.Stream != uuidA || done.Seq != 3 || done.Inits[wire.InitKey(id, "dwh", "t")] != "0-1-5" {
		t.Fatalf("the reader stays on the old stream: %+v", done)
	}
	sub, _ := a.streamAt(uuidA)
	if !hasMark(sub, VersionSwitchedMark) {
		t.Fatal("its publisher not told")
	}
	// a restart: applied.json read again, nothing building, nothing rebuilt
	got, err := readApplied(applied)
	if err != nil {
		t.Fatal(err)
	}
	if got.Stream != uuidA || got.Versions["dwh.t"].Current == nil || got.Versions["dwh.t"].Building != nil {
		t.Fatalf("applied.json after the switch: %+v", got)
	}
	b := &applier{dest: s, tr: root, root: root, cfg: a.cfg, path: a.path}
	ran := len(s.ran)
	if err := b.dropInterruptedVersions(ctx, nil, &got, applied); err != nil {
		t.Fatal(err)
	}
	if len(got.ReloadRequired) > 0 || len(s.ran) != ran || !s.tables["dwh.t"] {
		t.Fatalf("a restart after the switch rebuilt: %+v %v", got.ReloadRequired, s.ran[ran:])
	}
	// the publisher's side of the restart: its State still names the version (a stop before it
	// saw the switch); the switched mark moves it to the version's path, the old path deleted,
	// the version's index the live one
	c := &capture{root: root, statePath: filepath.Join(dir, "index-i.state.json"), cfg: a.cfg}
	key := wire.InitKey(id, "dwh", "t")
	c.state = wire.State{Stream: uuidB, Seq: 7, GTID: "0-1-9", Versions: map[string]string{key: uuidA}, Rebuilding: []string{initKeyByName(key)},
		LiveIndexes: []wire.Index{{Name: "i", Schema: "dwh", Table: "t", SQL: "SELECT id FROM s.t"}}} // before a re-put
	if err := c.abortStaleVersions(); err != nil {
		t.Fatal(err)
	}
	if c.state.Stream != uuidA || len(c.state.Versions) != 0 || len(c.state.Rebuilding) != 0 || c.state.Inits[key] != "0-1-9" {
		t.Fatalf("the publisher did not follow the switch: %+v", c.state)
	}
	// the re-put's definition is the live stream's now, never the SQL before it
	if len(c.state.LiveIndexes) != 1 || indexID(c.state.LiveIndexes[0]) != id || len(liveIndexesReplaced(c.state.LiveIndexes, a.cfg.Indexes)) != 0 {
		t.Fatalf("the stream keeps the old definition: %+v", c.state.LiveIndexes)
	}
}

// A switch the running publisher follows (runVersionBuild) leaves the State as a restart's does:
// the version's init the live one, the previous definition's init forgotten, the index no longer
// rebuilding (left there, it stayed superseded after its switch, dev3 08/12).
func TestVersionSwitchedInState(t *testing.T) {
	c := &capture{}
	key, old := wire.InitKey("i@new", "dwh", "t"), wire.InitKey("i@old", "dwh", "t")
	other := wire.InitKey("j@1", "dwh", "u")
	c.state = wire.State{Inits: map[string]string{old: "0-1-3", other: "0-1-2"}, Versions: map[string]string{key: uuidA},
		Rebuilding: []string{initKeyByName(key), initKeyByName(other)}}
	c.versionSwitchedIn(key, "0-1-9")
	if c.state.Inits[key] != "0-1-9" || c.state.Inits[old] != "" || c.state.Inits[other] != "0-1-2" || len(c.state.Versions) != 0 {
		t.Fatalf("%+v", c.state)
	}
	if !slices.Equal(c.state.Rebuilding, []string{initKeyByName(other)}) {
		t.Fatalf("still rebuilding: %v", c.state.Rebuilding)
	}
	// a State a switch left before the fix (dev3: the version current, its index still
	// rebuilding): cleared at the start; a reload under way (its version building, or its inits
	// forgotten by the request) keeps its mark
	idx := wire.Index{Name: "i", Schema: "dwh", Table: "t"}
	cur := wire.InitKey(indexID(idx), "dwh", "t")
	c = &capture{cfg: wire.Config{Indexes: []wire.Index{idx}}}
	c.state = wire.State{Inits: map[string]string{cur: "0-1-9"}, Rebuilding: []string{initKeyByName(cur)}}
	c.keepRebuilding()
	if len(c.state.Rebuilding) != 0 {
		t.Fatalf("a switched index kept rebuilding: %v", c.state.Rebuilding)
	}
	c.state = wire.State{Rebuilding: []string{initKeyByName(cur)}} // a reload request: inits forgotten
	c.keepRebuilding()
	c.state.Inits = map[string]string{cur: "0-1-9"}
	c.state.Versions = map[string]string{wire.InitKey("i@other", "dwh", "t"): uuidA} // a build of it under way
	c.keepRebuilding()
	if !slices.Equal(c.state.Rebuilding, []string{initKeyByName(cur)}) {
		t.Fatalf("a reload under way lost its mark: %v", c.state.Rebuilding)
	}
}
