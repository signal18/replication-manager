// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/signal18/replication-manager/config"
)

// TestReadTemplateContentNeverWrites: a local template whose canonical form differs (no
// app-config-version: the reader stamps it) is read in its canonical form and left as it was by
// ReadTemplateContent, the assistant's read; GetTemplateContent, the GUI's, still rewrites it.
func TestReadTemplateContentNeverWrites(t *testing.T) {
	dir := t.TempDir()
	cl := &Cluster{Name: "c1", Conf: &config.Config{WorkingDir: dir}}
	path := filepath.Join(GlobalTemplatesRoot(dir), "web", "nginx.toml")
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	legacy := "app-port = \"80\"\nprov-app-docker-img = \"nginx:1\"\n"
	if err := os.WriteFile(path, []byte(legacy), 0o640); err != nil {
		t.Fatal(err)
	}
	content, err := cl.ReadTemplateContent("web/nginx")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(content), "app-config-version") {
		t.Fatalf("read in its canonical form: %s", content)
	}
	if b, _ := os.ReadFile(path); string(b) != legacy {
		t.Fatalf("ReadTemplateContent rewrote the local copy: %q", b)
	}
	if _, err := cl.GetTemplateContent("web/nginx"); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(path); string(b) == legacy {
		t.Fatal("GetTemplateContent rewrites a non-canonical local copy (the difference this test relies on)")
	}
}

// TestReadTemplateContentNeverSyncs: a template that is neither local nor in the repository cache
// is an error for ReadTemplateContent, which never syncs nor clones the repository (no cache is
// created, nothing is fetched), whatever its configuration.
func TestReadTemplateContentNeverSyncs(t *testing.T) {
	dir := t.TempDir()
	cl := &Cluster{Name: "c1", Conf: &config.Config{WorkingDir: dir, ProvAppTemplateRepo: "https://templates.example.invalid/apps.git"}}
	if _, err := cl.ReadTemplateContent("wordpress/wordpress"); err == nil {
		t.Fatal("a template not read yet is an error")
	}
	cache, err := cl.Conf.ResolveAppTemplateRepoCacheDir()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(cache); !os.IsNotExist(err) {
		t.Fatalf("the repository cache was created (a clone was tried): %v", err)
	}
}
