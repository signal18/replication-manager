// Vigie's run cards (ASSISTANT_PLUGIN.md § Actions through MCP): the parts that need no React, run
// by plain Node tests. A card launches one MCP tool of this instance, as the user, through
// POST /api/assistant/actions/run; nothing runs before the click.

// canRun: the card may be launched: no argument missing, and for a destructive tool the name of its
// target typed exactly.
export function canRun(run, typed) {
  if (!run || (Array.isArray(run.missing) && run.missing.length > 0)) return false
  if (!run.destructive) return true
  return typeof typed === 'string' && typed.trim() !== '' && typed.trim() === run.confirm
}

// runBody is the body of the run call.
export function runBody(run, typed) {
  const body = { tool: run.tool, arguments: run.arguments || {} }
  if (run.destructive) body.confirm = (typed || '').trim()
  return body
}

// parseResult reads a tool's result text: its JSON when it is JSON, else the text itself.
export function parseResult(text) {
  if (typeof text !== 'string' || text.trim() === '') return null
  try {
    return JSON.parse(text)
  } catch {
    return text
  }
}

// servicesLines are the services of a cluster start or stop (cluster-start, cluster-stop,
// get-cluster-services), one line each, and whether the run is finished.
export function servicesLines(result) {
  const r = parseResult(result)
  if (!r || typeof r !== 'object' || !Array.isArray(r.services)) return { lines: [], done: false }
  const lines = r.services.map((s) => `${s.kind} ${s.name}: ${s.status}${s.detail ? ` (${s.detail})` : ''}`)
  return { lines, done: !!r.finished && !String(r.finished).startsWith('0001-') }
}

// resultText is a tool result in a line or a few, for a card that has no better view of it.
export function resultText(result) {
  const r = parseResult(result)
  if (r === null) return ''
  if (typeof r === 'string') return r
  if (r.status) return String(r.status)
  return JSON.stringify(r).slice(0, 400)
}
