// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package dbhelper

import (
	"math/big"
	"testing"
)

// The SQL of the document id, MariaDB and PostgreSQL: one integer key as is, any other the first
// 64 bits of the MD5. The PostgreSQL form reads the digest as a signed bigint and brings it back
// to the unsigned value: the arithmetic is checked on the two halves of the range.
func TestDocIDExpr(t *testing.T) {
	if got := DocIDExpr([]string{"`a`", "`b`"}, false, false); got != "CAST(CONV(LEFT(MD5(CONCAT_WS('|', `a`, `b`)), 16), 16, 10) AS UNSIGNED)" {
		t.Fatalf("mariadb: %s", got)
	}
	if got := DocIDExpr([]string{"`id`"}, true, false); got != "CAST(`id` AS UNSIGNED)" {
		t.Fatalf("mariadb single: %s", got)
	}
	if got := DocIDExpr([]string{`"a"`, `"b"`}, false, true); got != `(((('x' || left(md5(concat_ws('|', "a", "b")), 16))::bit(64)::bigint)::numeric % 18446744073709551616 + 18446744073709551616) % 18446744073709551616)` {
		t.Fatalf("postgresql: %s", got)
	}
	m, _ := new(big.Int).SetString("18446744073709551616", 10)
	pg := func(signed int64) *big.Int { // (s % m + m) % m, PostgreSQL's numeric modulo keeps the dividend's sign
		s := big.NewInt(signed)
		r := new(big.Int).Rem(s, m)
		r.Add(r, m)
		return r.Rem(r, m)
	}
	// a MariaDB id above 2^63 is a negative bigint in PostgreSQL
	u, _ := new(big.Int).SetString("14682810179646552295", 10)
	signed := new(big.Int).Sub(u, m).Int64()
	if pg(signed).Cmp(u) != 0 || pg(42).Int64() != 42 {
		t.Fatalf("postgresql unsigned: %s, %s", pg(signed), pg(42))
	}
}
