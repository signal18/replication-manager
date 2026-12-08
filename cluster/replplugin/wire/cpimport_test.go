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
	rows = EncodeTSV(rows, []interface{}{"3", `\N`, "-0.0001", "x\x00y", `q"\`})
	got := string(EncodeCpimport(nil, rows))
	want := "1\t\\N\t\"\"\t12.3400\t2026-12-08 10:11:12.123456\n" +
		"2\t\"a\tb\"\t\"line1\nline2\r\"\t\"say \\\"hi\\\"\"\tback\\slash\n" +
		"3\t\\N\t-0.0001\tx\x00y\t\"q\\\"\\\\\"\n"
	if got != want {
		t.Fatalf("cpimport text:\n%q\nwant\n%q", got, want)
	}
	if EncodeCpimport(nil, nil) != nil {
		t.Fatal("no rows: nothing")
	}
}

// TestCpimportArgs: the format options the receiver's text needs, and the measured threads.
func TestCpimportArgs(t *testing.T) {
	got := CpimportArgs()
	want := []string{"-s", `\t`, "-E", `"`, "-e", "0", "-r", "4", "-w", "8"}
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

// TestCpimportVerbatim: rows without a quote, whose backslashes are all NULL fields, go as they are.
func TestCpimportVerbatim(t *testing.T) {
	for in, want := range map[string]bool{
		"1\tabc\t\\N\n2\t\\N\tx\n": true,
		"\\N\t1\n":                 true,
		"1\t\\N":                   true,
		"1\ta\\tb\n":               false, // an escaped tab
		"1\t\\Nx\n":                false,
		"1\tsay \"hi\"\n":          false,
		"1\tback\\\\slash\n":       false,
		"":                         true,
	} {
		if got := CpimportVerbatim([]byte(in)); got != want {
			t.Errorf("%q: %v, want %v", in, got, want)
		}
	}
}

// BenchmarkEncodeCpimport: TPC-C order_line rows (about 70 bytes each).
func BenchmarkEncodeCpimport(b *testing.B) {
	var rows []byte
	for i := 0; i < 100000; i++ {
		rows = EncodeTSV(rows, []interface{}{"3001", "7", "42", "11", "88231", "42", "2026-12-08 10:11:12", "5", "432.17", "abcdefghijklmnopqrstuvwx"})
	}
	b.SetBytes(int64(len(rows)))
	var out []byte
	for i := 0; i < b.N; i++ {
		out = EncodeCpimport(out[:0], rows)
	}
}

// BenchmarkCpimportVerbatim: the check of the same rows, sent as they are.
func BenchmarkCpimportVerbatim(b *testing.B) {
	var rows []byte
	for i := 0; i < 100000; i++ {
		rows = EncodeTSV(rows, []interface{}{"3001", "7", "42", "11", "88231", "42", nil, "5", "432.17", "abcdefghijklmnopqrstuvwx"})
	}
	b.SetBytes(int64(len(rows)))
	for i := 0; i < b.N; i++ {
		if !CpimportVerbatim(rows) {
			b.Fatal("not verbatim")
		}
	}
}
