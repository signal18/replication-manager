// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package kubernetes

import (
	"context"
	"fmt"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/plugins/kvstore"
	"github.com/signal18/replication-manager/plugins/orchestrators"
	kclient "k8s.io/client-go/kubernetes"
)

// Orchestrator is the Kubernetes backend as the cluster holds it: it implements
// orchestrators.Service and orchestrators.Namespace itself (SERVICE_DESCRIPTION.md section 8). It
// keeps no state of its own: what it reads of the cluster comes through its seam at each call
// (the settings, built from the cluster's configuration; the service a description describes,
// asked lazily, in the order the actions always asked it), so one value serves every call and a
// fresh one behaves the same. The operations Kubernetes lacks (freeze, the working node, a proxy's
// definition refresh, the instances of a database or a proxy, the namespace creation...) are not
// declared: the embedded Unsupported (Seam.Unsupported) answers them with the cluster's
// not-supported errors, whose texts the API and the logs know.
type Orchestrator struct {
	// Unsupported answers every operation the type does not declare (Seam.Unsupported).
	Unsupported
	name string
	seam Seam
}

var (
	_ orchestrators.Service    = (*Orchestrator)(nil)
	_ orchestrators.Namespace  = (*Orchestrator)(nil)
	_ orchestrators.ConfigMaps = (*Orchestrator)(nil)
)

// Scope is which settings a call reads: the base ones, or the base ones and the values a render
// of one kind adds.
type Scope int

const (
	// ScopeBase: the keys every call reads.
	ScopeBase Scope = iota
	// ScopeDatabase: the base ones and the per-pod domain the servers are known by.
	ScopeDatabase
	// ScopeProxy: the base ones and the proxies' computed values (the ProxySQL image, the
	// MaxScale config flavour).
	ScopeProxy
	// ScopeDomain: only the namespace, prov-net-cni and the cluster domain, which is all Domain
	// reads: Domain is asked from everywhere (GetDomain), so it takes none of the locks the full
	// settings take (the DR URLs, the API users).
	ScopeDomain
)

// Unsupported answers the operations this backend does not have, with the error the cluster's
// callers know for each (its former per-kind name).
type Unsupported interface {
	orchestrators.Service
	orchestrators.Namespace
	orchestrators.ConfigMaps
	orchestrators.AppRoutes
}

// Credentials are the cluster's credential values and sinks the Secret writes use, asked at the
// moment of each write. A value is never logged (F10).
type Credentials interface {
	// StoreItem is the version-queue item of key holding value, written by this instance now.
	StoreItem(key, value string) kvstore.StoreItem
	// StoreTimeout bounds a write of the cluster's Secret.
	StoreTimeout() kvstore.Timeout
	// Report hands a value written to the Secret to the credential stores (never read back).
	Report(key, value string)
	// Queue queues a value for the orchestrator's store writer (its own goroutine and timeout).
	Queue(key, value string)
	// AuthHeader is the API auth header the init containers log in with, "" when none is in use.
	AuthHeader() string
	// JobsKey is replication-manager's persistent jobs key, "" without one.
	JobsKey() string
}

// DatabaseServer is a database server as the backend asks it while an action runs.
type DatabaseServer interface {
	// Name is the server's name: its Deployment's.
	Name() string
	// URL is the server's address, for the error lines.
	URL() string
	// Password is the root password the provisioning writes into the cluster's Secret.
	Password() string
	// ResolveImage records the release the configured image means today, before a provisioning
	// renders it (no error: a provisioning renders the declared name).
	ResolveImage()
	// DeployImage is the image a render of the Deployment uses now.
	DeployImage() string
	// Resources are the database container's caps.
	Resources() orchestrators.Resources
	// LiveResize runs the cluster's live resource resizer on the server.
	LiveResize(grow bool) error
	// The values the provisioning asks while it runs (DatabaseHandle), the Secret writes aside.
	VolumeLayout(serviceDirs bool)
	NodeHostnameLabel() (string, error)
	Describe() orchestrators.ServiceDescription
	SensorForbidden(err error) error
	WaitStarted()
	// EngineApp is the app an engine server runs as (its service is the app's).
	EngineApp() (AppHandle, bool)
}

