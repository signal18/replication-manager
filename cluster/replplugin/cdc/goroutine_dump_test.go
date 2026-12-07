// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"bytes"
	"strings"
	"testing"
)

// The dump lists every goroutine with its stack, between its markers.
func TestWriteGoroutineDump(t *testing.T) {
	var b bytes.Buffer
	writeGoroutineDump(&b)
	s := b.String()
	if !strings.Contains(s, "=== goroutine dump ") || !strings.Contains(s, "goroutine ") || !strings.Contains(s, "TestWriteGoroutineDump") || !strings.HasSuffix(s, "=== end of the goroutine dump ===\n") {
		t.Fatalf("%.500s", s)
	}
}
