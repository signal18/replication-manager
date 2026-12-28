package cluster_test

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"sort"
	"testing"

	. "github.com/signal18/replication-manager/cluster"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/plugins/proxies/haproxy"
	"github.com/signal18/replication-manager/plugins/proxies/maxscale"
	"github.com/signal18/replication-manager/plugins/proxies/proxysql"
	"github.com/signal18/replication-manager/plugins/proxies/shardproxy"
	"github.com/signal18/replication-manager/plugins/proxies/sphinx"
)

var updateProxyGolden = flag.Bool("update-proxy-golden", false, "rewrite testdata/opensvc_proxy_sections.golden.json")

// The OpenSVC sections each proxy kind renders (container#prx, the sharding proxy's engines
// bundle, the Sphinx reindex task), over every container type, storage layout, HAProxy mode,
// MaxScale mode and Sphinx image, recorded from develop before the proxies described themselves
// (#2691). The generic rendering must give the same bytes: the golden file never changes. An
// external test (package cluster_test): it builds the proxies moved under plugins/proxies, which
// import the cluster package.
func openSVCProxySectionCases() map[string]func() (*Cluster, DatabaseProxy) {
	cases := map[string]func() (*Cluster, DatabaseProxy){}
	for _, provType := range []string{"docker", "podman", "oci", "package"} {
		for _, disk := range []string{"volume", "loopback"} {
			base := func() *Cluster {
				c := &Cluster{Name: "c1", Conf: &config.Config{ProvProxType: provType, ProvType: "docker", ProvProxDiskType: disk,
					ProvProxDockerRunArgs: "--ulimit nofile=1024:1024", ProvSphinxCron: "0 0 * * *"}}
				return c
			}
			for _, mode := range []string{"runtimeapi", "externalcheck", "standby"} {
				cases[fmt.Sprintf("haproxy/%s/%s/%s", provType, disk, mode)] = func() (*Cluster, DatabaseProxy) {
					c := base()
					c.Conf.HaproxyMode = mode
					return c, &haproxy.HaproxyProxy{Proxy: Proxy{ClusterGroup: c, Type: config.ConstProxyHaproxy}}
				}
			}
			cases[fmt.Sprintf("proxysql/%s/%s", provType, disk)] = func() (*Cluster, DatabaseProxy) {
				c := base()
				return c, &proxysql.ProxySQLProxy{Proxy: Proxy{ClusterGroup: c, Type: config.ConstProxySqlproxy}}
			}
			for _, mode := range []string{"pinloki", "legacy"} {
				cases[fmt.Sprintf("maxscale/%s/%s/%s", provType, disk, mode)] = func() (*Cluster, DatabaseProxy) {
					c := base()
					c.Conf.MxsMode = mode
					return c, &maxscale.MaxscaleProxy{Proxy: Proxy{ClusterGroup: c, Type: config.ConstProxyMaxscale}}
				}
			}
			for _, bundle := range []bool{false, true} {
				cases[fmt.Sprintf("shardproxy/%s/%s/bundle=%v", provType, disk, bundle)] = func() (*Cluster, DatabaseProxy) {
					c := base()
					c.Conf.ProvDbDockerEnginesBundle = bundle
					c.Conf.ProvProxShardingImg = "mariadb:11.4"
					return c, &shardproxy.MariadbShardProxy{Proxy: Proxy{ClusterGroup: c, Type: config.ConstProxySpider}}
				}
			}
			for _, img := range []string{"leodido/sphinxsearch:2.2", "manticoresearch/manticore:6.3"} {
				cases[fmt.Sprintf("sphinx/%s/%s/%s", provType, disk, img)] = func() (*Cluster, DatabaseProxy) {
					c := base()
					c.Conf.ProvSphinxImg = img
					return c, &sphinx.SphinxProxy{Proxy: Proxy{ClusterGroup: c, Type: config.ConstProxySphinx}}
				}
			}
		}
	}
	return cases
}

// openSVCProxyKindSections is the part of OpenSVCGetProxyTemplateSectionMap that depends on the
// proxy's kind, applied to a section map holding only the data volume (which the sharding proxy's
// engines bundle extends).
func openSVCProxyKindSections(cluster *Cluster, pri DatabaseProxy) map[string]map[string]string {
	svcsection := map[string]map[string]string{"volume#01": {"directories": "etc data"}}
	cluster.OpenSVCAddProxyKindSections(svcsection, pri)
	return svcsection
}

func TestOpenSVCProxyKindSectionsGolden(t *testing.T) {
	got := map[string]map[string]map[string]string{}
	cases := openSVCProxySectionCases()
	names := make([]string, 0, len(cases))
	for name := range cases {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		c, p := cases[name]()
		got[name] = openSVCProxyKindSections(c, p)
	}
	b, err := json.MarshalIndent(got, "", "\t")
	if err != nil {
		t.Fatal(err)
	}
	path := "testdata/opensvc_proxy_sections.golden.json"
	if *updateProxyGolden {
		if err := os.WriteFile(path, b, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(want) != string(b) {
		var w map[string]map[string]map[string]string
		_ = json.Unmarshal(want, &w)
		for _, name := range names {
			wb, _ := json.Marshal(w[name])
			gb, _ := json.Marshal(got[name])
			if string(wb) != string(gb) {
				t.Errorf("%s:\n got  %s\n want %s", name, gb, wb)
			}
		}
	}
}