// ProxyServer is a proxy as the backend asks it while an action runs.
type ProxyServer interface {
	// Describe is what the proxy is rendered from (describeProxyForKubernetes).
	Describe() orchestrators.ServiceDescription
	// Refused reports a refusal of the provisioning (ProxyHandle.Refused).
	Refused(err error) error
}

// Seam is what the cluster gives the backend at its construction (SERVICE_DESCRIPTION.md
// section 3).
type Seam struct {
	// Settings are the cluster's settings of scope, built at each call.
	Settings func(scope Scope) Settings
	// Log is the orchestrator module's logger; LogGeneral the general module's (the password
	// rotation's lines, written there before the move).
	Log        func(level string, format string, args ...interface{})
	LogGeneral func(level string, format string, args ...interface{})
	// Database and Proxy resolve a description to its service (the cluster's serviceOf).
	Database func(d orchestrators.ServiceDescription) DatabaseServer
	Proxy    func(d orchestrators.ServiceDescription) ProxyServer
	// App resolves a description to its app. Traits().AppServices follows it (none without it), and
	// so does everything an engine server does as an app.
	App func(d orchestrators.ServiceDescription) AppHandle
	// Unsupported answers what this backend does not have.
	Unsupported Unsupported
	// Credentials are the cluster's credential values and sinks.
	Credentials Credentials
	// ErrServerStore is the error of a server-level store whose plugin is not this backend's.
	ErrServerStore error
	// SetNodeHostnameLabels keeps the nodes' hostname labels the last nodes list read, for the
	// placement of a Deployment (the cluster keeps them across a rebuild of its orchestrators).
	SetNodeHostnameLabels func(labels map[string]string)
	// Client, when set, is the clientset of every call (a test's fake clientset).
	Client kclient.Interface
}

// NewOrchestrator is the backend named name over its seam.
func NewOrchestrator(name string, seam Seam) *Orchestrator {
	return &Orchestrator{Unsupported: seam.Unsupported, name: name, seam: seam}
}

// Backend is the backend of one call: the settings of scope read now, the logger, the client seam.
func (o *Orchestrator) Backend(scope Scope) *Backend {
	b := New(o.seam.Settings(scope), o.seam.Log)
	b.Client = o.seam.Client
	return b
}

func (o *Orchestrator) Name() string { return o.name }
func (o *Orchestrator) Type() string { return config.ConstOrchestratorKubernetes }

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
		HasTerminal:         false,
		HasAtomicRestart:    true,
		DefinitionReplaces:  true,
		AppServices:         o.seam.App != nil,
		// a PVC keeps the owner its storage class gives it without prov-db-volume-uid
		VolumeOwnedByStorage: true,
		Delivery:             orchestrators.DeliveryImage,
	}
}

// Check lists the nodes: the kubeconfig loads and the API server answers.
func (o *Orchestrator) Check() error {
	_, err := o.Nodes()
	return err
}

// Nodes lists the nodes as agents and keeps their hostname labels for the placement.
func (o *Orchestrator) Nodes() ([]orchestrators.Agent, error) {
	client, err := o.Backend(ScopeBase).Connect()
	if err != nil {
		return nil, err
	}
	return o.NodesFromClient(client)
}

// NodesFromClient is Nodes on a given client.
func (o *Orchestrator) NodesFromClient(client kclient.Interface) ([]orchestrators.Agent, error) {
	agents, hostnameLabels, err := o.Backend(ScopeBase).NodesFromClient(client)
	if err != nil {
		return nil, err
	}
	if o.seam.SetNodeHostnameLabels != nil {
		o.seam.SetNodeHostnameLabels(hostnameLabels)
	}
	return agents, nil
}

