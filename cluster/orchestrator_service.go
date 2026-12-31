// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"fmt"
	"sync"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/plugins/orchestrators"
	"github.com/signal18/replication-manager/utils/state"
)

// The seam between the common code and a backend's Service (SERVICE_DESCRIPTION.md section 8,
// "How a backend reaches the service's handle"): the common code hands every Service method the
// identity description of the service (describeServiceIdentity and its siblings: cheap, no
// side effect a backend sees, no log line), and a backend that needs the service itself (its
// cookies, the render of its definition, the values it asks lazily) resolves the description to
// it through the cluster (serviceOf), from its Kind and ID, never through a method argument.

// NamespaceDescription and the Refresh modes are the orchestrators package's.
type (
	NamespaceDescription = orchestrators.NamespaceDescription
	Refresh              = orchestrators.Refresh
)

// serviceRef is the service a description describes, as the cluster holds it: one of server,
// proxy and app; for a host (KindHost), the server or the proxy the host runs. workingProxy is
// the proxy whose working agent a read sets: the proxy itself, or its common part when that is
// all the caller holds (the proxies package's RefreshProxyWorkingAgent).
type serviceRef struct {
	server       *ServerMonitor
	proxy        DatabaseProxy
	workingProxy workingAgentProxy
	app          *App
}

// workingAgentProxy is what the read of a proxy's working agent needs of it.
type workingAgentProxy interface {
	GetName() string
	GetAgent() string
	GetWorkingAgent() string
	SetWorkingAgent(agent string)
}

// host is the host target of a KindHost reference.
func (r serviceRef) host() HostTarget { return HostTarget{Server: r.server, Proxy: r.proxy} }

// serviceRefs is the resolver's table: the service of each description handed out, by its key,
// overwritten at each description, so a description resolves to the very object it was made
// from (a test's server, an app being dropped, which are not, or no longer, in the cluster's
// lists). Bounded (F4): past serviceRefsSlack entries more than the cluster's services, the
// entries of services the cluster no longer holds are dropped.
type serviceRefs struct {
	mu   sync.Mutex
	refs map[string]serviceRef
}

const serviceRefsSlack = 64

func serviceKey(d ServiceDescription) string {
	return string(d.Kind) + "|" + string(d.Guest) + "|" + d.ID + "|" + d.URL
}

func (cluster *Cluster) registerService(key string, ref serviceRef) {
	cluster.storeService(key, ref, true)
}

// storeService records ref under key; !replace keeps an entry already there (a proxy known by its
// common part never hides the whole proxy the actions resolve to).
func (cluster *Cluster) storeService(key string, ref serviceRef, replace bool) {
	t := &cluster.serviceRefs
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.refs == nil {
		t.refs = make(map[string]serviceRef)
	}
	if _, ok := t.refs[key]; ok && !replace {
		return
	}
	t.refs[key] = ref
	if len(t.refs) > len(cluster.Servers)+len(cluster.Proxies)+len(cluster.Apps)+serviceRefsSlack {
		for k, r := range t.refs {
			if k != key && !cluster.holdsService(r) {
				delete(t.refs, k)
			}
		}
	}
}

// holdsService: the reference's service is one of the cluster's (by pointer).
func (cluster *Cluster) holdsService(r serviceRef) bool {
	for _, s := range cluster.Servers {
		if r.server != nil && s == r.server {
			return true
		}
	}
	for _, p := range cluster.Proxies {
		if r.proxy != nil && p == r.proxy {
			return true
		}
	}
	for _, a := range cluster.Apps {
		if r.app != nil && a == r.app {
			return true
		}
	}
	return false
}

// serviceOf resolves a description to its service: the object it was made from, else the
// cluster's service of that Kind and ID. The zero serviceRef when there is none (a description
// of a nil server resolves to a nil server, as the methods taking a server got one).
func (cluster *Cluster) serviceOf(d ServiceDescription) serviceRef {
	t := &cluster.serviceRefs
	t.mu.Lock()
	ref, ok := t.refs[serviceKey(d)]
	t.mu.Unlock()
	if ok || d.ID == "" {
		return ref
	}
	kind := d.Kind
	if kind == orchestrators.KindHost {
		kind = d.Guest
	}
	switch kind {
	case orchestrators.KindDatabase:
		for _, s := range cluster.Servers {
			if s != nil && s.Id == d.ID {
				return serviceRef{server: s}
			}
		}
	case orchestrators.KindProxy:
		for _, p := range cluster.Proxies {
			if p != nil && p.GetId() == d.ID {
				return serviceRef{proxy: p, workingProxy: p}
			}
		}
	case orchestrators.KindApp:
		for _, a := range cluster.Apps {
			if a != nil && a.Id == d.ID {
				return serviceRef{app: a}
			}
		}
	}
	return serviceRef{}
}

