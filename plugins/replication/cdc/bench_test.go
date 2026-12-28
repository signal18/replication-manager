// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/signal18/replication-manager/plugins/replication/wire"
)

// The two sides of a build measured alone, each against a stub of the other (CDC_S3_STREAM.md,
// "The load speed of a build", 10), on a real source or target named by the environment; skipped
// when it is not set (never in the unit tests' way):
//
//	CDC_BENCH_SOURCE=host:port CDC_BENCH_USER=u CDC_BENCH_PASSWORD=... CDC_BENCH_SQL='SELECT ...' \
//	CDC_BENCH_PARTITION_COLUMN=ts CDC_BENCH_PARTITION_PERIOD=day CDC_BENCH_THREADS=8 \
//	CDC_BENCH_RANGE_STEP=100000 CDC_BENCH_PART_MB=1024 [CDC_BENCH_SAVE=/dir] \
//	go test -run '^$' -bench BenchmarkInitPublisher -benchtime 1x -cpuprofile pub.prof .
//
// The publisher alone: the index's init read from the source and cut into parts, each part handed
// to a stub transport that drops it at once (or writes it into CDC_BENCH_SAVE, a local queue, for
// the receiver's bench): the publisher's own rows/s and its stages.
//
//	CDC_BENCH_TARGET=host:port CDC_BENCH_USER=u CDC_BENCH_PASSWORD=... CDC_BENCH_SQL='SELECT ...' \
//	CDC_BENCH_SCHEMA=bench CDC_BENCH_REPLAY=/dir CDC_BENCH_THREADS=8 \
//	go test -run '^$' -bench BenchmarkInitReceiver -benchtime 1x -cpuprofile recv.prof .
//
// The receiver alone: the checkpoints a publisher's bench saved replayed into an empty version of
// CDC_BENCH_SCHEMA.<CDC_BENCH_TABLE> as fast as it takes them: the apply side's own rows/s and its
// stages. The index (CDC_BENCH_SQL and the partitioning) must be the publisher bench's: its id is
// in the checkpoints.

// benchIndex is the index of the benches, from the environment.
func benchIndex() wire.Index {
	step, _ := strconv.Atoi(os.Getenv("CDC_BENCH_RANGE_STEP"))
	on := true
	return wire.Index{Name: "bench", SQL: os.Getenv("CDC_BENCH_SQL"), Schema: envOr("CDC_BENCH_SCHEMA", "cdc_bench"), Table: envOr("CDC_BENCH_TABLE", "t"),
		RangeStep: step, PartitionColumn: os.Getenv("CDC_BENCH_PARTITION_COLUMN"), PartitionPeriod: os.Getenv("CDC_BENCH_PARTITION_PERIOD"),
		TargetEngine: envOr("CDC_BENCH_ENGINE", "InnoDB"), DocID: &on, Generation: 1}
}

func envOr(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}

func benchEndpoint(b *testing.B, key string) wire.Endpoint {
	hp := os.Getenv(key)
	if hp == "" || os.Getenv("CDC_BENCH_SQL") == "" {
		b.Skip(key + " and CDC_BENCH_SQL not set: a bench against a real server only")
	}
	host, port, _ := cutLast(hp, ":")
	p, _ := strconv.Atoi(port)
	return wire.Endpoint{Host: host, Port: p, User: envOr("CDC_BENCH_USER", "root")}
}

func cutLast(s, sep string) (string, string, bool) {
	for i := len(s) - len(sep); i >= 0; i-- {
		if s[i:i+len(sep)] == sep {
			return s[:i], s[i+len(sep):], true
		}
	}
	return s, "", false
}

func benchStages(b *testing.B, rows int64, took time.Duration) {
	b.ReportMetric(float64(rows)/took.Seconds(), "rows/s")
	for _, s := range stages.times() {
		b.Logf("  %-18s %9.1f s %6d", s.Stage, float64(s.Ms)/1000, s.Count)
	}
	b.Logf("%d rows in %s: %.0f rows/s", rows, took.Round(time.Millisecond), float64(rows)/took.Seconds())
}

