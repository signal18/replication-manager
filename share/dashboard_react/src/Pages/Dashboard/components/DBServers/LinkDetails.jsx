import React from 'react'
import TableType2 from '../../../../components/TableType2'
import parentStyles from '../../styles.module.scss'

// The details of a link row (its expanded row and its card), as the back end describes them
// (MonitorRow.details): its name, its plugin, its ends, its applied and read positions, its error.
export const linkDetailRows = (d) =>
  d
    ? [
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
