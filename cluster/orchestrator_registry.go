// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Authors: Guillaume Lefranc <guillaume@signal18.io>
//          Stephane Varoqui  <svaroqui@gmail.com>
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"context"
	"fmt"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/config/credstore"
	"github.com/signal18/replication-manager/plugins/orchestrators"
)

// orchestratorConfig is one orchestrator's configuration: config.OrchestratorConfig, the
// struct of an [orchestrator.<name>] block, which a flat configuration synthesizes
// (synthesizedOrchestratorConfig, design section 3.2).
type orchestratorConfig = config.OrchestratorConfig

// synthesizedOrchestratorConfig is the orchestrator a cluster's configuration describes: named
// after its type and carrying the flat keys as they are (3.2), or named after the block
// prov-orchestrator names, whose keys config.ResolveOrchestrator copied onto the configuration.
func synthesizedOrchestratorConfig(conf *config.Config) orchestratorConfig {
	if conf == nil {
		return orchestratorConfig{}
	}
	return conf.SynthesizedOrchestratorConfig()
}

// newOrchestratorList builds the cluster's orchestrators, as newProxyList builds its proxies:
// today the one synthesized from prov-orchestrator and the flat keys, under its type name.
// An unknown type leaves the registry empty; Orchestrator() then answers with a
// nullOrchestrator. The provisioning of prov.go goes through it (step 2, #2628, design 13); the
// other files of the design's inventory still dispatch on the type.
func (cluster *Cluster) newOrchestratorList() error {
	cluster.orchestratorsMutex.Lock()
	defer cluster.orchestratorsMutex.Unlock()
	cluster.Orchestrators = make(map[string]Orchestrator)
	oc := synthesizedOrchestratorConfig(cluster.Conf)
	if orch, ok := cluster.newOrchestrator(oc); ok {
		cluster.Orchestrators[oc.Name] = orch
	}
	return nil
}

// newOrchestrator builds the backend of one configuration; false for an unknown type.
func (cluster *Cluster) newOrchestrator(oc orchestratorConfig) (Orchestrator, bool) {
	switch oc.Type {
	case config.ConstOrchestratorOpenSVC:
		return newOpenSVCOrchestrator(cluster, oc.Name), true
	case config.ConstOrchestratorKubernetes:
		return newK8sOrchestrator(cluster, oc.Name), true
	case config.ConstOrchestratorOnPremise:
		return newOnPremiseOrchestrator(cluster, oc.Name), true
	case config.ConstOrchestratorLocalhost:
		return newLocalhostOrchestrator(cluster, oc.Name), true
	case config.ConstOrchestratorSlapOS:
		return newSlapOSOrchestrator(cluster, oc.Name), true
	case config.ConstOrchestratorProxmox:
		return newProxmoxOrchestrator(cluster, oc.Name), true
	case config.ConstOrchestratorScript, config.ConstOrchestratorOpenStack:
		return newScriptOrchestrator(cluster, oc.Name, oc.Type), true
	}
	return nil, false
}

// serviceOrchestratorType is the backend whose service operations an orchestrator type
// uses, for the dispatch that still switches on the type (cluster.GetOrchestrator(), until
// migration step 2 routes every caller through the interface). The proxmox backend is the
// on-premise backend's service operations plus the host facet (design 10.4), so every
// switch on the type treats a proxmox cluster exactly as an on-premise one; the registry
// (Orchestrator()) still resolves the configured type, so the host facet is the proxmox one.
//
// The script and openstack backends run an executable (the client's, or a delivered one) that
// answers exit 3 for an action it leaves to replication-manager: that generic path is the
// on-premise one over SSH (ORCHESTRATOR_INTERFACE.md section 4), so they map the same way.
func serviceOrchestratorType(provOrchestrator string) string {
	switch provOrchestrator {
	case config.ConstOrchestratorProxmox, config.ConstOrchestratorScript, config.ConstOrchestratorOpenStack:
		return config.ConstOrchestratorOnPremise
	}
	return provOrchestrator
}

// Orchestrator is the cluster's orchestrator, the client's pre and post scripts around each of
// its actions on a service (scriptedOrchestrator): never nil.
func (cluster *Cluster) Orchestrator() Orchestrator {
	return cluster.withActionScripts(cluster.rawOrchestrator())
}

