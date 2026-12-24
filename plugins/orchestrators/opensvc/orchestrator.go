// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package opensvc

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/opensvc"
	"github.com/signal18/replication-manager/plugins/orchestrators"
)

// Orchestrator is the OpenSVC backend as the cluster's orchestrator: it implements
// orchestrators.Service and orchestrators.Namespace itself, and the named leftovers that take
// descriptions (doc/implementation/cluster/SERVICE_DESCRIPTION.md section 8). Built once per
// orchestrator by the cluster's registry with its Seam; each action connects to the agent (one
// connection per action, as before the move) and runs on a Backend.
type Orchestrator struct {
	seam Seam
}

var (
	_ orchestrators.Service              = (*Orchestrator)(nil)
	_ orchestrators.Namespace            = (*Orchestrator)(nil)
	_ orchestrators.TestDatabasePreparer = (*Orchestrator)(nil)
	_ orchestrators.InstanceReads        = (*Orchestrator)(nil)
	_ orchestrators.ConfigMaps           = (*Orchestrator)(nil)
	_ orchestrators.ResourceCaps         = (*Orchestrator)(nil)
	_ orchestrators.AppRoutes            = (*Orchestrator)(nil)
	_ orchestrators.Terminal             = (*Orchestrator)(nil)
)

// Fallback is what the backend answers for what it does not do: the cluster's not-supported
// answers, whose operation names (the per-kind names of before the interface took the
// description) the API and the logs show.
type Fallback interface {
	orchestrators.Service
	orchestrators.Namespace
	orchestrators.Upgrader
	orchestrators.TestDatabasePreparer
	orchestrators.InstanceReads
	orchestrators.ConfigMaps
	orchestrators.ResourceCaps
	orchestrators.AppRoutes
	orchestrators.HostStatusReader
	orchestrators.Terminal
}

// Seam is what the cluster gives the backend at its construction: its settings (copied at each
// call), the connection, the logger and the state hooks, and the resolvers of a description to
// the service's handle (the values asked lazily, in the order of the calls).
type Seam struct {
	// Name is the orchestrator's configured name.
	Name string
	// Settings are the keys the actions read, copied at each call.
	Settings func() ActionSettings
	// Connect is the connection to the agent (ConnSettings and ConnHooks of the cluster).
	Connect func() opensvc.Collector
	// Log is the orchestrator module's logger; LogModule logs in another module of the cluster's
	// log (the app's, the general one).
	Log       func(level string, format string, args ...interface{})
	LogModule func(module int, level string, format string, args ...interface{})
	// OpenState opens a cluster state of the orchestrator (WARN0045, WARN0046).
	OpenState func(code string)
	// SetVolumeRefusal records or clears the refusal of a volume object's grow (WARN0384).
	SetVolumeRefusal func(path string, r *VolumeRefusal)
	// NodesFailed is the agent's node list that could not be read (ERR00082).
	NodesFailed func(err error)
	// NodesAnswered: the agent answered the node list (an empty one included), or not.
	NodesAnswered func(answered bool)
	// Unsupported answers what the backend does not do.
	Unsupported Fallback
	// Cluster is what the provisioning asks of the cluster itself.
	Cluster ClusterSeam
	// Namespace is what the namespace's methods ask of the cluster.
	Namespace NamespaceSeam
	// Database, Proxy and App resolve a description to the service's handle.
	Database func(d orchestrators.ServiceDescription) DatabaseHandle
	Proxy    func(d orchestrators.ServiceDescription) ProxyHandle
	App      func(d orchestrators.ServiceDescription) AppHandle
}

// New is the backend of one orchestrator.
func New(seam Seam) *Orchestrator { return &Orchestrator{seam: seam} }

