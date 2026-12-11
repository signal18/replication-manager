// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package configurator

import (
	"strings"
	"testing"

	"github.com/signal18/replication-manager/config"
	"github.com/sirupsen/logrus"
)

// The S3 engine's cnf has a comment that mentions mariadb_command without being one ("read at start
// only (no mariadb_command)"). It stopped the dynamic config with "separator ':' not found", and the
// apply of every tag (SetDBDynamicConfig, filter "") lost the commands of the tags read after it.
// Now such a line is skipped: the s3 tag alone gives no command and no error, and with s3 on, the
// commands of the other tags (spider) are all there.
func TestDynamicConfigSkipsCommentsMentioningTheCommand(t *testing.T) {
	var c Configurator
	c.SetLogger(logrus.New())
	c.SetConfig(config.Config{ProvDBConfig: true})
	if err := c.loadModule(TypeDB); err != nil {
		t.Fatal(err)
	}
	c.SetTags(TypeDB, []string{"docker", "innodb", "s3", "spider"})
	datadir := t.TempDir()
	if err := c.GenerateDatabaseConfig(datadir, t.TempDir(), "/usr", map[string]string{}, "test", true, nil); err != nil {
		t.Fatal(err)
	}
	got, err := c.GetDatabaseDynamicConfig("s3", "mariadb_command", datadir)
	if err != nil {
		t.Fatalf("the s3 tag's comment stopped the dynamic config: %v", err)
	}
	if strings.TrimSpace(got) != "" {
		t.Fatalf("the s3 tag has no dynamic command, got %q", got)
	}
	all, err := c.GetDatabaseDynamicConfig("", "mariadb_command", datadir)
	if err != nil {
		t.Fatalf("filter \"\": %v", err)
	}
	if !strings.Contains(all, "INSTALL SONAME 'ha_spider'") {
		t.Fatalf("with s3 on, the spider tag's commands are missing from the apply of every tag: %q", all)
	}
	if !strings.Contains(all, "SET GLOBAL optimizer_search_depth") {
		t.Fatalf("a \"# # mariadb_command:\" line (optimizer) is a command as before: %q", all)
	}
	if strings.Contains(all, "read at start only") {
		t.Fatalf("a comment was taken as a command: %q", all)
	}
}
