package cluster

import (
	"testing"

	"github.com/signal18/replication-manager/config"
)

// The same database under two spellings is one server: "db1" and "db1:3306" (default port),
// case-insensitive host; "db11" and another port are other servers.
func TestDeclaredDBServer(t *testing.T) {
	cl := &Cluster{Conf: &config.Config{Hosts: "db1, db2:3307"}}
	for srv, want := range map[string]string{
		"db1:3306": "db1", "DB1": "db1", "db1": "db1",
		"db2:3307": "db2:3307", "db2": "", "db11:3306": "", "db1:3307": "",
	} {
		if got := cl.declaredDBServer(srv); got != want {
			t.Errorf("declaredDBServer(%q) = %q, want %q", srv, got, want)
		}
	}
	if got := (&Cluster{Conf: &config.Config{}}).declaredDBServer("db1"); got != "" {
		t.Errorf("empty list: %q", got)
	}
}