// rawOrchestrator is the backend itself: the registered one named by prov-orchestrator, built on
// the spot when the setting changed since newOrchestratorList ran, a nullOrchestrator (every
// method ErrOrchestratorNotSupported) for an unknown type: never nil. For a check on the
// backend's type; the actions go through Orchestrator().
func (cluster *Cluster) rawOrchestrator() Orchestrator {
	name := ""
	if cluster.Conf != nil {
		name = cluster.Conf.ConfiguredOrchestrator()
	}
	cluster.orchestratorsMutex.RLock()
	orch, ok := cluster.Orchestrators[name]
	cluster.orchestratorsMutex.RUnlock()
	if ok {
		return orch
	}
	orch, ok = cluster.newOrchestrator(synthesizedOrchestratorConfig(cluster.Conf))
	if !ok {
		return newNullOrchestrator(cluster, name)
	}
	cluster.orchestratorsMutex.Lock()
	if cluster.Orchestrators == nil {
		cluster.Orchestrators = make(map[string]Orchestrator)
	}
	cluster.Orchestrators[name] = orch
	cluster.orchestratorsMutex.Unlock()
	return orch
}

// SetOrchestratorBlocks gives the cluster the instance's current [orchestrator.<name>] blocks
// (the orchestrators API changed one) and points it again at the orchestrator it names: a
// changed block's keys and secrets reach the cluster's configuration.
func (cluster *Cluster) SetOrchestratorBlocks(blocks map[string]*config.OrchestratorConfig) error {
	cluster.Conf.SetOrchestratorBlocks(blocks)
	return cluster.applyOrchestrator(cluster.Conf.ConfiguredOrchestrator())
}

// applyOrchestrator points the cluster at value, a block name or a type
// (config.ResolveOrchestrator), refreshes its secret cache from its credential chain (a
// block's secrets win there) and rebuilds its orchestrator registry.
func (cluster *Cluster) applyOrchestrator(value string) error {
	prevName, prevKeys := cluster.Conf.ProvOrchestratorName, cluster.Conf.OrchestratorBlockKeys()
	if err := cluster.Conf.ResolveOrchestrator(value); err != nil {
		return err
	}
	// the instance's values of the type-scoped keys follow the new type (#2681)
	cluster.Conf.ScopeInstanceOrchestratorKeys()
	cluster.logOrchestratorKeysTaken(prevName, prevKeys)
	if cluster.Conf.Secrets != nil {
		cluster.CredentialChain().Refresh()
	}
	return cluster.newOrchestratorList()
}

// orchestrator is the orchestrator a server is placed on: the cluster's, until the
// per-server override exists (design section 3.3).
func (cluster *Cluster) orchestrator(server *ServerMonitor) Orchestrator {
	return cluster.Orchestrator()
}

// serviceBackend is a backend that reuses another backend's own service operations (proxmox,
// script and openstack reuse the on-premise ones): serviceBase is that backend.
type serviceBackend interface {
	serviceBase() Orchestrator
}

// serviceOrchestrator is the backend whose own operations the cluster's type reuses: the
// cluster's orchestrator, or for a type built over another backend (serviceBackend) that
// backend, as serviceOrchestratorType resolves the type. The common code that dispatched on
// GetOrchestrator() calls it, so each of those paths keeps the backend it ran: a script
// cluster takes the on-premise path there, not the script's own actions (which of those paths
// should reach the script contract is the maintainer's choice, ORCHESTRATOR_INTERFACE.md 15).
// Never nil.
func (cluster *Cluster) serviceOrchestrator() Orchestrator {
	orch := cluster.rawOrchestrator()
	if b, ok := orch.(serviceBackend); ok {
		return cluster.withActionScripts(b.serviceBase())
	}
	return cluster.withActionScripts(orch)
}

// GetOrchestrator is the orchestrator type the services of the cluster are dispatched on: the
// configured prov-orchestrator, except a backend that reuses another's service operations
// (proxmox: the on-premise ones, serviceOrchestratorType). The configured value is
// Conf.ProvOrchestrator; the backend itself is cluster.Orchestrator(). The common code of the
// cluster package never calls it (it calls the interface); it stays for the API and the GUI.
func (cluster *Cluster) GetOrchestrator() string {
	return serviceOrchestratorType(cluster.Conf.ProvOrchestrator)
}

