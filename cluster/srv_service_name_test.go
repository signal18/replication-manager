package cluster

import (
	"hash/crc64"
	"os"
	"testing"
	"time"

	"github.com/signal18/replication-manager/config"
)

// serverMonitorTestDir is a working directory for tests that make ServerMonitors: a new monitor
// starts background work (its log tailers, its backup directory) that may still write there when
// the test ends, which t.TempDir's removal reports as "directory not empty". Removed once settled.
func serverMonitorTestDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "repman-srv-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		var err error
		for i := 0; i < 100; i++ {
			if err = os.RemoveAll(dir); err == nil {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Errorf("remove %s: %v", dir, err)
	})
	return dir
}

// The parent's monitor of a child's server (AddChildServers: source = the child cluster) is
// named after the child's service, never the parent's service of the same short name (dev3:
// the child's db1 carried dev3/svc/db1, the parent master's service). The parent's own
// servers keep theirs, and only they are the parent's to provision, unprovision or bootstrap.
func TestParentMonitorOfChildServerCarriesTheChildServiceName(t *testing.T) {
	c := &Cluster{Name: "dev3", Conf: &config.Config{WorkingDir: serverMonitorTestDir(t)}, crcTable: crc64.MakeTable(crc64.ECMA)}
	own, err := c.newServerMonitor("db1:3306", "u", "p", false, "", "")
	if err != nil {
		t.Fatal(err)
	}
	child, err := c.newServerMonitor("db1:3306", "u", "p", false, "", "dev3-child")
	if err != nil {
		t.Fatal(err)
	}
	if own.ServiceName != "dev3/svc/db1" {
		t.Errorf("own server: %q", own.ServiceName)
	}
	if child.ServiceName != "dev3-child/svc/db1" {
		t.Errorf("child server seen from the parent: %q, want dev3-child/svc/db1", child.ServiceName)
	}
	c.Servers = []*ServerMonitor{own, child}
	if got := c.ownServers(); len(got) != 1 || got[0] != own {
		t.Errorf("ownServers: %v", got)
	}
	if got := c.galeraProvisionOrder(); len(got) != 1 || got[0] != own {
		t.Errorf("the provision order must hold the parent's own servers only: %v", got)
	}
}
