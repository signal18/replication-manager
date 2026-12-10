// The one read of the embedded graphite for every chart: /graphite/render?format=raw, proxied by
// repman's API. renderRaw sends one target and returns every series of the answer, parsed once
// here (parseRaw); each chart maps the values its own way (a gap as 0, as NaN or as null).

// unnamed: a target whose series name is blanked (the chart names it itself)
export const unnamed = (target) => `alias(${target},'')`

// parseRaw: the raw format, one line per series: "<name>,<start>,<end>,<step>|v,v,None,...". The
// name may hold commas (an aliased target): the last three fields are always start, end and step
// (seconds). A value is a number, or null for None (no point in that period). A malformed line is
// skipped.
export function parseRaw(text) {
  const out = []
  for (const line of String(text || '').split('\n')) {
    const parts = line.split('|')
    if (parts.length !== 2) continue
    const head = parts[0].split(',')
    if (head.length < 4) continue
    const n = head.length
    out.push({
      name: head.slice(0, n - 3).join(','),
      start: parseInt(head[n - 3]),
      end: parseInt(head[n - 2]),
      step: parseInt(head[n - 1]),
      values: parts[1].split(',').map((v) => (v === 'None' ? null : parseFloat(v)))
    })
  }
  return out
}

// renderRaw: the series of target over [from, until] (unix seconds). noCache skips graphite's
// request and find caches (a chart that polls). Throws on an HTTP error (its status on the error),
// on a network error, and an AbortError when signal aborts.
export async function renderRaw(target, { from, until, signal, noCache = false } = {}) {
  const params = new URLSearchParams()
  params.set('format', 'raw')
  params.set('target', target)
  params.set('from', String(from))
  params.set('until', String(until))
  if (noCache) params.set('noCache', '1')
  const res = await fetch(`/graphite/render?${params.toString()}`, signal ? { signal } : undefined)
  if (!res.ok) throw Object.assign(new Error(`HTTP error ${res.status}`), { status: res.status })
  return parseRaw(await res.text())
}
