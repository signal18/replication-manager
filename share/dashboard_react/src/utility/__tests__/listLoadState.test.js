// Polled cluster list body tests (Clusters Local, Clusters Peer, Clusters For Sale).
// Run with: node src/utility/__tests__/listLoadState.test.js
//
// Reproduces the flicker of the cluster list for a user with no cluster: the body was
// `!loading && list.length === 0 ? <empty message> : <table>`, and every poll set
// `loading` (getClusters.pending) then cleared it, so the empty message and an empty
// table swapped at each refresh. The body now follows listLoadState(loaded, items):
// a spinner before the first answer only, then a stable empty state.
//
// The slice transitions below mirror globalClustersSlice (getClusters pending /
// fulfilled / rejected): the slice itself has Vite-only imports that plain Node cannot
// resolve.

import { listLoadState, LIST_LOADING, LIST_EMPTY, LIST_ROWS } from '../listLoadState.js'

let passed = 0
let failed = 0
function assert(condition, description) {
  if (condition) { passed++; console.log(`  ✓ ${description}`) }
  else { failed++; console.log(`  ✗ ${description}`) }
}

// globalClustersSlice, getClusters cases
const initial = () => ({ loading: false, clusters: [], clustersLoaded: false })
const pending = (s) => ({ ...s, loading: true })
const fulfilled = (s, data) => ({ ...s, loading: false, clusters: data, clustersLoaded: true })
const rejected = (s) => ({ ...s, loading: false, clustersLoaded: true })

// what the body shows
const newBody = (s) => listLoadState(s.clustersLoaded, s.clusters)
const oldBody = (s) => (!s.loading && (s.clusters || []).length === 0 ? 'empty' : 'table')

// One mount fetch, then two poll cycles, each answering an empty list (a user with no
// cluster). Record the body after every transition.
function run(body, answer) {
  const seen = []
  let s = initial()
  s = pending(s); seen.push(body(s))           // mount fetch in flight
  s = fulfilled(s, answer); seen.push(body(s)) // first answer
  for (let i = 0; i < 2; i++) {
    s = pending(s); seen.push(body(s))         // poll in flight
    s = fulfilled(s, answer); seen.push(body(s))
  }
  return seen
}

console.log('\nBefore the fix: the old body flickers on an empty list')
{
  const seen = run(oldBody, [])
  assert(seen.slice(1).includes('table') && seen.slice(1).includes('empty'),
    `old body alternates empty message and empty table across polls (${seen.join(' → ')})`)
}

console.log('\nAfter the fix: empty list, two poll cycles')
{
  const seen = run(newBody, [])
  assert(seen[0] === LIST_LOADING, 'spinner while the first fetch is in flight')
  assert(seen.slice(1).every((v) => v === LIST_EMPTY),
    `empty state after the first answer and at every poll, never loading (${seen.join(' → ')})`)
}

console.log('\nThe server answers null for an empty list')
{
  const seen = run(newBody, null)
  assert(seen.slice(1).every((v) => v === LIST_EMPTY), 'null counts as empty, never loading after the first answer')
}

console.log('\nA list with rows stays a list across polls')
{
  const seen = run(newBody, [{ name: 'c1' }])
  assert(seen.slice(1).every((v) => v === LIST_ROWS), 'rows after the first answer and at every poll')
}

console.log('\nA failed first fetch ends the loading state')
{
  let s = pending(initial())
  s = rejected(s)
  assert(newBody(s) === LIST_EMPTY, 'rejected first fetch shows the empty state, not a spinner forever')
  s = pending(s)
  assert(newBody(s) === LIST_EMPTY, 'the next poll in flight does not bring the spinner back')
}

console.log(`\n${passed} passed, ${failed} failed`)
if (failed > 0) process.exit(1)