// Storages are the storage classes.
func (o *Orchestrator) Storages() ([]orchestrators.Storage, error) {
	classes, err := o.StorageClasses()
	if err != nil {
		return nil, err
	}
	storages := make([]orchestrators.Storage, 0, len(classes))
	for _, class := range classes {
		storages = append(storages, orchestrators.Storage{Name: class, Type: "storageclass"})
	}
	return storages, nil
}

// StorageClasses lists the StorageClass names, for the provisioning GUI's dropdown.
func (o *Orchestrator) StorageClasses() ([]string, error) {
	client, err := o.Backend(ScopeBase).Connect()
	if err != nil {
		return nil, err
	}
	return o.Backend(ScopeBase).StorageClassesFromClient(client)
}

// RunsJobsContainer: every database Deployment carries the jobs container.
func (o *Orchestrator) RunsJobsContainer() bool { return true }

// The Service: a database server, a proxy or an app. No freeze, no proxy definition refresh: not
// supported.

// runsApp: d is an app, and the backend runs app services.
func (o *Orchestrator) runsApp(d orchestrators.ServiceDescription) bool {
	return d.Kind == orchestrators.KindApp && o.Traits().AppServices
}

// withApp runs one operation of the backend on the app d describes.
func (o *Orchestrator) withApp(d orchestrators.ServiceDescription, run func(*Backend, kclient.Interface, AppHandle) error) error {
	client, err := o.Backend(ScopeBase).Connect()
	if err != nil {
		return err
	}
	return run(o.Backend(ScopeBase), client, o.seam.App(d))
}

// engineApp is the app a database server runs as, as on OpenSVC: the database's own Deployment would
// be the cluster's database image under the server's name. None without the app services.
func (o *Orchestrator) engineApp(h DatabaseServer) (AppHandle, bool) {
	if !o.Traits().AppServices {
		return nil, false
	}
	return h.EngineApp()
}

// Provision: a database server's Deployment, PVC and Services (its release recorded first; the
// Deployment carries a release, not a pointer, #1862), or a proxy's; an app's objects.
func (o *Orchestrator) Provision(d orchestrators.ServiceDescription) error {
	if o.runsApp(d) {
		return o.withApp(d, (*Backend).ProvisionApp)
	}
	switch d.Kind {
	case orchestrators.KindDatabase:
		h := o.seam.Database(d)
		if app, ok := o.engineApp(h); ok {
			client, err := o.Backend(ScopeBase).Connect()
			if err != nil {
				return err
			}
			return o.Backend(ScopeBase).ProvisionApp(client, app)
		}
		h.ResolveImage()
		b := o.Backend(ScopeDatabase)
		client, err := b.Connect()
		if err != nil {
			return err
		}
		return b.ProvisionDatabase(client, d, databaseProvision{DatabaseServer: h, o: o})
	case orchestrators.KindProxy:
		h := o.seam.Proxy(d)
		client, err := o.Backend(ScopeBase).Connect()
		if err != nil {
			return err
		}
		return o.ProvisionProxyWithClient(client, h)
	}
	return o.Unsupported.Provision(d)
}

// ProvisionProxyWithClient is the provisioning of a proxy on a given client.
func (o *Orchestrator) ProvisionProxyWithClient(client kclient.Interface, h ProxyServer) error {
	return o.Backend(ScopeProxy).ProvisionProxy(client, h.Describe(), proxyProvision{ProxyServer: h, o: o})
}

// Unprovision removes a database server's Deployment and Service, or a proxy's Deployment and
// Service; the PVCs stay. An engine server's is its app's, whose PVCs go.
func (o *Orchestrator) Unprovision(d orchestrators.ServiceDescription) error {
	if o.runsApp(d) {
		return o.withApp(d, (*Backend).UnprovisionApp)
	}
	switch d.Kind {
	case orchestrators.KindDatabase:
		h := o.seam.Database(d)
		client, err := o.Backend(ScopeBase).Connect()
		if err != nil {
			return err
		}
		if app, ok := o.engineApp(h); ok {
			return o.Backend(ScopeBase).UnprovisionApp(client, app)
		}
		return o.Backend(ScopeBase).UnprovisionDatabase(client, h.Name())
	case orchestrators.KindProxy:
		h := o.seam.Proxy(d)
		client, err := o.Backend(ScopeBase).Connect()
		if err != nil {
			return err
		}
		return o.Backend(ScopeBase).UnprovisionProxy(client, h.Describe())
	}
	return o.Unsupported.Unprovision(d)
}

