// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package moduleset

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The branch of an overlay path is its longest leading directories naming a ruleset, followed by
// a first archive directory.
func TestSplitOverlayPath(t *testing.T) {
	root := "mariadb.svc.mrm.db.cnf"
	branches := map[string]bool{root: true, root + ".generic": true, root + ".generic.enginespider": true, root + ".package.deb": true}
	isBranch := func(n string) bool { return branches[n] }
	roots := map[string]bool{"etc": true, "init": true, "bootstrap": true}
	for _, c := range []struct{ rel, ruleset, archive string }{
		{"generic/init/dbjobs_new", root + ".generic", "init/dbjobs_new"},
		{"generic/enginespider/etc/mysql/x.cnf", root + ".generic.enginespider", "etc/mysql/x.cnf"},
		{"package/deb/bootstrap/x86_64/bootstrap", root + ".package.deb", "bootstrap/x86_64/bootstrap"},
		{"etc/mysql/my.cnf", root, "etc/mysql/my.cnf"},
		{"generic/enginespidr/etc/x.cnf", "", ""}, // a typo of a branch: no archive root follows generic
		{"package/etc/x.cnf", "", ""},             // package itself is no branch here
		{"generic/init", "", ""},                  // a directory only
	} {
		r, a, ok := SplitOverlayPath(root, c.rel, isBranch, roots)
		if r != c.ruleset || a != c.archive || ok != (c.ruleset != "") {
			t.Errorf("%s: %q %q %v", c.rel, r, a, ok)
		}
	}
	for ms, want := range map[string]string{"mariadb.svc.mrm.db": "mariadb", "mariadb.svc.mrm.proxy": "proxy", "valkey.svc.mrm.db": "valkey", "mariadb.node.kernel": ""} {
		if dir, _, _ := OverlayRoot(ms); dir != want {
			t.Errorf("%s: %q", ms, dir)
		}
	}
	// one top directory per database product for the database moduleset
	for ms, want := range map[string]string{"mariadb.svc.mrm.db": "mariadb mysql percona", "mariadb.svc.mrm.proxy": "proxy", "valkey.svc.mrm.db": "valkey", "mariadb.node.kernel": ""} {
		if got := strings.Join(OverlayTops(ms), " "); got != want {
			t.Errorf("%s: tops %q", ms, got)
		}
	}
}

// Every database product directory carries the compliance's links; a file common to the products
// is one file, the others' copy a relative link to it, listed in the manifest with the file it
// shares; a link leaving the archive to no file of the overlay is refused.
func TestBuildOverlayProducts(t *testing.T) {
	tree, _ := filepath.Abs(filepath.Join(exports, "modulesets"))
	overlay := filepath.Join(t.TempDir(), "overlay")
	manifest := filepath.Join(filepath.Dir(overlay), OverlayManifest)
	mine := filepath.Join(overlay, "mariadb/generic/init/mine")
	os.MkdirAll(filepath.Dir(mine), 0o755)
	os.WriteFile(mine, []byte("#!/bin/sh\n"), 0o755)
	for _, p := range []string{"mysql", "percona"} {
		os.MkdirAll(filepath.Join(overlay, p, "generic/init"), 0o755)
		os.Symlink("../../../mariadb/generic/init/mine", filepath.Join(overlay, p, "generic/init/mine"))
	}
	if _, err := BuildOverlay(tree, overlay, manifest, false); err != nil {
		t.Fatal(err)
	}
	for _, p := range DatabaseProducts {
		if l, _ := os.Readlink(filepath.Join(overlay, p, "generic/enginespider/etc/mysql/conf.d/01_engine_spider.cnf")); l != "../replication-manager.d/engine_spider.cnf" {
			t.Errorf("%s: no compliance link: %q", p, l)
		}
	}
	data, _ := os.ReadFile(manifest)
	for _, want := range []string{
		"0755\tmariadb.svc.mrm.db.cnf.generic\tinit/mine\tmariadb/generic/init/mine\n",
		"0755\tmariadb.svc.mrm.db.cnf.generic\tinit/mine\tmysql/generic/init/mine\tmariadb/generic/init/mine\n",
		"0755\tmariadb.svc.mrm.db.cnf.generic\tinit/mine\tpercona/generic/init/mine\tmariadb/generic/init/mine\n",
	} {
		if !strings.Contains(string(data), want) {
			t.Errorf("manifest has no %q:\n%s", want, data)
		}
	}
	lines := ParseOverlayManifest(data)
	found := false
	for _, l := range lines {
		if l.Path == "mysql/generic/init/mine" {
			found = l.Source == "mariadb/generic/init/mine" && l.Target == "" && l.Mode == "0755"
		}
	}
	if !found {
		t.Errorf("the shared file parsed wrong: %+v", lines)
	}
	if problems, err := BuildOverlay(tree, overlay, manifest, true); err != nil || len(problems) != 0 {
		t.Fatalf("check after build: %v %v", problems, err)
	}
	os.Remove(mine)
	if _, err := BuildOverlay(tree, overlay, manifest, false); err == nil || !strings.Contains(err.Error(), "a link to no file") {
		t.Errorf("a shared link to no file accepted: %v", err)
	}
}

