// The "New conversation" button asks for a confirmation only while a creation form is half filled.
// Run with: node src/components/Vigie/__tests__/conversation.test.js

import { formInProgress } from '../conversation.js'

let passed = 0
let failed = 0
function assert(condition, description) {
  if (condition) { passed++; console.log(`  ✓ ${description}`) }
  else { failed++; console.log(`  ✗ ${description}`) }
}

const reply = (target) => ({ kind: 'reply', name: 'reply', label: target, target })
console.log('conversation')
assert(!formInProgress([]), 'an empty conversation: no confirmation')
assert(!formInProgress([{ answer: { text: 'The catalogue…', actions: [{ kind: 'flow', name: 'create-app' }] } }]), 'a plain answer: no confirmation')
assert(formInProgress([{ answer: { text: 'What name?', actions: [reply('cancel')] } }]), 'a question of a form: confirmation')
assert(!formInProgress([{ answer: { actions: [reply('cancel')] } }, { answer: { text: 'Ready: …', actions: [] } }]), 'a finished form: no confirmation')

console.log(`\n${passed} passed, ${failed} failed`)
if (failed > 0) process.exit(1)
