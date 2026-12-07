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
	mc := appTargetConfig(app)
	if mc.ReadTimeout != appTargetIOTimeout || mc.WriteTimeout != appTargetIOTimeout || len(mc.Params) != 0 {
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
