// Vigie's run cards: a safe tool runs on one click, a destructive one only with its target's name
// typed, a card missing arguments never runs; a cluster start's result shows each service.
// Run with: node src/components/Vigie/__tests__/run.test.js

import { canRun, runBody, servicesLines, resultText } from '../run.js'

let passed = 0
let failed = 0
function assert(condition, description) {
  if (condition) { passed++; console.log(`  ✓ ${description}`) }
  else { failed++; console.log(`  ✗ ${description}`) }
}

console.log('run cards')
const start = { tool: 'cluster-start', arguments: { cluster_name: 'dev4-tpcc' }, destructive: false }
assert(canRun(start, ''), 'a safe tool runs on one click')
assert(JSON.stringify(runBody(start, 'x')) === '{"tool":"cluster-start","arguments":{"cluster_name":"dev4-tpcc"}}', 'a safe tool sends no confirmation')
const stop = { tool: 'database-stop', arguments: { cluster_name: 'c1', server_name: 'db2:3306' }, destructive: true, confirm: 'db2:3306' }
assert(!canRun(stop, ''), 'a destructive tool without the name typed: refused')
assert(!canRun(stop, 'db2'), 'a destructive tool with another name: refused')
assert(canRun(stop, ' db2:3306 '), "a destructive tool with its target's name: runs")
assert(runBody(stop, ' db2:3306 ').confirm === 'db2:3306', 'the typed name is sent')
assert(!canRun({ tool: 'database-stop', missing: ['server_name'] }, 'x'), 'a card missing an argument never runs')
const plan = '{"by":"carl","started":"2026-12-18T21:00:00Z","services":[{"kind":"database","name":"db1:3306","status":"started"},{"kind":"proxy","name":"px:6032","status":"failed","detail":"boom"},{"kind":"app","name":"blog","status":"skipped","detail":"not provisioned: provision it first"}]}'
const { lines, done } = servicesLines(plan)
assert(lines.length === 3 && lines[1] === 'proxy px:6032: failed (boom)' && !done, 'each service of a running start, its error said')
assert(servicesLines(plan.replace('"services"', '"finished":"2026-12-18T21:01:00Z","services"')).done, 'a finished start is done')
assert(resultText('{"status":"server start initiated"}') === 'server start initiated', "a tool's status")
assert(resultText('forbidden: carl may not /api/clusters/c1/servers/1/actions/stop') .startsWith('forbidden'), 'a refusal as it is')

console.log(`\n${passed} passed, ${failed} failed`)
if (failed > 0) process.exit(1)
