// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

// Command moduleset keeps the decompiled copy of the collector's moduleset exports and the overlay's
// links (doc/implementation/cluster/configurator/OVERLAY.md, MODULESET_TREE.md). The exports in
// share/opensvc are the collector's, never edited here.
//
//	moduleset decompile [-in share/opensvc/moduleset_<name>.json]   (make modulesets)
//	                  the tree of every export (or of -in), the served host scripts of the tree,
//	                  the overlay's links and its manifest
//	moduleset check   exit 1 when the tree, the served host scripts or the overlay's links and
//	                  manifest are not what decompile writes (make modulesets-check)
//	moduleset feed -name <moduleset> [-groups-like <moduleset>]
//	                  optional, wired into no build: the collector from the tree: COLLECTOR_API,
//	                  COLLECTOR_USER, COLLECTOR_PASSWORD, COLLECTOR_DRY_RUN=1 to read only; the
//	                  groups from -groups-like or COLLECTOR_GROUPS_LIKE
package main

import (
	"bytes"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/signal18/replication-manager/utils/moduleset"
)

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	fs := flag.NewFlagSet(os.Args[1], flag.ExitOnError)
	tree := fs.String("tree", "share/opensvc/modulesets", "the decompiled tree, one directory per moduleset")
	out := fs.String("out", "share/opensvc", "where the exports are (moduleset_<name>.json)")
	static := fs.String("static", "share/dashboard/static/configurator/onpremise", "where the host scripts are served from")
	overlay := fs.String("overlay", "share/configurator/overlay", "the configurator overlay")
	in := fs.String("in", "", "decompile: one export only")
	name := fs.String("name", "", "feed: the moduleset to feed the collector with")
	groupsLike := fs.String("groups-like", os.Getenv("COLLECTOR_GROUPS_LIKE"), "feed: the moduleset whose groups every object gets")
	fs.Parse(os.Args[2:])
	var err error
	switch os.Args[1] {
	case "decompile":
		err = decompileAll(*in, *out, *tree, *static, *overlay)
	case "check":
		err = check(*out, *tree, *static, *overlay)
	case "feed":
		err = feed(*tree, *name, *groupsLike)
	default:
		usage()
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "moduleset:", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: moduleset decompile|check|feed [-in export] [-tree dir] [-out dir] [-overlay dir] [-name moduleset] [-groups-like moduleset]")
	os.Exit(2)
}

// exportsOf are the exports under out, or in alone.
func exportsOf(in, out string) ([]string, error) {
	if in != "" {
		return []string{in}, nil
	}
	files, err := filepath.Glob(filepath.Join(out, "moduleset_*.json"))
	sort.Strings(files)
	return files, err
}

func decompileAll(in, out, tree, static, overlay string) error {
	files, err := exportsOf(in, out)
	if err != nil {
		return err
	}
	for _, f := range files {
		if err := decompile(f, tree); err != nil {
			return fmt.Errorf("%s: %w", f, err)
		}
	}
	if scripts, err := moduleset.BuildHostScripts(tree, static, false); err != nil {
		return err
	} else if len(scripts) > 0 {
		return fmt.Errorf("served host scripts not in the moduleset tree: %s", strings.Join(scripts, " "))
	}
	_, err = moduleset.BuildOverlay(tree, overlay, filepath.Join(filepath.Dir(overlay), moduleset.OverlayManifest), false)
	return err
}

// check compares the tree with the decompile of every export, the served host scripts with the
// tree, and the overlay's links and manifest with what decompile writes.
func check(out, tree, static, overlay string) error {
	files, err := exportsOf("", out)
	if err != nil {
		return err
	}
	tmp, err := os.MkdirTemp("", "moduleset-check")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	var differ []string
	have := map[string]bool{}
	for _, f := range files {
		if err := decompile(f, tmp); err != nil {
			return fmt.Errorf("%s: %w", f, err)
		}
		name := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(f), "moduleset_"), ".json")
		have[name] = true
		differ = append(differ, compareDirs(filepath.Join(tmp, name), filepath.Join(tree, name))...)
	}
	names, _ := moduleset.Names(tree)
	for _, n := range names {
		if !have[n] {
			differ = append(differ, filepath.Join(tree, n)+" (no export)")
		}
	}
	scripts, err := moduleset.BuildHostScripts(tree, static, true)
	if err != nil {
		return err
	}
	differ = append(differ, scripts...)
	links, err := moduleset.BuildOverlay(tree, overlay, filepath.Join(filepath.Dir(overlay), moduleset.OverlayManifest), true)
	if err != nil {
		return err
	}
	differ = append(differ, links...)
	if len(differ) > 0 {
		return fmt.Errorf("not what make modulesets writes (run it): %s", strings.Join(differ, " "))
	}
	return nil
}

// compareDirs names the files of want and have that are not the same.
func compareDirs(want, have string) []string {
	files := map[string]bool{}
	for _, root := range []string{want, have} {
		filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err == nil && !d.IsDir() {
				rel, _ := filepath.Rel(root, p)
				files[rel] = true
			}
			return nil
		})
	}
	var differ []string
	for rel := range files {
		a, errA := os.ReadFile(filepath.Join(want, rel))
		b, errB := os.ReadFile(filepath.Join(have, rel))
		if errA != nil || errB != nil || !bytes.Equal(a, b) {
			differ = append(differ, filepath.Join(have, rel))
		}
	}
	sort.Strings(differ)
	return differ
}

// decompile writes the tree of the export in, as tree/<name> (its file name without
// moduleset_ and .json), replacing that directory.
func decompile(in, tree string) error {
	base := filepath.Base(in)
	if !strings.HasPrefix(base, "moduleset_") || !strings.HasSuffix(base, ".json") {
		return fmt.Errorf("-in must be a moduleset_<name>.json export")
	}
	data, err := os.ReadFile(in)
	if err != nil {
		return err
	}
	dir := filepath.Join(tree, strings.TrimSuffix(strings.TrimPrefix(base, "moduleset_"), ".json"))
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	return moduleset.Decompile(data, dir)
}

// feed writes the build of the moduleset name into the collector the environment names.
func feed(tree, name, groupsLike string) error {
	if name == "" {
		return fmt.Errorf("-name is required")
	}
	c, err := moduleset.CollectorFromEnv(func(s string) { fmt.Println("moduleset feed: " + s) })
	if err != nil {
		return err
	}
	data, err := moduleset.Build(filepath.Join(tree, name))
	if err != nil {
		return err
	}
	return c.Feed(data, groupsLike)
}
