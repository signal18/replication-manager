// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package alertmanager

import (
	"testing"
	"time"

	"github.com/signal18/replication-manager/plugins/alerts/alertstest"
	"github.com/signal18/replication-manager/utils/state"
)

// The resend posts the firing set again, adds a trigger state open in the state machine and
// missing from the set, and resolves an entry the state machine dropped for two rounds.
func TestAlertmanagerResendReconciles(t *testing.T) {
	c := alertstest.New()
	c.Conf.MonitoringAlertTrigger = "ERR00042,WARN0023"
	c.Conf.AlertAlertmanager = true
	c.Conf.AlertAlertmanagerURL = "http://unused.invalid"
	ch := New(c)

	// a trigger state open since before the start: never got an opened edge. The tick sets
	// it, ends with ClearState, then CheckAlertChannels queues the resend: CurState is empty
	// then, the state is in the last tick's states.
	c.SM.AddState("WARN0023", state.State{ErrType: "WARNING", ErrDesc: "No GTID", ServerUrl: "db2:3306"})
	c.SM.ClearState()
	out := ch.reconcile(time.Now())
	if len(out) != 1 || out[0].Labels["code"] != "WARN0023" || out[0].Labels["severity"] != "warning" || out[0].EndsAt != "" {
		t.Fatalf("reconcile must fire the open trigger state: %+v", out)
	}
	// the state clears (its resolve missed): one round still firing, the second resolves
	c.SM.ClearState()
	if out = ch.reconcile(time.Now()); len(out) != 1 || out[0].EndsAt != "" {
		t.Fatalf("first miss keeps it firing: %+v", out)
	}
	if out = ch.reconcile(time.Now()); len(out) != 1 || out[0].EndsAt == "" {
		t.Fatalf("second miss resolves it: %+v", out)
	}
	if ch.FiringCount() != 0 {
		t.Fatal("the resolved entry must leave the set")
	}

	// the interval: due once, then not before it elapses
	c.Conf.AlertAlertmanagerResendInterval = 60
	now := time.Now()
	if !ch.ResendDue(now) || ch.ResendDue(now.Add(30*time.Second)) || !ch.ResendDue(now.Add(61*time.Second)) {
		t.Fatal("resend interval")
	}
}

// A state's type maps to the Alertmanager severity; "WARNING", the type most states carry
// (ERR00042 included), is a warning, not info.
func TestAlertSeverity(t *testing.T) {
	for errType, want := range map[string]string{"ERROR": "critical", "ERR": "critical", "WARN": "warning", "WARNING": "warning", "INFO": "info", "": "info"} {
		if got := Severity(errType); got != want {
			t.Fatalf("Severity(%q) = %q, want %q", errType, got, want)
		}
	}
}
