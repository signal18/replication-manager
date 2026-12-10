import { Box, Flex, Table, Tbody, Td, Text, Th, Thead, Tr } from '@chakra-ui/react'
import { createColumnHelper } from '@tanstack/react-table'
import DataGrid, { numericSort } from '../../../../components/DataGrid'
import { statusBadge } from '../../../Dashboard/components/DBServers/RowCells'
import PropTypes from 'prop-types'
import { supportText } from '../../../../utility/releaseSupport'
import { useMemo } from 'react'
import TableType2 from '../../../../components/TableType2'
import styles from './styles.module.scss'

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

const columnHelper = createColumnHelper()

// The monitor panel of an app watched by a product monitor plugin (app-monitor-mode redis,
// elasticsearch, clickhouse, rustfs...): its product, its one-word status, and what the plugin read
// at its last check as key/values, the same for every product (the database Status tab's grid:
// search, sort, numbers as numbers), never a screen per product. Read only.
function MonitorPanel({ monitor }) {
  const values = useMemo(() => monitor?.values || {}, [monitor])
  const rows = useMemo(() => {
    if (!monitor) return []
    return [
      { key: 'Product', value: `${monitor.flavor || monitor.product}${monitor.version ? ' ' + monitor.version : ''}` },
      { key: 'Status', value: monitor.status ? statusBadge(monitor.status, monitor.statusLevel) : '-' },
      { key: 'Role', value: monitor.role || '-' },
      { key: 'Release', value: supportText(monitor.support) || 'no release information for this product' },
      { key: 'Last check', value: monitor.checkedAt ? new Date(monitor.checkedAt).toLocaleString() : '-' }
    ]
  }, [monitor])
  const valueRows = useMemo(
    () =>
      Object.keys(values)
        .sort()
        .map((k) => ({ variableName: k, value: /bytes$|_memory$|^maxmemory$/.test(k) && bytes(values[k]) ? `${values[k]} (${bytes(values[k])})` : values[k] })),
    [values]
  )
  const columns = useMemo(
    () => [
      columnHelper.accessor((row) => row.variableName, { id: 'status', header: 'Key', width: '50%' }),
      columnHelper.accessor((row) => row.value, { id: 'value', header: 'Value', sortingFn: numericSort })
    ],
    []
  )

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
      {valueRows.length > 0 && <DataGrid heading='Status' data={valueRows} columns={columns} storageKey='appMonitorStatusColumns' />}
    </Flex>
  )
}

MonitorPanel.propTypes = {
  monitor: PropTypes.shape({
    product: PropTypes.string,
    flavor: PropTypes.string,
    version: PropTypes.string,
    role: PropTypes.string,
    status: PropTypes.string,
    statusLevel: PropTypes.string,
    values: PropTypes.object,
    links: PropTypes.array,
    findings: PropTypes.array,
    error: PropTypes.string,
    checkedAt: PropTypes.string
  })
}

export default MonitorPanel