// Start: node has no meaning, nor in Stop: a service here is one pod, which the scheduler places.
func (o *Orchestrator) Start(d orchestrators.ServiceDescription, node string) error {
	if o.runsApp(d) {
		return o.withApp(d, (*Backend).StartApp)
	}
	switch d.Kind {
	case orchestrators.KindDatabase:
		h := o.seam.Database(d)
		client, err := o.Backend(ScopeBase).Connect()
		if err != nil {
			return err
		}
		if app, ok := o.engineApp(h); ok {
			return o.Backend(ScopeBase).StartEngineApp(client, app, h.Resources())
		}
		return o.Backend(ScopeBase).StartDatabase(client, h.Name())
	case orchestrators.KindProxy:
		h := o.seam.Proxy(d)
		return o.Backend(ScopeBase).StartProxy(h.Describe())
	}
	return o.Unsupported.Start(d, node)
}

func (o *Orchestrator) Stop(d orchestrators.ServiceDescription, node string) error {
	if o.runsApp(d) {
		return o.withApp(d, (*Backend).StopApp)
	}
	switch d.Kind {
	case orchestrators.KindDatabase:
		h := o.seam.Database(d)
		client, err := o.Backend(ScopeBase).Connect()
		if err != nil {
			return err
		}
		if app, ok := o.engineApp(h); ok {
			return o.Backend(ScopeBase).StopApp(client, app)
		}
		return o.Backend(ScopeBase).StopDatabase(client, h.Name())
	case orchestrators.KindProxy:
		h := o.seam.Proxy(d)
		return o.Backend(ScopeBase).StopProxy(h.Describe())
	}
	return o.Unsupported.Stop(d, node)
}

// Restart is the rolling pod replacement of a database server (ForceRepullDatabase), where node and
// rid have no meaning, or the replacement of an app's pod, wherever it runs: one container of it
// (rid) is not supported. An engine server has none of its own, as on OpenSVC: the caller runs stop,
// wait, start, which leave its definition, its image with it, as they are.
func (o *Orchestrator) Restart(d orchestrators.ServiceDescription, node string, rid string) error {
	if o.runsApp(d) && rid == "" {
		return o.withApp(d, (*Backend).RestartApp)
	}
	if d.Kind != orchestrators.KindDatabase {
		return o.Unsupported.Restart(d, node, rid)
	}
	h := o.seam.Database(d)
	if _, ok := o.engineApp(h); ok {
		return o.Unsupported.Restart(d, node, rid)
	}
	client, err := o.Backend(ScopeBase).Connect()
	if err != nil {
		return err
	}
	return o.Backend(ScopeBase).ForceRepullDatabase(client, h.Name(), h.Resources())
}

