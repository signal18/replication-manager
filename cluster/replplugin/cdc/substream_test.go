// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
	"github.com/signal18/replication-manager/cluster/replplugin/wire"
)

// A version's sub-stream on both transports: its own checkpoints, invisible to its parent's
// listing; the switch mark written and read; removed whole.
func TestVersionSubStreams(t *testing.T) {
	dir := t.TempDir()
	for name, parent := range map[string]Transport{
		"disk": &diskQueue{dir: filepath.Join(dir, "q"), maxPending: 1 << 30},
		"s3":   newS3Queue(newFakeS3(), "b", "stream/i", 1<<30),
	} {
		sub, err := versionSub(parent, uuidA)
		if err != nil {
			t.Fatal(name, err)
		}
		if _, err := parent.(SubStreamer).Sub("../x"); err == nil {
			t.Fatal(name, "a name of several path elements must be refused")
		}
		if _, err := publishTo(sub, wire.Manifest{Seq: 1}, nil); err != nil {
			t.Fatal(name, err)
		}
		if _, err := publishTo(parent, wire.Manifest{Seq: 1}, nil); err != nil {
			t.Fatal(name, err)
		}
		if p := sub.Pending(0); len(p) != 1 || p[0] != 1 {
			t.Fatal(name, "sub", p)
		}
		if p := parent.Pending(0); len(p) != 1 {
			t.Fatal(name, "the parent lists its own checkpoints only", p)
		}
		ss := sub.(SubStreamer)
		var sw versionSwitched
		if found, err := ss.Mark(VersionSwitchedMark, &sw); err != nil || found {
			t.Fatal(name, found, err)
		}
		if err := ss.PutMark(VersionSwitchedMark, versionSwitched{UUID: uuidA, GTID: "0-1-9"}); err != nil {
			t.Fatal(name, err)
		}
		if found, err := ss.Mark(VersionSwitchedMark, &sw); err != nil || !found || sw.GTID != "0-1-9" {
			t.Fatal(name, found, err, sw)
		}
		if err := ss.Remove(); err != nil {
			t.Fatal(name, err)
		}
		if p := sub.Pending(0); len(p) != 0 {
			t.Fatal(name, "removed", p)
		}
		if found, _ := ss.Mark(VersionSwitchedMark, &sw); found {
			t.Fatal(name, "the mark removed with it")
		}
		if p := parent.Pending(0); len(p) != 1 {
			t.Fatal(name, "the parent untouched", p)
		}
	}
	if err := newS3Queue(newFakeS3(), "b", "", 1<<30).Remove(); err == nil {
		t.Fatal("a stream at the bucket's root is never removed whole")
	}
}

// A version's catch-up writes its version's table only; the live apply skips a checkpoint the
// switched version holds, and writes again from the first one past the switch.
func TestVersionTables(t *testing.T) {
	vs := &wire.IndexVersions{Schema: "dwh", Table: "t", Building: &wire.IndexVersion{UUID: uuidA, Table: "t_" + uuidA}}
	m := wire.Manifest{GTID: "0-1-5", Tables: []wire.TableFiles{{Schema: "dwh", Table: "t"}, {Schema: "dwh", Table: "u"}}}
	va := &applier{version: vs}
	if out := va.versionTables(m, &wire.Applied{}); len(out) != 1 || out[0].Table != "t_"+uuidA || m.Tables[0].Table != "t" {
		t.Fatal(out)
	}
	live := &applier{}
	done := &wire.Applied{Versions: map[string]*wire.IndexVersions{"dwh.t": {Schema: "dwh", Table: "t", SkipUntil: "0-1-7"}}}
	if out := live.versionTables(m, done); len(out) != 1 || out[0].Table != "u" {
		t.Fatal("within the switch: skipped", out)
	}
	m.GTID = "0-1-8"
	if out := live.versionTables(m, done); len(out) != 2 || done.Versions["dwh.t"].SkipUntil != "" {
		t.Fatal("past the switch: applied, the skip over", out, done.Versions["dwh.t"])
	}
}

