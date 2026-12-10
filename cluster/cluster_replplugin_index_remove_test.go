// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/signal18/replication-manager/config"
)

// A removed index leaves no file behind: its TOML, State, checkpoints, its spool and the State of
// each of its versions' streams; a reload keeps its TOML and its spool. (Its tables on the child:
// dbhelper.ListIndexObjects / DropIndexObjects, tested there.)
func TestRemovedIndexLeavesNoFile(t *testing.T) {
	cl := &Cluster{Name: "dwh", Conf: &config.Config{WorkingDir: t.TempDir()}}
	dir := t.TempDir()
	path := filepath.Join(dir, "index-sales_ap.toml")
	files := []string{path, filepath.Join(dir, "index-sales_ap.state.json"), filepath.Join(dir, "index-sales_ap.6a0249a52c7744a4bcef3329e783000a.state.json"),
		filepath.Join(dir, "index-sales_ap.v-6a0249a52c7744a4bcef3329e783000a.state.json"), filepath.Join(dir, "index-sales_ap.spool", "part-1"),
		filepath.Join(dir, "index-sales_apx.state.json")}
	for _, f := range files {
		if err := os.MkdirAll(filepath.Dir(f), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f, []byte("x"), 0o640); err != nil {
			t.Fatal(err)
		}
	}
	// a reload: its TOML and spool kept
	if err := cl.purgeReplPluginIndexFiles(path, "sales_ap", "dwh", "sales_ap", true); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{path, filepath.Join(dir, "index-sales_ap.spool", "part-1")} {
		if _, err := os.Stat(f); err != nil {
			t.Fatalf("a reload removed %s", f)
		}
	}
	if err := cl.purgeReplPluginIndexFiles(path, "sales_ap", "dwh", "sales_ap", false); err != nil {
		t.Fatal(err)
	}
	for _, f := range files[:5] {
		if _, err := os.Stat(f); !os.IsNotExist(err) {
			t.Fatalf("%s left after the removal", f)
		}
	}
	if _, err := os.Stat(files[5]); err != nil {
		t.Fatal("another index's file removed")
	}
}