// DatabaseHandle is a database server as the backend asks for it.
type DatabaseHandle interface {
	DatabaseProvision
	DatabaseRefresh
	// Describe is the server's identity with the agents it may be placed on and, on a Galera
	// cluster, the bootstrap option and the name wait of its next start.
	Describe() orchestrators.ServiceDescription
	// Identity is the server's identity description.
	Identity() orchestrators.ServiceDescription
	// PlacementNode is the node the service runs on (its working agent, asked when unknown).
	PlacementNode() string
	// AgentNames are the agents the server may be placed on (none: every node).
	AgentNames() []string
	// Index is the server's position in the cluster's servers.
	Index() (int, bool)
	// SetWorkingAgent sets the server's working agent from the nodes the daemon runs it on and
	// returns it.
	SetWorkingAgent(running []string) string
	// ValidateRestartRid refuses a resource id a database restart does not take.
	ValidateRestartRid(rid string) error
	// UnprovisionDescription is the server's identity and its ColumnStore volume.
	UnprovisionDescription() orchestrators.ServiceDescription
	// EngineApp is the app an engine server is rendered from (its service is the app's).
	EngineApp() (AppHandle, bool)
}

// ProxyHandle is a proxy as the backend asks for it.
type ProxyHandle interface {
	ProxyProvision
	Describe() orchestrators.ServiceDescription
	// Agent is the proxy's agent.
	Agent() string
	// Index is the proxy's position in the cluster's proxies.
	Index() (int, bool)
	// WorkingName is the name of the proxy whose working agent a read sets.
	WorkingName() string
	// SetWorkingAgent sets the proxy's working agent from the nodes the daemon runs it on and
	// returns it.
	SetWorkingAgent(running []string) string
}

// AppHandle is an app as the backend asks for it.
type AppHandle interface {
	AppProvision
	AppRefresh
	AppRoutesHandle
	// Describe is the app's identity and its configuration.
	Describe() orchestrators.ServiceDescription
	// RefuseMonitorOnly refuses an action on a monitor-only app (its service is not ours).
	RefuseMonitorOnly() error
	// Agent is the app's agent; Agents the agents of its configuration (prov-app-agents).
	Agent() string
	Agents() string
	// Index is the app's position in the cluster's apps.
	Index() (int, bool)
	// ServiceName is the app's service name.
	ServiceName() string
	// Started: the app was started or restarted (it arms the pg update of its cap).
	Started()
	// ValidateRestartRid refuses a resource id an app restart does not take.
	ValidateRestartRid(rid string) error
	// RefreshDefinition pushes the app's definition (before a restart on v3).
	RefreshDefinition() error
	// UnprovisionDescription is Describe with the app's volumes.
	UnprovisionDescription() orchestrators.ServiceDescription
}

// Name is the configured name.
func (o *Orchestrator) Name() string { return o.seam.Name }

// Type is the OpenSVC orchestrator type.
func (o *Orchestrator) Type() string { return config.ConstOrchestratorOpenSVC }

// Traits are what the OpenSVC backend can do.
func (o *Orchestrator) Traits() orchestrators.OrchestratorTraits {
	return orchestrators.OrchestratorTraits{
		IsContainer:         true,
		HasDNS:              true,
		HasSharedSecret:     true,
		HasPlacement:        true,
		HasPlanDisk:         true,
		HasImage:            true,
		RunsJobsInContainer: true,
		StartFetchesConfig:  true,
		ProvisionsNewHosts:  true,
		HasTerminal:         true,
		HasAtomicRestart:    true,
		AppResourceSensor:   true,
		MakesDiskFS:         true,
		// the rolling upgrade pushes each definition first (update-opensvc-template)
		DefinitionPushedBeforeRestart: true,
		HasServiceConfigKeys:          true,
	}
}

// notSupported is the error of an operation the backend has not on this API version.
func (o *Orchestrator) notSupported(op string) error {
	return fmt.Errorf("%w: %s on %s (%s)", orchestrators.ErrOrchestratorNotSupported, op, o.Name(), o.Type())
}

// backend connects to the agent and returns the backend for one action.
func (o *Orchestrator) backend() *Backend { return o.backendWith(o.seam.Connect()) }

// backendWith is the backend on a connection already made.
func (o *Orchestrator) backendWith(svc opensvc.Collector) *Backend {
	return &Backend{
		Svc:              svc,
		Settings:         o.seam.Settings(),
		Log:              o.seam.Log,
		LogModule:        o.seam.LogModule,
		OpenState:        o.seam.OpenState,
		SetVolumeRefusal: o.seam.SetVolumeRefusal,
	}
}

// Backend is the backend of one action on a connection the caller made (the cluster's code that
// shares a connection with its own calls).
func (o *Orchestrator) Backend(svc opensvc.Collector) *Backend { return o.backendWith(svc) }

