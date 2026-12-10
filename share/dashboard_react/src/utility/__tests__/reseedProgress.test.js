// Reseed-progress signal tests.
// Run with: node src/utility/__tests__/reseedProgress.test.js
//
// Reads the structured per-server field server.reseedProgress (not a parsed alert
// string), so the "in progress" set, the bar-vs-timer decision, and the byte/elapsed
// formatting are all exact.

import {
  getActiveReseeds,
  hasActiveReseed,
  reseedHasBar,
  reseedHasBytes,
  formatElapsed,
  formatRate,
  formatRateLine,
  formatReseedPhase,
} from '../reseedProgress.js'
import { formatBytes } from '../formatBytes.js'

let passed = 0
let failed = 0
function assert(condition, description) {
  if (condition) {
    passed++
  } else {
    failed++
    console.log(`  ✗ ${description}`)
  }
}

// ─── getActiveReseeds / hasActiveReseed ──────────────────────────────────────
{
  assert(getActiveReseeds(null).length === 0, 'null servers → no active reseeds')
  assert(getActiveReseeds([]).length === 0, 'empty servers → no active reseeds')
  assert(hasActiveReseed(undefined) === false, 'undefined servers → hasActiveReseed false')

  const servers = [
    { url: 'db1:3306', state: 'Slave' }, // no reseedProgress
    { url: 'db2:3306', reseedProgress: { inProgress: false } }, // idle marker
    { url: 'db3:3306', reseedProgress: { inProgress: true, percent: 42, total: 100, bytes: 42 } },
    { url: 'db4:3306', reseedProgress: { inProgress: true, percent: -1, fromRejoin: true } },
    null,
  ]
  const active = getActiveReseeds(servers)
  assert(active.length === 2, 'only servers with reseedProgress.inProgress are active')
  assert(active[0].url === 'db3:3306' && active[1].url === 'db4:3306', 'active rows carry the server url')
  assert(hasActiveReseed(servers) === true, 'a running reseed → hasActiveReseed true')
}

// ─── reseedHasBar (byte-instrumented vs generic timer) ───────────────────────
{
  assert(reseedHasBar({ percent: 42, total: 100 }) === true, 'byte-instrumented (percent>=0, total>0) → bar')
  assert(reseedHasBar({ percent: -1, total: 0, fromRejoin: true }) === false, 'generic timer (percent -1) → no bar')
  assert(reseedHasBar({ percent: 0, total: 100 }) === true, '0% with a known total still shows a bar')
  assert(reseedHasBar(null) === false, 'null → no bar')
}

// ─── reseedHasBytes (byte counts shown even with unknown total, e.g. direct reseed) ─
{
  assert(
    reseedHasBytes({ percent: -1, total: 0, bytes: 12345 }) === true,
    'unknown total but bytes streamed (direct reseed) → hasBytes'
  )
  assert(
    reseedHasBytes({ percent: -1, total: 0, bytes: 0 }) === false,
    'no bytes streamed yet → no hasBytes'
  )
  assert(
    reseedHasBytes({ percent: -1, fromRejoin: true }) === false,
    'generic rejoin timer with no byte instrumentation → no hasBytes'
  )
  assert(reseedHasBytes(null) === false, 'null → no hasBytes')
}

// ─── formatBytes (the GUI's one byte formatter) ──────────────────────────────
{
  assert(formatBytes(0) === '0 Bytes', '0 → 0 Bytes')
  assert(formatBytes(512) === '512 Bytes', '512 → 512 Bytes')
  assert(formatBytes(1024, 0) === '1 KB', '1024 → 1 KB')
  assert(formatBytes(100 * 1024 * 1024 * 1024, 0) === '100 GB', '100 GiB → 100 GB')
  assert(formatBytes(1536, 1) === '1.5 KB', '1536 → 1.5 KB')
  assert(formatBytes(undefined) === '—', 'unknown → —')
}

// ─── formatRate ("measuring…" for the sub-1s window, real rate/0B/s after) ────
{
  assert(
    formatRate(0, 0) === 'measuring…',
    'elapsedSecs 0 (just started) → measuring placeholder, even though rate is also 0'
  )
  assert(
    formatRate(3 * 1024 * 1024, 10) === '3 MB/s',
    'elapsed + nonzero rate → formatted rate'
  )
  assert(
    formatRate(0, 5) === '0 Bytes/s',
    'elapsed has passed but rate is genuinely 0 → real 0B/s shown, not hidden'
  )
}

// ─── formatRateLine (recent "now" rate + lifetime "avg" rate combined) ────────
{
  assert(
    formatRateLine({ rateBytesSec: 0, elapsedSecs: 0, recentRateReady: false }) === 'measuring…',
    'not enough ticks for recent, and avg not ready either → measuring placeholder'
  )
  assert(
    formatRateLine({ rateBytesSec: 5 * 1024 * 1024, elapsedSecs: 20, recentRateReady: false }) === '5 MB/s',
    'recent not ready yet → falls back to plain avg (same as formatRate alone)'
  )
  assert(
    formatRateLine({
      rateBytesSec: 18 * 1024 * 1024,
      elapsedSecs: 20,
      recentRateBytesSec: 3 * 1024 * 1024,
      recentRateReady: true,
    }) === '3 MB/s now · 18 MB/s avg',
    'both ready → "recent now · avg avg"'
  )
  assert(
    formatRateLine({
      rateBytesSec: 0,
      elapsedSecs: 0,
      recentRateBytesSec: 2 * 1024 * 1024,
      recentRateReady: true,
    }) === '2 MB/s now · measuring…',
    'recent ready before avg is (edge case) → "recent now · measuring…", no "avg" suffix on a placeholder'
  )
  assert(formatRateLine(null) === 'measuring…', 'null row → measuring placeholder, no throw')
}

// ─── formatElapsed ───────────────────────────────────────────────────────────
{
  assert(formatElapsed(45) === '45s', '45s')
  assert(formatElapsed(192) === '3m12s', '3m12s')
  assert(formatElapsed(3600 + 23 * 60 + 10) === '1h23m', '1h23m (drops seconds at hour scale)')
  assert(formatElapsed(-5) === '0s', 'negative clamps to 0s')
}

// ─── formatReseedPhase ────────────────────────────────────────────────────────
{
  assert(
    formatReseedPhase('waiting_receiver') === 'Waiting for destination receiver',
    'waiting_receiver → display label'
  )
  assert(
    formatReseedPhase('sending_sst') === 'Sending backup to destination',
    'sending_sst → display label'
  )
  assert(
    formatReseedPhase('applying_backup') === 'Applying physical backup on destination',
    'applying_backup → display label'
  )
  assert(formatReseedPhase('') === '', 'empty phase (unset, or a path that doesn\'t track it) → ""')
  assert(formatReseedPhase(undefined) === '', 'undefined phase → ""')
  assert(
    formatReseedPhase('some_future_phase') === '',
    'unrecognized phase falls back to "" rather than the raw string'
  )
}

console.log(`\nreseedProgress: ${passed} passed, ${failed} failed`)
if (failed > 0) process.exit(1)
