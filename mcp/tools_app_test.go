package repmanmcp

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/signal18/replication-manager/cluster"
	"github.com/signal18/replication-manager/config"
)

// On an orchestrator without app services the app tools answer an error result, never "started",
// and never the advice to provision first (#2639).
func TestAppToolsRefusedWithoutAppServices(t *testing.T) {
	s, f := newTestMCP(false, true)
	cl := &cluster.Cluster{Name: "c1", Conf: &config.Config{ProvOrchestrator: config.ConstOrchestratorKubernetes}}
	cl.Apps = []*cluster.App{{Id: "ap1", Name: "web", Host: "web", Port: "80", Datadir: t.TempDir(), ClusterGroup: cl, Mutex: &sync.Mutex{}, AppConfig: &config.AppConfig{}}}
	f.clusters["c1"] = cl
	for _, action := range []string{"provision", "unprovision", "start", "stop", "restart"} {
		out := call(s, context.Background(), "app-"+action, map[string]any{"cluster_name": "c1", "app_name": "web"})
		if !strings.Contains(out, `"isError":true`) || !strings.Contains(out, cluster.ErrOrchestratorNotSupported.Error()) ||
			strings.Contains(out, "started") || strings.Contains(out, "app-provision first") {
			t.Errorf("app-%s: %s", action, out)
		}
	}
}
