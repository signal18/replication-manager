// The creation windows' fields, as the windows and Vigie read them (share/assistant/forms.json).
// Run with: node src/utility/__tests__/formSpec.test.js

import { readFileSync } from 'node:fs'
import { formField, formFields, checkField, prefillValues } from '../formSpec.js'

const spec = JSON.parse(readFileSync(new URL('../../../../assistant/forms.json', import.meta.url), 'utf8'))

let passed = 0
let failed = 0
function assert(condition, description) {
  if (condition) { passed++; console.log(`  ✓ ${description}`) }
  else { failed++; console.log(`  ✗ ${description}`) }
}

console.log('formSpec')
assert(formFields(spec, 'new-app').map((f) => f.name).join(',') === 'template,host,port', 'the New server window in app mode asks template, host, port')
assert(formField(spec, 'new-cluster', 'clusterName')?.requiredMessage === 'ClusterName is required', 'the New cluster window keeps its message')
assert(checkField(formField(spec, 'new-server', 'host'), '  ') === 'Host is required', "an empty host is refused with the window's message")
assert(checkField(formField(spec, 'new-server', 'host'), 'db1') === '', 'a host passes')
assert(checkField(formField(spec, 'new-app', 'port'), '80') === '', 'a port passes')
for (const bad of ['0', '65536', 'abc', '80.5', '+80']) {
  assert(checkField(formField(spec, 'new-app', 'port'), bad) === 'Port is required (1-65535)', `port ${bad} is refused`)
}
assert(checkField(formField(spec, 'new-cluster', 'plan'), '') === '', 'an optional field may stay empty')
assert(spec.monitorTypes.some((t) => t.value === 'app') && spec.monitorTypes.length === 10, 'the monitor types the window lists')
const pre = prefillValues(spec, 'new-app', { template: 'wordpress/wordpress', host: 'blog', port: 80, other: 'x' })
assert(pre.template === 'wordpress/wordpress' && pre.port === '80' && pre.other === undefined, "a prefill keeps the window's own fields")

console.log(`\n${passed} passed, ${failed} failed`)
if (failed > 0) process.exit(1)
