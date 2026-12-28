// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"strings"
	"testing"

	"github.com/signal18/replication-manager/plugins/replication/wire"
)

// The Elasticsearch DDL tags: keyword-only strings, numerics not indexed except a column a reader
// filters on (the partition column, the keys), best compression in the signature; nosource is not a
// tag (dropped).
func TestElasticsearchDDLTags(t *testing.T) {
	o := esOptionsOf([]string{ESTagKeywordOnly, ESTagNoIndexNumerics})
	m, kw, _, _, _ := esFieldTypeWith("text", o, false)
	if m["type"] != "keyword" || kw {
		t.Fatalf("keywordonly text: %v %v", m, kw)
	}
	if m, _, _, _, _ := esFieldTypeWith("varchar(10)", o, false); m["fields"] != nil {
		t.Fatalf("keywordonly varchar: %v", m)
	}
	if m, _, _, _, _ := esFieldTypeWith("int(11)", o, false); m["index"] != false {
		t.Fatalf("noindexnumerics: %v", m)
	}
	if m, _, _, _, _ := esFieldTypeWith("int(11)", o, true); m["index"] != nil {
		t.Fatalf("a filtered column stays indexed: %v", m)
	}
	if m, _, _, _, _ := esFieldTypeWith("int(11)", esOptions{}, false); m["index"] != nil {
		t.Fatalf("no tag, indexed: %v", m)
	}
	keep := filterColumnsOf(wire.SchemaElement{PartitionColumn: "O_Entry_D", Key: []string{"replication_manager_doc_id"}, SourceKeys: []wire.SourceKeyColumns{{Table: "t", Columns: []string{"OL_W_ID"}}}})
	if !keep["o_entry_d"] || !keep["ol_w_id"] || keep["ol_amount"] {
		t.Fatalf("filter columns %v", keep)
	}
	es := NewElasticsearch()
	if es.DDLSignature(nil) != es.DDLSignature([]string{"nosource"}) || !strings.Contains(es.DDLSignature([]string{ESTagBestCompression}), "best_compression") {
		t.Fatal("signature")
	}
}

// A built index whose target's DDL tags changed is marked reload required, once; one not built yet
// is not; a destination without DDL tags never is.
func TestCheckDDLTags(t *testing.T) {
	a := &applier{dest: &Manticore{}, cfg: wire.Config{TargetTags: []string{ManticoreTagNoFastFetch}, Indexes: []wire.Index{{Name: "sales"}, {Name: "fresh"}}}}
	done := &wire.Applied{Indexes: []string{"sales@abc"}}
	if !a.checkDDLTags(done) || !strings.Contains(done.ReloadRequired["sales"], "fast_fetch=0") || done.ReloadRequired["fresh"] != "" {
		t.Fatalf("%v", done.ReloadRequired)
	}
	if a.checkDDLTags(done) {
		t.Fatal("marked once")
	}
	a.recordDDL(done, "sales@abc")
	delete(done.ReloadRequired, "sales")
	if a.checkDDLTags(done) {
		t.Fatal("made with the tags: nothing to reload")
	}
	// an index whose version is being built with other tags (its init list empty: an app target)
	v := &wire.Applied{DDL: map[string]string{"sales": a.ddlSignature(nil)}, Versions: map[string]*wire.IndexVersions{"s.sales": {Building: &wire.IndexVersion{Index: "sales@abc"}}}}
	if !a.checkDDLTags(v) || v.ReloadRequired["sales"] == "" {
		t.Fatalf("a version made with other tags: %v", v.ReloadRequired)
	}
	kv := &applier{dest: newKeyValue("valkey", nil), cfg: a.cfg}
	if kv.checkDDLTags(&wire.Applied{Indexes: []string{"sales@abc"}}) {
		t.Fatal("no DDL tags")
	}
}
