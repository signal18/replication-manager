// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package server

import (
	"fmt"
	"strings"
	"testing"
)

// A heartbeat formatted for a log line shows its fields, never its secret (F10).
func TestHeartbeatFormatMasksTheSecret(t *testing.T) {
	const secret = "hb-secret-4d1e"
	h := Heartbeat{UUID: "u1", Secret: secret, Cluster: "c1", Master: "db1:3306", UID: 2, Status: "A", Hosts: 2}
	for _, verb := range []string{"%v", "%+v", "%s", "%#v"} {
		for _, v := range []interface{}{h, &h} {
			out := fmt.Sprintf(verb, v)
			if strings.Contains(out, secret) {
				t.Errorf("%s of %T prints the secret: %s", verb, v, out)
			}
			if !strings.Contains(out, "c1") || !strings.Contains(out, "db1:3306") {
				t.Errorf("%s of %T lost the other fields: %s", verb, v, out)
			}
		}
	}
	if h.Secret != secret {
		t.Fatal("formatting changed the heartbeat itself")
	}
}
