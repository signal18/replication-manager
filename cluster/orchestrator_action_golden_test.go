package cluster

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/opensvc/opensvctest"
	"github.com/signal18/replication-manager/utils/state"
	"gopkg.in/ini.v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

type ctxT = context.Context

var metav1ListAll = metav1.ListOptions{}

// The calls the backends make for the lifecycle actions (start, stop, restart, the configuration
// update, the resize), recorded with the render goldens (SERVICE_DESCRIPTION.md section 5).
// OpenSVC: the requests an agent receives (method, path, query and body), consecutive repeats
// folded, against an agent that accepts everything. Kubernetes: the actions of the fake client.

// recordingAgent is an OpenSVC v3 agent that answers every request with an empty success and
// records it.
type recordingAgent struct {
	mu    sync.Mutex
	calls []string
}

func (a *recordingAgent) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	line := r.Method + " " + r.URL.Path
	if q := r.URL.Query().Encode(); q != "" {
		line += "?" + q
	}
	if len(b) > 0 {
		if r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/config/file") {
			// a definition written keyword by keyword from a map: its order is not the backend's
			b = canonicalIni(b)
		}
		line += " " + strings.TrimSpace(string(b))
	}
	a.mu.Lock()
	if n := len(a.calls); n == 0 || a.calls[n-1] != line {
		a.calls = append(a.calls, line)
	}
	a.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/config/file"):
		w.Write([]byte("[DEFAULT]\nnodes = node2\n\n[container#db]\ntype = docker\n"))
	case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/pool"):
		w.Write([]byte(`{"items":[{"name":"default","shared":false,"capabilities":["rox","rwx","roo","rwo","blk","snap"]},{"name":"drbd","shared":true,"capabilities":["rox","rwx","roo","rwo","snap","blk","shared"]}]}`))
	case r.Method == http.MethodGet:
		w.Write([]byte(`{"items":[]}`))
	default:
		w.Write([]byte(`{}`))
	}
}

// canonicalIni is a definition with its sections and keywords sorted.
func canonicalIni(b []byte) []byte {
	cfg, err := ini.Load(b)
	if err != nil {
		return b
	}
	var out strings.Builder
	names := cfg.SectionStrings()
	sort.Strings(names)
	for _, n := range names {
		keys := cfg.Section(n).KeyStrings()
		if len(keys) == 0 {
			continue
		}
		sort.Strings(keys)
		out.WriteString("[" + n + "]\n")
		for _, k := range keys {
			out.WriteString(k + " = " + cfg.Section(n).Key(k).String() + "\n")
		}
	}
	return []byte(out.String())
}

func (a *recordingAgent) golden() []byte {
	a.mu.Lock()
	defer a.mu.Unlock()
	return []byte(strings.Join(a.calls, "\n") + "\n")
}

// openSVCActionCluster is the render fixture wired to a recording v3 agent.
func openSVCActionCluster(t *testing.T, edit func(c *config.Config)) (*Cluster, *recordingAgent) {
	t.Helper()
	cl := renderGoldenCluster(edit)
	return cl, wireRecordingAgent(t, cl)
}

