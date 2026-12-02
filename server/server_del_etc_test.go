// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package server

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/signal18/replication-manager/config"
)

// A cluster whose [section] is in a configuration file outside the working directory (/etc)
// is reported with that file; one defined only in the working directory is not.
func TestClusterDefinedInEtc(t *testing.T) {
	etc := t.TempDir()
	work := t.TempDir()
	etcFile := filepath.Join(etc, "bench.toml")
	if err := os.WriteFile(etcFile, []byte("[bench]\ndb-servers-hosts = \"db1,db2\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	workFile := filepath.Join(work, "dyn", "dyn.toml")
	if err := os.MkdirAll(filepath.Dir(workFile), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(workFile, []byte("[dyn]\ndb-servers-hosts = \"db1\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	repman := &ReplicationManager{Conf: &config.Config{WorkingDir: work}, ConfigPathList: []string{etcFile, workFile}}

	if got := repman.clusterDefinedInEtc("bench"); got != etcFile {
		t.Fatalf("bench is defined in %s, got %q", etcFile, got)
	}
	if got := repman.clusterDefinedInEtc("dyn"); got != "" {
		t.Fatalf("dyn is defined in the working directory only, got %q", got)
	}
	if got := repman.clusterDefinedInEtc("absent"); got != "" {
		t.Fatalf("absent is defined nowhere, got %q", got)
	}
}
