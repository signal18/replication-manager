// Orchestrator helper tests.
// Run with: node src/utility/__tests__/orchestrator.test.js
//
// The GUI reads the cluster's orchestrator through utility/orchestrator.js: the resolved type the
// cluster API sends in config.provOrchestrator (also for a named [orchestrator.<name>] block), the
// block's name, the traits that gate the actions on the server, and the settings the block owns.

import assert from 'node:assert/strict'
import {
  orchestratorType,
  orchestratorName,
  orchestratorLabel,
  isOrchestrator,
  orchestratorHasHost,
  orchestratorHostBySsh,
  orchestratorBlockOwns,
  proxyProvisionSupported
} from '../orchestrator.js'

const flatOnpremise = {
  config: { provOrchestrator: 'onpremise', provOrchestratorName: '' },
  orchestratorTraits: { hostBySsh: true },
  orchestratorBlockSettings: []
}
const proxmoxBlock = {
  config: { provOrchestrator: 'proxmox', provOrchestratorName: 'pve-lab' },
  orchestratorTraits: { hasHost: true, hostBySsh: true },
  orchestratorBlockSettings: ['proxmox-api-url', 'prov-db-host-template']
}
const openstackBlock = {
  config: { provOrchestrator: 'openstack', provOrchestratorName: 'os-paris' },
  orchestratorTraits: { hasHost: true, hostBySsh: true },
  orchestratorBlockSettings: ['prov-net-cni-cluster']
}
const opensvc = { config: { provOrchestrator: 'opensvc' }, orchestratorTraits: { isContainer: true } }
const slapos = { config: { provOrchestrator: 'slapos' }, orchestratorTraits: {} }
// a server older than the traits: no orchestratorTraits, no orchestratorBlockSettings
const older = { config: { provOrchestrator: 'proxmox' } }

const tests = [
  ['type of a flat cluster', () => assert.equal(orchestratorType(flatOnpremise), 'onpremise')],
  ['type of a named block is the resolved type', () => assert.equal(orchestratorType(proxmoxBlock), 'proxmox')],
  ['type of nothing', () => assert.equal(orchestratorType(undefined), '')],
  ['name of a block', () => assert.equal(orchestratorName(proxmoxBlock), 'pve-lab')],
  ['name of a flat cluster', () => assert.equal(orchestratorName(flatOnpremise), '')],
  ['label of a block', () => assert.equal(orchestratorLabel(proxmoxBlock), 'pve-lab (proxmox)')],
  ['label of a flat cluster', () => assert.equal(orchestratorLabel(flatOnpremise), 'onpremise')],
  ['isOrchestrator on a block', () => assert.ok(isOrchestrator(proxmoxBlock, 'proxmox', 'script'))],
  ['isOrchestrator miss', () => assert.ok(!isOrchestrator(opensvc, 'kube'))],
  ['hasHost on proxmox and openstack', () => assert.ok(orchestratorHasHost(proxmoxBlock) && orchestratorHasHost(openstackBlock))],
  ['no hasHost on onpremise and opensvc', () => assert.ok(!orchestratorHasHost(flatOnpremise) && !orchestratorHasHost(opensvc))],
  ['no traits from an older server: nothing shown', () => assert.ok(!orchestratorHasHost(older) && !orchestratorHostBySsh(older))],
  ['hostBySsh on onpremise', () => assert.ok(orchestratorHostBySsh(flatOnpremise))],
  ['block owns its setting', () => assert.ok(orchestratorBlockOwns(proxmoxBlock, 'proxmox-api-url'))],
  ['block does not own another setting', () => assert.ok(!orchestratorBlockOwns(proxmoxBlock, 'prov-net-cni-cluster'))],
  ['flat form owns nothing', () => assert.ok(!orchestratorBlockOwns(flatOnpremise, 'onpremise-ssh-port'))],
  ['no setting, no lock', () => assert.ok(!orchestratorBlockOwns(openstackBlock, undefined))],
  ['older server, no lock', () => assert.ok(!orchestratorBlockOwns(older, 'proxmox-api-url'))],
  ['SSH backend provisions proxysql', () => assert.ok(proxyProvisionSupported(proxmoxBlock, { type: 'proxysql' }))],
  ['SSH backend provisions haproxy', () => assert.ok(proxyProvisionSupported(flatOnpremise, { type: 'haproxy' }))],
  ['SSH backend has nothing for maxscale', () => assert.ok(!proxyProvisionSupported(openstackBlock, { type: 'maxscale' }))],
  ['container backend provisions maxscale', () => assert.ok(proxyProvisionSupported(opensvc, { type: 'maxscale' }))],
  ['slapos provisions no proxy', () => assert.ok(!proxyProvisionSupported(slapos, { type: 'proxysql' }))],
  ['unknown orchestrator provisions no proxy', () => assert.ok(!proxyProvisionSupported({}, { type: 'proxysql' }))]
]

let failed = 0
for (const [name, fn] of tests) {
  try {
    fn()
  } catch (e) {
    failed++
    console.log(`  FAIL ${name}: ${e.message}`)
  }
}
console.log(`${tests.length - failed} passed, ${failed} failed`)
if (failed) process.exit(1)
