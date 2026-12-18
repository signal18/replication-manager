import { getApi } from './apiHelper'

export const globalClustersService = {
  getClusters,
  getClusterPeers,
  getClusterForSale,
  getMonitoredData,
  getTermsData,
  getGlobalAlerts,
  getGlobalMetrics,
  getGlobalResources,
  getGlobalInventory,
  getGlobalPrice,
  getMyUnits,
  getGlobalLogs,
  getGlobalLogHistory,
  getGlobalSecurityLogs,
  getGlobalAccessLogs,
  getGlobalJobs,
  switchGlobalSetting,
  switchGlobalSettingState,
  setGlobalSetting,
  clearGlobalSetting,
  addCluster,
  dropCluster,
  renameCluster,
  reloadClustersPlan,
  reloadClustersPlanInfo,
  calibrateSmtGain,
  calibrateIops,
  getCloud18Identity,
  getServerSecretKvList,
  getOrchestrators,
  putOrchestrator,
  removeOrchestrator,
  putServerSecretKv,
  switchServerSecretKv,
  removeServerSecretKv,
  sendAdminLoginReveal,
  openAdminLoginReveal,
  licensePull,
  refreshAppTemplateRepo,
  getAppTemplateStructureGuide,
  register,
  confirmRegister,
  getRegisterStatus,
  unregister,
  getSubscription,
  changeSubscription,
  getSubscriptionPlans,
  setServerActiveStatus,
  fetchDynamicClustersFromGit
}

function getClusters(baseURL) {
  return getApi(baseURL).get('clusters')
}

function getMonitoredData(baseURL) {
  return getApi(baseURL).get('monitor')
}

function getGlobalAlerts(baseURL) {
  return getApi(baseURL).get('global/alerts')
}

function getGlobalMetrics(baseURL) {
  return getApi(baseURL).get('global/metrics')
}

// the instance's inventory: every database, proxy, app and CDC link of the visible clusters (#1843)
function getGlobalInventory(baseURL) {
  return getApi(baseURL).get('global/inventory')
}

function getGlobalResources(baseURL) {
  return getApi(baseURL).get('global/resources')
}

function getGlobalPrice(baseURL, month) {
  return getApi(baseURL).get(month ? `global/price/${month}` : 'global/price')
}

function getGlobalLogs(baseURL) {
  return getApi(baseURL).get('global/http-logs')
}

// getGlobalLogHistory reads on-disk log history (beyond the in-memory ring
// buffer) by adding since/until to the same endpoint as getGlobalLogs -
// server/api_global.go's handlerMuxGlobalLogs switches to a bounded on-disk
// scan whenever since/until is present. params: { since, until, level,
// module, text, limit }.
function getGlobalLogHistory(params, baseURL) {
  return getApi(baseURL).get('global/http-logs', params)
}

// the instance Security Logs and Access Logs tabs: bounded in-memory rings, in the shape
// of global/http-logs ({ general: { buffer, len, dropped } })
function getGlobalSecurityLogs(baseURL) {
  return getApi(baseURL).get('global/security-logs')
}

function getGlobalAccessLogs(baseURL) {
  return getApi(baseURL).get('global/access-logs')
}

function getGlobalJobs(baseURL) {
  return getApi(baseURL).get('global/jobs')
}

function getTermsData(baseURL) {
  return getApi(baseURL).get('terms')
}

function getClusterPeers() {
  return getApi().get('clusters/peers')
}

function getClusterForSale() {
  return getApi().get('clusters/for-sale')
}

function getClusterPeerNodes() {
  return getApi().get('peers')
}

function switchGlobalSetting(setting) {
  return getApi().get(`clusters/settings/actions/switch/${setting}`)
}

// switchGlobalSettingState sets a global switch to on or off (Vigie's setting card)
function switchGlobalSettingState(setting, state) {
  return getApi().get(`clusters/settings/actions/switch/${setting}/${state}`)
}

function setGlobalSetting(setting, value) {
  return getApi().get(`clusters/settings/actions/set/${setting}/${encodeURIComponent(value)}`)
}

function clearGlobalSetting(setting) {
  return getApi().get(`clusters/settings/actions/clear/${setting}`)
}

function addCluster(clusterName, formdata) {
  return getApi().post(`clusters/actions/add/${clusterName}`, formdata)
}

function dropCluster(clusterName) {
  return getApi().post(`clusters/actions/delete/${clusterName}`)
}

function renameCluster(clusterName, newClusterName) {
  return getApi().post(`clusters/actions/rename/${clusterName}/${newClusterName}`)
}

