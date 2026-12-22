package cluster

import (
	"sort"
	"strings"
	"testing"
)

// Each capability reaches exactly the proxies the type assertion it replaced reached (#2688):
// the common code asked *ProxySQLProxy, *MariadbShardProxy, *HaproxyProxy or *MyProxyProxy, and
// now asks the capability; no other proxy may answer it, or it would run code it never ran.
func TestProxyCapabilitiesMatchTheKindsTheyReplace(t *testing.T) {
	proxies := map[string]DatabaseProxy{
		"proxysql": &ProxySQLProxy{}, "haproxy": &HaproxyProxy{}, "maxscale": &MaxscaleProxy{},
		"shardproxy": &MariadbShardProxy{}, "sphinx": &SphinxProxy{}, "myproxy": &MyProxyProxy{},
		"consul": &ConsulProxy{}, "external": &ExternalProxy{},
	}
	want := map[string]string{
		"proxysql":   "ActiveBootstrapper,AdminAccountHolder,MonitorAccountHolder,QueryRuleRouter",
		"shardproxy": "DatabaseUsersHolder,TableSharder",
		"haproxy":    "ProvisionedSettingsHolder",
		"myproxy":    "MonitorReleaser",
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
		sort.Strings(got)
		if g := strings.Join(got, ","); g != want[kind] {
			t.Errorf("%s: capabilities %q, want %q", kind, g, want[kind])
		}
	}
}
