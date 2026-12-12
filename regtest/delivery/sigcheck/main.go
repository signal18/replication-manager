// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

// sigcheck verifies delivered plugin binaries against the signatures a release ships, with
// the very function repman runs on each plugin it pulls (logplugin.VerifyPluginSignature):
// the delivery end-to-end test (#2522) states which plugin an instance on that release would
// refuse, and why, next to what the instance itself reports.
//
//	sigcheck <bin-dir> <sig-dir> <public-key>
//
// One line per file of <bin-dir> without an extension: "OK <name>" or "REFUSED <name>: <reason>".
// Exit 1 when any is refused.
package main

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"

	"github.com/signal18/replication-manager/cluster/logplugin"
)

func main() {
	if len(os.Args) != 4 {
		fmt.Fprintln(os.Stderr, "usage: sigcheck <bin-dir> <sig-dir> <public-key>")
		os.Exit(2)
	}
	binDir, sigDir, pub := os.Args[1], os.Args[2], os.Args[3]
	entries, err := os.ReadDir(binDir)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	names := []string{}
	for _, e := range entries {
		if !e.IsDir() && filepath.Ext(e.Name()) == "" {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	refused := 0
	for _, n := range names {
		if err := logplugin.VerifyPluginSignature(filepath.Join(binDir, n), sigDir, pub); err != nil {
			refused++
			fmt.Printf("REFUSED %s: %v\n", n, err)
			continue
		}
		fmt.Printf("OK %s\n", n)
	}
	if refused > 0 {
		os.Exit(1)
	}
}
