// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package opensvc

import (
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/opensvc"
	"github.com/signal18/replication-manager/plugins/orchestrators"
	"github.com/signal18/replication-manager/utils/misc"
)

// The provisioning of a service on the agent: the namespace's maps and keys it needs, the
// definition rendered for the API version in use, its creation and provision, in the order of
// the per-kind provisions before the move (the collector API's templates, v2, v3).

// DatabaseProvision is what a database's provisioning asks of the server and its cluster.
type DatabaseProvision interface {
	// Agent is the server's assigned agent.
	Agent() string
	// WarnRunAsVolume reports a run-as identity its volume cannot follow (the cluster's check).
	WarnRunAsVolume()
	// ResolveImage resolves the cluster's database image to a release (#1862).
	ResolveImage()
	// WaitStarted waits for the provisioned server to start.
	WaitStarted()
	// CollectorTemplate is the server's collector-API template, placed on agent, named name.
	CollectorTemplate(svc opensvc.Collector, agent opensvc.Host, name string) (string, error)
	// RenderV2 and RenderV3 are the server's definitions of the v2 and v3 APIs.
	RenderV2() ([]byte, error)
	RenderV3() ([]byte, error)
	// FailoverPlacement: the cluster's databases are placed for failover (#2004).
	FailoverPlacement() bool
}

// ProxyProvision is what a proxy's provisioning asks of the proxy and its cluster.
type ProxyProvision interface {
	// Name and ServiceName are the proxy's.
	Name() string
	ServiceName() string
	// ServerHosts are the hosts of the cluster's database servers.
	ServerHosts() []string
	// RenderV2 and RenderV3 are the proxy's definitions on the servers.
	RenderV2(servers string) ([]byte, error)
	RenderV3(servers string) ([]byte, error)
	// Datadir is the proxy's working directory; SetTemplateMD5 records its rendered definition.
	Datadir() string
	SetTemplateMD5(md5 string)
	// Template is how a proxy with a service template of its own is provisioned on a v2 agent or
	// through the collector API; false: it has none.
	Template() (ProxyTemplate, bool)
}

// ProxyPlacement is the agents a proxy's own template is placed on.
type ProxyPlacement int

const (
	PlaceOnProxyAgents ProxyPlacement = iota
	PlaceOnDatabaseAgents
	PlaceOnSphinxAgents
)

// ProxyTemplate is a proxy's own service template (the proxies package's TemplateProvisioning).
type ProxyTemplate struct {
	ServiceName              string
	Placement                ProxyPlacement
	PlacementGatesDefinition bool
	DefinitionWithTemplate   bool
	ServerSeparator          string
	// AlreadyServing: the proxy already serves (a self-serving proxy); nil: never.
	AlreadyServing func() bool
	// Render is the template on the servers, placed on agent.
	Render func(svc opensvc.Collector, servers string, agent opensvc.Host) (string, error)
}

// AppProvision is what an app's provisioning asks of the app and its cluster.
type AppProvision interface {
	// Object is the app's description for the object its template was rendered for (its
	// service name and agent as the app holds them).
	Object() orchestrators.ServiceDescription
	// ProvisionDatabase creates the app's schema and user before the service runs (#1870).
	ProvisionDatabase() error
	// RenewToken renews the app's API token when close to expiry (#2158).
	RenewToken() error
	// ValidateVolumeSizes refuses a volume size the orchestrator cannot make.
	ValidateVolumeSizes() error
	// AdoptEngineCredential: an engine app that is a monitored server brings the cluster its
	// credential.
	AdoptEngineCredential()
	// Maps are the app's variable maps, written on agent.
	Maps(agent string) AppMaps
	// RenderV2 and RenderV3 are the app's definitions.
	RenderV2() ([]byte, error)
	RenderV3() ([]byte, error)
	// Datadir is the app's working directory; SetProvisionedMD5 records its provisioned
	// definition.
	Datadir() string
	SetProvisionedMD5(md5 string)
	// ProvisionRoutes publishes the app's routes on the gateway.
	ProvisionRoutes() error
}

