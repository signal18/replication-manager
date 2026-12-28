// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package script

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/signal18/replication-manager/plugins/alerts"
	"github.com/signal18/replication-manager/plugins/alerts/alertstest"
	"github.com/signal18/replication-manager/utils/alert"
)

// The alert script is killed with its children at its timeout, even when a child keeps the
// output open; a failed script is a failed send.
func TestAlertScriptTimeoutKillsChildren(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh")
	}
	c := alertstest.New()
	script := filepath.Join(t.TempDir(), "alert.sh")
	os.WriteFile(script, []byte("#!/bin/sh\nsleep 30 &\nsleep 30\n"), 0o755)
	c.Conf.AlertScript = script
	c.Conf.AlertScriptTimeout = 1
	ch := New(c)
	ctx, cancel := context.WithTimeout(context.Background(), ch.Timeout())
	defer cancel()
	start := time.Now()
	err := ch.Send(ctx, alerts.AlertEvent{Alert: alert.Alert{Cluster: "c", Host: "h", PrevState: "a", State: "b"}})
	if err == nil {
		t.Fatal("a killed script is a failed send")
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Fatalf("the script ran %s past a 1 s timeout", d)
	}
}