function reloadClustersPlan(download = true) {
  return getApi().post(`clusters/settings/actions/reload-clusters-plans`, { download })
}

// SMT gain calibration (#1958): runs the embedded sysbench on the replication-manager host
// (about a minute) and, unless apply is false, writes resource-manager-smt-gain
function calibrateIops(apply = false) {
  return getApi().post(`clusters/settings/actions/calibrate-iops?apply=${apply}`)
}

function calibrateSmtGain(apply = true) {
  return getApi().post(`clusters/settings/actions/calibrate-smt-gain?apply=${apply}`)
}

// The Cloud18 login of this replication-manager (#2159): device login, no token ever returned
function getCloud18Identity() {
  return getApi().get(`clusters/settings/actions/cloud18-identity`)
}

// the named orchestrators, [orchestrator.<name>] blocks (ORCHESTRATOR_INTERFACE.md section 3):
// a change needs the local admin account; secrets go in and never come back (secretsSet)
function getOrchestrators() {
  return getApi().get('orchestrators')
}

function putOrchestrator(name, spec) {
  return getApi().post(`orchestrators/${encodeURIComponent(name)}`, spec)
}

function removeOrchestrator(name) {
  return getApi().delete(`orchestrators/${encodeURIComponent(name)}`)
}

// the server credential stores, which hold the server secrets: sysops and extsysops only
// (the server credentials grant on every cluster); secrets go in and never come back
function getServerSecretKvList() {
  return getApi().get(`clusters/settings/actions/server-secret-kv`)
}

function putServerSecretKv(spec, isEdit) {
  const path = isEdit ? `edit/${encodeURIComponent(spec.name)}` : 'add'
  return getApi().post(`clusters/settings/actions/server-secret-kv/${path}`, spec)
}

function switchServerSecretKv(entryName, enabled) {
  return getApi().post(`clusters/settings/actions/server-secret-kv/${enabled ? 'enable' : 'disable'}/${encodeURIComponent(entryName)}`)
}

function removeServerSecretKv(entryName) {
  return getApi().post(`clusters/settings/actions/server-secret-kv/remove/${encodeURIComponent(entryName)}`)
}

// the admin login by one-time link: the instance's sysops and extsysops signed in with Cloud18;
// the link goes to the email of the session, the answer never carries the value
function sendAdminLoginReveal() {
  return getApi().post(`clusters/settings/actions/admin-login-reveal/send`)
}

// opens a one-time admin login link in the signed-in session of the person it was mailed to
function openAdminLoginReveal(code) {
  return getApi().post(`clusters/settings/actions/admin-login-reveal/open`, { code })
}

// license-pull (#2309): load from a package file in the datadir what a git pull of the -pull
// repo would bring, for a replication-manager without internet access
function licensePull(path) {
  return getApi().post(`clusters/settings/actions/license-pull`, { path })
}

function reloadClustersPlanInfo(download = true) {
  return getApi().post(`clusters/settings/actions/reload-clusters-plan-info`, { download })
}

function refreshAppTemplateRepo(clusterName, baseURL, forceRefresh = false) {
	const suffix = forceRefresh ? '?forceRefresh=true' : ''
	return getApi(baseURL).get(`clusters/${clusterName}/templates/apps${suffix}`)
}

function getAppTemplateStructureGuide(clusterName, baseURL) {
	return getApi(baseURL).get(`clusters/${clusterName}/templates/apps/structure-guide`)
}

// Registration through Cloud18 (#2159): the URI, the admin's Cloud18 email and password (never stored),
// or the details of a new Cloud18 account (signUp)
function register(body) {
  return getApi().post('register', body)
}

function confirmRegister(email, password, uri) {
  return getApi().post('register/confirm', { email, password, uri })
}

function getRegisterStatus() {
  return getApi().get('register/status')
}

function unregister() {
  return getApi().post('register/unregister')
}

function getSubscription() {
  return getApi().get('register/subscription')
}

function changeSubscription(plan) {
  return getApi().post('register/subscription', { plan })
}

function getSubscriptionPlans() {
  return getApi().get('register/subscription/plans')
}

function setServerActiveStatus(baseURL) {
  return getApi(baseURL).get('actions/set-active-status')
}

function fetchDynamicClustersFromGit() {
  return getApi().post('clusters/actions/fetch-dynamic-from-git')
}

function getMyUnits(baseURL) {
  return getApi(baseURL).get('me/units')
}
