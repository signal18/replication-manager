// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package moduleset

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const exports = "../../share/opensvc"

// Every export decompiles into a tree that builds it back byte for byte.
func TestRoundTrip(t *testing.T) {
	files, _ := filepath.Glob(filepath.Join(exports, "moduleset_*.json"))
	if len(files) == 0 {
		t.Fatal("no moduleset export")
	}
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		dir := t.TempDir()
		if err := Decompile(data, dir); err != nil {
			t.Errorf("%s: %s", filepath.Base(f), err)
			continue
		}
		built, err := Build(dir)
		if err != nil {
			t.Errorf("%s: %s", filepath.Base(f), err)
			continue
		}
		if !bytes.Equal(built, data) {
			i := 0
			for i < len(built) && i < len(data) && built[i] == data[i] {
				i++
			}
			lo := max(0, i-80)
			t.Errorf("%s: built differs at byte %d:\n got  %q\n want %q", filepath.Base(f), i, built[lo:min(len(built), i+80)], data[lo:min(len(data), i+80)])
		}
	}
}

// Python's escaping: non-ASCII escaped in an ASCII style, kept otherwise; control characters
// as \u00xx.
func TestQuote(t *testing.T) {
	v := Str("é\x01\"\\\n😀~\x7f")
	if got := string(Encode(v, Style{ASCII: true})); got != `"\u00e9\u0001\"\\\n\ud83d\ude00~\u007f"` {
		t.Errorf("ascii: %s", got)
	}
	if got := string(Encode(v, Style{})); got != "\"é\\u0001\\\"\\\\\\n😀~\x7f\"" {
		t.Errorf("utf-8: %s", got)
	}
}

// The tree share/opensvc/modulesets is the decompile of the collector's exports (make modulesets):
// every export decompiles into its directory file for file, and every directory has its export.
func TestTreeIsTheDecompileOfTheExports(t *testing.T) {
	tree := filepath.Join(exports, "modulesets")
	files, _ := filepath.Glob(filepath.Join(exports, "moduleset_*.json"))
	have := map[string]bool{}
	for _, f := range files {
		name := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(f), "moduleset_"), ".json")
		have[name] = true
		data, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		dir := t.TempDir()
		if err := Decompile(data, dir); err != nil {
			t.Fatal(err)
		}
		filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			rel, _ := filepath.Rel(dir, p)
			want, _ := os.ReadFile(p)
			if got, err := os.ReadFile(filepath.Join(tree, name, rel)); err != nil || !bytes.Equal(got, want) {
				t.Errorf("share/opensvc/modulesets/%s/%s is not the decompile of its export (make modulesets)", name, rel)
			}
			return nil
		})
	}
	names, err := Names(tree)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range names {
		if !have[n] {
			t.Errorf("share/opensvc/modulesets/%s has no export", n)
		}
	}
}

// The served entry bootstraps (share/dashboard/static/configurator/onpremise) are the build of
// the overlay's bootstrap/x86_64/bootstrap, file for file, and nothing else is served: one per
// database product and OS branch, the proxies' in every OS directory; no export carries a host
// scripts' ruleset any more.
func TestServedBootstrapsAreTheBuild(t *testing.T) {
	differ, err := BuildServedBootstraps("../../share/configurator/overlay", "../../share/dashboard/static/configurator/onpremise", true)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range differ {
		t.Errorf("not the build of the overlay (make modulesets): %s", d)
	}
	files, err := ServedBootstraps("../../share/configurator/overlay")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"repository/debian/mariadb/bootstrap", "repository/redhat/mariadb/bootstrap", "package/linux/mariadb/bootstrap",
		"repository/debian/mysql/bootstrap", "repository/redhat/mysql/bootstrap", "package/linux/mysql/bootstrap", "repository/debian/percona/bootstrap", "package/linux/percona/bootstrap", "repository/redhat/percona/bootstrap",
		"repository/debian/haproxy/bootstrap", "repository/redhat/proxysql/bootstrap", "package/linux/proxysql/bootstrap"} {
		if len(files[want]) == 0 {
			t.Errorf("%s not served", want)
		}
	}
	for p := range files {
		if !strings.HasSuffix(p, "/bootstrap") {
			t.Errorf("%s served: only the entry bootstrap is", p)
		}
	}
	names, _ := Names(filepath.Join(exports, "modulesets"))
	for _, ms := range names {
		dirs, _ := os.ReadDir(filepath.Join(exports, "modulesets", ms, rulesetsDir))
		for _, d := range dirs {
			if strings.Contains(d.Name(), HostRulesetSegment) {
				t.Errorf("%s: a host scripts' ruleset in the export", d.Name())
			}
		}
	}
}

// A file variable's "imposed" values (#2696, cluster/configurator/db_imposed.go) are one more key
// of its $value: the build writes them into the export's var_value, beside path and fmt (what the
// feed gives the collector), and the decompile gives the same tree back.
func TestImposedValuesTravelInTheFileValue(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(exports, "moduleset_mariadb.svc.mrm.db.json"))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := Decompile(data, dir); err != nil {
		t.Fatal(err)
	}
	rs := filepath.Join(dir, "rulesets", "mariadb.svc.mrm.db.cnf.generic", "ruleset.json")
	tree, err := os.ReadFile(rs)
	if err != nil {
		t.Fatal(err)
	}
	const anchor = `"fmt": "@file:db_cnf_default_memory.cnf"`
	if !bytes.Contains(tree, []byte(anchor)) {
		t.Fatal("anchor not in the tree")
	}
	imposed := anchor + `,
          "imposed": [{"flavor": "MariaDB", "from": "11.4", "name": "innodb_log_file_size", "value": "1G"}]`
	if err := os.WriteFile(rs, bytes.Replace(tree, []byte(anchor), []byte(imposed), 1), 0o644); err != nil {
		t.Fatal(err)
	}
	built, err := Build(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(built, []byte(`\"imposed\":[{\"flavor\":\"MariaDB\",\"from\":\"11.4\",\"name\":\"innodb_log_file_size\",\"value\":\"1G\"}]`)) {
		t.Fatal("the export's var_value does not carry the imposed values")
	}
	again := t.TempDir()
	if err := Decompile(built, again); err != nil {
		t.Fatal(err)
	}
	rebuilt, err := Build(again)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(rebuilt, built) {
		t.Fatal("an export with imposed values does not round trip")
	}
}
