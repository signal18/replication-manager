import { Alert, AlertIcon, Badge, Box, Code, HStack, Spinner, Table, Tbody, Td, Text, Th, Thead, Tr, VStack } from '@chakra-ui/react'
import React, { useCallback, useEffect, useState } from 'react'
import PropTypes from 'prop-types'
import { useSelector } from 'react-redux'
import { clusterService } from '../../../../services/clusterService'
import AccordionComponent from '../../../../components/AccordionComponent'

// The app's configurator (GET apps/{app}/configurator): the configurator type its monitor declares
// (app-monitor-mode, in App Overview), the cluster's moduleset of that type and its copy, the tags of
// the type that selected a ruleset, the plan it is sized from and the values used, the tokens, and
// the files its start command writes, rendered now, read-only.
function Configurator({ clusterName, appId, monitorMode }) {
  const baseURL = useSelector((state) => state.auth.baseURL)
  const [view, setView] = useState(null)
  const [error, setError] = useState('')
  const [loading, setLoading] = useState(false)

  const load = useCallback(() => {
    setLoading(true)
    clusterService
      .getAppService(clusterName, 'configurator', appId, baseURL)
      .then((res) => {
        setView(res.data)
        setError('')
      })
      .catch((err) => setError(err?.response?.data || err.message))
      .finally(() => setLoading(false))
  }, [clusterName, appId, baseURL])

  // reloaded when the monitor mode changes in App Overview (the app's config is polled)
  useEffect(() => {
    load()
  }, [load, monitorMode])

  if (loading && !view) {
    return <Spinner />
  }
  if (error) {
    return (
      <Alert status='error'>
        <AlertIcon />
        {String(error)}
      </Alert>
    )
  }
  if (!view) {
    return null
  }
  if (!view.type) {
    return (
      <Alert status='info'>
        <AlertIcon />
        The monitor of this app (app-monitor-mode, in App Overview) declares no configurator type: its configuration files come from its image and template only.
      </Alert>
    )
  }
  const tokens = Object.entries(view.tokens || {}).sort(([a], [b]) => a.localeCompare(b))
  return (
    <VStack align='stretch' spacing={4} width='100%'>
      <HStack spacing={3} wrap='wrap'>
        <Text fontWeight='bold'>Type</Text>
        <Badge colorScheme='blue'>{view.type}</Badge>
        <Text fontWeight='bold'>Moduleset</Text>
        <Badge colorScheme={view.source === 'pull' ? 'green' : 'gray'}>
          {view.moduleset} {view.source === 'pull' ? 'pull copy (back office)' : view.source || 'none'}
        </Badge>
        <Text fontWeight='bold'>Files</Text>
        <Badge title={view.singleFile ? 'the product reads no include: each tag is merged into its configuration file' : 'one file per tag'}>
          {view.singleFile ? 'one file, tags merged' : 'fragments'}
        </Badge>
        <Text fontWeight='bold'>Tags</Text>
        {(view.tags || []).length === 0 ? <Text>none applied</Text> : (view.tags || []).map((tag) => <Badge key={tag} colorScheme='purple'>{tag}</Badge>)}
        <Text fontWeight='bold'>Sized from</Text>
        <Badge>{view.plan === 'database' ? 'the database plan' : 'the app plan'}</Badge>
        <Text>
          {view.memoryMb} MB, {view.cores} cores{view.iops ? `, ${view.iops} IOPS` : ''}
        </Text>
      </HStack>
      {view.error && (
        <Alert status='error'>
          <AlertIcon />
          {view.error}
        </Alert>
      )}
      <AccordionComponent
        heading={`Plan values (${tokens.length})`}
        body={
          <Table size='sm'>
            <Thead>
              <Tr>
                <Th>Token</Th>
                <Th>Value</Th>
              </Tr>
            </Thead>
            <Tbody>
              {tokens.map(([k, v]) => (
                <Tr key={k}>
                  <Td>{k}</Td>
                  <Td>{v}</Td>
                </Tr>
              ))}
            </Tbody>
          </Table>
        }
      />
      {(view.files || []).map((f) => (
        <AccordionComponent
          key={f.path}
          heading={f.path}
          body={
            <Box overflowX='auto'>
              <Code whiteSpace='pre' display='block' p={2}>
                {f.content}
              </Code>
            </Box>
          }
        />
      ))}
    </VStack>
  )
}

Configurator.propTypes = {
  clusterName: PropTypes.string.isRequired,
  appId: PropTypes.string.isRequired,
  monitorMode: PropTypes.string
}

export default Configurator
