import { Alert, AlertDescription, AlertIcon, Badge, Box, Button, Code, HStack, Table, Tbody, Td, Text, Th, Thead, Tr, VStack } from '@chakra-ui/react'
import { useCallback, useState } from 'react'
import { useSelector } from 'react-redux'
import PropTypes from 'prop-types'
import { settingsService } from '../../../../services/settingsService'
import ConfirmModal from '../../../../components/Modals/ConfirmModal'

// The app's configuration against its template (APP_CONFIG_SECTION.md): the template and the
// version the app was rendered from, the keys the operator set on purpose (kept by a reset), the
// drift (APPERR019) with its preview and its apply (the reset, overrides kept, then the refresh of
// the service).
const shortVersion = (v) => (v || '').replace(/^sha256:/, '').slice(0, 12)

function TemplateConfig({ clusterName, appId, appConfig, templateDrift }) {
  const baseURL = useSelector((state) => state.auth?.baseURL || '')
  const [preview, setPreview] = useState(null)
  const [result, setResult] = useState(null)
  const [error, setError] = useState('')
  const [busy, setBusy] = useState(false)
  const [confirmApply, setConfirmApply] = useState(false)
  const template = appConfig?.provAppTemplate || ''
  const overrides = appConfig?.provAppTemplateOverrides || []

  const runPreview = useCallback(async () => {
    setBusy(true)
    setError('')
    try {
      const { data } = await settingsService.previewResetAppTemplateImpact(clusterName, appId, template, false, baseURL)
      setPreview(data)
    } catch (e) {
      setError(e?.response?.data || e.message)
    }
    setBusy(false)
  }, [clusterName, appId, template, baseURL])

  const runApply = useCallback(async () => {
    setConfirmApply(false)
    setBusy(true)
    setError('')
    try {
      const { data } = await settingsService.applyAppTemplate(clusterName, appId, baseURL)
      setResult(data)
    } catch (e) {
      setResult(e?.response?.data || null)
      setError(e?.response?.data?.error || e.message)
    }
    setBusy(false)
  }, [clusterName, appId, baseURL])

  const clearOverride = useCallback(async (key) => {
    setError('')
    try {
      await settingsService.clearAppTemplateOverride(clusterName, appId, key, baseURL)
    } catch (e) {
      setError(e?.response?.data || e.message)
    }
  }, [clusterName, appId, baseURL])

  if (!template) {
    return <Text>This app has no template: its settings are its own.</Text>
  }

  return (
    <VStack align='stretch' spacing={3}>
      <HStack>
        <Text fontWeight='bold'>Template</Text>
        <Code>{template}</Code>
        <Text fontWeight='bold'>version</Text>
        <Code title={appConfig?.provAppTemplateVersion}>{shortVersion(appConfig?.provAppTemplateVersion) || 'not recorded yet'}</Code>
      </HStack>
      {templateDrift ? (
        <Alert status='warning'>
          <AlertIcon />
          <AlertDescription>Drift: {templateDrift}</AlertDescription>
        </Alert>
      ) : (
        <Text fontSize='sm'>The app matches its template's version.</Text>
      )}
      <Box>
        <Text fontWeight='bold'>Overrides (kept by a reset from the template)</Text>
        {overrides.length === 0 ? (
          <Text fontSize='sm'>None: a reset takes every template-owned value from the template.</Text>
        ) : (
          <HStack wrap='wrap'>
            {overrides.map((k) => (
              <HStack key={k} spacing={1}>
                <Badge colorScheme='purple'>{k}</Badge>
                <Button size='xs' variant='ghost' onClick={() => clearOverride(k)}>clear</Button>
              </HStack>
            ))}
          </HStack>
        )}
      </Box>
      <HStack>
        <Button size='sm' onClick={runPreview} isLoading={busy}>Preview template vs app</Button>
        <Button size='sm' colorScheme='orange' onClick={() => setConfirmApply(true)} isDisabled={busy}>Apply template</Button>
      </HStack>
      {error && <Text color='red.500' fontSize='sm'>{String(error)}</Text>}
      {preview && (
        <Table size='sm'>
          <Thead>
            <Tr><Th>Setting</Th><Th>App</Th><Th>Template</Th><Th>After a reset</Th></Tr>
          </Thead>
          <Tbody>
            {(preview.changes || []).filter((c) => c.field !== 'Deployment').map((c) => (
              <Tr key={c.key || c.field}>
                <Td>{c.key || c.field}</Td>
                <Td>{c.old}</Td>
                <Td>{c.new}</Td>
                <Td>{c.override ? <Badge colorScheme='purple'>override kept</Badge> : 'template'}</Td>
              </Tr>
            ))}
            {(preview.changes || []).some((c) => c.field === 'Deployment') && (
              <Tr><Td>deployment</Td><Td colSpan={3}>routes, paths, volumes or variables differ: they take the template's, the overridden variables kept</Td></Tr>
            )}
            {(preview.changes || []).length === 0 && (
              <Tr><Td colSpan={4}>No change: the app is its template's rendering.</Td></Tr>
            )}
          </Tbody>
        </Table>
      )}
      {result?.done && (
        <Box fontSize='sm'>
          {result.done.map((d) => <Text key={d}>done: {d}</Text>)}
        </Box>
      )}
      <ConfirmModal
        isOpen={confirmApply}
        closeModal={() => setConfirmApply(false)}
        onConfirmClick={runApply}
        title='Apply the template'
        body={`Apply template ${template} to this app? Its template-owned settings take the template's values (the overrides are kept), then the service definition and its config maps are refreshed; nothing is restarted.`}
      />
    </VStack>
  )
}

TemplateConfig.propTypes = {
  clusterName: PropTypes.string,
  appId: PropTypes.string,
  appConfig: PropTypes.object,
  templateDrift: PropTypes.string
}

export default TemplateConfig
