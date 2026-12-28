// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"strings"
	"testing"

	"github.com/signal18/replication-manager/plugins/replication/wire"
)

func TestEncodePostgresCopy(t *testing.T) {
	cols := []string{"id", "note", "payload", "d"}
	types := []string{"integer", "text", "bytea", "date"}
	var rows []byte
	rows = wire.EncodeTSV(rows, []interface{}{"1", "a\tb\\c\nd", []byte{0, 1, 0xff}, "2026-12-02"})
	rows = append(rows, '\n')
	rows = wire.EncodeTSV(rows, []interface{}{"2", nil, nil, nil})
	rows = append(rows, '\n')
	got, err := EncodePostgresCopy(rows, cols, types)
	if err != nil {
		t.Fatal(err)
	}
	want := "1\ta\\tb\\\\c\\nd\t\\\\x0001ff\t2026-12-02\n2\t\\N\t\\N\t\\N\n"
	if string(got) != want {
		t.Errorf("got %q\nwant %q", got, want)
	}
	for _, bad := range [][]interface{}{
		{"3", "nul\x00byte", nil, nil},
		{"4", nil, nil, "0000-00-00"},
	} {
		r := wire.EncodeTSV(nil, bad)
		if _, err := EncodePostgresCopy(r, cols, types); err == nil {
			t.Errorf("%q: accepted", r)
		}
	}
	if _, err := EncodePostgresCopy([]byte("1\t2\n"), cols, types); err == nil || !strings.Contains(err.Error(), "4 columns") {
		t.Errorf("a short row: %v", err)
	}
}
