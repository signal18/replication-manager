import React from 'react'
import TableType2 from '../../../../components/TableType2'
import parentStyles from '../../styles.module.scss'

const num = (n) => Number(n || 0).toLocaleString()
const dur = (s) => (s < 120 ? `${s} s` : s < 7200 ? `${Math.round(s / 60)} min` : `${(s / 3600).toFixed(1)} h`)
const since = (at) => {
  const t = Date.parse(at || '')
  return Number.isNaN(t) ? '' : dur(Math.max(0, Math.round((Date.now() - t) / 1000)))
}
const phases = {
  reading: 'reading the source and loading',
  loading: 'loading',
  finishing: 'finishing (partitions packed or published)',
  'catching-up': 'catching up, switched in once caught up',
  waiting: 'waiting for room'
}

// The progress of an index being (re)loaded, from the same status as the index card of the
// analytic child's settings (MonitorRow.details.build and initProgress): its phase, rows or
// partitions done of total, rate, elapsed, the version built beside the live one.
export const loadingDetailRows = (d) => {
  const b = d?.build
  const i = d?.initProgress
  if (!b && !i) return []
  const out = []
  if (i?.waiting && !(b?.rowsRead > 0) && !(i.rows > 0)) {
    out.push({ key: 'Loading', value: i.waiting })
  } else if (b) {
    out.push({ key: 'Reloading', value: `${phases[b.phase] || b.phase}${b.percent >= 0 ? ` ${b.percent}%` : ''}${b.waiting ? ` (${b.waiting})` : ''}` })
  } else {
    out.push({ key: 'Loading', value: `initial load${i.estimate > 0 ? ` ${Math.min(100, Math.round((i.rows * 100) / i.estimate))}%` : ''}` })
  }
  if (b) {
    if (b.phase === 'finishing' && b.partsTotal) out.push({ key: 'Partitions', value: `${num(b.partsDone)} of ${num(b.partsTotal)}` })
    out.push({ key: 'Rows', value: b.rowsKnown ? `${num(b.rowsLoaded)} loaded${b.rowsExpected ? ` of ${num(b.rowsExpected)}${b.readDoneAt ? '' : ' (estimate)'}` : ''}` : 'unknown (its process restarted during the build)' })
    if (b.rowsPerSecond) out.push({ key: 'Rate', value: `${num(b.rowsPerSecond)} rows/s${b.etaSeconds ? `, about ${dur(b.etaSeconds)} left` : ''}` })
    if (b.startedAt) out.push({ key: 'Elapsed', value: `${since(b.startedAt)} (since ${b.startedAt})` })
    out.push({ key: 'Version', value: `${b.version} beside the live one` })
  } else if (i) {
    out.push({ key: 'Rows', value: `${num(i.rows)} read${i.estimate > 0 ? ` of about ${num(i.estimate)}` : ''}` })
    if (i.startedAt) out.push({ key: 'Elapsed', value: `${since(i.startedAt)} (since ${i.startedAt})` })
  }
  return out
}

// The details of a link row (its expanded row and its card), as the back end describes them
// (MonitorRow.details): its name, its plugin, its ends, its applied and read positions, its error,
// and while its index (re)loads, its progress (loadingDetailRows).
export const linkDetailRows = (d) =>
  d
    ? [
        ...loadingDetailRows(d),
        { key: 'Link', value: d.link || 'default' },
        { key: 'Plugin', value: `${d.plugin}${d.engine ? ` (${d.engine})` : ''}` },
        { key: 'From', value: d.from || '-' },
        { key: 'Into', value: d.into || '-' },
        { key: 'Applied', value: d.applied || '-' },
        { key: 'Read', value: d.read || '-' },
        ...(d.error ? [{ key: 'Error', value: d.error }] : [])
      ]
    : []

function LinkDetails({ details, gridColor = '' }) {
  return (
    <TableType2
      dataArray={linkDetailRows(details)}
      templateColumns='30% auto'
      className={parentStyles.table}
      labelClassName={`${parentStyles.rowLabel} ${parentStyles[gridColor]}`}
      valueClassName={parentStyles.rowValue}
    />
  )
}

export default LinkDetails