// ClusterSeam is what the provisioning asks of the cluster itself: its namespace, the keys the
// namespace's services read, where replication-manager answers.
type ClusterSeam struct {
	// ClusterName is the cluster's name, its namespace.
	ClusterName func() string
	// Namespace is the cluster's namespace as the backend creates it, its objects on agent.
	Namespace func(agent string) NamespaceDescription
	// SeedPasswords writes the provisioning's password keys of the env secret through the
	// store writer, on svc; the error of each key it could not write.
	SeedPasswords func(svc opensvc.Collector) map[string]error
	// JobsKey is the cluster's jobs key.
	JobsKey func() string
	// SensorPrerequisites are the keys the sensor sidecar needs; nil when the system resources
	// are not monitored.
	SensorPrerequisites func() *SensorPrerequisites
	// MonitorURL is where replication-manager answers.
	MonitorURL func() string
	// ReportSecret reports a key written in a secret object to the stores.
	ReportSecret func(object, key, value string)
}

// Provision creates the service on the agent and provisions it.
func (o *Orchestrator) Provision(d orchestrators.ServiceDescription) error {
	switch d.Kind {
	case orchestrators.KindDatabase:
		return o.ProvisionDatabase(o.seam.Database(d))
	case orchestrators.KindProxy:
		return o.ProvisionProxy(o.seam.Proxy(d))
	case orchestrators.KindApp:
		return o.ProvisionApp(o.seam.App(d))
	}
	return o.seam.Unsupported.Provision(d)
}

// createMaps creates the cluster's namespace on the agent: its env secret, the password seeds
// through the store writer, the sensor's API key, its env config.
func (o *Orchestrator) createMaps(agent string) error {
	if o.seam.Settings().UseCollectorAPI {
		return errors.New("No support of Maps in Collector API")
	}
	b := o.backend()
	return b.CreateNamespace(o.seam.Cluster.Namespace(agent), func() map[string]error {
		// the password seeds go through the store writer, the single writer of these keys
		// (#2356): a direct write first left the queue nothing to save, so a reprovision lost
		// <KEY>_OLD
		return o.seam.Cluster.SeedPasswords(b.Svc)
	})
}

// PublishJobsKey publishes the cluster's jobs key as env/JOBS_API_KEY.
func (o *Orchestrator) PublishJobsKey(svc opensvc.Collector) error {
	return o.backendWith(svc).PublishJobsKey(o.seam.Cluster.ClusterName(), o.seam.Cluster.JobsKey())
}

// EnsureSensorPrerequisites makes sure the namespace can run the sensor sidecar, when the system
// resources are monitored.
func (o *Orchestrator) EnsureSensorPrerequisites(svc opensvc.Collector) error {
	p := o.seam.Cluster.SensorPrerequisites()
	if p == nil {
		return nil
	}
	return o.backendWith(svc).EnsureSensorPrerequisites(*p)
}

// ensureSensorPrerequisitesLogged runs EnsureSensorPrerequisites before a definition refresh; a
// failure is reported and the refresh goes on, as at provision.
func (o *Orchestrator) ensureSensorPrerequisitesLogged(svc opensvc.Collector, serviceName string) {
	if err := o.EnsureSensorPrerequisites(svc); err != nil {
		o.seam.Log(config.LvlWarn, "Sensor prerequisites of %s not published: %s", serviceName, err)
	}
}

