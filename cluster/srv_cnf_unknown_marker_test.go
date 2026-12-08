// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Authors: Stephane Varoqui <svaroqui@gmail.com>
// License: GNU General Public License, version 3. Redistribution/Reuse of this code is permitted under the GNU v3 license, as an additional term ALL code must carry the original Author(s) credit in comment form.
// See LICENSE in this directory for the integral text.

package cluster

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/state"
)

// A variable the running server reports is never unknown, whatever the config check said: the
// check ran without the server's plugin directory and marked every engine variable (rocksdb_*,
// spider_*, s3_*) of a server where those engines were active. Read before the runtime values,
// the marker is dropped at the write: 03_agreed.cnf carries no "agreed:unknown-variable" for it.
// A variable the server does not report keeps its marker.
func TestUnknownMarkerOfAReportedVariable(t *testing.T) {
	cl := &Cluster{Conf: &config.Config{WorkingDir: t.TempDir()}, Name: "c1", ConfigStateMachine: new(state.StateMachine), preservedVarsLoaded: true}
	cl.ConfigStateMachine.Init()
	s := &ServerMonitor{URL: "db1:3306", Id: "db1", ClusterGroup: cl, Datadir: t.TempDir(), VariablesMap: config.NewVariablesMap()}
	cl.Servers = []*ServerMonitor{s}
	reported := config.NewVariableState("rocksdb_max_open_files")
	reported.SetRuntimeValue("-1")
	s.VariablesMap.Set("rocksdb_max_open_files", reported)

	cnf := filepath.Join(t.TempDir(), "config.cnf")
	content := "[mysqld]\nloose_rocksdb_max_open_files=-1\n# unknown:loose_rocksdb_max_open_files=-1\n# unknown:spider_nosuch=1\n# unknown:s3_block_size=4M\n"
	if err := os.WriteFile(cnf, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
	if err := s.ReadVariablesFromConfigFile(cnf, "config", true); err != nil {
		t.Fatal(err)
	}
	if v := s.VariablesMap.Get("rocksdb_max_open_files"); v == nil || v.PreservedSource == "unknown-variable" {
		t.Fatalf("a reported variable marked unknown: %+v", v)
	}
	if v := s.VariablesMap.Get("spider_nosuch"); v == nil || v.PreservedSource != "unknown-variable" {
		t.Fatalf("an unreported variable lost its marker: %+v", v)
	}
	// s3_block_size marked before the server reported it: the runtime value arrives after
	s.VariablesMap.Get("s3_block_size").SetRuntimeValue("4194304")
	if err := s.WritePreservedVariables(); err != nil {
		t.Fatal(err)
	}
	agr, _ := os.ReadFile(filepath.Join(s.Datadir, "03_agreed.cnf"))
	if strings.Contains(string(agr), "s3_block_size") || strings.Contains(string(agr), "rocksdb_max_open_files") {
		t.Fatalf("a reported variable in the agreed file:\n%s", agr)
	}
	if !strings.Contains(string(agr), "# agreed:unknown-variable\nloose_spider_nosuch=1") {
		t.Fatalf("the unknown variable is not in the agreed file:\n%s", agr)
	}
}
