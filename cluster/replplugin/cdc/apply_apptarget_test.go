// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"testing"

	"github.com/signal18/replication-manager/cluster/replplugin/wire"
)

// An app target (Manticore over the MySQL protocol): its connections pooled and every read and
// write bounded, its handshake included; a SQL target keeps its session pool unchanged.
func TestAppTargetDB(t *testing.T) {
	app := wire.Config{Threads: 16, Target: wire.Endpoint{Host: "127.0.0.1", Port: 9306}, Indexes: []wire.Index{{TargetEngine: "manticore"}}}
	sql := wire.Config{Threads: 16, Target: wire.Endpoint{Host: "127.0.0.1", Port: 3306}, Indexes: []wire.Index{{TargetEngine: "innodb"}}}
	if !app.TargetIsApp() || sql.TargetIsApp() {
		t.Fatal("TargetIsApp")
	}
	mc := targetConfig(app)
	if mc.ReadTimeout != targetIOTimeout || mc.WriteTimeout != targetIOTimeout || len(mc.Params) != 0 {
		t.Fatalf("%+v", mc)
	}
	db, err := TargetDB(app)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if got := db.Stats().MaxOpenConnections; got != targetPoolSize(app) {
		t.Fatalf("max open %d", got)
	}
}

// A MariaDB or MySQL target is bounded too, its handshake included, and keeps its session rules:
// sql_log_bin=0 for an index stream, no idle connection.
func TestSQLTargetDBBounded(t *testing.T) {
	cfg := wire.Config{Threads: 4, Target: wire.Endpoint{Host: "127.0.0.1", Port: 3306}, Indexes: []wire.Index{{Name: "i", TargetEngine: "innodb"}}}
	mc := targetConfig(cfg)
	if mc.ReadTimeout != targetIOTimeout || mc.WriteTimeout != targetIOTimeout || mc.Timeout <= 0 {
		t.Fatalf("%+v", mc)
	}
	if !cfg.TargetNoBinlog() || len(mc.Params) == 0 {
		t.Fatalf("an index stream's target lost its sql_log_bin=0: %v %v", cfg.TargetNoBinlog(), mc.Params)
	}
	db, err := TargetDB(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if got := db.Stats().MaxOpenConnections; got != targetPoolSize(cfg) {
		t.Fatalf("max open %d", got)
	}
}