// wireRecordingAgent points a fixture cluster at a new recording v3 agent.
func wireRecordingAgent(t *testing.T, cl *Cluster) *recordingAgent {
	t.Helper()
	agent := &recordingAgent{}
	srv := httptest.NewTLSServer(agent)
	t.Cleanup(srv.Close)
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	dir, err := os.MkdirTemp("", "render-golden-p12-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	p12 := filepath.Join(dir, "cluster.p12")
	if err := os.WriteFile(p12, opensvctest.P12(t, "repman", ""), 0o600); err != nil {
		t.Fatal(err)
	}
	cl.Conf.WorkingDir = dir
	cl.Conf.SecretKey = []byte("0123456789abcdef")
	cl.Conf.ProvOrchestrator = config.ConstOrchestratorOpenSVC
	cl.Conf.ProvOpensvcP12Certificate = p12
	cl.Conf.ProvHost = u.Host
	cl.Conf.ImmuableFlagMap = map[string]interface{}{}
	cl.Conf.DynamicFlagMap = map[string]interface{}{}
	cl.Conf.DefaultFlagMap = map[string]interface{}{}
	cl.StateMachine = new(state.StateMachine)
	cl.StateMachine.Init()
	cl.SetOrchestratorVersion("v3")
	return agent
}

// goldenWithin runs an action with a deadline: a wait on a state the recording agent never reports
// ends with the deadline, the calls made until then are the golden.
func goldenWithin(d time.Duration, f func()) {
	done := make(chan struct{})
	go func() { defer close(done); f() }()
	select {
	case <-done:
	case <-time.After(d):
	}
}

type k8sActionLine struct {
	Verb      string `json:"verb"`
	Resource  string `json:"resource"`
	Namespace string `json:"namespace,omitempty"`
	Name      string `json:"name,omitempty"`
	Patch     string `json:"patch,omitempty"`
}

func k8sActionsGolden(client *fake.Clientset) []byte {
	lines := []k8sActionLine{}
	for _, a := range client.Actions() {
		l := k8sActionLine{Verb: a.GetVerb(), Resource: a.GetResource().Resource + subresource(a), Namespace: a.GetNamespace()}
		switch act := a.(type) {
		case k8stesting.GetAction:
			l.Name = act.GetName()
		case k8stesting.PatchAction:
			l.Name, l.Patch = act.GetName(), string(act.GetPatch())
		case k8stesting.DeleteAction:
			l.Name = act.GetName()
		case k8stesting.CreateAction:
			if o, ok := act.GetObject().(metav1.Object); ok {
				l.Name = o.GetName()
			}
		case k8stesting.UpdateAction:
			if o, ok := act.GetObject().(metav1.Object); ok {
				l.Name = o.GetName()
			}
		}
		lines = append(lines, l)
	}
	b, _ := json.MarshalIndent(lines, "", "\t")
	return append(b, '\n')
}

func subresource(a k8stesting.Action) string {
	if s := a.GetSubresource(); s != "" {
		return "/" + s
	}
	return ""
}

func renderGoldenActionCases() []RenderGoldenCase {
	cases := []RenderGoldenCase{}
	osvc := func(name string, edit func(c *config.Config), act func(cl *Cluster)) {
		cases = append(cases, RenderGoldenCase{"opensvc/actions/" + name + ".calls", func(t *testing.T) []byte {
			cl, agent := openSVCActionCluster(t, edit)
			goldenWithin(20*time.Second, func() { act(cl) })
			return agent.golden()
		}})
	}
	pinned := func(c *config.Config) { c.ProvAgents = "node2" }
	osvc("db-start", pinned, func(cl *Cluster) { cl.OpenSVCStartDatabaseService(cl.Servers[1]) })
	osvc("db-start-placed", nil, func(cl *Cluster) { cl.OpenSVCStartDatabaseService(cl.Servers[1]) })
	osvc("db-stop", pinned, func(cl *Cluster) { cl.OpenSVCStopDatabaseService(cl.Servers[1]) })
	osvc("db-stop-placed", nil, func(cl *Cluster) { cl.OpenSVCStopDatabaseService(cl.Servers[1]) })
	osvc("db-restart", pinned, func(cl *Cluster) { cl.OpenSVCRestartDatabaseService(cl.Servers[1], "", "") })
	osvc("db-config-update", pinned, func(cl *Cluster) { cl.OpenSVCUpdateDatabaseServiceConfig(cl.Servers[1], true) })
	osvc("db-resize-cpu", pinned, func(cl *Cluster) { cl.openSVC().ResizeCPU(cl.openSVCDatabaseOf(cl.Servers[1])) })
	osvc("db-resize-pgcap", func(c *config.Config) { pinned(c); c.ProvDBDockerRunArgsLimit = false }, func(cl *Cluster) {
		h := cl.openSVCDatabaseOf(cl.Servers[1])
		cl.openSVC().ApplyPGKeywords(h, h.DesiredPGCap())
	})
	proxy := func(cl *Cluster) DatabaseProxy {
		p := newTestKindProxy(cl, config.ConstProxySqlproxy, func(b *Proxy) {
			*b = Proxy{ClusterGroup: cl, Type: config.ConstProxySqlproxy, Name: "proxysql1", Host: "proxysql1.c1.svc.cluster",
				Port: "6033", Id: "pxproxysql1", ServiceName: "c1/svc/proxysql1", Agent: "node1"}
		})
		cl.Proxies = []DatabaseProxy{p}
		return p
	}
	osvc("proxy-start", nil, func(cl *Cluster) { cl.OpenSVCStartProxyService(proxy(cl)) })
	osvc("proxy-stop", nil, func(cl *Cluster) { cl.OpenSVCStopProxyService(proxy(cl)) })
	app := func(cl *Cluster) *App {
		a := &App{Id: "ap100", Name: "web", Host: "web.c1.svc.cluster", Port: "80", ServiceName: "c1/svc/web", Agent: "node1", ClusterGroup: cl,
			AppConfig: &config.AppConfig{ProvAppDockerImg: "nginx:1.27", ProvAppMem: "1024", ProvAppCpuCores: "2", ProvAppDisk: "10G",
				ProvAppHATopology: "flex", ProvAppAgents: "node1", Deployment: config.NewDeploymentConfig()}}
		cl.Apps = []*App{a}
		return a
	}
	osvc("app-start", nil, func(cl *Cluster) { cl.OpenSVCStartAppService(app(cl), "") })
	osvc("app-stop", nil, func(cl *Cluster) { cl.OpenSVCStopAppService(app(cl), "") })
	osvc("app-restart", nil, func(cl *Cluster) { cl.OpenSVCRestartAppService(app(cl), "", "") })

	k8s := func(name string, act func(cl *Cluster, client *fake.Clientset)) {
		cases = append(cases, RenderGoldenCase{"kubernetes/actions/" + name + ".json", func(t *testing.T) []byte {
			cl := renderGoldenCluster(nil)
			s := cl.Servers[1]
			dep := cl.k8sDatabaseDeployment(s, 3306, "node-a")
			objs := []runtime.Object{dep}
			if p := cl.k8sDatabasePVC(s); p != nil {
				objs = append(objs, p)
			}
			client := fake.NewSimpleClientset(objs...)
			client.ClearActions()
			goldenWithin(20*time.Second, func() { act(cl, client) })
			return k8sActionsGolden(client)
		}})
	}
	// the stop and the configuration update run through the backend's Service (the description,
	// the handle, the client), the other actions through its functions
	k8s("db-stop", func(cl *Cluster, client *fake.Clientset) {
		cl.k8sServiceWith(client).Stop(cl.describeServiceIdentity(cl.Servers[1]), "")
	})
	k8s("db-start", func(cl *Cluster, client *fake.Clientset) {
		cl.k8sStartDatabaseServiceWithWait(client, "db2", 2*time.Second, 100*time.Millisecond)
	})
	k8s("db-restart", func(cl *Cluster, client *fake.Clientset) { cl.k8sRestartDatabaseServiceWithClient(client, "db2") })
	k8s("db-config-update", func(cl *Cluster, client *fake.Clientset) {
		cl.k8sServiceWith(client).Refresh(cl.describeServiceIdentity(cl.Servers[1]), Refresh{Scope: refreshImage, ForcePull: true})
	})
	k8s("db-resize", func(cl *Cluster, client *fake.Clientset) { cl.k8sResizeWithClient(client, cl.Servers[1], true) })
	k8s("db-unprovision", func(cl *Cluster, client *fake.Clientset) {
		cl.k8sUnprovisionDatabaseServiceWithWait(client, "db2", 2*time.Second, 100*time.Millisecond)
	})
	k8s("proxy-start", func(cl *Cluster, client *fake.Clientset) { cl.k8sStartProxyServiceWithClient(client, "proxysql1") })
	k8s("proxy-stop", func(cl *Cluster, client *fake.Clientset) { cl.k8sStopProxyServiceWithClient(client, "proxysql1") })
	_ = fmt.Sprintf
	return cases
}
