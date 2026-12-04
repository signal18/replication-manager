// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/signal18/replication-manager/cluster/replplugin/wire"
)

// spoolFiles is the files in the spool directory.
func spoolFiles(t *testing.T) []string {
	t.Helper()
	m, err := filepath.Glob(filepath.Join(spoolDir, "*"))
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// A build's part spooled: the publisher writes each partition's rows to a file as they are
// encoded, hands the mapped files to the upload, and the files go once it is written; the reader
// extracts a large entry into a mapped file, gone once released. The bytes are the in-memory ones.
func TestSpooledParts(t *testing.T) {
	defer func(d string) { spoolDir = d }(spoolDir)
	if err := initSpool(filepath.Join(t.TempDir(), "x.spool")); err != nil {
		t.Fatal(err)
	}
	const n = 3000
	job := func() *initJob {
		return &initJob{key: "k", keyPos: []int{0}, src: &fakeSource{n: n, gtid: "0-1-42"}, partBytes: 16 << 10,
			elem: wire.SchemaElement{Index: "logs@1", Schema: "s", Table: "t", Columns: []wire.Column{{Name: "id"}, {Name: "ts"}}, Key: []string{"id"}, DeleteKey: []string{"id"}}}
	}
	// in memory, for the reference
	saved := spoolDir
	spoolDir = ""
	var want []byte
	if _, err := runInit(context.Background(), job(), func(string) error { return nil }, func(m wire.Manifest, f map[string][]byte) error {
		for _, tf := range m.Tables {
			want = append(want, f[tf.Inserts]...)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	spoolDir = saved
	// spooled, each part written into a queue (its files released by the write)
	q := &diskQueue{dir: filepath.Join(t.TempDir(), "q"), maxPending: 1 << 30}
	seq := int64(0)
	if _, err := runInit(context.Background(), job(), func(string) error { return nil }, func(m wire.Manifest, f map[string][]byte) error {
		seq++
		m.Seq = seq
		if m.Init != nil && len(m.Tables) > 0 && len(spoolFiles(t)) == 0 {
			t.Fatal("a part's rows not spooled")
		}
		_, err := publishTo(q, m, f)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if left := spoolFiles(t); len(left) != 0 || spoolBytes.Load() != 0 {
		t.Fatalf("spool files left after the uploads: %v, %d bytes", left, spoolBytes.Load())
	}
	var got []byte
	for s := int64(1); s <= seq; s++ {
		m, f, err := readSeq(q, s)
		if err != nil {
			t.Fatal(err)
		}
		for _, tf := range m.Tables {
			got = append(got, f[tf.Inserts]...)
		}
		releaseSpool(f)
	}
	if !bytes.Equal(got, want) || bytes.Count(got, []byte{'\n'}) != n || seq < 4 {
		t.Fatalf("spooled rows differ: %d bytes against %d, %d checkpoints", len(got), len(want), seq)
	}
	// the reader: a large entry extracted into a mapped spool file, released after its apply
	big := bytes.Repeat([]byte("1\tx\n"), (spoolMinBytes/4)+1)
	if _, err := publishTo(q, wire.Manifest{Seq: seq + 1}, map[string][]byte{"big.tsv": big, "small.tsv": []byte("2\ty\n")}); err != nil {
		t.Fatal(err)
	}
	_, f, err := readSeq(q, seq+1)
	if err != nil {
		t.Fatal(err)
	}
	if len(spoolFiles(t)) != 1 || !bytes.Equal(f["big.tsv"], big) || string(f["small.tsv"]) != "2\ty\n" {
		t.Fatalf("the large entry: %d spool files, %d bytes", len(spoolFiles(t)), len(f["big.tsv"]))
	}
	releaseSpool(f)
	releaseSpool(f) // twice: nothing more
	if left := spoolFiles(t); len(left) != 0 || spoolBytes.Load() != 0 {
		t.Fatalf("spool files left after the apply: %v", left)
	}
	// a part not handed out (the source failed): its files removed
	if _, err := os.Stat(spoolDir); err != nil {
		t.Fatal(err)
	}
}
