// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package wire

import (
	"bufio"
	"bytes"
	"encoding/json"
	"testing"
)

// TestEncodeCpimport: the values LOAD DATA receives (EncodeTSV) reach cpimport with the same
// bytes: NULL an empty field, the empty string and the values holding a separator, a newline or
// a quote enclosed (quote doubled), a backslash as data, DECIMAL and dates as they are.
func TestEncodeCpimport(t *testing.T) {
	rows := EncodeTSV(nil, []interface{}{"1", nil, "", "12.3400", "2026-12-08 10:11:12.123456"})
	rows = EncodeTSV(rows, []interface{}{"2", "a\tb", "line1\nline2\r", `say "hi"`, `back\slash`})
	rows = EncodeTSV(rows, []interface{}{"3", `\N`, "-0.0001", "x\x00y", "plain"})
	got := string(EncodeCpimport(nil, rows))
	want := "1\t\t\"\"\t12.3400\t2026-12-08 10:11:12.123456\n" +
		"2\t\"a\tb\"\t\"line1\nline2\r\"\t\"say \"\"hi\"\"\"\tback\\slash\n" +
		"3\t\"\\N\"\t-0.0001\tx\x00y\tplain\n"
	if got != want {
		t.Fatalf("cpimport text:\n%q\nwant\n%q", got, want)
	}
	// a literal \N string (not NULL) stays data: cpimport's escape character is the quote, a
	// backslash never starts a sequence
	if EncodeCpimport(nil, nil) != nil {
		t.Fatal("no rows: nothing")
	}
}

// TestCpimportArgs: the format options the receiver's text needs, and the measured threads.
func TestCpimportArgs(t *testing.T) {
	got := CpimportArgs()
	want := []string{"-s", `\t`, "-E", `"`, "-C", `"`, "-e", "0", "-r", "4", "-w", "8"}
	if len(got) != len(want) {
		t.Fatalf("%q", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("arg %d: %q, want %q", i, got[i], want[i])
		}
	}
}

// TestCpimportResultFrame: the result frame round trip on the plugin's stdin.
func TestCpimportResultFrame(t *testing.T) {
	res := CpimportResult{ID: "abc", Rows: 42, Errors: 0, Exit: 0, Message: "ok"}
	b, _ := json.Marshal(res)
	var buf bytes.Buffer
	if err := WriteInput(&buf, Input{Type: InputCpimportResult}, b); err != nil {
		t.Fatal(err)
	}
	in, payload, err := ReadInput(bufio.NewReader(&buf))
	if err != nil || in.Type != InputCpimportResult {
		t.Fatalf("%v %+v", err, in)
	}
	var got CpimportResult
	if err := json.Unmarshal(payload, &got); err != nil || got != res || !got.OK() {
		t.Fatalf("%v %+v", err, got)
	}
	if (CpimportResult{Errors: 1}).OK() || (CpimportResult{Exit: 1}).OK() || (CpimportResult{Fallback: true}).OK() {
		t.Fatal("a refused row, an exit code or a fallback is not OK")
	}
}
