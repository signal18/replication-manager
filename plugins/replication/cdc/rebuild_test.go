// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"context"
	"github.com/signal18/replication-manager/plugins/replication/wire"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
)

type packTo string

func (p packTo) PackEngine() string { return string(p) }
func (packTo) Repoint(context.Context, *sqlx.Conn, string, string, string, string) error {
	return nil
}

// The shared rebuild path's names and defaults; its scheduling and statements are exercised by the
// packers built on it (the S3 partitions plugin's tests).
func TestRebuilderBasics(t *testing.T) {
	if r, d := DeltaNames("events", "a", "ev"); r != "cdc_events_a_ev_replace" || d != "cdc_events_a_ev_delete" || AppliedName("events", "a", "ev") != "cdc_events_a_ev_applied" {
		t.Fatal("the delta tables' names")
	}
	// a partition's tables in turn: <t>_<p>, <t>_<p>_g, never over 64 characters
	if n, err := NextPartTable("ev", "p20261101", "ev_p20261101"); err != nil || n != "ev_p20261101_g" {
		t.Fatalf("next table %q %v", n, err)
	}
	if n, err := NextPartTable("ev", "p20261101", "ev_p20261101_g"); err != nil || n != "ev_p20261101" {
		t.Fatalf("next table %q %v", n, err)
	}
	if _, err := NextPartTable(strings.Repeat("t", 54), "p20261101", strings.Repeat("t", 54)+"_p20261101"); err == nil {
		t.Fatal("a table over 64 characters must be refused")
	}
	rb := NewRebuilder(packTo("S3"))
	if rb.Packer.PackEngine() != "S3" || rb.ArchiveInterval != time.Hour || rb.PartitionRows != 100000 || !rb.DeferOpen {
		t.Fatalf("defaults %+v", rb)
	}
	now := time.Now()
	rb.SetArchivedAt("a.ev", now)
	if !rb.ArchivedAt("a.ev").Equal(now) {
		t.Fatal("the last round")
	}
}

