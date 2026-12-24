// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package moduleset

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

const exports = "../../share/opensvc"

// Every export decompiles into a tree that builds it back byte for byte.
func TestRoundTrip(t *testing.T) {
	files, _ := filepath.Glob(filepath.Join(exports, "moduleset_*.json"))
	if len(files) == 0 {
		t.Fatal("no moduleset export")
	}
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		dir := t.TempDir()
		if err := Decompile(data, dir); err != nil {
			t.Errorf("%s: %s", filepath.Base(f), err)
			continue
		}
		built, err := Build(dir)
		if err != nil {
			t.Errorf("%s: %s", filepath.Base(f), err)
			continue
		}
		if !bytes.Equal(built, data) {
			i := 0
			for i < len(built) && i < len(data) && built[i] == data[i] {
				i++
			}
			lo := max(0, i-80)
			t.Errorf("%s: built differs at byte %d:\n got  %q\n want %q", filepath.Base(f), i, built[lo:min(len(built), i+80)], data[lo:min(len(data), i+80)])
		}
	}
}

// Python's escaping: non-ASCII escaped in an ASCII style, kept otherwise; control characters
// as \u00xx.
func TestQuote(t *testing.T) {
	v := Str("é\x01\"\\\n😀~\x7f")
	if got := string(Encode(v, Style{ASCII: true})); got != `"\u00e9\u0001\"\\\n\ud83d\ude00~\u007f"` {
		t.Errorf("ascii: %s", got)
	}
	if got := string(Encode(v, Style{})); got != "\"é\\u0001\\\"\\\\\\n😀~\x7f\"" {
		t.Errorf("utf-8: %s", got)
	}
}
