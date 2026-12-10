// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package wire

import "testing"

// A source schema written into another database: every schema a manifest names is mapped, the
// CDC schema never; a malformed map or one touching the CDC schema is refused.
func TestSchemaMap(t *testing.T) {
	m, err := ParseSchemaMap(" replication_manager_schema:tpcc , app:app_copy")
	if err != nil || m["replication_manager_schema"] != "tpcc" || m["app"] != "app_copy" {
		t.Fatalf("%v %v", m, err)
	}
	man := Manifest{Tables: []TableFiles{{Schema: "replication_manager_schema", Table: "stock1"}, {Schema: "other", Table: "x"}},
		Init: &InitPart{Schema: "replication_manager_schema"}, Schema: &SchemaElement{Schema: "app"}, DDL: &DDLElement{Schema: "replication_manager_schema"}}
	MapManifestSchemas(&man, m)
	if man.Tables[0].Schema != "tpcc" || man.Tables[1].Schema != "other" || man.Init.Schema != "tpcc" || man.Schema.Schema != "app_copy" || man.DDL.Schema != "tpcc" {
		t.Fatalf("%+v", man)
	}
	cdc := Manifest{Tables: []TableFiles{{Schema: CDCSchema, Table: CDCTablePrefix + "x_dwh_t_replace"}}}
	MapManifestSchemas(&cdc, m)
	if cdc.Tables[0].Schema != CDCSchema {
		t.Errorf("a CDC table mapped: %+v", cdc)
	}
	for _, bad := range []string{"a", "a:", "a.b:c", "x:" + CDCSchema} {
		if _, err := ParseSchemaMap(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	if m, err := ParseSchemaMap(""); m != nil || err != nil {
		t.Errorf("empty: %v %v", m, err)
	}
}