// Refresh: a database's image and pull policy (RefreshImage), and the Deployment update of its
// definition (the image and its pull policy, not the full pod spec: #1775 lists the full spec as
// the gap to write; section 6 item 5), KeepImage kept by the backend's own patch (#1861). The
// update errors, "not scaled to 0" included, while the Deployment still has live pods (the
// Kubernetes ordering of the rolling upgrade): unlike OpenSVC, where it is inert until the next
// start.
// An engine server's definition is its app's, with the image of the app's configuration whatever
// KeepImage says, as on OpenSVC; the cluster's database image (RefreshImage) is not for it.
// An app: its variables (RefreshConfig), or its definition; no other scope, as on OpenSVC.
func (o *Orchestrator) Refresh(d orchestrators.ServiceDescription, how orchestrators.Refresh) error {
	if o.runsApp(d) {
		switch how.Scope {
		case orchestrators.RefreshConfig:
			return o.withApp(d, (*Backend).RefreshAppConfig)
		case orchestrators.RefreshDefinition:
			return o.withApp(d, (*Backend).RefreshAppDefinition)
		}
	}
	if d.Kind == orchestrators.KindDatabase && !how.Inert {
		if app, ok := o.engineApp(o.seam.Database(d)); ok {
			if how.Scope != orchestrators.RefreshDefinition {
				return o.Unsupported.Refresh(d, how)
			}
			client, err := o.Backend(ScopeBase).Connect()
			if err != nil {
				return err
			}
			return o.Backend(ScopeBase).RefreshEngineApp(client, app)
		}
		switch how.Scope {
		case orchestrators.RefreshImage:
			return o.updateDatabaseImage(o.seam.Database(d), how.ForcePull, false)
		case orchestrators.RefreshDefinition:
			return o.updateDatabaseImage(o.seam.Database(d), false, how.KeepImage)
		}
	}
	return o.Unsupported.Refresh(d, how)
}

func (o *Orchestrator) updateDatabaseImage(h DatabaseServer, forcePull, keepImage bool) error {
	client, err := o.Backend(ScopeBase).Connect()
	if err != nil {
		return err
	}
	return o.Backend(ScopeBase).UpdateDatabaseImage(client, h.Name(), h.DeployImage(), h.Resources(), forcePull, keepImage)
}

// SetConfigKey writes one variable of an app; its pod reads it at its next start.
func (o *Orchestrator) SetConfigKey(d orchestrators.ServiceDescription, key string, value string) error {
	if !o.runsApp(d) {
		return o.Unsupported.SetConfigKey(d, key, value)
	}
	return o.withApp(d, func(b *Backend, client kclient.Interface, h AppHandle) error {
		return b.SetAppConfigKeys(client, h.Name(), map[string]string{key: value})
	})
}

// ConfigCurrent: the app's ConfigMap has the marker of what the cluster renders now.
func (o *Orchestrator) ConfigCurrent(d orchestrators.ServiceDescription) (current bool, err error) {
	if !o.runsApp(d) {
		return o.Unsupported.ConfigCurrent(d)
	}
	err = o.withApp(d, func(b *Backend, client kclient.Interface, h AppHandle) (err error) {
		current, err = b.AppMapsCurrent(client, h.Name(), h.MapsDigest())
		return err
	})
	return current, err
}

// Instances are an app's pods; those of a database or a proxy are not told.
func (o *Orchestrator) Instances(d orchestrators.ServiceDescription) (instances []orchestrators.ServiceInstance, err error) {
	if !o.runsApp(d) {
		return o.Unsupported.Instances(d)
	}
	err = o.withApp(d, func(b *Backend, client kclient.Interface, h AppHandle) (err error) {
		instances, err = b.AppInstances(client, h.Name())
		return err
	})
	return instances, err
}

// ProvisionRoutes publishes an app's routes on the cluster's ingress.
func (o *Orchestrator) ProvisionRoutes(d orchestrators.ServiceDescription) error {
	if !o.runsApp(d) {
		return o.Unsupported.ProvisionRoutes(d)
	}
	return o.withApp(d, (*Backend).ProvisionAppRoutes)
}

// WithdrawDropped withdraws the routes of an app that leaves the cluster. As on OpenSVC a failure is
// logged and the app is dropped.
func (o *Orchestrator) WithdrawDropped(d orchestrators.ServiceDescription, appcnf *config.AppConfig) error {
	if !o.runsApp(d) {
		return o.Unsupported.WithdrawDropped(d, appcnf)
	}
	if err := o.withApp(d, func(b *Backend, client kclient.Interface, h AppHandle) error {
		return b.WithdrawAppRoutes(client, h.Name())
	}); err != nil {
		o.seam.LogGeneral(config.LvlWarn, "Drop app %s: routes not withdrawn: %s", d.Name, err)
	}
	return nil
}

