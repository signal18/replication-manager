import { getApi } from './apiHelper'

export const configService = {
  cloud18S3Engine,
  addTypeTag,
  dropTypeTag,
  addDBTag,
  dropDBTag,
  addProxyTag,
  dropProxyTag,
  generateConfig,
  generateAllConfigs,
  preserveConfigPath,
  getPreservedVarsCnf,
  savePreservedVarsCnf,
  getTagContent,
  getComplianceDiff,
  acceptCompliance,
}

// the S3 engine backed by a bucket of the registered account on the Cloud18 storage (a key made once, kept)
function cloud18S3Engine(clusterName, baseURL) {
  return getApi(baseURL).post(`clusters/${clusterName}/settings/actions/cloud18-s3-engine`)
}

// the tags of a configurator type (db, proxy, manticore...): one route for every type
function addTypeTag(clusterName, type, tag, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/settings/actions/add-tag/${type}/${tag}`)
}

function dropTypeTag(clusterName, type, tag, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/settings/actions/drop-tag/${type}/${tag}`)
}

function addDBTag(clusterName, tag, baseURL) {
  return addTypeTag(clusterName, 'db', tag, baseURL)
}

function dropDBTag(clusterName, tag, baseURL) {
  return dropTypeTag(clusterName, 'db', tag, baseURL)
}

function addProxyTag(clusterName, tag, baseURL) {
  return addTypeTag(clusterName, 'proxy', tag, baseURL)
}

function dropProxyTag(clusterName, tag, baseURL) {
  return dropTypeTag(clusterName, 'proxy', tag, baseURL)
}

function generateConfig(clusterName, host, port, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/servers/${host}/${port}/config-gen`)
}

function generateAllConfigs(clusterName, type, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/settings/actions/generate-configs/${type}`)
}

function preserveConfigPath(clusterName, dbId, preserve, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/servers/${dbId}/config-path-preserve/${preserve}`)
}

function getPreservedVarsCnf(clusterName, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/settings/preserved-variables-cnf`)
}

function savePreservedVarsCnf(clusterName, content, baseURL) {
  return getApi(baseURL).post(`clusters/${clusterName}/settings/actions/save-preserved-variables-cnf`, { content })
}

// type: an app configurator type (its tag's files), none for a database tag
function getTagContent(clusterName, tagName, baseURL, type) {
  const q = type ? `?type=${encodeURIComponent(type)}` : ''
  return getApi(baseURL).get(`clusters/${clusterName}/configurator/tags/${tagName}/content${q}`)
}

function getComplianceDiff(clusterName, baseURL) {
  return getApi(baseURL).get(`clusters/${clusterName}/configurator/compliance-diff`)
}

// every type waiting for its accept, or the one type given
function acceptCompliance(clusterName, baseURL, type) {
  return getApi(baseURL).post(`clusters/${clusterName}/settings/actions/accept-compliance${type ? `/${type}` : ''}`)
}
