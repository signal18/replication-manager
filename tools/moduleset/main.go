// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

// Command moduleset builds the configurator's moduleset exports from their source tree, and
// decompiles an export into it (utils/moduleset, share/opensvc/modulesets/README.md).
//
//	moduleset build [-tree share/opensvc/modulesets] [-out share/opensvc] [-static share/dashboard/static/configurator/onpremise]
//	moduleset check [-tree ...] [-out ...]      exit 1 when an export differs from its tree
//	moduleset decompile -in share/opensvc/moduleset_<name>.json [-tree ...]
//	moduleset feed -name <moduleset> [-groups-like <moduleset>] [-tree ...]
//	                  the collector from the tree: COLLECTOR_API, COLLECTOR_USER, COLLECTOR_PASSWORD,
//	                  COLLECTOR_DRY_RUN=1 to read only; the groups from -groups-like or
//	                  COLLECTOR_GROUPS_LIKE
package main

import (
	"bytes"
	"flag"
	"fmt"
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
	tree := fs.String("tree", "share/opensvc/modulesets", "the source tree, one directory per moduleset")
	out := fs.String("out", "share/opensvc", "where the exports are written (moduleset_<name>.json)")
	static := fs.String("static", "share/dashboard/static/configurator/onpremise", "where the host scripts are served from (their build)")
	in := fs.String("in", "", "decompile: the export to decompile")
	name := fs.String("name", "", "feed: the moduleset to feed the collector with")
	groupsLike := fs.String("groups-like", os.Getenv("COLLECTOR_GROUPS_LIKE"), "feed: the moduleset whose groups every object gets")
	fs.Parse(os.Args[2:])
	var err error
	switch os.Args[1] {
	case "build":
		err = build(*tree, *out, *static, false)
	case "check":
		err = build(*tree, *out, *static, true)
	case "decompile":
		err = decompile(*in, *tree)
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
	fmt.Fprintln(os.Stderr, "usage: moduleset build|check|decompile|feed [-tree dir] [-out dir] [-in export] [-name moduleset] [-groups-like moduleset]")
	os.Exit(2)
}

// build writes (or, with check, compares) the export of every moduleset of the tree.
func build(tree, out, static string, check bool) error {
	names, err := moduleset.Names(tree)
	if err != nil {
		return err
	}
	sort.Strings(names)
	var differ []string
	for _, name := range names {
		data, err := moduleset.Build(filepath.Join(tree, name))
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		path := filepath.Join(out, "moduleset_"+name+".json")
		if check {
			if have, err := os.ReadFile(path); err != nil || !bytes.Equal(have, data) {
				differ = append(differ, path)
			}
			continue
		}
		if err := os.WriteFile(path, data, 0o644); err != nil {
			return err
		}
	}
	scripts, err := moduleset.BuildHostScripts(tree, static, check)
	if err != nil {
		return err
	}
	if check {
		differ = append(differ, scripts...)
	} else if len(scripts) > 0 {
		return fmt.Errorf("served host scripts not in the moduleset tree: %s", strings.Join(scripts, " "))
	}
	if len(differ) > 0 {
		return fmt.Errorf("not the build of the tree (run make modulesets): %s", strings.Join(differ, " "))
	}
	return nil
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