// Connect is a new connection to the agent.
func (o *Orchestrator) Connect() opensvc.Collector { return o.seam.Connect() }

// Check asks the daemon for its nodes: reachable, certificate or account accepted.
func (o *Orchestrator) Check() error {
	_, err := o.Nodes()
	return err
}

// Nodes are the agent's nodes.
func (o *Orchestrator) Nodes() ([]orchestrators.Agent, error) {
	agents, err := o.backend().Nodes()
	// the agent answered (an empty list included): the nodes can be initialised
	o.seam.NodesAnswered(err == nil || errors.Is(err, ErrNoNodes))
	return agents, err
}

// NodeStats are the daemon's per-node usage.
func (o *Orchestrator) NodeStats() ([]opensvc.DaemonNodeStats, error) {
	svc := o.seam.Connect()
	return svc.GetDaemonNodeStats()
}

// action is a service as the lifecycle actions of a Backend ask for it.
type action struct {
	running func() string
	agent   func() (opensvc.Host, error)
	agents  func() ([]opensvc.Host, error)
	started func()
}

func (h action) RunningNode() string { return h.running() }

func (h action) CollectorAgent() (opensvc.Host, error) { return h.agent() }

func (h action) CollectorAgents() ([]opensvc.Host, error) {
	if h.agents == nil {
		return nil, errors.New("no agent list for this service")
	}
	return h.agents()
}

func (h action) Started() {
	if h.started != nil {
		h.started()
	}
}

// databaseAction: a database runs where its working agent is (PlacementNode).
func (o *Orchestrator) databaseAction(h DatabaseHandle) action {
	return action{running: h.PlacementNode, agent: func() (opensvc.Host, error) { return o.DatabaseAgent(h) }}
}

func (o *Orchestrator) proxyAction(h ProxyHandle) action {
	return action{running: h.Agent, agent: func() (opensvc.Host, error) { return o.ProxyAgent(h) }}
}

// appAction: an app started or restarted arms the pg update of its cap.
func (o *Orchestrator) appAction(h AppHandle) action {
	return action{
		running: h.Agent,
		agent:   func() (opensvc.Host, error) { return o.AppAgent(h) },
		agents:  func() ([]opensvc.Host, error) { return o.AllAppAgents(h) },
		started: h.Started,
	}
}

// The agents of a service: the node list of the agent, filtered on the service's agents, the
// service taking the one of its position among the cluster's services of its kind.

// nodes reads the agent's nodes; a failure opens ERR00082.
func (o *Orchestrator) nodes(svc opensvc.Collector) []opensvc.Host {
	agents, err := svc.GetNodes()
	if err != nil {
		o.seam.NodesFailed(err)
	}
	return agents
}

// DatabaseAgent is the agent of a database server.
func (o *Orchestrator) DatabaseAgent(h DatabaseHandle) (opensvc.Host, error) {
	var clusteragents []opensvc.Host
	var agent opensvc.Host
	svc := o.seam.Connect()
	agents := o.nodes(svc)
	if agents == nil {
		return agent, errors.New("Error getting OpenSVC node list")
	}
	names := h.AgentNames()
	for _, node := range agents {
		// the server's agent list (engine app, prov-db-agents), every node when none
		if len(names) == 0 {
			clusteragents = append(clusteragents, node)
			continue
		}
		for _, n := range names {
			if n == node.Node_name {
				clusteragents = append(clusteragents, node)
				break
			}
		}
	}
	if i, ok := h.Index(); ok {
		if len(clusteragents) == 0 {
			return agent, errors.New("Indice not found in database node list")
		}
		return clusteragents[i%len(clusteragents)], nil
	}
	return agent, errors.New("Indice not found in database node list")
}

// ProxyAgent is the agent of a proxy, among the proxies' agents (prov-proxy-agents).
func (o *Orchestrator) ProxyAgent(h ProxyHandle) (opensvc.Host, error) {
	svc := o.seam.Connect()
	agents := o.nodes(svc)
	var clusteragents []opensvc.Host
	var agent opensvc.Host
	for _, node := range agents {
		if strings.Contains(svc.ProvProxAgents, node.Node_name) {
			clusteragents = append(clusteragents, node)
		}
	}
	if len(clusteragents) == 0 {
		return agent, errors.New("Indice not found in proxies agent list")
	}
	if i, ok := h.Index(); ok {
		return clusteragents[i%len(clusteragents)], nil
	}
	return agent, errors.New("Indice not found in proxies agent list")
}