// ProvisionDatabase provisions a database server: through the collector API, or its definition
// created on the v2 or v3 agent, then waits for it to start. An engine server (a PostgreSQL
// member rendered from an app template) is its app's service, provisioned from that template.
func (o *Orchestrator) ProvisionDatabase(h DatabaseHandle) error {
	if app, ok := h.EngineApp(); ok {
		// the database template would deploy the cluster's default image under the member's
		// name (MariaDB 13 answering on pg1:5432, pg-logical 2026-10-08). The app provision's
		// result is the server's.
		return o.ProvisionApp(app)
	}
	h.WarnRunAsVolume()
	svc := o.seam.Connect()
	agent, err := o.DatabaseAgent(h)
	if err != nil {
		return err
	}
	h.ResolveImage() // the service definition carries a release, not a pointer (#1862)

	if o.seam.Settings().UseCollectorAPI {
		err = o.provisionDatabaseV1(h, svc, agent)
	} else if svc.IsV3() {
		err = o.provisionDatabaseV3(h, svc)
	} else {
		err = o.provisionDatabaseV2(h, svc)
	}
	if err != nil {
		return err
	}
	h.WaitStarted()
	return nil
}

// provisionDatabaseV1 provisions the server through the collector API.
func (o *Orchestrator) provisionDatabaseV1(h DatabaseHandle, svc opensvc.Collector, agent opensvc.Host) error {
	return o.backendWith(svc).ProvisionDatabaseV1(h.Identity().ServiceName, agent.Node_id, func() (string, error) {
		return h.CollectorTemplate(svc, agent, h.Identity().ServiceName)
	})
}

func (o *Orchestrator) provisionDatabaseV2(h DatabaseHandle, svc opensvc.Collector) error {
	err := o.createMaps(h.Agent())
	if err != nil {
		return err
	}
	if err := o.PublishJobsKey(svc); err != nil {
		return err
	}
	res, err := h.RenderV2()
	if err != nil {
		return err
	}
	o.seam.Log(config.LvlInfo, "%s", TemplateForLog(string(res)))
	err = svc.CreateTemplateV2(o.seam.Cluster.ClusterName(), h.Identity().ServiceName, h.Agent(), res)
	if err != nil {
		o.seam.Log(config.LvlErr, "Can not provision database:  %s ", err)
	}
	return nil
}

func (o *Orchestrator) provisionDatabaseV3(h DatabaseHandle, svc opensvc.Collector) error {
	err := o.createMaps(h.Agent())
	if err != nil {
		return err
	}
	if err := o.PublishJobsKey(svc); err != nil {
		return err
	}
	res, err := h.RenderV3()
	if err != nil {
		return err
	}
	o.seam.Log(config.LvlInfo, "%s", TemplateForLog(string(res)))
	// a failover service is started after its provision (CreateAndProvision)
	d := h.Identity()
	d.Placement.Failover = h.FailoverPlacement()
	return o.backendWith(svc).CreateAndProvision(d, res)
}

// ProvisionProxy provisions a proxy: its definition created and provisioned on the v3 agent, or
// its definition or its own template on a v2 agent or through the collector API.
func (o *Orchestrator) ProvisionProxy(h ProxyHandle) error {
	svc := o.seam.Connect()
	agent, err := o.ProxyAgent(h)
	if err != nil {
		return err
	}

	if !o.seam.Settings().UseCollectorAPI && svc.IsV3() {
		err = o.provisionProxyV3(h, svc, agent)
		if err != nil {
			return err
		}
		return nil
	}

	// Unprovision if already in OpenSVC
	if o.seam.Settings().UseCollectorAPI {
		if err := o.backendWith(svc).CollectorProxyService(o.seam.Cluster.ClusterName(), h.Name()); err != nil {
			return err
		}
	}
	o.createMaps(agent.Node_name)
	return o.provisionTemplatedProxy(h, svc, agent, h.ServerHosts())
}

