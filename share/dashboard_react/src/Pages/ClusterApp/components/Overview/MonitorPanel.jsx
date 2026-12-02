import { Box, Flex, Progress, Table, Tbody, Td, Text, Th, Thead, Tr } from '@chakra-ui/react'
import PropTypes from 'prop-types'
import { useMemo } from 'react'
import TableType2 from '../../../../components/TableType2'
import styles from './styles.module.scss'

// The monitor panel of an app watched by a product monitor plugin (app-monitor-mode redis,
// memcached...): what the plugin read at its last check. Read only.

const bytes = (v) => {
  const n = Number(v)
  if (!Number.isFinite(n) || n < 0) return ''
  if (n === 0) return '0 B'
  const u = ['B', 'KiB', 'MiB', 'GiB', 'TiB']
  let i = 0
  let x = n
  while (x >= 1024 && i < u.length - 1) { x /= 1024; i++ }
  return `${x.toFixed(i ? 1 : 0)} ${u[i]}`
}

function MonitorPanel({ monitor }) {
  const values = useMemo(() => monitor?.values || {}, [monitor])
  const rows = useMemo(() => {
    if (!monitor) return []
    const v = values
    const memPct = Number(v.memory_pct)
    const out = [
      { key: 'Product', value: `${monitor.flavor || monitor.product}${monitor.version ? ' ' + monitor.version : ''}` },
      { key: 'Role', value: monitor.role || '-' },
      {
        key: 'Memory',
        value: (
          <Box w='100%'>
            <Text fontSize='sm'>{bytes(v.used_memory)}{Number(v.maxmemory) > 0 ? ` of ${bytes(v.maxmemory)} (${v.memory_pct}%)` : ' (no limit)'}{v.maxmemory_policy ? `, policy ${v.maxmemory_policy}` : ''}</Text>
            {Number.isFinite(memPct) && <Progress value={memPct} size='sm' colorScheme={memPct >= 90 ? 'red' : memPct >= 75 ? 'orange' : 'green'} />}
          </Box>
        )
      },
      { key: 'Hit ratio', value: v.hit_ratio ? `${v.hit_ratio}%` : '-' },
      { key: 'Evictions', value: v.evicted_keys ?? '-' },
      { key: 'Clients', value: `${v.connected_clients ?? '-'}${v.max_connections ? ' of ' + v.max_connections : ''}` },
      { key: 'Ops/s', value: v.ops_per_sec ?? '-' }
    ]
    if (v.keys !== undefined) out.push({ key: 'Keys', value: v.keys })
    if (v.curr_items !== undefined) out.push({ key: 'Items', value: v.curr_items })
    if (v.rdb_last_bgsave_status !== undefined) {
      out.push({ key: 'Persistence', value: `RDB last save ${v.rdb_last_save || '-'} (${v.rdb_last_bgsave_status}, ${v.rdb_changes_since_last_save ?? 0} changes since), AOF ${v.aof_enabled === '1' ? `on (write ${v.aof_last_write_status})` : 'off'}` })
    }
    out.push({ key: 'Last check', value: monitor.checkedAt ? new Date(monitor.checkedAt).toLocaleString() : '-' })
    return out
  }, [monitor, values])

  if (!monitor) return null
  if (monitor.error) {
    return (<Text color='red.500'>The {monitor.product} check failed: {monitor.error}</Text>)
  }
  return (
    <Flex direction='column' gap={3} w='100%'>
      <TableType2 dataArray={rows} className={styles.table} />
      {monitor.findings?.length > 0 && (
        <Box>
          {monitor.findings.map((f) => (
            <Text key={f.key} color={f.severity === 'ERROR' ? 'red.500' : 'orange.500'}>{f.key}: {f.text}</Text>
          ))}
        </Box>
      )}
      {monitor.links?.length > 0 && (
        <Table size='sm'>
          <Thead><Tr><Th>Link</Th><Th>Host</Th><Th>Status</Th><Th>Offset lag</Th><Th>Lag (s)</Th></Tr></Thead>
          <Tbody>
            {monitor.links.map((l) => (
              <Tr key={`${l.role}-${l.host}-${l.port}`}>
                <Td>{l.role === 'master' ? 'to master' : 'replica'}</Td>
                <Td>{l.host}:{l.port}</Td>
                <Td color={l.status === 'up' || l.status === 'online' ? 'green.500' : 'red.500'}>{l.status}</Td>
                <Td>{l.offsetLag >= 0 ? bytes(l.offsetLag) : '-'}</Td>
                <Td>{l.lagSeconds >= 0 ? l.lagSeconds : '-'}</Td>
              </Tr>
            ))}
          </Tbody>
        </Table>
      )}
    </Flex>
  )
}

MonitorPanel.propTypes = {
  monitor: PropTypes.shape({
    product: PropTypes.string,
    flavor: PropTypes.string,
    version: PropTypes.string,
    role: PropTypes.string,
    values: PropTypes.object,
    links: PropTypes.array,
    findings: PropTypes.array,
    error: PropTypes.string,
    checkedAt: PropTypes.string
  })
}

export default MonitorPanel
