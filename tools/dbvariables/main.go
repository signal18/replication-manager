// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

// Command dbvariables turns a `mariadbd --verbose --help` / `mysqld --verbose --help` output
// (stdin) into a release series' option list (stdout): normalized names, sorted, one per line
// (utils/dbvariables, share/scripts/capture_db_variables.sh). It fails on an output that holds
// no option, so a broken capture never replaces a list.
//
//	mariadbd --verbose --help | go run ./tools/dbvariables > share/opensvc/variables/mariadb-11.4.txt
package main

import (
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/signal18/replication-manager/utils/dbvariables"
)

// minOptions: fewer options than this is a help print cut short (an OOM, a refused start).
const minOptions = 200

func main() {
	data, err := io.ReadAll(os.Stdin)
	if err != nil {
		fmt.Fprintln(os.Stderr, "dbvariables:", err)
		os.Exit(1)
	}
	names := dbvariables.ParseHelp(string(data))
	if len(names) < minOptions {
		fmt.Fprintf(os.Stderr, "dbvariables: %d options only, not a complete --verbose --help output\n", len(names))
		os.Exit(1)
	}
	fmt.Print(strings.Join(names, "\n") + "\n")
}