// The position a version's applier starts from: its sub-stream's, its init's record once done.
func TestVersionDone(t *testing.T) {
	vs := &wire.IndexVersions{Schema: "dwh", Table: "t", Building: &wire.IndexVersion{UUID: uuidA, Index: "i@1", GTID: "0-1-3", Seq: 4, Applied: "0-1-6"}}
	done := &wire.Applied{Versions: map[string]*wire.IndexVersions{"dwh.t": vs}}
	v := versionDone(vs, done)
	if v.Seq != 4 || v.GTID != "0-1-6" || len(v.Inits) != 0 || v.Versions["dwh.t"] != vs {
		t.Fatalf("%+v", v)
	}
	vs.Building.InitDone = true
	v = versionDone(vs, done)
	if v.Inits[wire.InitKey("i@1", "dwh", "t")] != "0-1-3" || len(v.Indexes) != 1 {
		t.Fatalf("%+v", v)
	}
}

// replication-manager's reload request: the inits forgotten, the position kept, the request gone.
func TestTakeRebuildRequest(t *testing.T) {
	dir := t.TempDir()
	cfg := filepath.Join(dir, "index-a.toml")
	c := &capture{statePath: wire.StatePath(cfg), state: wire.State{GTID: "0-1-9", Inits: map[string]string{"i@1|dwh.t": "0-1-2"}}}
	if err := c.takeRebuildRequest(); err != nil || len(c.state.Inits) != 1 {
		t.Fatal("no request: nothing", err)
	}
	if err := os.WriteFile(wire.RebuildRequestPath(cfg), []byte("x"), 0640); err != nil {
		t.Fatal(err)
	}
	if err := c.takeRebuildRequest(); err != nil || len(c.state.Inits) != 0 || c.state.GTID != "0-1-9" {
		t.Fatal(err, c.state)
	}
	if _, err := os.Stat(wire.RebuildRequestPath(cfg)); !os.IsNotExist(err) {
		t.Fatal("the request removed")
	}
	st, err := wire.ReadState(c.statePath)
	if err != nil || st.GTID != "0-1-9" || len(st.Inits) != 0 {
		t.Fatal(st, err)
	}
	if k := "i@1|dwh.t"; true {
		i, s, tb := splitInitKey(k)
		if i != "i@1" || s != "dwh" || tb != "t" || !strings.Contains(k, "|") {
			t.Fatal(i, s, tb)
		}
	}
}

// A version's catch-up delta is written into its version's table and committed, with no
// position in the destination (the live one's): a skipped COMMIT rolled every delta back.
func TestVersionDeltaCommitted(t *testing.T) {
	db, _, mock := mockConn(t)
	vs := &wire.IndexVersions{Schema: "dwh", Table: "t", Building: &wire.IndexVersion{UUID: uuidA, Table: "t_" + uuidA}}
	va := &applier{dest: InnoDB{}, cfg: wire.Config{Rules: []wire.Rule{{Schema: "dwh"}}}, version: vs, noPosition: true}
	m := wire.Manifest{Seq: 3, GTID: "0-1-9", Tables: []wire.TableFiles{{Schema: "dwh", Table: "t", Inserts: "i", InsertRows: 1}}}
	mock.MatchExpectationsInOrder(true)
	mock.ExpectExec("SET SESSION sql_mode").WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec("START TRANSACTION").WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery("ENGINE").WithArgs("dwh", "t_"+uuidA).WillReturnRows(sqlmock.NewRows([]string{"e"}).AddRow("InnoDB"))
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO `dwh`.`t_" + uuidA + "`")).WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectExec("COMMIT").WillReturnResult(sqlmock.NewResult(0, 0))
	g, err := va.applyRead(context.Background(), db, m, map[string][]byte{"i": []byte("1\tx\n")}, &wire.Applied{Versions: map[string]*wire.IndexVersions{"dwh.t": vs}})
	if err != nil || g != "0-1-9" {
		t.Fatal(g, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
