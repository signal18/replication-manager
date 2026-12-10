import React from 'react'
import { Flex, Text } from '@chakra-ui/react'
import ChartTimeSeriesLine from '../ChartTimeSeriesLine'
import { formatBytes } from '../../utility/common'

// The graphs of monitored objects drawn from their monitor's DECLARATION alone (the API's
// `graphs` of an app or a proxy: { path, rates, metrics: [{ key, label, chart, unit, counter,
// aggregate }] }, cluster/monitor_graphs.go): no code per product. One chart per declared
// chart name, in declaration order.
//
//   members: [{ name, graphs }]: the objects drawn (one of them, or every one of a type)
//
// A counter is drawn as its rate per second, SUMMED over the members (two caches serving 10
// gets/s each serve 20). A level (memory, documents, a lag) is drawn per member, never summed nor
// maxed into one line: two apps holding 1 GB each are not "2 GB" of anything, nor "1 GB".
// Inside one member, several series of a key (a proxy reports per backend) fold by the
// declared aggregate (sum or max).

// An app is checked once a minute on carbon's 10 s grid: a sample stands until the next one
// (30 points = 5 minutes, then a silent member's line ends).
const KEEP = 30

const unitFormat = (unit) => {
  if (unit === 'bytes') return (v) => (v >= 1 ? formatBytes(v, 1) : String(+v.toFixed(2)))
  // a yes/no value: only its two ends are labelled (the axis ticks 0, 0.2... 1 between)
  if (unit === 'bool') return (v) => (v === 1 ? 'yes' : v === 0 ? 'no' : '')
  return null
}

function memberSeries(graphs, key, aggregate) {
  const fold = aggregate === 'sum' ? 'sumSeries' : 'maxSeries'
  return `${fold}(${graphs.path}.${key})`
}

// targetsOf: the graphite targets of one chart for the members drawn.
function targetsOf(metrics, members) {
  const many = members.length > 1
  const out = []
  metrics.forEach((m) => {
    if (m.counter) {
      const parts = members.map(({ graphs }) => {
        const s = memberSeries(graphs, m.key, m.aggregate || 'sum')
        // repman sent the rate (an app); else the raw total, its rate taken here (a proxy)
        return `keepLastValue(${graphs.rates ? s : `perSecond(${s})`},${KEEP})`
      })
      out.push({ target: `sumSeries(${parts.join(',')})`, label: many ? `${m.label} (all)` : m.label })
    } else {
      members.forEach(({ name, graphs }) => {
        out.push({
          target: `keepLastValue(${memberSeries(graphs, m.key, m.aggregate)},${KEEP})`,
          label: many ? `${name} ${m.label}` : m.label,
        })
      })
    }
  })
  return out
}

function MonitorGraphs({ members, windowSec, refreshMs, className }) {
  const drawn = (members || []).filter((m) => m?.graphs?.path && m.graphs.metrics?.length)
  if (drawn.length === 0) {
    return <Text p={4}>No graph declared for this monitor.</Text>
  }
  // the declaration of the type (every member of a type declares the same graphs)
  const charts = []
  drawn[0].graphs.metrics.forEach((m) => {
    let c = charts.find((x) => x.name === m.chart)
    if (!c) {
      c = { name: m.chart, unit: m.unit, counter: m.counter, metrics: [] }
      charts.push(c)
    }
    c.metrics.push(m)
  })
  return (
    <Flex wrap='wrap' gap='1.5rem' p='1rem'>
      {charts.map((c) => {
        const rate = c.metrics.some((m) => m.counter)
        const unit = c.unit === 'bool' ? '1 = yes' : c.unit === 'percent' ? '%' : c.unit
        return (
          <ChartTimeSeriesLine
            key={c.name}
            title={rate ? `${c.name} — per second` : c.name}
            yLabel={rate ? `${unit}/s` : unit}
            yTickFormat={unitFormat(c.unit)}
            cap={c.unit === 'percent' ? 100 : c.unit === 'bool' ? 1 : 0}
            windowSec={windowSec}
            refreshMs={refreshMs}
            targets={targetsOf(c.metrics, drawn)}
            className={className}
          />
        )
      })}
    </Flex>
  )
}

export default MonitorGraphs