// appAgents are the agent's nodes among the app's agents.
func (o *Orchestrator) appAgents(h AppHandle) []opensvc.Host {
	svc := o.seam.Connect()
	svc.ProvAppAgents = h.Agents()
	agents := o.nodes(svc)
	var clusteragents []opensvc.Host
	for _, node := range agents {
		if strings.Contains(svc.ProvAppAgents, node.Node_name) {
			clusteragents = append(clusteragents, node)
		}
	}
	return clusteragents
}

// AppAgent is the agent of an app, among its agents.
func (o *Orchestrator) AppAgent(h AppHandle) (opensvc.Host, error) {
	var agent opensvc.Host
	clusteragents := o.appAgents(h)
	if len(clusteragents) == 0 {
		return agent, errors.New("Indice not found in apps agent list")
	}
	if i, ok := h.Index(); ok {
		return clusteragents[i%len(clusteragents)], nil
	}
	return agent, errors.New("Indice not found in apps agent list")
}

// AllAppAgents are every agent of an app.
func (o *Orchestrator) AllAppAgents(h AppHandle) ([]opensvc.Host, error) {
	clusteragents := o.appAgents(h)
	if len(clusteragents) == 0 {
		return nil, errors.New("Indice not found in apps agent list")
	}
	return clusteragents, nil
}

// The lifecycle of a service: each method resolves the description to its handle and runs what
// the per-kind method of the same action ran.

// Start starts a database where it runs, a proxy, an app on node or every instance.
func (o *Orchestrator) Start(d orchestrators.ServiceDescription, node string) error {
	switch d.Kind {
	case orchestrators.KindDatabase:
		h := o.seam.Database(d)
		return o.backend().Start(h.Describe(), o.databaseAction(h), "")
	case orchestrators.KindProxy:
		h := o.seam.Proxy(d)
		return o.backend().Start(h.Describe(), o.proxyAction(h), "")
	case orchestrators.KindApp:
		h := o.seam.App(d)
		if err := h.RefuseMonitorOnly(); err != nil {
			return err
		}
		return o.backend().Start(h.Describe(), o.appAction(h), node)
	}
	return o.seam.Unsupported.Start(d, node)
}

// Stop stops a database where it runs, a proxy, an app on node or every instance.
func (o *Orchestrator) Stop(d orchestrators.ServiceDescription, node string) error {
	switch d.Kind {
	case orchestrators.KindDatabase:
		h := o.seam.Database(d)
		return o.backend().Stop(h.Describe(), o.databaseAction(h), "")
	case orchestrators.KindProxy:
		h := o.seam.Proxy(d)
		return o.backend().Stop(h.Describe(), o.proxyAction(h), "")
	case orchestrators.KindApp:
		h := o.seam.App(d)
		if err := h.RefuseMonitorOnly(); err != nil {
			return err
		}
		return o.backend().Stop(h.Describe(), o.appAction(h), node)
	}
	return o.seam.Unsupported.Stop(d, node)
}

// Restart: a database's is the atomic restart of one resource (container#jobs); without a
// resource id the caller runs stop, wait, start. An app's restart: on v3 its definition refreshed
// first (like the database rolling restart), then the instance on node when one is given
// (#2223), else every instance, which the orchestrator restarts one at a time.
func (o *Orchestrator) Restart(d orchestrators.ServiceDescription, node string, rid string) error {
	switch d.Kind {
	case orchestrators.KindDatabase:
		if rid == "" {
			return o.notSupported("RestartDatabaseService")
		}
		return o.RestartDatabase(o.seam.Database(d), node, rid)
	case orchestrators.KindApp:
		return o.RestartApp(o.seam.App(d), node, rid)
	}
	return o.seam.Unsupported.Restart(d, node, rid)
}

