// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package pgdest

import (
	"strings"
	"testing"

	"github.com/signal18/replication-manager/plugins/replication/wire"
)

func TestPostgreSQLRefusesIndexModeInPublicEdition(t *testing.T) {
	var d PostgreSQL
	if why := d.RefuseMode(wire.IndexModeTable); why != "" {
		t.Errorf("table mode refused: %s", why)
	}
	for _, m := range []string{"", wire.IndexModeIndex} {
		if why := d.RefuseMode(m); !strings.Contains(why, "enterprise edition") {
			t.Errorf("mode %q: %q", m, why)
		}
	}
	if why := d.RefuseEngine("InnoDB"); why == "" {
		t.Error("an engine accepted")
	}
}
