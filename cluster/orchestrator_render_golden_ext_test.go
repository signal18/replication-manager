package cluster_test

import (
	. "github.com/signal18/replication-manager/cluster"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/plugins/proxies/maxscale"
	"github.com/signal18/replication-manager/plugins/proxies/sphinx"
)

// The goldens of the proxies moved under plugins/proxies (MaxScale, Sphinx): an external test,
// since those packages import this one; the cases run in TestOrchestratorRenderGolden with the
// others (orchestrator_render_golden_test.go).
func init() {
	f := map[string]func() (*Cluster, DatabaseProxy){}
	add := func(name string, edit func(c *config.Config), mk func(c *Cluster) DatabaseProxy) {
		f[name] = func() (*Cluster, DatabaseProxy) {
			cl := RenderGoldenCluster(edit)
			p := mk(cl)
			cl.Proxies = []DatabaseProxy{p}
			return cl, p
		}
	}
	for _, disk := range []string{"volume", "loopback"} {
		disk := disk
		for _, mode := range []string{"pinloki", "legacy"} {
			mode := mode
			add("maxscale-"+mode+"-"+disk, func(c *config.Config) { c.ProvProxDiskType = disk; c.MxsMode = mode }, func(c *Cluster) DatabaseProxy {
				return &maxscale.MaxscaleProxy{Proxy: RenderGoldenProxy(c, config.ConstProxyMaxscale, "maxscale1", "3307")}
			})
		}
		add("sphinx-"+disk, func(c *config.Config) { c.ProvProxDiskType = disk }, func(c *Cluster) DatabaseProxy {
			return &sphinx.SphinxProxy{Proxy: RenderGoldenProxy(c, config.ConstProxySphinx, "sphinx1", "9312")}
		})
	}
	RenderGoldenExternalCases = append(RenderGoldenExternalCases, RenderGoldenProxyCases(f)...)
}