// RestartDatabase is a database's restart whatever its resource id (the restart of a server the
// cluster calls by its former name).
func (o *Orchestrator) RestartDatabase(h DatabaseHandle, node, rid string) error {
	b := o.backend()
	if err := h.ValidateRestartRid(rid); err != nil {
		o.seam.Log(config.LvlErr, "Database restart validation failed: %s", err)
		return err
	}
	return b.Restart(h.Identity(), o.databaseAction(h), node, rid)
}

// RestartApp is an app's restart.
func (o *Orchestrator) RestartApp(h AppHandle, node, rid string) error {
	if err := h.RefuseMonitorOnly(); err != nil {
		return err
	}
	if err := h.ValidateRestartRid(rid); err != nil {
		o.seam.Log(config.LvlErr, "App restart validation failed: %s", err)
		return err
	}
	b := o.backend()
	if b.Svc.IsV3() {
		if err := h.RefreshDefinition(); err != nil {
			o.seam.Log(config.LvlWarn, "App %s restarts on its current definition, the refresh failed: %s", h.Describe().Name, err)
		}
	}
	return b.Restart(h.Describe(), o.appAction(h), node, rid)
}

// Unprovision purges a service and its volume objects. An engine server's is its app's: the app
// unprovision purges its service and the volume objects of its template.
func (o *Orchestrator) Unprovision(d orchestrators.ServiceDescription) error {
	switch d.Kind {
	case orchestrators.KindDatabase:
		h := o.seam.Database(d)
		if app, ok := h.EngineApp(); ok {
			return o.unprovisionApp(app)
		}
		return o.backend().Unprovision(h.UnprovisionDescription(), o.databaseAction(h))
	case orchestrators.KindProxy:
		h := o.seam.Proxy(d)
		return o.backend().Unprovision(h.Describe(), o.proxyAction(h))
	case orchestrators.KindApp:
		return o.unprovisionApp(o.seam.App(d))
	}
	return o.seam.Unsupported.Unprovision(d)
}

func (o *Orchestrator) unprovisionApp(h AppHandle) error {
	if err := h.RefuseMonitorOnly(); err != nil {
		return err
	}
	d := h.UnprovisionDescription()
	return o.backend().Unprovision(d, o.appAction(h))
}

// Freeze and Unfreeze are the v3 instance freeze of a database; on the collector API (v2) they
// do nothing.
func (o *Orchestrator) Freeze(d orchestrators.ServiceDescription) error {
	if d.Kind != orchestrators.KindDatabase {
		return o.seam.Unsupported.Freeze(d)
	}
	h := o.seam.Database(d)
	if o.seam.Settings().UseCollectorAPI {
		return nil
	}
	return o.backend().Freeze(h.Identity(), o.databaseAction(h))
}

func (o *Orchestrator) Unfreeze(d orchestrators.ServiceDescription) error {
	if d.Kind != orchestrators.KindDatabase {
		return o.seam.Unsupported.Unfreeze(d)
	}
	h := o.seam.Database(d)
	if o.seam.Settings().UseCollectorAPI {
		return nil
	}
	return o.backend().Unfreeze(h.Identity(), o.databaseAction(h))
}

// NotSupportedAPI turns the API-version refusals into the interface's sentinel.
func NotSupportedAPI(err error) error {
	if errors.Is(err, ErrAbortNotSupported) || errors.Is(err, ErrClearNotSupported) {
		return fmt.Errorf("%w: %w", orchestrators.ErrOrchestratorNotSupported, err)
	}
	return err
}

// Abort aborts the action in progress on a service.
func (o *Orchestrator) Abort(d orchestrators.ServiceDescription) error {
	return NotSupportedAPI(o.abort(d))
}

func (o *Orchestrator) abort(d orchestrators.ServiceDescription) error {
	switch d.Kind {
	case orchestrators.KindDatabase:
		return o.backend().Abort(o.seam.Database(d).Identity())
	case orchestrators.KindProxy:
		return o.backend().Abort(o.seam.Proxy(d).Describe())
	case orchestrators.KindApp:
		h := o.seam.App(d)
		if err := h.RefuseMonitorOnly(); err != nil {
			return err
		}
		return o.backend().Abort(h.Describe())
	}
	return o.seam.Unsupported.Abort(d)
}