// Resize: the Pod resize patch carries the whole prov-db-* pair, so the cpu step lands with it;
// confirmation is asynchronous (the pending resize, completed on the monitor tick).
func (o *Orchestrator) Resize(d orchestrators.ServiceDescription) error {
	if d.Kind != orchestrators.KindDatabase {
		return o.Unsupported.Resize(d)
	}
	h := o.seam.Database(d)
	if err := h.LiveResize(d.Resources.Grow); err != nil {
		return fmt.Errorf("Live cpu Pod resize failed on %s (DB tuning applied, container cap unchanged): %s", h.URL(), err)
	}
	return nil
}

// The Namespace: the cluster's Secret, the per-pod domain.

// Secrets: the cluster's Secret (ClusterStore), or the Secret repman-system in n.Name for the
// server level (n.Plugin).
func (o *Orchestrator) Secrets(n orchestrators.NamespaceDescription) (kvstore.StoreWriter, error) {
	if n.Plugin == "" {
		return o.ClusterStore(), nil
	}
	if n.Plugin != config.ConstSecretKvPluginKubernetes {
		return nil, o.seam.ErrServerStore
	}
	return &Store{Backend: o.Backend(ScopeBase), Namespace: n.Name, Secret: config.ConstSecretKvKubernetesServerSecret, Prefixed: true, Timeout: o.seam.Credentials.StoreTimeout}, nil
}

// Domain: the headless Service's per-pod domain with prov-net-cni, none without (a bare Service
// name resolves to a ClusterIP).
func (o *Orchestrator) Domain(n orchestrators.NamespaceDescription) (string, error) {
	s := o.seam.Settings(ScopeDomain)
	if s.NetCNI {
		return "." + HeadlessServiceName + "." + n.Name + ".svc." + s.ClusterDomain, nil
	}
	return "", nil
}

// The cluster's Secret: the root password, the API auth header and the jobs key, written through
// the store writer (which keeps <KEY>_OLD) and reported to the credential stores (#2227 rule 7),
// never read back.

// ClusterStore is the cluster's Secret as a store writer.
func (o *Orchestrator) ClusterStore() *Store {
	b := o.Backend(ScopeBase)
	return &Store{Backend: b, Namespace: b.Settings.Namespace, Secret: ClusterSecretName(b.Settings.Namespace), Timeout: o.seam.Credentials.StoreTimeout}
}

// PatchSecretValues creates or updates the cluster's Secret with the given pairs (a merge Patch:
// any other key already on the Secret stays), then reports them to the credential stores.
func (o *Orchestrator) PatchSecretValues(client kclient.Interface, values map[string]string) error {
	b := o.Backend(ScopeBase)
	if err := b.PatchNamedSecret(context.TODO(), client, b.Settings.Namespace, ClusterSecretName(b.Settings.Namespace), values); err != nil {
		return err
	}
	// the values set go to the credential stores, never read back (#2227 rule 7)
	for k, v := range values {
		o.seam.Credentials.Report(k, v)
	}
	return nil
}

// PublishDatabaseSecret writes MYSQL_ROOT_PASSWORD through the store writer, which keeps the
// superseded value in <KEY>_OLD (#2356), then the stores get the value (rule 7). It takes the
// password explicitly, so the rotation calls it with the freshly rotated value.
func (o *Orchestrator) PublishDatabaseSecret(client kclient.Interface, password string) error {
	cred := o.seam.Credentials
	if _, err := o.ClusterStore().WriteWith(context.TODO(), client, []kvstore.StoreItem{cred.StoreItem(SecretKeyRootPassword, password)}, cred.StoreTimeout()); err != nil {
		return err
	}
	cred.Report(SecretKeyRootPassword, password)
	return nil
}