// BuildOverlay links every file and symbolic link of each branch at its archive path, leaves a
// real file in place of its link and lists it in the manifest with its mode, rewrites a stale link,
// removes an extra one, refuses a directory that is no branch; check names what build would do.
func TestBuildOverlay(t *testing.T) {
	tree, _ := filepath.Abs(filepath.Join(exports, "modulesets"))
	overlay := filepath.Join(t.TempDir(), "overlay")
	manifest := filepath.Join(filepath.Dir(overlay), OverlayManifest)
	spider := filepath.Join(overlay, "mariadb/generic/etc/mysql/replication-manager.d/engine_spider.cnf")
	mine := filepath.Join(overlay, "mariadb/generic/init/mine")
	os.MkdirAll(filepath.Dir(mine), 0o755)
	os.WriteFile(mine, []byte("#!/bin/sh\n"), 0o755)
	if problems, err := BuildOverlay(tree, overlay, manifest, true); err != nil || len(problems) == 0 {
		t.Fatalf("check of an empty overlay: %v %v", problems, err)
	}
	if _, err := BuildOverlay(tree, overlay, manifest, false); err != nil {
		t.Fatal(err)
	}
	target, err := os.Readlink(spider)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(spider); err != nil || !strings.Contains(target, "opensvc/modulesets/mariadb.svc.mrm.db/rulesets/mariadb.svc.mrm.db.cnf.generic/") || len(got) == 0 {
		t.Fatalf("link %s -> %s: %v", spider, target, err)
	}
	if l, _ := os.Readlink(filepath.Join(overlay, "mariadb/generic/enginespider/etc/mysql/conf.d/01_engine_spider.cnf")); l != "../replication-manager.d/engine_spider.cnf" {
		t.Errorf("the activation link of a tag is the compliance's relative link: %q", l)
	}
	if l, _ := os.Readlink(filepath.Join(overlay, "proxy/haproxy/init/checkmaster")); l == "" {
		t.Error("no link in the proxies' haproxy branch")
	}
	if problems, err := BuildOverlay(tree, overlay, manifest, true); err != nil || len(problems) != 0 {
		t.Fatalf("check after build: %v %v", problems, err)
	}
	data, _ := os.ReadFile(manifest)
	if !strings.Contains(string(data), "0755\tmariadb.svc.mrm.db.cnf.generic\tinit/mine\tmariadb/generic/init/mine\n") || strings.Contains(string(data), "engine_spider") {
		t.Fatalf("manifest:\n%s", data)
	}

	// a real file in place of a link replaces it; the build leaves it alone
	os.Remove(spider)
	os.WriteFile(spider, []byte("[mysqld]\n"), 0o644)
	if problems, _ := BuildOverlay(tree, overlay, manifest, true); len(problems) != 1 || !strings.Contains(problems[0], "differs") {
		t.Fatalf("a replacement not seen: %v", problems)
	}
	BuildOverlay(tree, overlay, manifest, false)
	if got, _ := os.ReadFile(spider); string(got) != "[mysqld]\n" {
		t.Fatal("the build overwrote a real file")
	}
	data, _ = os.ReadFile(manifest)
	if !strings.Contains(string(data), "0644\tmariadb.svc.mrm.db.cnf.generic\tetc/mysql/replication-manager.d/engine_spider.cnf\t") {
		t.Fatalf("manifest:\n%s", data)
	}

	// a stale and an extra link, then a missing one
	ls := filepath.Join(overlay, "mariadb/generic/etc/mysql/replication-manager.d/engine_s3.cnf")
	os.Remove(ls)
	os.Symlink("../../../../opensvc/modulesets/gone", ls)
	extra := filepath.Join(overlay, "mariadb/generic/etc/mysql/gone.cnf")
	os.Symlink("../../../../../opensvc/modulesets/x/gone.cnf", extra)
	problems, _ := BuildOverlay(tree, overlay, manifest, true)
	if strings.Join(problems, ",") != "extra link mariadb/generic/etc/mysql/gone.cnf,stale link mariadb/generic/etc/mysql/replication-manager.d/engine_s3.cnf" {
		t.Fatalf("%v", problems)
	}
	BuildOverlay(tree, overlay, manifest, false)
	if _, err := os.Lstat(extra); !os.IsNotExist(err) {
		t.Error("the extra link kept")
	}
	os.Remove(ls)
	if problems, _ := BuildOverlay(tree, overlay, manifest, true); len(problems) != 1 || !strings.HasPrefix(problems[0], "missing link") {
		t.Fatalf("%v", problems)
	}

	// a file in no branch, a top directory naming no moduleset
	bad := filepath.Join(overlay, "mariadb/generic/enginespidr/etc/x.cnf")
	os.MkdirAll(filepath.Dir(bad), 0o755)
	os.WriteFile(bad, nil, 0o644)
	if _, err := BuildOverlay(tree, overlay, manifest, false); err == nil || !strings.Contains(err.Error(), "matches no compliance branch") {
		t.Errorf("a typo of a branch accepted: %v", err)
	}
	os.RemoveAll(filepath.Join(overlay, "mariadb/generic/enginespidr"))
	os.MkdirAll(filepath.Join(overlay, "nosuch/generic"), 0o755)
	if _, err := BuildOverlay(tree, overlay, manifest, false); err == nil || !strings.Contains(err.Error(), "names no moduleset") {
		t.Errorf("an unknown top directory accepted: %v", err)
	}
}

