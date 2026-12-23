// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"encoding/json"
	"fmt"
	"hash/crc64"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/opensvc"
)

// proxyKindsRecord: what each proxy kind's constructor builds, its configuration environment
// (GetEnv, the input of its rendered configuration) and its collector-API template.
func proxyKindsRecord(wd string, build func(kind string, c *Cluster) DatabaseProxy) map[string]string {
	out := map[string]string{}
	safe := func(name string, f func() string) {
		defer func() {
			if r := recover(); r != nil {
				out[name] = fmt.Sprintf("panic: %v", r)
			}
		}()
		out[name] = f()
	}
	names := []string{"consul", "external", "haproxy", "janitor", "maxscale", "myproxy", "proxysql", "shardproxy", "sphinx"}
	for _, orch := range []string{config.ConstOrchestratorOpenSVC, config.ConstOrchestratorKubernetes, config.ConstOrchestratorOnPremise} {
		for _, cni := range []bool{false, true} {
			for _, head := range []string{"", "head1"} {
				for _, kind := range names {
					key := fmt.Sprintf("%s/%s/cni=%v/head=%s", kind, orch, cni, head)
					mk := func() (*Cluster, DatabaseProxy) {
						c := &Cluster{Name: "c1", crcTable: crc64.MakeTable(crc64.ECMA), Conf: &config.Config{WorkingDir: wd, ProvOrchestrator: orch, ProvNetCNI: cni, ClusterHead: head, ProvOrchestratorCluster: "cloud18",
							ProxysqlAdminPort: "6032", ProxysqlPort: "3306", ProxysqlReaderHostgroup: "1", ProxysqlWriterHostgroup: "0", ProvCodeApp: "app1",
							MdbsProxyHosts: "shard1:3307", MyproxyPort: 4000, MyproxyUser: "mu", ProxyJanitorHosts: "janitor1", ProxyJanitorPort: "3306",
							ExtProxyVIP: "ext1:3306", HaproxyMode: "runtimeapi", HaproxyWritePort: 3306, HaproxyReadPort: 3307, MxsPort: "6603", SphinxQLPort: "9306", ProvProxDisk: "10g", ProvCores: "2", ProvMem: "1024", ProvProxCores: "1", ProvProxMem: "512",
							Secrets: config.NewSecrets(map[string]config.Secret{"proxysql-user": {Value: "external"}, "proxysql-password": {Value: "pw"}})}}
						p := build(kind, c)
						return c, p
					}
					safe(key+"/new", func() string { _, p := mk(); b, _ := json.Marshal(p); return strings.ReplaceAll(string(b), wd, "<wd>") })
					safe(key+"/env", func() string {
						c, p := mk()
						p.SetCluster(c)
						p.SetID()
						b, _ := json.Marshal(p.GetEnv())
						return strings.ReplaceAll(string(b), wd, "<wd>")
					})
					safe(key+"/template", func() string {
						c, p := mk()
						p.SetCluster(c)
						p.SetID()
						t, ok := p.(TemplatedProxy)
						if !ok {
							return "none"
						}
						s, err := t.ServiceTemplate(opensvc.Collector{ProvProxMicroSrv: "docker", ProvFSType: "zfs", ProvFSPool: "pool1", ProvNetIface: "eth0", ProvProxDisk: "10g"}, "db1,db2", opensvc.Host{Node_name: "node1"})
						return strings.ReplaceAll(fmt.Sprintf("%s|err=%v", s, err), wd, "<wd>")
					})
				}
			}
		}
	}
	return out
}

// The proxy kinds through the interfaces only, as the monitor sees them: what each constructor
// builds, its configuration environment (GetEnv, the input of its rendered configuration) and
// its collector-API template, over the orchestrators, prov-net-cni and a parent cluster. Recorded
// from develop before the kinds moved to plugins/proxies (#2697): the moved code must give the
// same bytes, so the golden file never changes.
func TestProxyKindsGolden(t *testing.T) {
	// the kinds moved under plugins/proxies come from the registry (linked in this test binary
	// by the external tests' import of plugins/proxies), the others from their constructor here
	registered := map[string]struct {
		typ       string
		placement int
		host      string
	}{
		"consul": {config.ConstProxyConsul, 1, "consul1"}, "external": {config.ConstProxyExternal, 1, "ext1"},
		"janitor": {config.ConstProxyJanitor, 1, "janitor1"}, "maxscale": {config.ConstProxyMaxscale, 1, "maxscale1"},
		"myproxy": {config.ConstProxyMyProxy, 0, ""}, "proxysql": {config.ConstProxySqlproxy, 1, "proxysql1"},
		"sphinx": {config.ConstProxySphinx, 1, "sphinx1"}, "haproxy": {config.ConstProxyHaproxy, 1, "haproxy1"},
	}
	build := func(kind string, c *Cluster) DatabaseProxy {
		if r, ok := registered[kind]; ok {
			return c.newRegisteredProxy(r.typ, r.placement, r.host)
		}
		switch kind {
		case "shardproxy":
			return NewMariadbShardProxy(1, c, "shard1")
		}
		return nil
	}
	got := proxyKindsRecord(t.TempDir(), build)
	b, err := os.ReadFile("testdata/proxy_kinds.golden.json")
	if err != nil {
		t.Fatal(err)
	}
	var want map[string]string
	if err := json.Unmarshal(b, &want); err != nil {
		t.Fatal(err)
	}
	if len(got) != len(want) {
		t.Fatalf("%d cases, the golden file has %d", len(got), len(want))
	}
	// the time of the render (the generation line of the configuration environment, the delay
	// statistics of a proxy's database server) is the clock's, not the kind's
	genline := regexp.MustCompile(`[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(\.[0-9]+)?(Z|[+-][0-9]{2}:[0-9]{2})`)
	for name, w := range want {
		if genline.ReplaceAllString(got[name], "<time>") != genline.ReplaceAllString(w, "<time>") {
			t.Errorf("%s:\n got  %s\n want %s", name, got[name], w)
		}
	}
}
