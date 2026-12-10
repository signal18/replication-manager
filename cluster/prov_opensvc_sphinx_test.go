// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"strings"
	"testing"
)

// The Sphinx container takes its paths and its command from the image: the 2016 leodido image as
// before, the official Manticore image with its own directories, the indexer then searchd in the
// foreground.
func TestSphinxLayoutOfImage(t *testing.T) {
	old := sphinxLayoutOf("leodido/sphinxsearch")
	if old.manticore || old.command != "indexall.sh" || !strings.Contains(old.mounts("/b"), "/b/etc/sphinx:/usr/local/etc:rw") || !strings.Contains(old.mounts("/b"), "/b/data:/var/idx/sphinx:rw") {
		t.Fatalf("leodido: %+v %s", old, old.mounts("/b"))
	}
	for _, img := range []string{"manticoresearch/manticore:32.1.3", "docker.io/manticoresearch/manticore:32.1.3"} {
		m := sphinxLayoutOf(img)
		if !m.manticore || m.entrypoint != "/bin/sh" || !strings.Contains(m.command, "indexer --all") || !strings.Contains(m.command, "searchd --nodetach") {
			t.Fatalf("%s: %+v", img, m)
		}
		if got := m.runArgs("/b"); !strings.Contains(got, "-v /b/etc/manticoresearch:/etc/manticoresearch:rw") || !strings.Contains(got, "-v /b/data:/var/lib/manticore:rw") || !strings.Contains(got, "-v /b/log:/var/log/manticore:rw") {
			t.Fatalf("%s run args: %s", img, got)
		}
	}
}

// manticore.conf: searchd on the SphinxQL and API ports; the plain index of the query on the
// master only when a query is set, its newlines flattened.
func TestManticoreConf(t *testing.T) {
	c := manticoreConf("customers", "SELECT c_id, c_data\nFROM dwh.customer1", "db1", "3306", "repman", "pw", "9306", "9312")
	for _, want := range []string{"source customers_src", "sql_host = db1", "sql_port = 3306", "sql_query = SELECT c_id, c_data FROM dwh.customer1", "index customers", "path = /var/lib/manticore/customers", "listen = 9306:mysql41", "listen = 9312"} {
		if !strings.Contains(c, want) {
			t.Fatalf("missing %q in\n%s", want, c)
		}
	}
	if c := manticoreConf("x", "", "db1", "3306", "u", "p", "9306", "9312"); strings.Contains(c, "source") || !strings.Contains(c, "searchd") {
		t.Fatalf("no query: %s", c)
	}
}
