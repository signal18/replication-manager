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

// The host scripts (SERVICE_DESCRIPTION.md section 8) live in the moduleset tree only: a ruleset
// <moduleset>.cnf.host.<packaging>.<os>.<product> holds the scripts of one product for one
// packaging and OS family, each a file variable at init/host/<product>/<file> of config.tar.gz.
// The tree served raw over HTTP (share/dashboard/static/configurator/onpremise/<packaging>/<os>/
// <product>/<file>, which the hosts download their bootstrap from) is their build (HostScripts,
// make modulesets): raw content; a file that needs an %%ENV%% substituted (the allocator's
// systemd drop-in) is in config.tar.gz only.

// HostRulesetSegment names a ruleset of the host scripts.
const HostRulesetSegment = ".cnf.host."

// HostScriptDir is the directory of the served tree of a host scripts' ruleset, and whether name
// is one.
func HostScriptDir(name string) (string, bool) {
	i := strings.Index(name, HostRulesetSegment)
	if i < 0 {
		return "", false
	}
	parts := strings.Split(name[i+len(HostRulesetSegment):], ".")
	if len(parts) != 3 {
		return "", false
	}
	return path.Join(parts...), true
}

// HostScripts are the files of the served tree the moduleset tree at tree gives: path under the
// served tree -> content.
func HostScripts(tree string) (map[string][]byte, error) {
	names, err := Names(tree)
	if err != nil {
		return nil, err
	}
	out := map[string][]byte{}
	for _, ms := range names {
		dirs, err := os.ReadDir(filepath.Join(tree, ms, rulesetsDir))
		if err != nil {
			return nil, err
		}
		for _, d := range dirs {
			dir, ok := HostScriptDir(d.Name())
			if !ok {
				continue
			}
			r, err := buildRuleset(filepath.Join(tree, ms, rulesetsDir, d.Name()))
			if err != nil {
				return nil, fmt.Errorf("ruleset %s: %w", d.Name(), err)
			}
			vars, _ := r.Get("variables")
			for _, v := range vars.Items {
				raw, _ := v.Get("var_value")
				inner, err := Parse([]byte(raw.Text))
				if err != nil {
					return nil, fmt.Errorf("ruleset %s: %w", d.Name(), err)
				}
				p, _ := inner.Get("path")
				content, _ := inner.Get("fmt")
				if strings.Contains(content.Text, "%%ENV:") {
					continue // the configurator substitutes it: in config.tar.gz only, never served raw
				}
				file := path.Join(dir, path.Base(p.Text))
				if _, dup := out[file]; dup {
					return nil, fmt.Errorf("two host scripts at %s", file)
				}
				out[file] = []byte(content.Text)
			}
		}
	}
	return out, nil
}

// BuildHostScripts writes the served tree static from the moduleset tree, or, with check, names
// every file that differs, is missing or is not the build of the tree.
func BuildHostScripts(tree, static string, check bool) ([]string, error) {
	files, err := HostScripts(tree)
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
	err = filepath.WalkDir(static, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(static, p)
		if _, ok := files[filepath.ToSlash(rel)]; !ok {
			differ = append(differ, p+" (not in the moduleset tree)")
		}
		return nil
	})
	sort.Strings(differ)
	return differ, err
}
