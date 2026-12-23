// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/plugins/replication/wire"
)

const salesSQL = "SELECT ol.ol_w_id, ol.ol_d_id, ol.ol_o_id, ol.ol_number, ol.ol_quantity, ol.ol_amount, o.o_entry_d, o.o_carrier_id, c.c_id, c.c_last, c.c_credit, i.i_id, i.i_name, i.i_price FROM s.order_line1 ol JOIN s.orders1 o ON o.o_w_id = ol.ol_w_id AND o.o_d_id = ol.ol_d_id AND o.o_id = ol.ol_o_id JOIN s.customer1 c ON c.c_w_id = o.o_w_id AND c.c_d_id = o.o_d_id AND c.c_id = o.o_c_id JOIN s.item1 i ON i.i_id = ol.ol_i_id"

func salesFields() []field {
	f := func(table, col string) field { return field{name: col, schema: "s", orgTable: table, orgName: col} }
	return []field{f("order_line1", "ol_w_id"), f("order_line1", "ol_d_id"), f("order_line1", "ol_o_id"), f("order_line1", "ol_number"),
		f("order_line1", "ol_quantity"), f("order_line1", "ol_amount"), f("orders1", "o_entry_d"), f("orders1", "o_carrier_id"),
		f("customer1", "c_id"), f("customer1", "c_last"), f("customer1", "c_credit"), f("item1", "i_id"), f("item1", "i_name"), f("item1", "i_price")}
}

func stubSalesKeys(t *testing.T) {
	saved := primaryKeyOf
	t.Cleanup(func() { primaryKeyOf = saved })
	primaryKeyOf = func(_ context.Context, _ *sqlx.DB, schema, table string) ([]string, error) {
		return map[string][]string{"order_line1": {"ol_w_id", "ol_d_id", "ol_o_id", "ol_number"}, "orders1": {"o_w_id", "o_d_id", "o_id"},
			"customer1": {"c_w_id", "c_d_id", "c_id"}, "item1": {"i_id"}}[table], nil
	}
}

// The deduplicated query: orders1's and customer1's key columns are not returned, the inner
// joins make them equal to order_line1's (customer1's warehouse through orders1's): each is held
// by the returned column, once in the destination's key.
func TestIndexFromFieldsJoinEqualities(t *testing.T) {
	stubSalesKeys(t)
	m, err := indexFromFields(context.Background(), nil, wire.Index{Name: "sales", SQL: salesSQL, Schema: "dwh", Table: "sales"}, salesFields())
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(m.key, ","); got != "ol_w_id,ol_d_id,ol_o_id,ol_number,c_id,i_id" {
		t.Fatalf("key %s", got)
	}
	if fmt.Sprint(m.keyPos) != "[0 1 2 3 8 11]" {
		t.Fatalf("keyPos %v", m.keyPos)
	}
	want := map[string]string{"order_line1": "ol_w_id,ol_d_id,ol_o_id,ol_number", "orders1": "ol_w_id,ol_d_id,ol_o_id", "customer1": "ol_w_id,ol_d_id,c_id", "item1": "i_id"}
	for _, st := range m.tables {
		if got := strings.Join(st.cols, ","); got != want[st.table] {
			t.Fatalf("%s held by %s, want %s", st.table, got, want[st.table])
		}
	}
}

// Equalities that do not hold on every row are not used: a LEFT JOIN's ON, an OR, a query that
// does not parse. The key column must then be returned, as before.
func TestIndexFromFieldsJoinEqualitiesRefused(t *testing.T) {
	stubSalesKeys(t)
	for name, sql := range map[string]string{
		"left join":   strings.Replace(salesSQL, "JOIN s.orders1 o", "LEFT JOIN s.orders1 o", 1),
		"or":          strings.Replace(salesSQL, "o.o_w_id = ol.ol_w_id AND", "(o.o_w_id = ol.ol_w_id OR 1=1) AND", 1),
		"unparsable":  salesSQL + " ))",
		"unqualified": strings.Replace(salesSQL, "o.o_w_id = ol.ol_w_id", "o_w_id = ol_w_id", 1),
	} {
		if _, err := indexFromFields(context.Background(), nil, wire.Index{Name: "sales", SQL: sql, Schema: "dwh", Table: "sales"}, salesFields()); err == nil || !strings.Contains(err.Error(), "o_w_id") {
			t.Fatalf("%s: %v", name, err)
		}
	}
	// the WHERE of an inner join holds on every row
	where := "SELECT ol.ol_w_id, ol.ol_d_id, ol.ol_o_id, ol.ol_number, o.o_entry_d FROM s.order_line1 ol, s.orders1 o WHERE (o.o_w_id = ol.ol_w_id) AND o.o_d_id = ol.ol_d_id AND o.o_id = ol.ol_o_id AND o.o_carrier_id > 2"
	m, err := indexFromFields(context.Background(), nil, wire.Index{Name: "w", SQL: where, Schema: "dwh", Table: "w"}, salesFields()[:7])
	if err != nil || strings.Join(m.key, ",") != "ol_w_id,ol_d_id,ol_o_id,ol_number" {
		t.Fatalf("where: %v %v", m, err)
	}
}
