// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"bytes"
	"context"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/plugins/replication/wire"
)

// streamedJob is an index init read by one session from a mocked source of n rows of width w.
func streamedJob(t *testing.T, n, w int) (*initJob, sqlmock.Sqlmock) {
	t.Helper()
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	q := "SELECT o.id, o.v FROM shop.o"
	s := &selectSource{db: sqlx.NewDb(db, "mysql"), query: q, step: 2, drive: &sourceTable{schema: "shop", table: "o", pk: []string{"id"}, cols: []string{"id"}}}
	mock.ExpectQuery(regexp.QuoteMeta("SELECT @@gtid_current_pos")).WillReturnRows(sqlmock.NewRows([]string{"g"}).AddRow("0-1-42"))
	mock.ExpectExec("SET SESSION TRANSACTION ISOLATION LEVEL REPEATABLE READ").WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec("START TRANSACTION WITH CONSISTENT SNAPSHOT").WillReturnResult(sqlmock.NewResult(0, 0))
	rows := sqlmock.NewRows([]string{"id", "v"})
	pad := strings.Repeat("x", w)
	for i := 1; i <= n; i++ {
		rows.AddRow(i, pad)
	}
	// the one SELECT: no range, no probe of a range's bound
	mock.ExpectQuery(regexp.QuoteMeta("SELECT * FROM (" + q + ") AS d")).WillReturnRows(rows)
	mock.ExpectExec("ROLLBACK").WillReturnResult(sqlmock.NewResult(0, 0))
	j := &initJob{key: "k", keyPos: []int{0}, src: s, partBytes: 64 << 10,
		elem: wire.SchemaElement{Index: "o@1", Schema: "s", Table: "t", Columns: []wire.Column{{Name: "id"}, {Name: "v"}}, Key: []string{"id"}, DeleteKey: []string{"id"}}}
	return j, mock
}

// streamedSetup: a spool, the streamed read on, a source read by one session.
func streamedSetup(t *testing.T, maxMB int) {
	t.Helper()
	d, readers, max, chunk, free := spoolDir, sourceReaders, spoolMaxMB, streamChunkBytes, spoolFree
	t.Cleanup(func() {
		spoolDir, sourceReaders, spoolMaxMB, streamChunkBytes, spoolFree = d, readers, max, chunk, free
	})
	if err := initSpool(filepath.Join(t.TempDir(), "x.spool")); err != nil {
		t.Fatal(err)
	}
	sourceReaders, spoolMaxMB, streamChunkBytes = 1, maxMB, 4<<10
	spoolFree = func(string) (int64, int64, error) { return 1 << 40, 2 << 40, nil }
}

// One source session: the init is one streamed SELECT (no range, no probe); its rows keep being
// read while the upload of the first part waits (the read never pauses a half-read result set),
// the parts queued on disk go out in order, the init-end last with every row counted, and the
// spool is empty once they are written.
func TestStreamedInitOneSelect(t *testing.T) {
	streamedSetup(t, 1024)
	const n = 20000
	j, mock := streamedJob(t, n, 20)
	var got []byte
	var parts []int
	var lastRows int64
	if _, err := runInit(context.Background(), j, func(string) error { return nil }, func(m wire.Manifest, f map[string][]byte) error {
		if m.Init == nil {
			return nil
		}
		if len(parts) == 0 {
			// the first part's upload waits until the source is read whole
			for deadline := time.Now().Add(10 * time.Second); j.rows.Load() < n; time.Sleep(time.Millisecond) {
				if time.Now().After(deadline) {
					return fmt.Errorf("the read paused while the first part waited: %d rows of %d", j.rows.Load(), n)
				}
			}
		}
		parts = append(parts, m.Init.Part)
		for _, tf := range m.Tables {
			got = append(got, f[tf.Inserts]...)
		}
		if m.Init.Last {
			lastRows = m.Init.Rows
		}
		releaseSpool(f)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
	for i, p := range parts {
		if p != i+1 {
			t.Fatalf("parts out of order: %v", parts)
		}
	}
	if len(parts) < 4 || lastRows != n || bytes.Count(got, []byte{'\n'}) != n {
		t.Fatalf("%d parts, init-end rows %d, %d lines", len(parts), lastRows, bytes.Count(got, []byte{'\n'}))
	}
	if left := spoolFiles(t); len(left) != 0 || spoolBytes.Load() != 0 {
		t.Fatalf("spool left: %v, %d bytes", left, spoolBytes.Load())
	}
}

// The spool's cap reached (uploads slower than the read): the build fails with the reason, the
// parts still queued removed, nothing sent after the failure.
func TestStreamedInitSpoolCap(t *testing.T) {
	streamedSetup(t, 1)
	j, _ := streamedJob(t, 40000, 100)
	sent := 0
	_, err := runInit(context.Background(), j, func(string) error { return nil }, func(m wire.Manifest, f map[string][]byte) error {
		if m.Init != nil {
			sent++
			time.Sleep(100 * time.Millisecond)
		}
		releaseSpool(f)
		return nil
	})
	if err == nil || !strings.Contains(err.Error(), "spool_max_mb") {
		t.Fatalf("no spool cap: %v (%d parts sent)", err, sent)
	}
	if left := spoolFiles(t); len(left) != 0 || spoolBytes.Load() != 0 {
		t.Fatalf("spool left: %v, %d bytes", left, spoolBytes.Load())
	}
}

// The filesystem's reserve reached: the build fails with the reason.
func TestStreamedInitDiskReserve(t *testing.T) {
	streamedSetup(t, 1024)
	spoolFree = func(string) (int64, int64, error) { return 1 << 30, 100 << 30, nil } // 1 GB free of 100
	j, _ := streamedJob(t, 2000, 20)
	_, err := runInit(context.Background(), j, func(string) error { return nil }, func(m wire.Manifest, f map[string][]byte) error {
		releaseSpool(f)
		return nil
	})
	if err == nil || !strings.Contains(err.Error(), "under its reserve") {
		t.Fatalf("no reserve: %v", err)
	}
	if left := spoolFiles(t); len(left) != 0 {
		t.Fatalf("spool left: %v", left)
	}
}

// spool_max_mb 0: one session reads by ranges, as before (no streamed read).
func TestStreamedInitOff(t *testing.T) {
	streamedSetup(t, 0)
	s := &selectSource{readers: nil}
	if used, err := streamInit(context.Background(), s, nil, nil, nil, nil, nil); used || err != nil {
		t.Fatal(used, err)
	}
}
