// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"context"
	"github.com/signal18/replication-manager/cluster/replplugin/wire"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
)

type packTo string

func (p packTo) PackEngine() string { return string(p) }

// The shared rebuild path's names and defaults; its scheduling and statements are exercised by the
// packers built on it (the S3 partitions plugin's tests).
func TestRebuilderBasics(t *testing.T) {
	if r, d := DeltaNames("events", "a", "ev"); r != "cdc_events_a_ev_replace" || d != "cdc_events_a_ev_delete" || AppliedName("events", "a", "ev") != "cdc_events_a_ev_applied" {
		t.Fatal("the delta tables' names")
	}
	if n, err := WorkTable("ev", "p20261101"); err != nil || n != "ev_w_p20261101" {
		t.Fatalf("work table %q %v", n, err)
	}
	if _, err := WorkTable(strings.Repeat("t", 60), "p20261101"); err == nil {
		t.Fatal("a work table over 64 characters must be refused")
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

// The engine DDL of the partition rebuilds (pack, exchange, drop) is told apart from the copies
// and deltas, which still run in parallel.
func TestEngineDDL(t *testing.T) {
	for q, want := range map[string]bool{
		"ALTER TABLE `dwh`.`t_w_p0` ENGINE=S3":                                        true,
		"ALTER TABLE `dwh`.`t` EXCHANGE PARTITION p0 WITH TABLE `dwh`.`t_w_p0`":       true,
		"DROP TABLE IF EXISTS `dwh`.`t_w_p0`":                                         true,
		"INSERT INTO `dwh`.`t_w_p0` SELECT t.*, 0 FROM `dwh`.`t` PARTITION (p0) AS t": true,
		"INSERT INTO `dwh`.`t_w_p0` SELECT * FROM `replication_manager_schema`.`d`":   false,
		"ALTER TABLE `dwh`.`t_w_p0` DROP COLUMN `_cdc_seq`":                           false,
	} {
		if engineDDL(q) != want {
			t.Fatalf("%s: %v", q, !want)
		}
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
