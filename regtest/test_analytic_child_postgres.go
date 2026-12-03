// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package regtest

import (
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/signal18/replication-manager/cluster"
	"github.com/signal18/replication-manager/cluster/replplugin/wire"
	"github.com/signal18/replication-manager/config"
)

// testAnalyticChildPostgres: a PostgreSQL child of this MariaDB cluster, fed by
// repl-mariadb-postgresql-cdc (CDC_POSTGRESQL_DESTINATION.md), created and driven through the API
// only. The child is one PostgreSQL server of the active-passive topology (create-child with that
// destination). It checks:
//  1. table mode (both editions, an index of mode table given at the creation): order_line copied
//     as it is into its own schema, its rows equal on PostgreSQL after
//     the init, then after inserts, updates (one of the key) and deletes on MariaDB;
//  2. index mode (the enterprise edition, when this instance has it): the TPC-C order lines
//     denormalizing query kept in a table RANGE-partitioned by district (a fixed width of 3), its
//     partitions made on PostgreSQL, its rows equal to the query on MariaDB after the init, a
//     change on each joined table and a load; with the public edition the index is refused with
//     the reason naming the enterprise edition;
//  3. the position kept in PostgreSQL (replication_manager_schema.cdc_position);
//  4. at the end the child is dropped and the test schema too.
//
// Not in the ALL list: it provisions a PostgreSQL server on the orchestrator. Run it by name on
// the MariaDB cluster: /api/clusters/<cluster>/tests/actions/run/testAnalyticChildPostgres
func (regtest *RegTest) TestAnalyticChildPostgres(cl *cluster.Cluster, conf string, test *cluster.Test) bool {
	const name = "AnalyticChildPostgres"
	plugin := cluster.ReplicationPluginMariaDBPostgreSQLCDC
	fail := func(format string, args ...any) bool {
		tlsLogf(cl, "FAIL "+name+": "+format, args...)
		return false
	}
	master := cl.GetMaster()
	if master == nil || !master.IsMariaDB() {
		tlsLogf(cl, "Skipping %s: needs a MariaDB master", name)
		return true
	}
	if APIToken == nil || APIRequest == nil || APIRequestBody == nil {
		tlsLogf(cl, "Skipping %s: no API in this run", name)
		return true
	}
	manifest, err := cl.ReplicationPluginManifest(plugin)
	if err != nil {
		tlsLogf(cl, "Skipping %s: %s is not installed: %s", name, plugin, err)
		return true
	}
	enterprise := manifest.Edition == "enterprise"
	if err := tlsExecOneConn(master, tpccSchemaStatements()...); err != nil {
		return fail("TPC-C schema: %s", err)
	}
	defer tlsExecOneConn(cl.GetMaster(), "DROP DATABASE IF EXISTS "+tpccSchema)

	// the child: one PostgreSQL server, the table copy as its first index (mode table)
	copyIndex := config.ReplicationPluginIndex{Name: "order-line-copy", Mode: "table", Tables: []string{tpccSchema + ".order_line"}, SlaveSchema: pgCopySchema}
	extra := map[string]any{"destination": plugin, "mode": "index", "indexes": []config.ReplicationPluginIndex{copyIndex}, "dbCount": 1, "name": fmt.Sprintf("%s-pg%d", cl.Name, time.Now().Unix()%100000)}
	run, skipped, ok := createCheckedChildWith(cl, "child", config.GrantClusterReplication, map[string]int{"Master": 1}, extra)
	if run.created {
		defer stagingDelete(cl, run.tok, run.name)
	}
	if skipped {
		return true
	}
	if !ok {
		return fail("the PostgreSQL child could not be created")
	}
	var child *cluster.Cluster
	if err := tlsWait(5*time.Minute, func() (err error) {
		if child, err = cl.GetClusterFromName(run.name); err != nil {
			return err
		}
		if m := child.GetMaster(); m == nil || !m.IsPostgreSQLHost() {
			return fmt.Errorf("no PostgreSQL master on %s", run.name)
		}
		return nil
	}); err != nil {
		return fail("child %s: %v", run.name, err)
	}
	pg := child.GetMaster().Conn.DB
	tok, err := APIToken(child, config.GrantClusterSettings)
	if err != nil {
		return fail("%s", err)
	}
	base := "/api/clusters/" + run.name

	// 1. table mode
	tableRows := func(db *sql.DB, postgres bool) (string, int, error) {
		cols := []string{"ol_w_id", "ol_d_id", "ol_o_id", "ol_number", "ol_i_id", "ol_quantity", "ol_amount"}
		from := tpccSchema + ".order_line"
		if postgres {
			from = pgCopySchema + ".order_line"
		}
		return pgRegtestDigest(db, postgres, cols, from, "ol_w_id, ol_d_id, ol_o_id, ol_number")
	}
	same := func(what string, rows func(*sql.DB, bool) (string, int, error)) error {
		return tlsWait(cdcRegtestCatch, func() error {
			a, na, err := rows(cl.GetMaster().Conn.DB, false)
			if err != nil {
				return fmt.Errorf("MariaDB: %w", err)
			}
			b, nb, err := rows(pg, true)
			if err != nil {
				return fmt.Errorf("PostgreSQL: %w (status %v)", err, child.ReplicationPluginStatuses())
			}
			if a != b || na != nb {
				return fmt.Errorf("%s: MariaDB %d rows %s, PostgreSQL %d rows %s", what, na, a[:12], nb, b[:12])
			}
			return nil
		})
	}
	start := time.Now()
	if err := same("table copy after its init", tableRows); err != nil {
		return fail("%s", err)
	}
	tlsLogf(cl, "%s: order_line copied into PostgreSQL in %s", name, time.Since(start).Round(time.Second))
	if err := tlsExecOneConn(cl.GetMaster(),
		"START TRANSACTION",
		fmt.Sprintf("INSERT INTO %s.order_line VALUES (1, 1, 900001, 1, 5, 2, 3.50), (1, 4, 900001, 1, 6, 1, 1.25)", tpccSchema),
		fmt.Sprintf("UPDATE %s.order_line SET ol_amount = ol_amount + 1 WHERE ol_d_id = 2 AND ol_o_id < 20", tpccSchema),
		fmt.Sprintf("UPDATE %s.order_line SET ol_o_id = 900002 WHERE ol_w_id = 1 AND ol_d_id = 3 AND ol_o_id = 3 AND ol_number = 1", tpccSchema),
		fmt.Sprintf("DELETE FROM %s.order_line WHERE ol_d_id = 5 AND ol_o_id < 10", tpccSchema),
		"COMMIT",
	); err != nil {
		return fail("changes: %s", err)
	}
	if err := same("table copy after the changes", tableRows); err != nil {
		return fail("%s", err)
	}
	var positions int
	if err := pg.QueryRow("SELECT count(*) FROM " + wire.CDCSchema + "." + wire.CDCPositionTable).Scan(&positions); err != nil || positions == 0 {
		return fail("the position in PostgreSQL: %d rows, %v", positions, err)
	}
	tlsLogf(cl, "%s: inserts, updates (one of the key) and deletes equal on PostgreSQL; the position kept there (%d readers)", name, positions)

	// 2. index mode
	index := config.ReplicationPluginIndex{Name: tpccIndexName, SQL: tpccDenormalizingQuery(), SlaveSchema: tpccDenormSchema, SlaveTable: tpccDenormTable, PartitionColumn: "ol_d_id", PartitionPeriod: "3"}
	body, _ := json.Marshal(index)
	code, _, resp, err := APIRequestBody(tok, http.MethodPost, base+"/replication-plugin-index-actions/put", body)
	if !enterprise {
		// the public edition copies tables: the index is refused, at its put or at its schema
		if err == nil && code == 200 {
			if werr := tlsWait(5*time.Minute, func() error {
				for _, st := range child.ReplicationPluginStatuses() {
					if strings.Contains(st.ApplyError+st.Error, "enterprise edition") {
						return nil
					}
				}
				return fmt.Errorf("no refusal yet: %v", child.ReplicationPluginStatuses())
			}); werr != nil {
				return fail("the public edition took an index: %s", werr)
			}
		}
		tlsLogf(cl, "PASS %s: table copy into PostgreSQL; the index mode refused by the public edition, as designed", name)
		return true
	}
	if err != nil || code != 200 {
		return fail("index: HTTP %d %v %s", code, err, resp)
	}
	ready := func() (wire.Status, bool) {
		for _, st := range child.ReplicationPluginStatuses() {
			if slices.Contains(st.IndexesReady, tpccIndexName) {
				return st, true
			}
		}
		return wire.Status{}, false
	}
	start = time.Now()
	if err := tlsWait(cdcRegtestCatch, func() error {
		if _, ok := ready(); ok {
			return nil
		}
		return fmt.Errorf("index %s not ready: %v", tpccIndexName, child.ReplicationPluginStatuses())
	}); err != nil {
		return fail("init: %s", err)
	}
	var parts int
	if err := pg.QueryRow("SELECT count(*) FROM pg_inherits i JOIN pg_class p ON p.oid = i.inhparent JOIN pg_namespace n ON n.oid = p.relnamespace WHERE n.nspname = $1 AND p.relname = $2", tpccDenormSchema, tpccDenormTable).Scan(&parts); err != nil || parts < 4 {
		return fail("the partitions of %s.%s on PostgreSQL: %d, %v", tpccDenormSchema, tpccDenormTable, parts, err)
	}
	indexRows := func(db *sql.DB, postgres bool) (string, int, error) {
		from := "(" + tpccDenormalizingQuery() + ") d"
		if postgres {
			from = tpccDenormSchema + "." + tpccDenormTable
		}
		return pgRegtestDigest(db, postgres, tpccColumns, from, "ol_w_id, ol_d_id, ol_o_id, ol_number")
	}
	if err := same("index after its init", indexRows); err != nil {
		return fail("%s", err)
	}
	tlsLogf(cl, "%s: index %s ready in %s, %d partitions on PostgreSQL, equal to the query", name, tpccIndexName, time.Since(start).Round(time.Second), parts)
	if err := tlsExecOneConn(cl.GetMaster(),
		"START TRANSACTION",
		fmt.Sprintf("UPDATE %s.customer SET c_last = 'RENAMED' WHERE c_w_id = 1 AND c_d_id = 1 AND c_id = 1", tpccSchema),
		fmt.Sprintf("UPDATE %s.item SET i_name = 'renamed item', i_price = i_price + 1 WHERE i_id = 2", tpccSchema),
		fmt.Sprintf("DELETE FROM %s.item WHERE i_id = 3", tpccSchema),
		fmt.Sprintf("UPDATE %s.orders SET o_carrier_id = 7 WHERE o_w_id = 1 AND o_d_id = 4 AND o_id = 4", tpccSchema),
		fmt.Sprintf("DELETE FROM %s.order_line WHERE ol_w_id = 1 AND ol_d_id = 6 AND ol_o_id = 6", tpccSchema),
		"COMMIT",
	); err != nil {
		return fail("changes on the joined tables: %s", err)
	}
	if err := same("index after a change on each joined table", indexRows); err != nil {
		return fail("%s", err)
	}
	for o := 300001; o < 300001+300; o++ {
		d, c := 1+o%tpccDistricts, 1+o%tpccCustomers
		if err := tlsExecOneConn(cl.GetMaster(), "START TRANSACTION",
			fmt.Sprintf("INSERT INTO %s.orders VALUES (1, %d, %d, %d, NOW(), NULL, 2)", tpccSchema, d, o, c),
			fmt.Sprintf("INSERT INTO %s.order_line VALUES (1, %d, %d, 1, %d, 1, 1.10), (1, %d, %d, 2, %d, 2, 2.20)", tpccSchema, d, o, 1+o%tpccItems, d, o, 1+(o*3)%tpccItems),
			"COMMIT"); err != nil {
			return fail("load: %s", err)
		}
	}
	if err := same("index after a load", indexRows); err != nil {
		return fail("%s", err)
	}
	tlsLogf(cl, "PASS %s: table copy and partitioned index into PostgreSQL equal to MariaDB after the init, the changes and a load", name)
	return true
}

// pgCopySchema: the PostgreSQL schema the table copy of the test goes into.
const pgCopySchema = "regtest_tpcc_copy"

// pgRegtestDigest is the row count and the SHA-256 of the rows of from in order, each row its
// columns as text joined by '|' (NULL as N), the same text on MariaDB and on PostgreSQL.
func pgRegtestDigest(db *sql.DB, postgres bool, cols []string, from, order string) (string, int, error) {
	exprs := make([]string, len(cols))
	for i, c := range cols {
		if postgres {
			exprs[i] = "coalesce(" + c + "::text, 'N')"
		} else {
			exprs[i] = "IFNULL(" + c + ", 'N')"
		}
	}
	join := "CONCAT_WS('|', " + strings.Join(exprs, ", ") + ")"
	if postgres {
		join = "concat_ws('|', " + strings.Join(exprs, ", ") + ")"
	}
	rows, err := db.Query("SELECT " + join + " FROM " + from + " ORDER BY " + order)
	if err != nil {
		return "", 0, err
	}
	defer rows.Close()
	h := sha256.New()
	n := 0
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return "", n, err
		}
		h.Write([]byte(s + "\n"))
		n++
	}
	return fmt.Sprintf("%x", h.Sum(nil)), n, rows.Err()
}
