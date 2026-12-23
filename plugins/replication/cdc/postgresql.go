// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"bytes"
	"encoding/hex"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/plugins/replication/wire"
	"github.com/signal18/replication-manager/utils/dbhelper"
)

// The core's side of a PostgreSQL destination (repl-mariadb-postgresql-cdc,
// CDC_POSTGRESQL_DESTINATION.md): its connection, its table description and the COPY text of a
// checkpoint's rows. The destination itself (cdc/pgdest) imports the pgx driver: a plugin of
// another destination never links it.

// PostgresDriver is the database/sql driver a PostgreSQL target is opened with: pgx's, registered
// by the PostgreSQL destination (cdc/pgdest imports github.com/jackc/pgx/v5/stdlib).
const PostgresDriver = "pgx"

// EncodePostgresCopy turns the checkpoint's TSV (LOAD DATA's escapes, \N for NULL) into
// PostgreSQL's COPY text format for columns of types (information_schema's data_type): a bytea
// in hex, every other value as its text. A NUL byte in a value other than a bytea, or a zero date
// (MariaDB's 0000-00-00), is refused with the column: PostgreSQL cannot hold them, and a silent
// change would make the copy differ from its source.
func EncodePostgresCopy(rows []byte, cols, types []string) ([]byte, error) {
	var out bytes.Buffer
	out.Grow(len(rows) + len(rows)/8)
	line := 0
	for len(rows) > 0 {
		var l []byte
		l, rows = cutLine(rows)
		if len(l) == 0 {
			continue
		}
		line++
		fields := wire.DecodeTSV(l)
		if len(fields) != len(types) {
			return nil, fmt.Errorf("row %d has %d values for %d columns", line, len(fields), len(types))
		}
		for i, f := range fields {
			if i > 0 {
				out.WriteByte('\t')
			}
			if f == nil {
				out.WriteString(`\N`)
				continue
			}
			t := types[i]
			switch {
			case t == "bytea":
				out.WriteString(`\\x`)
				out.WriteString(hex.EncodeToString(f))
				continue
			case bytes.IndexByte(f, 0) >= 0:
				return nil, fmt.Errorf("row %d, column %s: a NUL byte, which a PostgreSQL %s cannot hold", line, cols[i], t)
			case (t == "date" || strings.HasPrefix(t, "timestamp")) && bytes.HasPrefix(f, []byte("0000-00-00")):
				return nil, fmt.Errorf("row %d, column %s: the zero date %q, which a PostgreSQL %s cannot hold", line, cols[i], f, t)
			}
			for _, c := range f {
				switch c {
				case '\\':
					out.WriteString(`\\`)
				case '\t':
					out.WriteString(`\t`)
				case '\n':
					out.WriteString(`\n`)
				case '\r':
					out.WriteString(`\r`)
				default:
					out.WriteByte(c)
				}
			}
		}
		out.WriteByte('\n')
	}
	return out.Bytes(), nil
}

// postgresDB opens a PostgreSQL endpoint with the pgx driver (COPY), in the endpoint's database
// ("postgres" when none).
func postgresDB(e wire.Endpoint, password string) (*sqlx.DB, error) {
	db := e.Database
	if db == "" {
		db = "postgres"
	}
	u := url.URL{Scheme: "postgres", User: url.UserPassword(e.User, password), Host: net.JoinHostPort(e.Host, strconv.Itoa(e.Port)), Path: "/" + db}
	q := u.Query()
	q.Set("sslmode", "prefer")
	q.Set("connect_timeout", strconv.Itoa(int((10 * time.Second).Seconds())))
	q.Set("application_name", "repl-mariadb-postgresql-cdc")
	u.RawQuery = q.Encode()
	sdb, err := sqlx.Open(PostgresDriver, u.String())
	if err != nil {
		return nil, err
	}
	sdb.SetMaxOpenConns(4)
	// never a pooled connection, as for MariaDB: each one leaves with its session and its
	// temporary tables
	sdb.SetMaxIdleConns(0)
	return sdb, nil
}

// readPostgresTableDesc describes a table of a PostgreSQL target: its columns (their PostgreSQL
// types) and whether it has a primary key; no MariaDB table options.
func readPostgresTableDesc(db *sqlx.DB, d TableDesc) (TableDesc, error) {
	const cols = "SELECT column_name::text, data_type::text, is_nullable = 'YES' FROM information_schema.columns WHERE table_schema = $1 AND table_name = $2 ORDER BY ordinal_position"
	rows, err := db.Query(cols, d.Schema, d.Table)
	if err != nil {
		return d, fmt.Errorf("%w (%s)", err, cols)
	}
	defer rows.Close()
	for rows.Next() {
		var c dbhelper.TableColumn
		if err := rows.Scan(&c.Name, &c.DataType, &c.Nullable); err != nil {
			return d, err
		}
		c.ColumnType = c.DataType
		d.Columns = append(d.Columns, c)
	}
	if err := rows.Err(); err != nil {
		return d, err
	}
	const pk = "SELECT EXISTS (SELECT 1 FROM pg_index i JOIN pg_class c ON c.oid = i.indrelid JOIN pg_namespace n ON n.oid = c.relnamespace WHERE n.nspname = $1 AND c.relname = $2 AND i.indisprimary)"
	if err := db.QueryRow(pk, d.Schema, d.Table).Scan(&d.PrimaryKey); err != nil {
		return d, fmt.Errorf("%w (%s)", err, pk)
	}
	return d, nil
}