// proxyRunsOnMonitor: an HAProxy in haproxy-mode=standby always runs on the monitor's own
// host, started and reloaded through its own local PID (HaproxyProxy.Init(),
// cluster/prx_haproxy.go), whatever orchestrator runs the cluster's databases: there is no
// remote equivalent.
func (cluster *Cluster) proxyRunsOnMonitor(prx DatabaseProxy) bool {
	return prx.GetType() == config.ConstProxyHaproxy && cluster.Conf.HaproxyMode == "standby"
}

// proxyOrchestrator is the orchestrator a proxy's service is driven by (design 9.4): the
// localhost backend for a proxy that runs on the monitor (proxyRunsOnMonitor), the
// cluster's otherwise.
func (cluster *Cluster) proxyOrchestrator(prx DatabaseProxy) Orchestrator {
	if cluster.proxyRunsOnMonitor(prx) {
		return cluster.withActionScripts(newLocalhostOrchestrator(cluster, config.ConstOrchestratorLocalhost))
	}
	return cluster.Orchestrator()
}

// proxyServiceOrchestrator is the backend whose own operations a proxy's service uses: the
// localhost backend for a proxy that runs on the monitor, serviceOrchestrator otherwise.
func (cluster *Cluster) proxyServiceOrchestrator(prx DatabaseProxy) Orchestrator {
	if cluster.proxyRunsOnMonitor(prx) {
		return cluster.withActionScripts(newLocalhostOrchestrator(cluster, config.ConstOrchestratorLocalhost))
	}
	return cluster.serviceOrchestrator()
}

// databaseLayout is the layout today's per-server getters compute; the adapters delegate to
// them until migration step 5 turns the getters around.
func (cluster *Cluster) databaseLayout(server *ServerMonitor) ServiceLayout {
	layout := ServiceLayout{Domain: cluster.GetDomain()}
	if server == nil {
		return layout
	}
	layout.Datadir = server.GetDatabaseDatadir()
	layout.Confdir = server.GetDatabaseConfdir()
	layout.Basedir = server.GetDatabaseBasedir()
	layout.ClientBasedir = server.GetDatabaseClientBasedir()
	layout.Binary = server.GetDatabaseBinary()
	layout.Socket = server.GetDatabaseSocket()
	layout.BindAddress = server.GetBindAddress()
	return layout
}

// proxyLayout is the layout today's proxy getters compute.
func (cluster *Cluster) proxyLayout(prx DatabaseProxy) ServiceLayout {
	layout := ServiceLayout{Domain: cluster.GetDomain()}
	if prx == nil {
		return layout
	}
	layout.BindAddress = prx.GetBindAddress()
	if p, ok := prx.(interface {
		GetConfigDatadir() string
		GetConfigConfigdir() string
	}); ok {
		layout.Datadir = p.GetConfigDatadir()
		layout.Confdir = p.GetConfigConfigdir()
	}
	return layout
}

// unsupportedOrchestrator answers ErrOrchestratorNotSupported to every operation. Each
// backend embeds it and declares the methods it implements; the methods it does not declare
// fall through to these. orch is the embedding backend, for the error's name and type.
type unsupportedOrchestrator struct {
	orch OrchestratorInfo
}

func (u *unsupportedOrchestrator) Nodes() ([]Agent, error) { return nil, notSupported("Nodes", u.orch) }
func (u *unsupportedOrchestrator) Storages() ([]Storage, error) {
	return nil, notSupported("Storages", u.orch)
}
func (u *unsupportedOrchestrator) NodeStats() ([]NodeStats, error) {
	return nil, notSupported("NodeStats", u.orch)
}
func (u *unsupportedOrchestrator) Check() error                            { return notSupported("Check", u.orch) }
func (u *unsupportedOrchestrator) Layout(*ServerMonitor) ServiceLayout     { return ServiceLayout{} }
func (u *unsupportedOrchestrator) ProxyLayout(DatabaseProxy) ServiceLayout { return ServiceLayout{} }

