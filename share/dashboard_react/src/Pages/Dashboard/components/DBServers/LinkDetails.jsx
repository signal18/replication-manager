import React from 'react'
import TableType2 from '../../../../components/TableType2'
import parentStyles from '../../styles.module.scss'
import { linksOf, linkPosition } from './utils'

// The expanded row (and card) of a link row (parentLinkRows: a replication running into this
// cluster from a parent cluster): its plugin, its ends, its position and its errors, as the back end
// reports them.
const val = (v) => (v && typeof v === 'object' ? (v.Valid ? v.String : '') : v || '')

export const linkDetailRows = (row) => {
  const r = linksOf(row)[0]
  if (!r) return []
  const err = val(r.lastIoError) || val(r.lastSqlError)
  return [
    { key: 'Link', value: val(r.connectionName) || 'default' },
    { key: 'Plugin', value: `${r.pluginLabel || r.plugin || 'native'}${r.engine ? `, ${r.engine}` : ''}` },
    { key: 'From', value: `${r.sourceServer || ''}${r.sourceCluster ? ` (${r.sourceCluster})` : ''}` },
    { key: 'Into', value: `${r.targetServer || ''}${r.targetCluster ? ` (${r.targetCluster})` : ''}` },
    { key: 'Applied', value: linkPosition(r) || '-' },
    { key: 'Read', value: val(r.gtidIoPos) || '-' },
    ...(err ? [{ key: 'Error', value: err }] : [])
  ]
}

function LinkDetails({ row, gridColor = '' }) {
  return (
    <TableType2
      dataArray={linkDetailRows(row)}
      templateColumns='30% auto'
      className={parentStyles.table}
      labelClassName={`${parentStyles.rowLabel} ${parentStyles[gridColor]}`}
      valueClassName={parentStyles.rowValue}
    />
  )
}

export default LinkDetails