// PublishJobsKey writes the jobs key into the cluster's Secret before a Deployment maps it, so
// that no Pod is ever created with a volume item the Secret does not hold. Through the Secret's
// store writer: an unchanged value is not written again and a changed one keeps the superseded
// value in JOBS_API_KEY_OLD. The key is derived, so it is not reported to the credential stores.
// Nothing without a persistent key. The value is never logged (F10).
func (o *Orchestrator) PublishJobsKey(client kclient.Interface) error {
	cred := o.seam.Credentials
	key := cred.JobsKey()
	if key == "" {
		return nil
	}
	if _, err := o.ClusterStore().WriteWith(context.TODO(), client, []kvstore.StoreItem{cred.StoreItem(SecretKeyJobsKey, key)}, cred.StoreTimeout()); err != nil {
		return fmt.Errorf("publish the jobs key: %w", err)
	}
	return nil
}

// PublishAuthHeader writes the API auth header into the cluster's Secret, when one is in use.
func (o *Orchestrator) PublishAuthHeader(client kclient.Interface) error {
	if authHeaderValue := o.seam.Credentials.AuthHeader(); authHeaderValue != "" {
		return o.PatchSecretValues(client, map[string]string{SecretKeyAPIAuthHeader: authHeaderValue})
	}
	return nil
}

// RotateDatabasePassword patches the cluster's Secret with the freshly rotated password: one
// Secret for the whole cluster, so a single patch covers every server's Deployment.
func (o *Orchestrator) RotateDatabasePassword(password string) error {
	client, err := o.Backend(ScopeBase).ConnectAPI()
	if err != nil {
		o.seam.LogGeneral(config.LvlErr, "ProvisionRotatePasswords error: Cannot init Kubernetes client API %s ", err)
		return err
	}
	return o.RotateDatabasePasswordWithClient(client, password)
}

// RotateDatabasePasswordWithClient is the rotation's write on a given client. Without it, the
// dbjobs sidecar (which reads MYSQL_ROOT_PASSWORD as a live credential) would keep authenticating
// with the pre-rotation password indefinitely, and a future from-scratch reprovision would seed a
// fresh datadir with the wrong initial root password.
func (o *Orchestrator) RotateDatabasePasswordWithClient(client kclient.Interface, password string) error {
	if err := o.PublishDatabaseSecret(client, password); err != nil {
		o.seam.LogGeneral(config.LvlErr, "ProvisionRotatePasswords error: Cannot update Kubernetes secret: %s ", err)
		return err
	}
	return nil
}

// FollowAdminPassword queues the API auth header the new password gives, when there is one.
func (o *Orchestrator) FollowAdminPassword(password string) error {
	cred := o.seam.Credentials
	if header := cred.AuthHeader(); header != "" {
		cred.Queue(SecretKeyAPIAuthHeader, header)
	}
	return nil
}

// databaseProvision is the handle of a database provisioning: the server's values, and the
// Secret writes, which are the backend's.
type databaseProvision struct {
	DatabaseServer
	o *Orchestrator
}

var _ DatabaseHandle = databaseProvision{}

// PublishSecrets writes the root password, then the jobs key (OpenSVC: openSVCPublishJobsKey)
// before any Deployment maps it (a monitor that becomes active later repairs it), then the API
// auth header (written here at provision/reprovision; an admin password change afterward is
// followed by FollowAdminPassword, as OpenSVC's REPLICATION_MANAGER_PASSWORD is).
func (h databaseProvision) PublishSecrets(client kclient.Interface) error {
	if err := h.o.PublishDatabaseSecret(client, h.Password()); err != nil {
		return err
	}
	if err := h.o.PublishJobsKey(client); err != nil {
		return err
	}
	return h.o.PublishAuthHeader(client)
}

// proxyProvision is the handle of a proxy provisioning: the proxy's refusal, and the auth header
// write, which is the backend's.
type proxyProvision struct {
	ProxyServer
	o *Orchestrator
}

var _ ProxyHandle = proxyProvision{}

func (h proxyProvision) PublishAuthHeader(client kclient.Interface) error {
	return h.o.PublishAuthHeader(client)
}