func (u *unsupportedOrchestrator) Provision(d ServiceDescription) error {
	return notSupported(legacyOp("Provision", d), u.orch)
}
func (u *unsupportedOrchestrator) Unprovision(d ServiceDescription) error {
	return notSupported(legacyOp("Unprovision", d), u.orch)
}
func (u *unsupportedOrchestrator) Start(d ServiceDescription, _ string) error {
	return notSupported(legacyOp("Start", d), u.orch)
}
func (u *unsupportedOrchestrator) Stop(d ServiceDescription, _ string) error {
	return notSupported(legacyOp("Stop", d), u.orch)
}
func (u *unsupportedOrchestrator) Restart(d ServiceDescription, _ string, _ string) error {
	return notSupported(legacyOp("Restart", d), u.orch)
}
func (u *unsupportedOrchestrator) Freeze(d ServiceDescription) error {
	return notSupported(legacyOp("Freeze", d), u.orch)
}
func (u *unsupportedOrchestrator) Unfreeze(d ServiceDescription) error {
	return notSupported(legacyOp("Unfreeze", d), u.orch)
}
func (u *unsupportedOrchestrator) Abort(d ServiceDescription) error {
	return notSupported(legacyOp("Abort", d), u.orch)
}
func (u *unsupportedOrchestrator) ClearInstanceState(d ServiceDescription, _ string) error {
	return notSupported(legacyOp("ClearInstanceState", d), u.orch)
}
func (u *unsupportedOrchestrator) Refresh(d ServiceDescription, how Refresh) error {
	return notSupported(legacyRefreshOp(d, how), u.orch)
}
func (u *unsupportedOrchestrator) Definition(d ServiceDescription) ([]byte, []byte, error) {
	return nil, nil, notSupported(legacyOp("Definition", d), u.orch)
}
func (u *unsupportedOrchestrator) Instances(d ServiceDescription) ([]ServiceInstance, error) {
	return nil, notSupported(legacyOp("Instances", d), u.orch)
}
func (u *unsupportedOrchestrator) Resize(d ServiceDescription) error {
	return notSupported(legacyOp("Resize", d), u.orch)
}
func (u *unsupportedOrchestrator) Reload(d ServiceDescription) error {
	return notSupported(legacyOp("Reload", d), u.orch)
}
func (u *unsupportedOrchestrator) ConfigKey(d ServiceDescription, _ string) ([]byte, error) {
	return nil, notSupported(legacyOp("ConfigKey", d), u.orch)
}
func (u *unsupportedOrchestrator) SetConfigKey(d ServiceDescription, _ string, _ string) error {
	return notSupported(legacyOp("SetConfigKey", d), u.orch)
}
func (u *unsupportedOrchestrator) Upgrade(d ServiceDescription) error {
	return notSupported(legacyOp("Upgrade", d), u.orch)
}
func (u *unsupportedOrchestrator) PrepareTestDatabase(d ServiceDescription) error {
	return notSupported(legacyOp("PrepareTestDatabase", d), u.orch)
}
func (u *unsupportedOrchestrator) WorkingNode(d ServiceDescription) (string, error) {
	return "", notSupported(legacyOp("WorkingNode", d), u.orch)
}
func (u *unsupportedOrchestrator) InstanceNodes(d ServiceDescription) ([]string, error) {
	return nil, notSupported(legacyOp("InstanceNodes", d), u.orch)
}
func (u *unsupportedOrchestrator) RunningImage(d ServiceDescription) (string, error) {
	return "", notSupported(legacyOp("RunningImage", d), u.orch)
}
func (u *unsupportedOrchestrator) ConfigCurrent(d ServiceDescription) (bool, error) {
	return false, notSupported(legacyOp("ConfigCurrent", d), u.orch)
}
func (u *unsupportedOrchestrator) ArmResourceCap(d ServiceDescription) error {
	return notSupported(legacyOp("ArmResourceCap", d), u.orch)
}
func (u *unsupportedOrchestrator) ApplyResourceCap(d ServiceDescription) error {
	return notSupported(legacyOp("ApplyResourceCap", d), u.orch)
}
func (u *unsupportedOrchestrator) ResourceCap(d ServiceDescription) (int, int, error) {
	return 0, 0, notSupported(legacyOp("ResourceCap", d), u.orch)
}
func (u *unsupportedOrchestrator) ProvisionRoutes(d ServiceDescription) error {
	return notSupported(legacyOp("ProvisionRoutes", d), u.orch)
}
func (u *unsupportedOrchestrator) WithdrawRoutes(d ServiceDescription) error {
	return notSupported(legacyOp("WithdrawRoutes", d), u.orch)
}
func (u *unsupportedOrchestrator) WithdrawDropped(d ServiceDescription, _ *config.AppConfig) error {
	return notSupported(legacyOp("WithdrawDropped", d), u.orch)
}
func (u *unsupportedOrchestrator) HostStatus(d ServiceDescription) (HostStatus, error) {
	return HostStatus{}, notSupported(legacyOp("HostStatus", d), u.orch)
}
func (u *unsupportedOrchestrator) CreateNamespace(NamespaceDescription) error {
	return notSupported("CreateNamespace", u.orch)
}
func (u *unsupportedOrchestrator) RemoveNamespace(NamespaceDescription) error {
	return notSupported("UnprovisionSecret", u.orch)
}