// describeAppIdentity is an app's identity and placement only.
func (cluster *Cluster) describeAppIdentity(app *App) ServiceDescription {
	d := ServiceDescription{Kind: orchestrators.KindApp, Namespace: cluster.Name}
	if app != nil {
		d.ID, d.Name, d.URL, d.Host = app.Id, app.Name, app.GetURL(), app.Host
		// an app's service name (GetServiceName) is its own cluster's; one not attached to a
		// cluster yet is named in the describing one
		d.ServiceName = cluster.Name + "/svc/" + app.Name
		if app.ClusterGroup != nil {
			d.ServiceName = app.GetServiceName()
		}
		d.Placement = orchestrators.Placement{Agent: app.Agent, Node: app.Agent}
	}
	cluster.registerService(serviceKey(d), serviceRef{app: app})
	return d
}

// describeBaseProxyIdentity is the identity of a proxy known by its common part (the proxies
// package hands its *Proxy, not the whole proxy): the same identity as the whole proxy's, which
// it resolves to when the whole proxy was described.
func (cluster *Cluster) describeBaseProxyIdentity(p *Proxy) ServiceDescription {
	d := ServiceDescription{Kind: orchestrators.KindProxy, Namespace: cluster.Name}
	if p != nil {
		d.ID, d.Name, d.ServiceName, d.URL, d.Host = p.GetId(), p.GetName(), p.GetServiceName(), p.GetURL(), p.GetHost()
		d.Placement = orchestrators.Placement{Agent: p.GetAgent(), Node: p.GetAgent()}
		d.Proxy = &orchestrators.ProxyService{Type: p.GetType(), Port: p.GetPort()}
	}
	if p != nil {
		cluster.storeService(serviceKey(d), serviceRef{workingProxy: p}, false)
	}
	return d
}

// describeHostIdentity is the identity of the host (VM) under a database server or a proxy.
func (cluster *Cluster) describeHostIdentity(t HostTarget) ServiceDescription {
	var d ServiceDescription
	if t.Proxy != nil {
		d = cluster.describeProxyIdentity(t.Proxy)
	} else {
		d = cluster.describeServiceIdentity(t.Server)
	}
	d.Guest, d.Kind = d.Kind, orchestrators.KindHost
	cluster.registerService(serviceKey(d), serviceRef{server: t.Server, proxy: t.Proxy})
	return d
}

// DescribeDatabaseHost is the identity description of the host under server, for the API's host
// actions (server/api_database_host.go): the common code's "describe, then call the Service".
func (cluster *Cluster) DescribeDatabaseHost(server *ServerMonitor) ServiceDescription {
	return cluster.describeHostIdentity(DatabaseHost(server))
}

// clusterNamespace is the cluster's own namespace.
func (cluster *Cluster) clusterNamespace() NamespaceDescription {
	return NamespaceDescription{Name: cluster.Name}
}

// legacyOp is the name an operation had, per kind, before the interface took the description
// (StartDatabaseService, StartProxyService, StartAppService, StartHost...): the not-supported
// errors, which the API and the logs show, keep their text.
func legacyOp(op string, d ServiceDescription) string {
	kind := map[orchestrators.ServiceKind]string{orchestrators.KindDatabase: "Database", orchestrators.KindProxy: "Proxy", orchestrators.KindApp: "App"}[d.Kind]
	host := d.Kind == orchestrators.KindHost
	switch op {
	case "Provision", "Unprovision", "Start", "Stop", "Abort":
		if host {
			return op + "Host"
		}
		if kind != "" {
			return op + kind + "Service"
		}
	case "Restart":
		if host {
			return "RebootHost"
		}
		if kind != "" {
			return "Restart" + kind + "Service"
		}
	case "Freeze", "Unfreeze":
		return op + "DatabaseService"
	case "ClearInstanceState":
		if kind != "" {
			return "Clear" + kind + "InstanceState"
		}
	case "Definition":
		return "RenderDatabaseServiceDefinition"
	case "Instances":
		return "ServiceInstances"
	case "Resize":
		return "ResizeDatabaseCPU"
	case "Reload":
		return "ReloadAppService"
	case "ConfigKey":
		return "AppConfigKey"
	case "SetConfigKey":
		return "SetAppConfigKey"
	case "Upgrade":
		return "UpgradeDatabaseService"
	case "WorkingNode":
		if d.Kind == orchestrators.KindProxy {
			return "RefreshProxyWorkingAgent"
		}
		return "DatabaseWorkingNode"
	case "InstanceNodes":
		return "AppInstanceNodes"
	case "RunningImage":
		return "DatabaseServiceImage"
	case "ConfigCurrent":
		return "AppConfigCurrent"
	case "ArmResourceCap":
		return "ArmDatabaseResourceCap"
	case "ApplyResourceCap":
		if d.Kind == orchestrators.KindApp {
			return "ApplyAppResourceCap"
		}
		return "ApplyDatabaseResourceCap"
	case "ResourceCap":
		return "AppResourceCap"
	case "ProvisionRoutes":
		return "ProvisionAppRoutes"
	case "WithdrawRoutes":
		return "WithdrawAppRoutes"
	case "WithdrawDropped":
		return "WithdrawDroppedApp"
	}
	return op
}

