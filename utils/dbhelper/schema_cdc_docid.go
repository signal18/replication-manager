// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package dbhelper

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/jmoiron/sqlx"
)

// DocIDExpr is the SQL of a CDC index's document id over its key columns (already quoted), the
// same value the core computes in Go (cdc.DocID): one integer column as is, any other key the
// first 64 bits of the MD5 of its values joined by '|', as an unsigned number.
//   - MariaDB / MySQL: CAST(CONV(LEFT(MD5(CONCAT_WS('|', k1, k2)), 16), 16, 10) AS UNSIGNED).
//   - PostgreSQL: the same digest read as bit(64), a signed bigint brought back to the unsigned
//     value as a numeric (PostgreSQL has no unsigned 64-bit type). Equal to MariaDB's for integer
//     and text keys only: PostgreSQL renders a date, a timestamp or a numeric in its own text form.
func DocIDExpr(keyCols []string, singleInteger, postgres bool) string {
	if singleInteger && len(keyCols) == 1 {
		if postgres {
			return "(" + keyCols[0] + ")::numeric"
		}
		return "CAST(" + keyCols[0] + " AS UNSIGNED)"
	}
	cols := strings.Join(keyCols, ", ")
	if postgres {
		const m = "18446744073709551616"
		return "(((('x' || left(md5(concat_ws('|', " + cols + ")), 16))::bit(64)::bigint)::numeric % " + m + " + " + m + ") % " + m + ")"
	}
	return "CAST(CONV(LEFT(MD5(CONCAT_WS('|', " + cols + ")), 16), 16, 10) AS UNSIGNED)"
}

// DocIDCount is the rows of schema.table and its distinct document ids (column col): fewer
// distinct ids than rows is a collision (the CDC core's check at the end of an init and after a
// merge). MariaDB, MySQL and PostgreSQL (a PostgreSQL CDC destination: the same statement with
// its quoting, the id a NUMERIC(20,0)).
func DocIDCount(ctx context.Context, conn *sqlx.Conn, schema, table, col string) (rows, distinct int64, query string, err error) {
	quoted, qcol, err := docIDNames(conn, schema, table, col)
	if err != nil {
		return 0, 0, "", err
	}
	query = "SELECT COUNT(*), COUNT(DISTINCT " + qcol + ") FROM " + quoted
	err = conn.QueryRowxContext(ctx, query).Scan(&rows, &distinct)
	return rows, distinct, query, err
}

// DocIDHolders are the rows of schema.table holding one of ids in their document id column col:
// each row its id then its key columns, as text. The CDC core compares their keys with the rows
// it wrote: another key under the same id is a collision. The ids are numbers written in the
// statement (an unsigned 64-bit id above the signed range is not a portable argument). MariaDB,
// MySQL and PostgreSQL (each column read as text on PostgreSQL, ::text, so a NUMERIC id and any
// key type scan into a string as on MariaDB).
func DocIDHolders(ctx context.Context, conn *sqlx.Conn, schema, table, col string, keyCols []string, ids []uint64) ([][]string, string, error) {
	if len(ids) == 0 {
		return nil, "", nil
	}
	quoted, qcol, err := docIDNames(conn, schema, table, col)
	if err != nil {
		return nil, "", err
	}
	pg := IsPostgresConn(conn)
	sel := []string{qcol}
	for _, k := range keyCols {
		if pg {
			sel = append(sel, QuotePostgresIdentifier(k))
		} else {
			sel = append(sel, QuoteMySQLIdentifier(k))
		}
	}
	if pg {
		for i := range sel {
			sel[i] += "::text"
		}
	}
	in := make([]string, len(ids))
	for i, id := range ids {
		in[i] = strconv.FormatUint(id, 10)
		if !pg {
			// a list mixing ids above 2^63 with lower ones is compared out of the index on MariaDB
			// past eq_range_index_dive_limit values: a full scan of the index per statement
			// (11.8, 2M rows, 10 s each); every value cast to the column's type keeps the range
			in[i] = "CAST(" + in[i] + " AS UNSIGNED)"
		}
	}
	query := fmt.Sprintf("SELECT %s FROM %s WHERE %s IN (%s)", strings.Join(sel, ", "), quoted, qcol, strings.Join(in, ","))
	rows, err := conn.QueryContext(ctx, query)
	if err != nil {
		return nil, query, err
	}
	defer rows.Close()
	var out [][]string
	for rows.Next() {
		vals := make([]*string, len(sel))
		ptrs := make([]interface{}, len(sel))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, query, err
		}
		r := make([]string, len(vals))
		for i, v := range vals {
			if v != nil {
				r[i] = *v
			}
		}
		out = append(out, r)
	}
	return out, query, rows.Err()
}

// docIDNames: schema.table and the id column quoted for the engine of conn (PostgreSQL or
// MariaDB/MySQL).
func docIDNames(conn *sqlx.Conn, schema, table, col string) (quoted, qcol string, err error) {
	if IsPostgresConn(conn) {
		quoted, err = pgTable(schema, table)
		return quoted, QuotePostgresIdentifier(col), err
	}
	quoted, err = QuoteMySQLTableIdentifier(schema + "." + table)
	return quoted, QuoteMySQLIdentifier(col), err
}
