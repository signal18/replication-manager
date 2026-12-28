package cluster

import (
	"strings"
	"testing"

	"github.com/signal18/replication-manager/config"
)

func TestPostgresProxyCredential(t *testing.T) {
	for _, tc := range []struct {
		name                string
		heartbeatConfigured bool
		wantUser, wantPass  string
	}{
		{"database credential", false, "repman", "dbpass"},
		{"write heartbeat credential", true, "heartbeat", "heartbeatpass"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cl := &Cluster{Conf: &config.Config{Secrets: config.NewSecrets(map[string]config.Secret{
				"db-servers-credential":                 {Value: "repman:dbpass"},
				"monitoring-write-heartbeat-credential": {Value: "heartbeat:heartbeatpass"},
			})}}
			if tc.heartbeatConfigured {
				cl.Conf.MonitorWriteHeartbeatCredential = "configured"
			}
			user, pass := cl.postgresProxyCredential()
			if user != tc.wantUser || pass != tc.wantPass {
				t.Errorf("postgresProxyCredential() = %q:%q, want %q:%q", user, pass, tc.wantUser, tc.wantPass)
			}
		})
	}
}

// The PostgreSQL user sync loads the cluster credential, and the write heartbeat
// credential too when configured; one username with two passwords keeps the
// heartbeat one and reports the conflict.
func TestPostgresProxySQLUsers(t *testing.T) {
	for _, tc := range []struct {
		name         string
		heartbeat    string // "" = not configured
		want         []string
		wantConflict bool
	}{
		{"heartbeat unset", "", []string{"repman:dbpass"}, false},
		{"distinct heartbeat user", "heartbeat:heartbeatpass", []string{"repman:dbpass", "heartbeat:heartbeatpass"}, false},
		{"same user, same password", "repman:dbpass", []string{"repman:dbpass"}, false},
		{"same user, different passwords", "repman:otherpass", []string{"repman:otherpass"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cl := &Cluster{Conf: &config.Config{Secrets: config.NewSecrets(map[string]config.Secret{
				"db-servers-credential":                 {Value: "repman:dbpass"},
				"monitoring-write-heartbeat-credential": {Value: tc.heartbeat},
			})}}
			if tc.heartbeat != "" {
				cl.Conf.MonitorWriteHeartbeatCredential = "configured"
			}
			users, conflict := cl.proxySQLClearUsers()
			var got []string
			for _, u := range users {
				got = append(got, u.User+":"+u.Password)
			}
			if strings.Join(got, ",") != strings.Join(tc.want, ",") || conflict != tc.wantConflict {
				t.Errorf("proxySQLClearUsers() = %v conflict=%v, want %v conflict=%v", got, conflict, tc.want, tc.wantConflict)
			}
		})
	}
}
