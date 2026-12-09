// TextForm focus rule tests.
// Run with: node src/utility/__tests__/textFormFocus.test.js
//
// A TextForm mounted (the tree picker closed, never open) must not take the focus: that focus
// scrolled the page to the end of a table remounted by a poll.

import { treeFocusAction } from '../textFormFocus.js'

let passed = 0
let failed = 0
function assert(condition, description) {
  if (condition) { passed++ }
  else { failed++; console.log(`  ✗ ${description}`) }
}

assert(treeFocusAction(false, false) === null, 'a mount takes no focus')
assert(treeFocusAction(false, true) === 'blur', 'the picker opening blurs the input')
assert(treeFocusAction(true, true) === 'blur', 'the picker still open keeps it blurred')
assert(treeFocusAction(true, false) === 'focus', 'the picker closing gives the focus back')

console.log(`textFormFocus: ${passed} passed, ${failed} failed`)
if (failed > 0) process.exit(1)
