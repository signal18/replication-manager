package cluster

import (
	"hash/crc64"
	"testing"

	"github.com/signal18/replication-manager/config"
)

// The parent's monitor of a child's server (AddChildServers: source = the child cluster) is
// named after the child's service, never the parent's service of the same short name (dev3:
// the child's db1 carried dev3/svc/db1, the parent master's service). The parent's own
// servers keep theirs, and only they are the parent's to provision, unprovision or bootstrap.
func TestParentMonitorOfChildServerCarriesTheChildServiceName(t *testing.T) {
	c := &Cluster{Name: "dev3", Conf: &config.Config{WorkingDir: t.TempDir()}, crcTable: crc64.MakeTable(crc64.ECMA)}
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