func (o *Orchestrator) provisionProxyV3(h ProxyHandle, svc opensvc.Collector, agent opensvc.Host) error {
	err := o.createMaps(agent.Node_name)
	if perr := o.EnsureSensorPrerequisites(svc); perr != nil {
		o.seam.Log(config.LvlWarn, "Proxy %s sensor prerequisites not published: %s", h.Name(), perr)
	}
	if err != nil {
		return err
	}

	res, err := h.RenderV3(strings.Join(h.ServerHosts(), " "))
	if err != nil {
		return err
	}

	o.seam.Log(config.LvlInfo, "%s", TemplateForLog(string(res)))

	templatefile := filepath.Join(h.Datadir(), "opensvc_template.ini")
	if werr := os.WriteFile(templatefile, res, 0600); werr != nil {
		o.seam.Log(config.LvlWarn, "Failed to write template file %s: %s", templatefile, werr)
	}

	h.SetTemplateMD5(misc.GetMD5HashFromBytes(res))

	return o.backendWith(svc).CreateAndProvision(h.Describe(), res)
}

// provisionTemplatedProxy pushes a proxy's definition on a v2 agent, or its own service template
// through the collector API (opensvc-use-collector-api), the same way for every proxy: what
// differs, its placement, its server list, its template, the proxy describes (ProxyTemplate). A
// proxy with no template of its own is not provisioned there.
func (o *Orchestrator) provisionTemplatedProxy(h ProxyHandle, svc opensvc.Collector, agent opensvc.Host, srvlist []string) error {
	p, ok := h.Template()
	if !ok {
		return nil
	}
	agents := svc.ProvProxAgents
	switch p.Placement {
	case PlaceOnDatabaseAgents:
		agents = svc.ProvAgents
	case PlaceOnSphinxAgents:
		agents = o.seam.Settings().SphinxAgents
	}
	placed := strings.Contains(agents, agent.Node_name)
	if p.PlacementGatesDefinition {
		if !placed {
			return nil
		}
		if p.AlreadyServing != nil && p.AlreadyServing() {
			return nil
		}
	}
	pushDefinition := func() error {
		res, err := h.RenderV2(strings.Join(srvlist, " "))
		if err != nil {
			// reported like every other path: the provisioning waits for one result (#2628)
			return err
		}
		return svc.CreateTemplateV2(o.seam.Cluster.ClusterName(), p.ServiceName, h.Agent(), res)
	}
	if !o.seam.Settings().UseCollectorAPI {
		if !p.DefinitionWithTemplate {
			return pushDefinition()
		}
		return nil
	}
	if p.DefinitionWithTemplate {
		if err := pushDefinition(); err != nil {
			return err
		}
	}
	if !placed {
		return nil
	}
	res, err := p.Render(svc, strings.Join(srvlist, p.ServerSeparator), agent)
	if err != nil {
		return err
	}
	return o.backendWith(svc).ProvisionCollectorTemplate(h.ServiceName(), res, agent.Node_id)
}

// PushAppMaps creates the app's sec and cfg objects and writes its keys.
func (o *Orchestrator) PushAppMaps(agent string, h AppHandle) error {
	if o.seam.Settings().UseCollectorAPI {
		return ErrMapsCollectorAPI
	}
	b := o.backend()
	return b.PushAppMaps(h.Maps(agent), o.seam.Cluster.ReportSecret)
}