// Secrets: the cluster's shared secret is a writer answering ErrOrchestratorNotSupported, never
// nil; a server-level store is not supported.
func (u *unsupportedOrchestrator) Secrets(n NamespaceDescription) (credstore.StoreWriter, error) {
	if n.Plugin == "" {
		return &notSupportedStore{orch: u.orch}, nil
	}
	return nil, notSupported("ServerSecretStore", u.orch)
}
func (u *unsupportedOrchestrator) FreePort(NamespaceDescription) (string, error) {
	return "", notSupported("FreeServicePort", u.orch)
}
func (u *unsupportedOrchestrator) Domain(NamespaceDescription) (string, error) {
	return "", notSupported("ServiceDomain", u.orch)
}
func (u *unsupportedOrchestrator) InitCredentials() []initCredential { return nil }
func (u *unsupportedOrchestrator) RotateDatabasePassword(string) error {
	return notSupported("RotateDatabasePassword", u.orch)
}
func (u *unsupportedOrchestrator) TerminalCommand(TerminalRequest) (TerminalCommand, error) {
	return TerminalCommand{}, notSupported("TerminalCommand", u.orch)
}
func (u *unsupportedOrchestrator) DefaultContainer(TerminalTarget) (string, bool) { return "", false }
func (u *unsupportedOrchestrator) DatabaseResizer() (ResourceResizer, error) {
	return nil, notSupported("DatabaseResizer", u.orch)
}
func (u *unsupportedOrchestrator) RunsJobsContainer() bool { return false }
func (u *unsupportedOrchestrator) ApplyDatabaseTagDefaults() error {
	return notSupported("ApplyDatabaseTagDefaults", u.orch)
}
func (u *unsupportedOrchestrator) FollowAdminPassword(string) error {
	return notSupported("FollowAdminPassword", u.orch)
}
func (u *unsupportedOrchestrator) WriteClusterConfigKey(string, string) error {
	return notSupported("WriteClusterConfigKey", u.orch)
}
func (u *unsupportedOrchestrator) CheckDatabaseSecret() error {
	return notSupported("CheckDatabaseSecret", u.orch)
}
func (u *unsupportedOrchestrator) ScrapeResourceSensors() error {
	return notSupported("ScrapeResourceSensors", u.orch)
}

// backendOrchestrator is what a backend package's orchestrator answers itself
// (plugins/orchestrators/<name>): every method of the Orchestrator interface that takes no type of
// the cluster, its not-supported ones through the cluster's answers (orchestrators.Fallback).
// Embedded as an interface in the cluster's composition, its methods sit one level above the
// cluster's not-supported answers (hostUnsupported), whatever the backend embeds itself.
type backendOrchestrator interface {
	Name() string
	Type() string
	Traits() OrchestratorTraits
	Check() error
	Nodes() ([]Agent, error)
	orchestrators.Fallback
}

// hostUnsupported answers, one level below a backend embedded as a backendOrchestrator, the
// operations neither the backend nor the cluster-side part has.
type hostUnsupported struct {
	*unsupportedOrchestrator
}

