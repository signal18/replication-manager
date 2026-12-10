import React, { useState } from 'react'
import { Box, Button, Text } from '@chakra-ui/react'
import TableType2 from '../../../../components/TableType2'
import parentStyles from '../../styles.module.scss'

// The CDC info section of a CDC link (monitor_cdc, MONITOR_PLUGIN.md): the card's and the servers
// table's expanded row. Everything comes from the back end's cdcInfo, nothing computed here.
const bytes = (n) => {
  if (!n) return '0'
  const u = ['B', 'KB', 'MB', 'GB', 'TB']
  let i = 0
  let v = n
  while (v >= 1024 && i < u.length - 1) {
    v /= 1024
    i++
  }
  return `${v.toFixed(i ? 1 : 0)} ${u[i]}`
}

export const cdcInfoRows = (info) => {
  if (!info) return []
  const usage = info.usage
  return [
    { key: 'Index', value: info.index },
    { key: 'Stream', value: info.path || '' },
    { key: 'Storage', value: info.provider || '' },
    { key: 'Runs as / started by', value: `${info.runsAs || '-'} / ${info.startedBy || info.runsAs || '-'}` },
    { key: 'Checkpoints published / applied', value: `${info.publishedSeq ?? 0} / ${info.appliedSeq ?? 0}` },
    { key: 'Lag', value: `${info.lagSeconds ?? 0} s, ${info.lagCheckpoints ?? 0} checkpoints` },
    { key: 'Last checkpoint', value: info.lastCheckpoint || '' },
    { key: 'Checkpoint size / published', value: `${bytes(info.checkpointBytes)} / ${bytes(info.publishedBytes)}` },
    {
      key: 'In the bucket',
      value: usage
        ? usage.error
          ? `not counted: ${usage.error}`
          : `${usage.objects} checkpoints, ${bytes(usage.bytes)}${usage.capBytes ? ` of ${bytes(usage.capBytes)}` : ''}${usage.capAgeSeconds ? `, ${Math.round(usage.capAgeSeconds / 3600)} h kept` : ''} (${usage.at})`
        : 'not counted yet'
    },
    { key: 'Destination', value: `${info.destSchema || '-'}${info.targetEngine ? ` (${info.targetEngine})` : ''}` },
    ...(info.pendingReset ? [{ key: 'Pending', value: `stream reset ${info.pendingReset}` }] : [])
  ]
}

// the remote side, as its replication-manager answered (or why it did not)
export const cdcRemoteRows = (remote) => {
  if (!remote) return []
  if (!remote.reachable) {
    return [{ key: 'Remote replication-manager', value: `unreachable: ${remote.error || '?'} (${remote.readAt || ''}), shown from the bucket` }]
  }
  return [
    { key: 'Remote replication-manager', value: `${remote.url} / ${remote.cluster} (${remote.readAt})` },
    { key: 'Remote servers', value: (Array.isArray(remote.servers) ? remote.servers : []).map((s) => `${s.name} ${s.state}`).join(', ') || '-' },
    ...(remote.reader ? [{ key: 'Remote reader', value: `${remote.reader.enabled ? 'on' : 'off'}, ${remote.reader.state || ''}` }] : []),
    ...(remote.errors?.length ? [{ key: `Remote errors (${remote.errors.length})`, value: <AlertLines lines={remote.errors} /> }] : []),
    ...(remote.warnings?.length ? [{ key: `Remote warnings (${remote.warnings.length})`, value: <AlertLines lines={remote.warnings} /> }] : [])
  ]
}

// AlertLines: one line per alert, its first line only, the first three shown and a toggle for the
// rest; a long word wraps instead of being clipped by the card
function AlertLines({ lines }) {
  const [open, setOpen] = useState(false)
  const shown = open ? lines : lines.slice(0, 3)
  return (
    <Box minW={0}>
      {shown.map((l, i) => (
        <Text key={i} fontSize='sm' noOfLines={open ? undefined : 1} title={l} sx={{ overflowWrap: 'anywhere' }}>
          {String(l).split('\n')[0]}
        </Text>
      ))}
      {lines.length > 3 && (
        <Button size='xs' variant='link' onClick={() => setOpen(!open)}>
          {open ? 'less' : `${lines.length - 3} more`}
        </Button>
      )}
    </Box>
  )
}

function CDCInfo({ info, remote, gridColor = '' }) {
  if (!info) return null
  return (
    <TableType2
      dataArray={[...cdcInfoRows(info), ...cdcRemoteRows(remote)]}
      templateColumns='30% minmax(0, 1fr)'
      className={parentStyles.table}
      labelClassName={`${parentStyles.rowLabel} ${parentStyles[gridColor] || ''}`}
      valueClassName={parentStyles.rowValue}
    />
  )
}

export default CDCInfo