// ProvisionApp provisions an app: its database and its token first, then on v3 its maps, its
// namespace's keys and its definition created and provisioned, or on v2 its definition; then its
// routes, and the pg update of its cap armed.
func (o *Orchestrator) ProvisionApp(h AppHandle) error {
	svc := o.seam.Connect()
	id := h.Describe().ID
	o.seam.Log(config.LvlDbg, "Provisioning app %s on OpenSVC", id)
	agent, err := o.AppAgent(h)
	if err != nil {
		o.seam.Log(config.LvlErr, "Can not find app agent:  %s ", err)
		return err
	}

	o.seam.Log(config.LvlDbg, "Found app agent %s. Creating maps", agent.Node_name)

	// Database auto-create (#1870): the schema and the user exist before the service runs;
	// a refusal (foreign schema or user) aborts the provision.
	if err := h.ProvisionDatabase(); err != nil {
		return err
	}
	// API token (#2158): renewed before the variables are pushed when close to expiry; a
	// failure keeps the current token (still valid) and the provision goes on.
	if err := h.RenewToken(); err != nil {
		o.seam.LogModule(config.ConstLogModApp, config.LvlWarn, "App %s: API token not renewed: %s", h.Describe().Name, err)
	}

	if !o.seam.Settings().UseCollectorAPI && svc.IsV3() {
		err = o.ProvisionAppV3(h, svc, agent)
		if err != nil {
			o.seam.Log(config.LvlErr, "Can not provision app:  %s ", err)
			return err
		}
		if err = h.ProvisionRoutes(); err != nil {
			o.seam.Log(config.LvlErr,
				"App %s service provisioned but route publication failed: %s — retry via update-routes when DNS and gateway are ready", id, err)
		}
		// om3 applies the pg keywords on a pg update only: armed here like after a start,
		// or a new app runs uncapped until its first restart
		h.Started()
		return nil
	}

	if err := h.ValidateVolumeSizes(); err != nil {
		o.seam.Log(config.LvlErr, "Can not provision app: %s", err)
		return err
	}

	err = o.PushAppMaps(agent.Node_name, h)
	if err != nil {
		o.seam.Log(config.LvlErr, "Can not create maps:  %s ", err)
		return err
	}

	o.seam.Log(config.LvlDbg, "Getting app template %s for OpenSVC", id)

	res, err := h.RenderV2()
	if err != nil {
		o.seam.Log(config.LvlErr, "Can not get app template:  %s ", err)
		return err
	}

	o.seam.Log(config.LvlDbg, "Creating app template %s on OpenSVC", id)

	templatefile := filepath.Join(h.Datadir(), "opensvc_template.json")
	_ = os.WriteFile(templatefile, res, 0644)

	h.SetProvisionedMD5(misc.GetMD5HashFromBytes(res))

	obj := h.Object()
	err = svc.CreateTemplateV2(o.seam.Cluster.ClusterName(), obj.ServiceName, obj.Placement.Agent, res)
	if err != nil {
		o.seam.Log(config.LvlErr, "Can not create app template:  %s ", err)
		return err
	}
	if err = h.ProvisionRoutes(); err != nil {
		o.seam.Log(config.LvlErr,
			"App %s service provisioned but route publication failed: %s — retry via update-routes when DNS and gateway are ready", id, err)
	}
	h.Started()
	return nil
}

// ProvisionAppV3 is an app's provisioning on the v3 agent: its maps, its namespace's env objects
// and sensor keys, its definition written beside it, created and provisioned.
func (o *Orchestrator) ProvisionAppV3(h AppHandle, svc opensvc.Collector, agent opensvc.Host) error {
	if err := h.ValidateVolumeSizes(); err != nil {
		return err
	}

	// a database engine app that is a monitored server brings the cluster its credential
	h.AdoptEngineCredential()
	err := o.PushAppMaps(agent.Node_name, h)
	if err != nil {
		return err
	}
	o.backendWith(svc).EnsureAppNamespaceEnv(o.seam.Cluster.ClusterName(), agent.Node_name, o.seam.Cluster.MonitorURL())
	if err := o.EnsureSensorPrerequisites(svc); err != nil {
		// The sidecar is monitoring, never a reason to refuse the app: log and go on, a
		// later provision publishes what is missing.
		o.seam.Log(config.LvlWarn, "App %s sensor prerequisites not published: %s", h.Describe().Name, err)
	}

	res, err := h.RenderV3()
	if err != nil {
		return err
	}

	o.seam.Log(config.LvlInfo, "%s", TemplateForLog(string(res)))

	templatefile := filepath.Join(h.Datadir(), "opensvc_template.ini")
	if err := os.WriteFile(templatefile, res, 0600); err != nil {
		o.seam.Log(config.LvlWarn, "Failed to write template file %s: %s", templatefile, err)
	}

	h.SetProvisionedMD5(misc.GetMD5HashFromBytes(res))

	// the creation waits out an orchestration in progress (CreateAndProvision)
	return o.backendWith(svc).CreateAndProvision(h.Object(), res)
}
