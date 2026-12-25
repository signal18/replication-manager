// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package moduleset

import (
	"bytes"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
)

// The host scripts (SERVICE_DESCRIPTION.md section 8, OVERLAY.md) live in the configurator overlay
// (decided 25/12): <product>/<deb|rpm|package/deb|package/rpm>/bootstrap/<arch>/<script> for the
// database servers, proxy/<haproxy|proxysql/default>/bootstrap/<arch>/<script> for the proxies, and
// reach the server's config.tar.gz at bootstrap/<arch>/<script>. Only the entry bootstrap, which
// downloads the archive, is served raw over HTTP (share/dashboard/static/configurator/onpremise/
// <packaging>/<os>/<product>/bootstrap, which the hosts download first): ServedBootstraps, built
// from the overlay's bootstrap/x86_64/bootstrap (make modulesets). The other scripts come from the
// archive.

// HostRulesetSegment names a ruleset of the host scripts, as the exports carried them on 24/12: no
// export has one any more; a pull copy that still does is not rendered.
const HostRulesetSegment = ".cnf.host."

// servedArch is the architecture of the served entry bootstraps (a shell script, the same for
// every architecture until one differs).
const servedArch = "x86_64"

// servedDirs maps a database product's overlay branch to its served directory; the proxies' branch
// to its product.
var servedDirs = map[string]string{"deb": "repository/debian", "rpm": "repository/redhat", "package/deb": "package/linux"}

// ProxyBootstrapDir is the overlay branch of a proxy product's host scripts (proxy/<dir>/bootstrap/):
// "" for a product without one.
func ProxyBootstrapDir(product string) string {
	switch product {
	case "haproxy":
		return "haproxy"
	case "proxysql":
		return "proxysql/default"
	}
	return ""
}

// ServedBootstraps are the files of the served tree the overlay at overlay gives: path under the
// served tree -> content. A database product's entry bootstrap is served in the directory of its
// branch; a proxy's, the same for every OS, in the three.
func ServedBootstraps(overlay string) (map[string][]byte, error) {
	out := map[string][]byte{}
	add := func(src, served string) error {
		data, err := os.ReadFile(filepath.Join(overlay, filepath.FromSlash(src), "bootstrap", servedArch, "bootstrap"))
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			return err
		}
		if strings.Contains(string(data), "%%ENV:") {
			return fmt.Errorf("%s: an entry bootstrap is served raw, it cannot need %%%%ENV%%%%", src)
		}
		out[path.Join(served, "bootstrap")] = data
		return nil
	}
	branches := make([]string, 0, len(servedDirs))
	for b := range servedDirs {
		branches = append(branches, b)
	}
	sort.Strings(branches)
	for _, product := range DatabaseProducts {
		for _, b := range branches {
			if err := add(path.Join(product, b), path.Join(servedDirs[b], product)); err != nil {
				return nil, err
			}
		}
	}
	for _, product := range []string{"haproxy", "proxysql"} {
		for _, b := range branches {
			if err := add(path.Join("proxy", ProxyBootstrapDir(product)), path.Join(servedDirs[b], product)); err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}

// BuildServedBootstraps writes the served tree static from the overlay and removes what it does not
// give, or, with check, names every file that differs, is missing or is not the build.
func BuildServedBootstraps(overlay, static string, check bool) ([]string, error) {
	files, err := ServedBootstraps(overlay)
	if err != nil {
		return nil, err
	}
	var differ []string
	for p, content := range files {
		full := filepath.Join(static, filepath.FromSlash(p))
		if check {
			if have, err := os.ReadFile(full); err != nil || !bytes.Equal(have, content) {
				differ = append(differ, full)
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			return nil, err
		}
		if err := os.WriteFile(full, content, 0o644); err != nil {
			return nil, err
		}
	}
	var extra []string
	err = filepath.WalkDir(static, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(static, p)
		if _, ok := files[filepath.ToSlash(rel)]; !ok {
			extra = append(extra, p)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	for _, p := range extra {
		if check {
			differ = append(differ, p+" (not an entry bootstrap of the overlay)")
		} else if err := os.Remove(p); err != nil {
			return nil, err
		}
	}
	sort.Strings(differ)
	return differ, nil
}
