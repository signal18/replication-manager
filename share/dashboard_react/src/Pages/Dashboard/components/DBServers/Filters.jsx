import React from 'react'
import { Text } from '@chakra-ui/react'
import TableType2 from '../../../../components/TableType2'
import parentStyles from '../../styles.module.scss'
import { channelsOf } from './utils'

// The Filters block of a server (its card and its expanded row): what a server's replication
// leaves out, read where repman reads it for the election (isFailoverCandidate: binlog filters from
// SHOW MASTER STATUS, replication filters per channel from SHOW SLAVE STATUS), only the non-empty
// ones:
//   - a master: Binlog_Do_DB, Binlog_Ignore_DB, which filter what reaches every replica and every
//     CDC capture; a replica of a filtering master says "filtered at the source";
//   - a replica: each channel's Replicate_* and rewrites;
//   - a CDC publisher: its publish pattern (replication-plugin-publish-tables);
//   - whether check-replication-filters and check-binlog-filters are on, and a replica whose
//     filters differ from the master's (filtersDiffer): not a failover candidate when the check is on
//     (WARN0374).

const val = (v) => (v && typeof v === 'object' ? (v.Valid ? v.String : '') : v || '')

export const filterRows = (row, master, conf) => {
  const rows = []
  const ms = row?.masterStatus || {}
  if (ms.binlogDoDB) rows.push({ key: 'Binlog Do DB', value: ms.binlogDoDB })
  if (ms.binlogIgnoreDB) rows.push({ key: 'Binlog Ignore DB', value: ms.binlogIgnoreDB })
  const mms = master?.masterStatus || {}
  if (row?.isSlave && master && master.id !== row.id && (mms.binlogDoDB || mms.binlogIgnoreDB)) {
    rows.push({ key: 'At the source', value: `filtered at the source: ${[mms.binlogDoDB && `do ${mms.binlogDoDB}`, mms.binlogIgnoreDB && `ignore ${mms.binlogIgnoreDB}`].filter(Boolean).join(', ')}` })
  }
  for (const ch of channelsOf(row)) {
    const name = val(ch.connectionName) || 'default'
    for (const [k, label] of [
      ['replicateDoDb', 'Do DB'],
      ['replicateIgnoreDb', 'Ignore DB'],
      ['replicateDoTable', 'Do Table'],
      ['replicateIgnoreTable', 'Ignore Table'],
      ['replicateWildDoTable', 'Wild Do Table'],
      ['replicateWildIgnoreTable', 'Wild Ignore Table'],
      ['replicateRewriteDb', 'Rewrite DB']
    ]) {
      const v = val(ch[k])
      if (v) rows.push({ key: `Channel ${name}: ${label}`, value: <Text sx={{ overflowWrap: 'anywhere' }}>{v}</Text> })
    }
  }
  if (row?.id === master?.id && conf?.replicationPluginPublishTables) {
    rows.push({ key: 'CDC publish', value: <Text sx={{ overflowWrap: 'anywhere' }}>{conf.replicationPluginPublishTables}</Text> })
  }
  if (row?.filtersDiffer) {
    const refused = (conf?.checkReplicationFilters && row.filtersDiffer.includes('replication')) || (conf?.checkBinlogFilters && row.filtersDiffer.includes('binlog'))
    rows.push({ key: 'Differ from the master', value: <Text color={refused ? 'red.500' : undefined}>{row.filtersDiffer}{refused ? ' -- not a candidate: filters differ' : ''}</Text> })
  }
  if (rows.length > 0) {
    rows.push({ key: 'Election checks', value: `check-replication-filters ${conf?.checkReplicationFilters ? 'on' : 'off'}, check-binlog-filters ${conf?.checkBinlogFilters ? 'on' : 'off'}` })
  }
  return rows
}

function Filters({ row, master, conf, gridColor = '' }) {
  const rows = filterRows(row, master, conf)
  if (rows.length === 0) return null
  return (
    <TableType2
      dataArray={rows}
      templateColumns='30% minmax(0, 1fr)'
      className={parentStyles.table}
      labelClassName={`${parentStyles.rowLabel} ${parentStyles[gridColor] || ''}`}
      valueClassName={parentStyles.rowValue}
    />
  )
}

export default Filters