// AbortRaw is Abort with the API-version refusals as the backend answers them (the API's
// abort of one service, by its former name).
func (o *Orchestrator) AbortRaw(d orchestrators.ServiceDescription) error { return o.abort(d) }

// ClearInstanceState clears the failed state of the instance on node.
func (o *Orchestrator) ClearInstanceState(d orchestrators.ServiceDescription, node string) error {
	return NotSupportedAPI(o.clear(d, node))
}

func (o *Orchestrator) clear(d orchestrators.ServiceDescription, node string) error {
	switch d.Kind {
	case orchestrators.KindDatabase:
		return o.backend().ClearInstanceState(o.seam.Database(d).Identity(), node)
	case orchestrators.KindProxy:
		return o.backend().ClearInstanceState(o.seam.Proxy(d).Describe(), node)
	case orchestrators.KindApp:
		h := o.seam.App(d)
		if err := h.RefuseMonitorOnly(); err != nil {
			return err
		}
		return o.backend().ClearInstanceState(h.Describe(), node)
	}
	return o.seam.Unsupported.ClearInstanceState(d, node)
}

// ClearRaw is ClearInstanceState with the API-version refusals as the backend answers them.
func (o *Orchestrator) ClearRaw(d orchestrators.ServiceDescription, node string) error {
	return o.clear(d, node)
}

// Instances reads the instances of a service from the v3 daemon state; the v2 collector API
// does not tell.
func (o *Orchestrator) Instances(d orchestrators.ServiceDescription) ([]orchestrators.ServiceInstance, error) {
	svc := o.seam.Connect()
	if !svc.IsV3() {
		return nil, o.notSupported("ServiceInstances")
	}
	states, err := svc.GetInstanceStatesV3(d.ServiceName)
	if err != nil {
		return nil, err
	}
	out := make([]orchestrators.ServiceInstance, 0, len(states))
	for _, st := range states {
		out = append(out, orchestrators.ServiceInstance{Node: st.Node, Avail: st.Avail, MonitorState: st.MonitorState, Frozen: st.Frozen,
			Stopped: st.Stopped, Provisioned: st.Provisioned})
	}
	return out, nil
}

// WorkingNode: a database's or a proxy's working agent, the node the daemon runs its service on
// (its agent when the service runs there).
func (o *Orchestrator) WorkingNode(d orchestrators.ServiceDescription) (string, error) {
	switch d.Kind {
	case orchestrators.KindDatabase:
		h := o.seam.Database(d)
		agents, err := o.backend().RunningNodes(h.Identity().ServiceName)
		if err != nil {
			return "", err
		}
		return h.SetWorkingAgent(agents), nil
	case orchestrators.KindProxy:
		h := o.seam.Proxy(d)
		agents, err := o.backend().RunningNodes(d.Namespace + "/svc/" + h.WorkingName())
		if err != nil {
			return "", err
		}
		return h.SetWorkingAgent(agents), nil
	}
	return o.seam.Unsupported.WorkingNode(d)
}

// WorkingAgent is the node a service runs on, its agent when it runs there.
func WorkingAgent(running []string, agent string) string {
	if !slices.Contains(running, agent) {
		return running[0]
	}
	return agent
}

// InstanceNodes reads the instances of an app service from the v3 daemon state; the v2
// collector API acts on the service as a whole.
func (o *Orchestrator) InstanceNodes(d orchestrators.ServiceDescription) ([]string, error) {
	if d.Kind != orchestrators.KindApp {
		return o.seam.Unsupported.InstanceNodes(d)
	}
	svc := o.seam.Connect()
	if !svc.IsV3() {
		return nil, o.notSupported("AppInstanceNodes")
	}
	return svc.GetServiceNodeFromStateV3(o.seam.App(d).ServiceName())
}

// RunningImage is the image a database's service configuration names.
func (o *Orchestrator) RunningImage(d orchestrators.ServiceDescription) (string, error) {
	if d.Kind != orchestrators.KindDatabase {
		return o.seam.Unsupported.RunningImage(d)
	}
	h := o.seam.Database(d)
	img := o.backend().CurrentImage(h.Identity())
	if img == "" {
		return "", fmt.Errorf("image of %s unknown: the service configuration could not be read", h.Identity().URL)
	}
	return img, nil
}