// notSupportedStore is the secret store of a backend without a shared secret: every write
// and read answers ErrOrchestratorNotSupported, so a caller never holds a nil store.
type notSupportedStore struct {
	orch OrchestratorInfo
}

func (s *notSupportedStore) WriteAll(_ context.Context, items []credstore.StoreItem, _ credstore.Timeout) ([]credstore.StoreItem, error) {
	return items, notSupported("SecretStore.WriteAll", s.orch)
}

func (s *notSupportedStore) ReadCurrent(string) (string, bool, error) {
	return "", false, notSupported("SecretStore.ReadCurrent", s.orch)
}

// compile-time check: notSupportedStore is an orchestratorStore.
var _ orchestratorStore = (*notSupportedStore)(nil)

// nullOrchestrator stands for an unknown prov-orchestrator: it has a name and no type, and
// every operation answers ErrOrchestratorNotSupported, so a caller never dereferences nil.
type nullOrchestrator struct {
	unsupportedOrchestrator
	cluster *Cluster
	name    string
}

var _ Orchestrator = (*nullOrchestrator)(nil)

func newNullOrchestrator(cluster *Cluster, name string) *nullOrchestrator {
	n := &nullOrchestrator{cluster: cluster, name: name}
	n.unsupportedOrchestrator.orch = n
	return n
}

func (n *nullOrchestrator) Name() string               { return n.name }
func (n *nullOrchestrator) Type() string               { return "" }
func (n *nullOrchestrator) Traits() OrchestratorTraits { return OrchestratorTraits{} }
func (n *nullOrchestrator) Check() error               { return notSupported("Check", n) }
func (n *nullOrchestrator) Layout(server *ServerMonitor) ServiceLayout {
	return n.cluster.databaseLayout(server)
}
func (n *nullOrchestrator) ProxyLayout(prx DatabaseProxy) ServiceLayout {
	return n.cluster.proxyLayout(prx)
}

// logOrchestratorKeysTaken says, when the block the cluster stays on changes, which settings the
// block now sets (the cluster's own value no longer applies) and which it no longer sets (the
// cluster's own value applies again) (#2657): an infrastructure key the block leaves unset is
// the cluster's, so a block edit can move it. The key only, never a value (F10).
func (cluster *Cluster) logOrchestratorKeysTaken(prevName string, prevKeys []string) {
	name := cluster.Conf.ProvOrchestratorName
	if name == "" || name != prevName {
		return // a load, or another orchestrator: not a block edit
	}
	before := map[string]bool{}
	for _, k := range prevKeys {
		before[k] = true
	}
	for _, k := range cluster.Conf.OrchestratorBlockKeys() {
		if !before[k] {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo,
				"%s is now set by orchestrator %s: the cluster's own value no longer applies", k, name)
		}
		delete(before, k)
	}
	for k := range before {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo,
			"%s is no longer set by orchestrator %s: the cluster's own value applies again", k, name)
	}
}

// MigrateToOrchestrator attaches the cluster to the block name at the upgrade to the orchestrator
// entries (#2657) and saves it. The block was built from the cluster's own values (its type's
// entry when they are the instance's, else its own extra instance), so nothing it runs with
// changes: the guard against a change under provisioned services does not apply.
func (cluster *Cluster) MigrateToOrchestrator(name string) error {
	if err := cluster.applyOrchestrator(name); err != nil {
		return err
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlInfo,
		"Orchestrator migration: the cluster runs on orchestrator %s (%s)", name, cluster.Conf.ProvOrchestrator)
	cluster.Save()
	return nil
}

func (p *App) GetOrchestrator() string {
	return p.GetCluster().Conf.ProvOrchestrator
}

// containerSettingRefusal refuses a setting only the container backends render (the
// xtrabackup image, the run-as identity): elsewhere it would have no effect and would only
// raise a reprovision cookie for nothing.
func (cluster *Cluster) containerSettingRefusal(setting string) error {
	if cluster.serviceOrchestrator().Traits().IsContainer {
		return nil
	}
	return fmt.Errorf("%s is only supported with the %s and %s orchestrators, this cluster uses %q",
		setting, config.ConstOrchestratorOpenSVC, config.ConstOrchestratorKubernetes, cluster.GetOrchestrator())
}