// A rebuild session has the destination's schema as its default database: MariaDB 12.3 refuses
// the delta's multi-table DELETE by alias without one (error 1046).
func TestRebuildSessionUsesSchema(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mock.ExpectExec("USE `dwh`").WillReturnResult(sqlmock.NewResult(0, 0))
	w := PartitionWork{Session: func(ctx context.Context) (*sqlx.Conn, error) { return sqlx.NewDb(db, "mysql").Connx(ctx) }}
	conn, err := rebuildSession(context.Background(), w, "dwh")
	if err != nil {
		t.Fatal(err)
	}
	conn.Close()
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

type rebuildingDest struct{ InnoDB }

func (rebuildingDest) MaintainPartitions(context.Context, PartitionWork) error { return nil }

// A destination that accumulates in its own delta (S3) is never staged, whatever its merge
// interval; another is staged with a merge interval or a non-transactional index engine.
func TestStagedApply(t *testing.T) {
	yes := func() bool { return true }
	no := func() bool { return false }
	if stagedApply(rebuildingDest{}, 60000, yes) {
		t.Fatal("a rebuild-family destination must never go through the staging")
	}
	if !stagedApply(InnoDB{}, 60000, no) || !stagedApply(InnoDB{}, 0, yes) || stagedApply(InnoDB{}, 0, no) {
		t.Fatal("staging: a merge interval or a non-transactional index engine")
	}
}

// The engine DDL of the partition rebuilds (pack, swap, drop, the copy out of a packed table) is
// told apart from the deltas, which still run in parallel.
func TestEngineDDL(t *testing.T) {
	for q, want := range map[string]bool{
		"ALTER TABLE `dwh`.`t_p0_g` ENGINE=S3 COMPRESSION_ALGORITHM=zlib":                                                                  true,
		"RENAME TABLE `dwh`.`t_p0` TO `dwh`.`t_p0_old`, `dwh`.`t_p0_g` TO `dwh`.`t_p0`":                                                    true,
		"DROP TABLE IF EXISTS `dwh`.`t_p0_g`":                                                                                              true,
		"INSERT INTO `dwh`.`t_p0_g` SELECT t.*, 0 FROM `dwh`.`t_p0` AS t":                                                                  true,
		"REPLACE INTO `dwh`.`t_p0_g` SELECT * FROM `replication_manager_schema`.`r` PARTITION (`p0`)":                                      false,
		"INSERT INTO `replication_manager_schema`.`a` (`partition`, `seq`) VALUES ('p0', 9) ON DUPLICATE KEY UPDATE `seq` = VALUES(`seq`)": false,
		"ALTER TABLE `dwh`.`t_p0_g` DROP COLUMN `_cdc_seq`":                                                                                false,
	} {
		if engineDDL(q) != want {
			t.Fatalf("%s: %v", q, !want)
		}
	}
}

// A partition's tables in turn: the rebuild of the one the front reads writes the other.
func TestPartGeneration(t *testing.T) {
	pd := PartitionedDest{Schema: "dwh", Table: "sales", Base: "sales_s3_b4"}
	if c, n, err := partGeneration(pd, "p00000000000050", ""); err != nil || c != "sales_s3_b4_p00000000000050" || n != "sales_s3_b4_p00000000000050_g" {
		t.Fatalf("%s %s %v", c, n, err)
	}
	if c, n, err := partGeneration(pd, "p00000000000050", "sales_s3_b4_p00000000000050_g"); err != nil || c != "sales_s3_b4_p00000000000050_g" || n != "sales_s3_b4_p00000000000050" {
		t.Fatalf("%s %s %v", c, n, err)
	}
	if _, _, err := partGeneration(PartitionedDest{Table: strings.Repeat("x", 48)}, "p00000000000050", ""); err == nil {
		t.Fatal("a name past 64 characters must be refused")
	}
}

// The S3 archive rebuilds one partition at a time unless its own setting says otherwise: the
// init's workers (Threads) never set it (16 init workers for Manticore made several S3 rebuilds
// run at once on the same child, and MariaDB 12.3's S3 engine crashed).
func TestRebuildThreadsAreTheirOwn(t *testing.T) {
	if rebuildThreadsOf(0) != 1 || rebuildThreadsOf(3) != 3 || rebuildThreadsOf(1000) != maxThreads {
		t.Fatalf("rebuild threads: %d %d %d", rebuildThreadsOf(0), rebuildThreadsOf(3), rebuildThreadsOf(1000))
	}
	cfg := wire.Config{Threads: 16}
	if rebuildThreadsOf(cfg.RebuildThreads) != 1 {
		t.Fatal("16 init workers must not rebuild 16 S3 partitions at once")
	}
}

// sealPacker records the seals and repoints of a round; fail makes the seal fail.
type sealPacker struct {
	calls []string
	fail  bool
}

func (*sealPacker) PackEngine() string { return "AriaPacked" }
func (p *sealPacker) Repoint(_ context.Context, _ *sqlx.Conn, _, _, partition, next string) error {
	p.calls = append(p.calls, "repoint "+partition+" "+next)
	return nil
}
func (*sealPacker) Seals() bool { return true }
func (p *sealPacker) Seal(_ context.Context, _ *sqlx.Conn, schema string, tables []string) error {
	p.calls = append(p.calls, "seal "+schema+" "+strings.Join(tables, ","))
	if p.fail {
		return context.DeadlineExceeded
	}
	return nil
}

// A sealed round (packed Aria): every partition's next table built first, one seal for all of
// them, then each repointed and its replaced table dropped; a failed seal drops every next table,
// repoints nothing, and fails every partition of the round.
func TestSealedRound(t *testing.T) {
	for _, fail := range []bool{false, true} {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		p := &sealPacker{fail: fail}
		rb := NewRebuilder(p)
		w := PartitionWork{Session: func(ctx context.Context) (*sqlx.Conn, error) { return sqlx.NewDb(db, "mysql").Connx(ctx) }}
		td := PartitionedDest{Schema: "dwh", Table: "t"}
		round := rb.newRound()
		if round == nil {
			t.Fatal("a Sealer that seals makes rounds")
		}
		for _, n := range []string{"1", "2"} {
			mock.ExpectExec("USE `dwh`").WillReturnResult(sqlmock.NewResult(0, 0))
			mock.ExpectExec("DROP TABLE IF EXISTS n" + n).WillReturnResult(sqlmock.NewResult(0, 0))
			mock.ExpectExec("BUILD n" + n).WillReturnResult(sqlmock.NewResult(0, 0))
		}
		mock.ExpectExec("USE `dwh`").WillReturnResult(sqlmock.NewResult(0, 0))
		for _, n := range []string{"1", "2"} {
			if fail {
				mock.ExpectExec("DROP TABLE IF EXISTS n" + n).WillReturnResult(sqlmock.NewResult(0, 0))
			} else {
				mock.ExpectExec("DROP old" + n).WillReturnResult(sqlmock.NewResult(0, 0))
			}
		}
		for _, n := range []string{"1", "2"} {
			if err := rb.runRebuild(context.Background(), w, td, "p"+n, "n"+n, []string{"DROP TABLE IF EXISTS n" + n, "BUILD n" + n}, []string{"DROP old" + n}, round); err != nil {
				t.Fatal(err)
			}
		}
		if len(p.calls) != 0 {
			t.Fatalf("sealed or repointed before the round's end: %v", p.calls)
		}
		failed := rb.finishRound(context.Background(), w, td, round)
		want := "seal dwh n1,n2 | repoint p1 n1 | repoint p2 n2"
		if fail {
			want = "seal dwh n1,n2"
		}
		if got := strings.Join(p.calls, " | "); got != want {
			t.Fatalf("fail %v: %s, want %s", fail, got, want)
		}
		if (len(failed) == 2) != fail {
			t.Fatalf("fail %v: failed %v", fail, failed)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(fail, err)
		}
		db.Close()
	}
	if NewRebuilder(packTo("S3")).newRound() != nil {
		t.Fatal("a Packer that does not seal: each partition repointed once built")
	}
}
