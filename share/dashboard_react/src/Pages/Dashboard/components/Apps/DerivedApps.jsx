import { Badge, Box, Code, Table, Tbody, Td, Text, Th, Thead, Tooltip, Tr } from '@chakra-ui/react'
import { useEffect, useState } from 'react'
import { useSelector } from 'react-redux'
import PropTypes from 'prop-types'
import { clusterService } from '../../../../services/clusterService'

// The cluster's database servers and proxies as apps (APP_CONFIG_SECTION.md, derived apps): the
// implicit template, the monitor, the plan in the app's model (size, units reserved and consumed
// from the ledger), what each inherits from the cluster and what it overrides. Read-only: they are
// derived from the cluster's config, never written, and keep their own monitors and actions on the
// servers and proxies pages.
const fmtUnits = (v) => (typeof v === 'number' ? (Math.round(v * 100) / 100).toString() : '')

function DerivedApps({ clusterName }) {
  const baseURL = useSelector((state) => state.auth?.baseURL || '')
  const clusterApps = useSelector((state) => state.cluster.clusterApps)
  const [derived, setDerived] = useState([])

  useEffect(() => {
    if (!clusterName) return
    let live = true
    clusterService
      .getClusterDerivedApps(clusterName, baseURL)
      .then(({ data }) => live && setDerived(Array.isArray(data) ? data : []))
      .catch(() => live && setDerived([]))
    return () => {
      live = false
    }
    // refreshed with the app list
  }, [clusterName, baseURL, clusterApps])

  if (derived.length === 0) return null

  return (
    <Box mt={4}>
      <Text fontWeight='bold' mb={2}>
        Members as apps <Badge ml={2}>derived from cluster config, read-only</Badge>
      </Text>
      <Table size='sm'>
        <Thead>
          <Tr>
            <Th>Name</Th>
            <Th>Kind</Th>
            <Th>Template</Th>
            <Th>Monitor</Th>
            <Th>State</Th>
            <Th>Plan</Th>
            <Th>Units</Th>
            <Th>Inherits</Th>
            <Th>Overrides</Th>
          </Tr>
        </Thead>
        <Tbody>
          {derived.map((d) => (
            <Tr key={`${d.kind}-${d.id}`}>
              <Td>{d.name}</Td>
              <Td>{d.kind}</Td>
              <Td><Code>{d.provAppTemplate}</Code></Td>
              <Td>{d.appMonitorMode}</Td>
              <Td>{d.state}</Td>
              <Td>
                <Tooltip label={d.plan?.source}>
                  <Text>{d.plan?.provAppCpuCores} cores, {d.plan?.provAppMemory} MB, {d.plan?.provAppDiskSize} GB</Text>
                </Tooltip>
              </Td>
              <Td>
                {fmtUnits(d.plan?.planned)} {d.plan?.unit} planned
                {d.plan?.consumedSeen ? `, ${fmtUnits(d.plan?.consumed)} consumed` : ''}
              </Td>
              <Td>
                <Tooltip label={(d.inherits || []).map((s) => `${s.key} = ${s.value}`).join('\n')}>
                  <Text>{(d.inherits || []).length} cluster defaults</Text>
                </Tooltip>
              </Td>
              <Td>
                {(d.overrides || []).length === 0
                  ? 'none'
                  : d.overrides.map((s) => (
                      <Tooltip key={s.key} label={`cluster default: ${s.default || '(empty)'}`}>
                        <Badge colorScheme='purple' mr={1}>{s.key} = {s.value}</Badge>
                      </Tooltip>
                    ))}
              </Td>
            </Tr>
          ))}
        </Tbody>
      </Table>
    </Box>
  )
}

DerivedApps.propTypes = {
  clusterName: PropTypes.string
}

export default DerivedApps