// legacyRefreshOp is the name of a Refresh per kind and scope.
func legacyRefreshOp(d ServiceDescription, how Refresh) string {
	switch d.Kind {
	case orchestrators.KindProxy:
		return "RefreshProxyServiceDefinition"
	case orchestrators.KindApp:
		if how.Scope == orchestrators.RefreshConfig {
			return "UpdateAppConfig"
		}
		return "RefreshAppServiceDefinition"
	}
	switch how.Scope {
	case orchestrators.RefreshImage:
		return "UpdateDatabaseServiceConfig"
	case orchestrators.RefreshBootstrapOption:
		return "RemoveDatabaseBootstrapOption"
	}
	if how.Inert {
		return "PushDatabaseServiceDefinition"
	}
	return "RefreshDatabaseServiceDefinition"
}

// appServiceStopped reads the orchestrator's observed state of the app (the instance on node,
// every instance when node is "", ALL or *) from its instances: stopped when no instance runs and
// none is still in its stop (orchestrators.InstancesStopped). detail says what was read, for the
// logs and the action state. An error is a read that failed; ErrOrchestratorNotSupported: the
// orchestrator does not tell, the app's monitor state decides.
func (cluster *Cluster) appServiceStopped(orch Orchestrator, app *App, node string) (bool, string, error) {
	instances, err := orch.Instances(cluster.describeAppIdentity(app))
	if err != nil {
		return false, "", err
	}
	return orchestrators.InstancesStopped(instances, node)
}

// describeResize is the identity description of a database server for a live resize of its
// container: the direction of the cpu step that ResizeDynamicResources took (grow).
func (cluster *Cluster) describeResize(server *ServerMonitor, grow bool) ServiceDescription {
	d := cluster.describeServiceIdentity(server)
	d.Resources.Grow = grow
	return d
}

// The scopes of a Refresh, as the common code names them.
const (
	refreshImage           = orchestrators.RefreshImage
	refreshConfig          = orchestrators.RefreshConfig
	refreshBootstrapOption = orchestrators.RefreshBootstrapOption
)

// ReloadAppService makes the running app reload its configuration, on each of its instances
// (the API's reload): the identity description, then the Service's Reload.
func (cluster *Cluster) ReloadAppService(app *App) error {
	return cluster.Orchestrator().Reload(cluster.describeAppIdentity(app))
}

// RefuseAppAction refuses an action on an app's service (provision, unprovision, start, stop,
// restart) when the cluster's orchestrator runs no app services (Traits().AppServices), before
// anything is done: nothing sent, no client script, no cookie. The refusal is a state of the app
// (APPERR027), cleared by the next action on an orchestrator that runs them, and an error that
// wraps ErrOrchestratorNotSupported (HTTP 501, the MCP tool's error result). A monitor-only app
// runs elsewhere: its own error, no state. nil: the action goes on, with the backend's own checks.
func (cluster *Cluster) RefuseAppAction(app *App, action string) error {
	orch := cluster.rawOrchestrator()
	if orch.Traits().AppServices {
		app.ResetAppError(ErrAppNotSupported)
		return nil
	}
	if err := cluster.refuseMonitorOnlyApp(app); err != nil {
		return err
	}
	app.RecordAppError(ErrAppNotSupported, state.State{ErrType: config.LvlWarn, ErrKey: ErrAppNotSupported, ErrFrom: "APP", ServerUrl: app.Host,
		ErrDesc: fmt.Sprintf(config.ClusterError[ErrAppNotSupported], app.GetId(), action, orch.Name())})
	return fmt.Errorf("%w: %s of app %s on %s", ErrOrchestratorNotSupported, action, app.GetId(), orch.Name())
}

// StartAppService, StopAppService, RestartAppService and UnprovisionAppService are the actions of
// the API and the MCP tools on an app's service, whatever the orchestrator: refused when it runs no
// app services, else the backend's own (rawOrchestrator: these actions run no client script, the
// app's action workflow does). InitAppService (prov.go) is the provision.
func (cluster *Cluster) StartAppService(app *App, node string) error {
	if err := cluster.RefuseAppAction(app, "start"); err != nil {
		return err
	}
	return cluster.rawOrchestrator().Start(cluster.describeAppIdentity(app), node)
}

func (cluster *Cluster) StopAppService(app *App, node string) error {
	if err := cluster.RefuseAppAction(app, "stop"); err != nil {
		return err
	}
	return cluster.rawOrchestrator().Stop(cluster.describeAppIdentity(app), node)
}

func (cluster *Cluster) RestartAppService(app *App, node string) error {
	if err := cluster.RefuseAppAction(app, "restart"); err != nil {
		return err
	}
	return cluster.rawOrchestrator().Restart(cluster.describeAppIdentity(app), node, "")
}

func (cluster *Cluster) UnprovisionAppService(app *App) error {
	if err := cluster.RefuseAppAction(app, "unprovision"); err != nil {
		return err
	}
	return cluster.rawOrchestrator().Unprovision(cluster.describeAppIdentity(app))
}

// ProvisionAppRoutes publishes an app's routes as its configuration gives them now, on the cluster's
// gateway or its ingress.
func (cluster *Cluster) ProvisionAppRoutes(app *App) error {
	return cluster.rawOrchestrator().ProvisionRoutes(cluster.describeAppIdentity(app))
}
