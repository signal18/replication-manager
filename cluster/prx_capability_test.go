package cluster_test

import (
	"sort"
	"strings"
	"testing"

	. "github.com/signal18/replication-manager/cluster"
	"github.com/signal18/replication-manager/plugins/proxies/maxscale"
	"github.com/signal18/replication-manager/plugins/proxies/sphinx"
)

// An external test (package cluster_test): it builds the proxies moved under plugins/proxies.
// Each capability reaches exactly the proxies the type assertion it replaced reached (#2688):
// the common code asked *ProxySQLProxy, *MariadbShardProxy, *HaproxyProxy or *MyProxyProxy, and
// now asks the capability; no other proxy may answer it, or it would run code it never ran.
func TestProxyCapabilitiesMatchTheKindsTheyReplace(t *testing.T) {
	proxies := map[string]DatabaseProxy{
		"proxysql": &ProxySQLProxy{}, "haproxy": &HaproxyProxy{}, "maxscale": &maxscale.MaxscaleProxy{},
		"shardproxy": &MariadbShardProxy{}, "sphinx": &sphinx.SphinxProxy{}, "myproxy": &MyProxyProxy{},
		"consul": &ConsulProxy{}, "external": &ExternalProxy{},
	}
	want := map[string]string{
		"proxysql":   "ActiveBootstrapper,AdminAccountHolder,MonitorAccountHolder,QueryRuleRouter",
		"shardproxy": "DatabaseUsersHolder,TableSharder",
		"haproxy":    "ProvisionedSettingsHolder",
		"myproxy":    "MonitorReleaser",
		"maxscale":   "FailoverFalsePositiveChecker,ReadOnMasterPusher",
	}
	for kind, p := range proxies {
		var got []string
		if _, ok := p.(QueryRuleRouter); ok {
			got = append(got, "QueryRuleRouter")
		}
		if _, ok := p.(TableSharder); ok {
			got = append(got, "TableSharder")
		}
		if _, ok := p.(MonitorAccountHolder); ok {
			got = append(got, "MonitorAccountHolder")
		}
		if _, ok := p.(AdminAccountHolder); ok {
			got = append(got, "AdminAccountHolder")
		}
		if _, ok := p.(DatabaseUsersHolder); ok {
			got = append(got, "DatabaseUsersHolder")
		}
		if _, ok := p.(ProvisionedSettingsHolder); ok {
			got = append(got, "ProvisionedSettingsHolder")
		}
		if _, ok := p.(ActiveBootstrapper); ok {
			got = append(got, "ActiveBootstrapper")
		}
		if _, ok := p.(MonitorReleaser); ok {
			got = append(got, "MonitorReleaser")
		}
		if _, ok := p.(ReadOnMasterPusher); ok {
			got = append(got, "ReadOnMasterPusher")
		}
		if _, ok := p.(FailoverFalsePositiveChecker); ok {
			got = append(got, "FailoverFalsePositiveChecker")
		}
		sort.Strings(got)
		if g := strings.Join(got, ","); g != want[kind] {
			t.Errorf("%s: capabilities %q, want %q", kind, g, want[kind])
		}
	}
}

// The v2 and collector-API provisioning of each kind, as the per-kind blocks of
// OpenSVCProvisionProxyService did it before #2691: the agents that place it, the separator of
// its template's server list, whether the placement gates the definition too (the sharding
// proxy), whether the definition goes with the template only (Sphinx).
func TestTemplateProvisioningMatchesThePerKindBlocks(t *testing.T) {
	c := &Cluster{Name: "c1"}
	cases := []struct {
		p    TemplatedProxy
		want ProxyTemplateProvisioning
	}{
		{&HaproxyProxy{Proxy: Proxy{ClusterGroup: c, ServiceName: "c1/svc/h"}}, ProxyTemplateProvisioning{ServiceName: "c1/svc/h", Placement: PlaceOnProxyAgents, ServerSeparator: " "}},
		{&maxscale.MaxscaleProxy{Proxy: Proxy{ClusterGroup: c, ServiceName: "c1/svc/m"}}, ProxyTemplateProvisioning{ServiceName: "c1/svc/m", Placement: PlaceOnProxyAgents, ServerSeparator: " "}},
		{&ProxySQLProxy{Proxy: Proxy{ClusterGroup: c, ServiceName: "c1/svc/p"}}, ProxyTemplateProvisioning{ServiceName: "c1/svc/p", Placement: PlaceOnDatabaseAgents, ServerSeparator: ","}},
		{&MariadbShardProxy{Proxy: Proxy{ClusterGroup: c, ServiceName: "c1/svc/s"}}, ProxyTemplateProvisioning{ServiceName: "c1/svc/s", Placement: PlaceOnProxyAgents, ServerSeparator: " ", PlacementGatesDefinition: true}},
		{&sphinx.SphinxProxy{Proxy: Proxy{ClusterGroup: c, ServiceName: "c1/svc/x"}}, ProxyTemplateProvisioning{ServiceName: "c1/svc/x", Placement: PlaceOnSphinxAgents, ServerSeparator: " ", DefinitionWithTemplate: true}},
	}
	for _, tc := range cases {
		if got := tc.p.TemplateProvisioning(); got != tc.want {
			t.Errorf("%T: %+v, want %+v", tc.p, got, tc.want)
		}
	}
	for _, p := range []DatabaseProxy{&MyProxyProxy{}, &ConsulProxy{}, &ExternalProxy{}} {
		if _, ok := p.(TemplatedProxy); ok {
			t.Errorf("%T has no template of its own: the old blocks never provisioned it", p)
		}
	}
}

// The proxies moved under plugins/proxies have no on-premise installation: their provisioning
// creates no VM (TestProxyHostScope covers the kinds of this package).
func TestMovedProxiesGetNoHost(t *testing.T) {
	for _, p := range []DatabaseProxy{&maxscale.MaxscaleProxy{}, &sphinx.SphinxProxy{}} {
		if ProxyGetsHost(p) {
			t.Errorf("%T gets a VM", p)
		}
	}
}
