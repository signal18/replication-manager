// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"fmt"
	"io"
	"os"
	"os/signal"
	"runtime/pprof"
	"syscall"
	"time"
)

// dumpGoroutinesOnQuit makes SIGQUIT write every goroutine with its stack and wait (the debugging
// rule: a stall is read live, never by killing it) to stderr, which replication-manager keeps in
// the plugin's bounded stderr log (logs/<toml>.stderr.log beside its TOML), and the plugin goes on.
// Go's default on SIGQUIT dumps and exits, and replication-manager kept only the last line of
// stderr: a stalled Manticore reload's dump was lost (07/12). Send it with kill -QUIT <pid>.
func dumpGoroutinesOnQuit() {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGQUIT)
	go func() {
		for range ch {
			writeGoroutineDump(os.Stderr)
		}
	}()
}

// writeGoroutineDump writes the goroutine dump to w, framed by its time.
func writeGoroutineDump(w io.Writer) {
	fmt.Fprintf(w, "=== goroutine dump %s (SIGQUIT), the plugin goes on ===\n", time.Now().UTC().Format(time.RFC3339))
	pprof.Lookup("goroutine").WriteTo(w, 2)
	fmt.Fprintf(w, "=== end of the goroutine dump ===\n")
}
