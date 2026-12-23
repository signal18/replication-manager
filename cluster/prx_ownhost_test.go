// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster_test

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"

	. "github.com/signal18/replication-manager/cluster"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/plugins/proxies/consul"
	"github.com/signal18/replication-manager/plugins/proxies/external"
	"github.com/signal18/replication-manager/plugins/proxies/haproxy"
	"github.com/signal18/replication-manager/plugins/proxies/janitor"
	"github.com/signal18/replication-manager/plugins/proxies/maxscale"
	"github.com/signal18/replication-manager/plugins/proxies/myproxy"
	"github.com/signal18/replication-manager/plugins/proxies/proxysql"
	"github.com/signal18/replication-manager/plugins/proxies/shardproxy"
	"github.com/signal18/replication-manager/plugins/proxies/sphinx"
)

// Moved from prov_onpremise_haproxy_test.go to an external test (package cluster_test): it builds
// the proxies moved under plugins/proxies.

// onPremiseBootstrapDir and onPremiseBootstrapVariants are those of prov_onpremise_haproxy_test.go.
const onPremiseBootstrapDir = "../share/dashboard/static/configurator/onpremise"

var onPremiseBootstrapVariants = []string{"repository/debian", "repository/redhat", "package/linux"}

func ownHostTestHaproxy(mode string) *haproxy.HaproxyProxy {
	cl := &Cluster{Name: "c1", Conf: &config.Config{HaproxyMode: mode}}
	return &haproxy.HaproxyProxy{Proxy: Proxy{Type: config.ConstProxyHaproxy, Name: "prx1", Host: "prx1.c1.lab.test", Port: "1999",
		WritePort: 3306, ReadPort: 3307, ReadWritePort: 3306, ClusterGroup: cl}}
}

// The proxies that get a VM are those the on-premise path installs: ProxySQL and HAProxy; not an
// HAProxy in standby mode, which runs on the monitor's own host; none of the others.
func TestProxyGetsHost(t *testing.T) {
	cl := &Cluster{Name: "c1", Conf: &config.Config{}}
	for _, tc := range []struct {
		name string
		prx  DatabaseProxy
		want bool
	}{
		{"proxysql", &proxysql.ProxySQLProxy{Proxy: Proxy{Type: config.ConstProxySqlproxy, ClusterGroup: cl}}, true},
		{"haproxy runtimeapi", ownHostTestHaproxy("runtimeapi"), true},
		{"haproxy externalcheck", ownHostTestHaproxy("externalcheck"), true},
		{"haproxy dataplaneapi", ownHostTestHaproxy("dataplaneapi"), true},
		{"haproxy standby, on the monitor's host", ownHostTestHaproxy("standby"), false},
		{"haproxy in its constructor, before it joins the cluster", &haproxy.HaproxyProxy{Proxy: Proxy{Type: config.ConstProxyHaproxy}}, true},
		{"maxscale", &maxscale.MaxscaleProxy{}, false},
		{"shard proxy", &shardproxy.MariadbShardProxy{}, false},
		{"external", &external.ExternalProxy{}, false},
		{"myproxy", &myproxy.MyProxyProxy{}, false},
		{"janitor", &janitor.ProxyJanitor{}, false},
		{"consul", &consul.ConsulProxy{}, false},
		{"sphinx", &sphinx.SphinxProxy{}, false},
	} {
		if got := ProxyGetsHost(tc.prx); got != tc.want {
			t.Errorf("%s: proxyGetsHost = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// A VM is created only for a proxy the on-premise path can install: every type proxyGetsHost
// answers true for has its bootstrap on each path a cluster's tags may select, valid bash, the
// same script on the three (the distribution changes nothing for these services).
func TestProxyHostBootstraps(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("no bash to check the scripts with")
	}
	var types []string
	for _, prx := range []DatabaseProxy{
		&proxysql.ProxySQLProxy{Proxy: Proxy{Type: config.ConstProxySqlproxy}}, ownHostTestHaproxy("runtimeapi"),
		&maxscale.MaxscaleProxy{Proxy: Proxy{Type: config.ConstProxyMaxscale}}, &shardproxy.MariadbShardProxy{Proxy: Proxy{Type: config.ConstProxySpider}},
	} {
		if ProxyGetsHost(prx) {
			types = append(types, prx.GetType())
		}
	}
	if !slices.Contains(types, config.ConstProxyHaproxy) || !slices.Contains(types, config.ConstProxySqlproxy) {
		t.Fatalf("proxy types with a VM: %v", types)
	}
	for _, typ := range types {
		var first []byte
		for _, variant := range onPremiseBootstrapVariants {
			path := filepath.Join(onPremiseBootstrapDir, variant, typ, "bootstrap")
			data, err := os.ReadFile(path)
			if err != nil {
				t.Errorf("%s gets a VM but has no on-premise bootstrap: %v", typ, err)
				continue
			}
			if out, err := exec.Command(bash, "-n", path).CombinedOutput(); err != nil {
				t.Errorf("%s is not valid bash: %v %s", path, err, out)
			}
			if first == nil {
				first = data
			} else if !bytes.Equal(first, data) {
				t.Errorf("%s differs from the %s one", path, onPremiseBootstrapVariants[0])
			}
		}
	}
}
