// The cluster's orchestrator, as the cluster API describes it (GET /api/clusters/{cluster}):
// - config.provOrchestrator: the resolved TYPE (opensvc, kube, onpremise, local, slapos, proxmox,
//   script, openstack), also for a cluster whose prov-orchestrator names an [orchestrator.<name>]
//   block: the server resolves the block to its type (config.ResolveOrchestrator);
// - config.provOrchestratorName: the block's name, empty for the flat form;
// - orchestratorTraits: the backend's traits (cluster.OrchestratorTraits), the facts that gate its
//   actions on the server (hasHost: the host actions, hostBySsh: the services over SSH,
//   appServices: the actions on an app's service);
// - orchestratorBlockSettings: the cluster settings the block sets, which the cluster settings API
//   refuses (409): they are changed in the block (Setup → Orchestrators).
// Every page reads the orchestrator through these functions, never config.provOrchestrator nor a
// list of types of its own (ORCHESTRATOR_INTERFACE.md 14.1).

const configOf = (cluster) => cluster?.config || {}

// orchestratorType is the resolved type of the cluster's orchestrator ('' when unknown).
export function orchestratorType(cluster) {
  return configOf(cluster).provOrchestrator || ''
}

// orchestratorName is the block the cluster uses, '' for the flat form.
export function orchestratorName(cluster) {
  return configOf(cluster).provOrchestratorName || ''
}

// orchestratorLabel is what a page shows: "pve-lab (proxmox)" for a block, the type otherwise.
export function orchestratorLabel(cluster) {
  const type = orchestratorType(cluster)
  const name = orchestratorName(cluster)
  return name && name !== type ? `${name} (${type})` : type
}

// isOrchestrator: the cluster's orchestrator is one of the types given.
export function isOrchestrator(cluster, ...types) {
  return types.includes(orchestratorType(cluster))
}

// orchestratorTraits are the backend's traits; all false when the API does not send them.
export function orchestratorTraits(cluster) {
  return cluster?.orchestratorTraits || {}
}

// orchestratorHasHost: the backend drives the machine under each database server (Proxmox, the
// script contract, OpenStack): the host settings and the host actions (status, start, stop,
// reboot) of the server menu. The host API answers 501 without it (api_database_host.go).
export function orchestratorHasHost(cluster) {
  return !!orchestratorTraits(cluster).hasHost
}

// orchestratorHostBySsh: the services run on hosts reached over SSH (on-premise and the backends
// built on it: Proxmox, script, OpenStack): the on-premise SSH settings apply.
export function orchestratorHostBySsh(cluster) {
  return !!orchestratorTraits(cluster).hostBySsh
}

// orchestratorHasAppServices: the backend runs an app's service: the app actions of the app menu
// that are not one orchestrator's own. The API refuses them without it (orchestrator_service.go
// RefuseAppAction).
export function orchestratorHasAppServices(cluster) {
  return !!orchestratorTraits(cluster).appServices
}

// orchestratorBlockOwns: the setting is set by the cluster's orchestrator block, changed there.
export function orchestratorBlockOwns(cluster, setting) {
  const owned = cluster?.orchestratorBlockSettings
  return !!setting && Array.isArray(owned) && owned.includes(setting)
}

// The proxies an SSH host backend provisions (cluster/prov_onpremise_prx.go
// OnPremiseProvisionProxyService): ProxySQL and HAProxy installed over SSH, the database of a
// shard proxy; on Proxmox and OpenStack the VM of a ProxySQL proxy is created first. Another
// proxy type has nothing to provision there.
const SSH_PROVISIONED_PROXIES = ['proxysql', 'haproxy', 'shardproxy']

// proxyProvisionSupported: the Provision / Unprovision Proxy actions do something for this proxy
// on the cluster's orchestrator (cluster/orchestrator_matrix_test.go, ProvisionProxyService): the
// container backends provision every proxy, an SSH host backend the types above, SlapOS none.
export function proxyProvisionSupported(cluster, proxy) {
  const type = orchestratorType(cluster)
  if (!type || type === 'slapos') return false
  // the local backend provisions the same three (cluster/prov_localhost_prx.go)
  if (orchestratorHostBySsh(cluster) || type === 'local') return SSH_PROVISIONED_PROXIES.includes(proxy?.type)
  return true
}

// settingJsonKey is the cluster config's JSON name of a setting: the camelCase of its kebab name
// (T19: the three tag forms are the mechanical transform of one another).
export function settingJsonKey(setting) {
  return String(setting || '').replace(/-([a-z0-9])/g, (_, c) => c.toUpperCase())
}

// orchestratorChoices are the orchestrators a cluster may deploy on, from the monitor's
// serviceOrchestrators (GetOrchestratorsProv): the blocks (label: their type) and the enabled
// types, names and types only, never a block's values. Each {value, name}, the block first.
export function orchestratorChoices(serviceOrchestrators) {
  const avail = (serviceOrchestrators || []).filter((o) => o?.available)
  const blocks = avail.filter((o) => o.label).map((o) => ({ value: o.name, name: `${o.name} (${o.label})` }))
  const types = avail.filter((o) => !o.label).map((o) => ({ value: o.name, name: o.name }))
  return [...blocks, ...types]
}

// orchestratorBlockGroup is the section of a block's key in the block editor (#2657).
export function orchestratorBlockGroup(key) {
  if (/^onpremise-ssh/.test(key)) return 'SSH'
  if (/^prov-(db|proxy)-host-(template|image)/.test(key)) return 'VM templates and image'
  if (key === 'prov-net-cni-cluster' || key === 'prov-orchestrator-cluster') return 'Network and DNS'
  if (key === 'prov-db-host-upgrade-script' || key === 'prov-db-host-reboot-timeout') return 'Upgrade'
  if (/^prov-kube-/.test(key)) return 'Storage'
  return 'Access'
}

// ORCHESTRATOR_BLOCK_GROUPS is the order of the editor's sections.
export const ORCHESTRATOR_BLOCK_GROUPS = ['Access', 'SSH', 'VM templates and image', 'Network and DNS', 'Upgrade', 'Storage']
