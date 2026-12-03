import React from 'react'
import TableType2 from '../../../../components/TableType2'
import parentStyles from '../../styles.module.scss'
import { linksOf } from './utils'

// The expanded row of a link row (asLinkRow: a child cluster's master, an app fed by this cluster):
// each of its links from this cluster's master, one line each, as the back end reports it: the
// row's columns show the first one (the worst), this lists them all (a child of several indexes).
const val = (v) => (v && typeof v === 'object' ? (v.Valid ? v.String : '') : v || '')

export const linkDetailRows = (row) =>
  linksOf(row).map((l) => {
    const name = val(l.connectionName) || 'default'
    const lag = l.secondsBehindMaster?.Valid ? `${l.secondsBehindMaster.Int64} s` : '-'
    const err = val(l.lastIoError) || val(l.lastSqlError)
    return {
      key: `${name} (${l.pluginLabel || l.plugin || 'native'}${l.engine ? `, ${l.engine}` : ''})`,
      value: `IO ${val(l.slaveIoRunning) || '-'}, SQL ${val(l.slaveSqlRunning) || '-'}, delay ${lag}, at ${val(l.gtidSlavePos) || [val(l.relayMasterLogFile), val(l.execMasterLogPos)].filter(Boolean).join(':') || '-'}${err ? `, error: ${err}` : ''}`
    }
  })

function LinkDetails({ row, gridColor = '' }) {
  const rows = [
    ...(row?.ownState ? [{ key: 'In its cluster', value: `${row.ownState}${row.sourceClusterName ? ` of ${row.sourceClusterName}` : ''}` }] : []),
    ...linkDetailRows(row)
  ]
  return (
    <TableType2
      dataArray={rows}
      templateColumns='30% auto'
      className={parentStyles.table}
      labelClassName={`${parentStyles.rowLabel} ${parentStyles[gridColor]}`}
      valueClassName={parentStyles.rowValue}
    />
  )
}

export default LinkDetails