func BenchmarkInitPublisher(b *testing.B) {
	src := benchEndpoint(b, "CDC_BENCH_SOURCE")
	os.Setenv(wire.EnvSourcePassword, os.Getenv("CDC_BENCH_PASSWORD")) // the source the index's description reads
	ctx := context.Background()
	db, err := endpointDB(src, os.Getenv("CDC_BENCH_PASSWORD"), false)
	if err != nil {
		b.Fatal(err)
	}
	defer db.Close()
	cfg := wire.Config{Source: src, Indexes: []wire.Index{benchIndex()}}
	threads, _ := strconv.Atoi(envOr("CDC_BENCH_THREADS", "1"))
	sourceReaders = threads
	initPartMB, _ = strconv.Atoi(envOr("CDC_BENCH_PART_MB", "1024"))
	// one session: CDC_BENCH_SPOOL_MB > 0 reads it by one streamed SELECT (spool_max_mb), 0 by ranges
	spoolMaxMB, _ = strconv.Atoi(envOr("CDC_BENCH_SPOOL_MB", "0"))
	if err := initSpool(filepath.Join(b.TempDir(), "bench.spool")); err != nil {
		b.Fatal(err)
	}
	for i := 0; i < b.N; i++ {
		stages = stageClock{}
		metas, _, err := resolveIndexes(ctx, cfg, db)
		if err != nil {
			b.Fatal(err)
		}
		j, err := indexInitJob(ctx, db, metas[0])
		if err != nil {
			b.Fatal(err)
		}
		var q *diskQueue
		if dir := os.Getenv("CDC_BENCH_SAVE"); dir != "" {
			os.RemoveAll(dir)
			q = &diskQueue{dir: dir, maxPending: 1 << 50}
		}
		seq := int64(0)
		start := time.Now()
		_, err = runInit(ctx, j, func(string) error { return nil }, func(m wire.Manifest, files map[string][]byte) error {
			seq++
			m.Seq = seq
			if q == nil {
				releaseSpool(files) // the stub: dropped at once
				return nil
			}
			_, err := publishTo(q, m, files)
			return err
		})
		if err != nil {
			b.Fatal(err)
		}
		benchStages(b, j.rows.Load(), time.Since(start))
		b.Logf("readers %d, %d checkpoints", lastSourceReaders.Load(), seq)
	}
}

func BenchmarkInitReceiver(b *testing.B) {
	tgt := benchEndpoint(b, "CDC_BENCH_TARGET")
	os.Setenv(wire.EnvTargetPassword, os.Getenv("CDC_BENCH_PASSWORD"))
	replay := os.Getenv("CDC_BENCH_REPLAY")
	if replay == "" {
		b.Skip("CDC_BENCH_REPLAY not set: the checkpoints of a publisher's bench (CDC_BENCH_SAVE)")
	}
	ctx := context.Background()
	db, err := endpointDB(tgt, os.Getenv("CDC_BENCH_PASSWORD"), true)
	if err != nil {
		b.Fatal(err)
	}
	defer db.Close()
	threads, _ := strconv.Atoi(envOr("CDC_BENCH_THREADS", "2"))
	idx := benchIndex()
	cfg := wire.Config{Target: tgt, Threads: threads, Indexes: []wire.Index{idx}}
	db.SetMaxOpenConns(targetPoolSize(cfg)) // as TargetDB
	if err := initSpool(filepath.Join(b.TempDir(), "bench.spool")); err != nil {
		b.Fatal(err)
	}
	for i := 0; i < b.N; i++ {
		stages = stageClock{}
		initRowsWritten.Store(0)
		// a fresh copy of the saved checkpoints (the apply deletes each one it applied)
		dir := filepath.Join(b.TempDir(), fmt.Sprintf("q%d", i))
		if out, err := exec.Command("cp", "-r", replay, dir).CombinedOutput(); err != nil {
			b.Fatal(err, string(out))
		}
		conn, err := db.Connx(ctx)
		if err != nil {
			b.Fatal(err)
		}
		if _, err := conn.ExecContext(ctx, "CREATE DATABASE IF NOT EXISTS `"+idx.Schema+"`"); err != nil {
			b.Fatal(err)
		}
		conn.Close()
		q := &diskQueue{dir: dir, maxPending: 1 << 50}
		a := &applier{dest: InnoDB{}, cfg: cfg, path: filepath.Join(b.TempDir(), "bench.toml"), tr: q, root: q, indexes: nil}
		pending := q.Pending(0)
		done := wire.Applied{}
		applied := filepath.Join(b.TempDir(), fmt.Sprintf("a%d.json", i))
		start := time.Now()
		for done.Seq < pending[len(pending)-1] {
			failed, _ := a.applyPending(ctx, db, &done, applied, nil, false)
			if failed != nil {
				b.Fatal(failed)
			}
		}
		benchStages(b, initRowsWritten.Load(), time.Since(start))
	}
}