// The overlay of the repository is what make modulesets writes: its links and its manifest.
func TestOverlayIsTheBuild(t *testing.T) {
	problems, err := BuildOverlay(filepath.Join(exports, "modulesets"), "../../share/configurator/overlay", "../../share/configurator/"+OverlayManifest, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range problems {
		t.Errorf("share/configurator/overlay is not what make modulesets writes: %s", p)
	}
}

// The file variables without a content of their own (an empty file, a reference) get a content file
// beside their ruleset, which the overlay links; the build ignores it.
func TestInlineFilesDecompiled(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(exports, "moduleset_mariadb.svc.mrm.db.json"))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := Decompile(data, dir); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"mariadb.svc.mrm.db.cnf.deb/post_bootstrap", "mariadb.svc.mrm.db.cnf.docker.secssl/db_cnf_sslca.pem"} {
		if _, err := os.Stat(filepath.Join(dir, rulesetsDir, f)); err != nil {
			t.Errorf("%s: %v", f, err)
		}
	}
	if l, err := os.Readlink("../../share/configurator/overlay/mariadb/deb/init/post_bootstrap"); err != nil || !strings.HasSuffix(l, "mariadb.svc.mrm.db.cnf.deb/post_bootstrap") {
		t.Errorf("post_bootstrap not linked in the deb branch: %q %v", l, err)
	}
}
