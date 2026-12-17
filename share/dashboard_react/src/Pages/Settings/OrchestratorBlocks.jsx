import {
  Badge,
  Flex,
  FormControl,
  FormLabel,
  Input,
  Modal,
  ModalBody,
  ModalCloseButton,
  ModalContent,
  ModalFooter,
  ModalHeader,
  ModalOverlay,
  Select,
  Stack,
  Text,
  Tooltip
} from '@chakra-ui/react'
import React, { useCallback, useEffect, useState } from 'react'
import RMButton from '../../components/RMButton'
import ConfirmModal from '../../components/Modals/ConfirmModal'
import parentStyles from '../../components/Modals/styles.module.scss'
import { globalClustersService } from '../../services/globalClustersService'
import { useTheme } from '../../ThemeProvider'
import { NAME_PATTERN, SettingField } from './ArchiveListSettings'

// The named orchestrators (ORCHESTRATOR_INTERFACE.md section 3): [orchestrator.<name>] blocks,
// each a type and the keys the flat configuration of that type uses, under the same names. A
// cluster's prov-orchestrator names a block or a type. A block of a configuration file is
// read-only; a block a cluster uses cannot be removed. Secrets go in and never come back.

const TYPE_HELP = {
  opensvc: 'An OpenSVC collector and cluster.',
  kube: 'A Kubernetes cluster.',
  onpremise: 'Hosts reached over SSH.',
  local: 'Processes on the monitor host.',
  slapos: 'SlapOS partitions.',
  proxmox: 'Proxmox VE hosts: the database services over SSH, the VM through the Proxmox API. Creating the VMs uses the delivered orchestrator-proxmox executable.',
  script: 'Your own executable: <script> <action> <kind> <host> <port> <cluster>, secrets in its environment, exit 3 when it leaves an action to replication-manager (the on-premise path over SSH).',
  openstack: 'An OpenStack project through the delivered orchestrator-openstack executable; exit 3 leaves an action to the on-premise path over SSH.'
}

function OrchestratorFormModal({ isOpen, closeModal, types, block, onSave }) {
  const { theme } = useTheme()
  const isEdit = !!block?.name
  const [name, setName] = useState(block?.name || '')
  const [type, setType] = useState(block?.type || 'onpremise')
  // a secret comes masked: the field starts empty (left empty, the secret is kept)
  const [values, setValues] = useState(Object.fromEntries(Object.entries(block?.keys || {})
    .map(([k, v]) => [k, (block?.secretsSet || []).includes(k) || v === '*****' ? '' : v])))
  const [error, setError] = useState('')
  const [isSaving, setIsSaving] = useState(false)
  const keys = types[type] || []

  const handleSave = async () => {
    setError('')
    if (!isEdit && !new RegExp(NAME_PATTERN).test(name)) {
      setError('Name: lowercase letters, digits, - and _ only')
      return
    }
    if (!isEdit && types[name]) {
      setError('Name: a type name is ambiguous, choose another one')
      return
    }
    const out = {}
    const unset = []
    keys.forEach((k) => {
      const v = values[k.key]
      if (v === '' || v === null || v === undefined) {
        if (isEdit && !k.secret && block.keys?.[k.key] !== '' && block.keys?.[k.key] !== undefined) unset.push(k.key)
        return
      }
      out[k.key] = String(v)
    })
    setIsSaving(true)
    const err = await onSave(isEdit ? block.name : name, { type, keys: out, unset })
    setIsSaving(false)
    if (err) setError(err)
  }

  return (
    <Modal isOpen={isOpen} onClose={closeModal} size='lg' scrollBehavior='inside'>
      <ModalOverlay />
      <ModalContent className={theme === 'light' ? parentStyles.modalLightContent : parentStyles.modalDarkContent}>
        <ModalHeader>{isEdit ? `Edit orchestrator ${block.name}` : 'Add an orchestrator'}</ModalHeader>
        <ModalCloseButton />
        <ModalBody>
          <Stack spacing='3'>
            {!isEdit && (
              <FormControl>
                <FormLabel fontSize='sm' mb='1'>Name</FormLabel>
                <Input size='sm' value={name} placeholder='infra1' onChange={(e) => setName(e.target.value.trim().toLowerCase())} />
              </FormControl>
            )}
            <FormControl>
              <FormLabel fontSize='sm' mb='1'>Type</FormLabel>
              <Select size='sm' value={type} onChange={(e) => setType(e.target.value)}>
                {Object.keys(types).sort().map((t) => <option key={t} value={t}>{t}</option>)}
              </Select>
              <Text fontSize='sm' opacity='0.7' mt='1'>{TYPE_HELP[type]}</Text>
            </FormControl>
            {keys.map((k) => (
              <FormControl key={k.key}>
                <FormLabel fontSize='sm' mb='1'>{k.key}</FormLabel>
                <SettingField st={{ name: k.key, type: ['secret', 'bool', 'int'].includes(k.type) ? k.type : 'string' }}
                  value={values[k.key] ?? (k.type === 'bool' ? undefined : '')}
                  onChange={(v) => setValues((prev) => ({ ...prev, [k.key]: v }))}
                  secretSet={(block?.secretsSet || []).includes(k.key)} />
                {k.default !== '' && <Text fontSize='xs' opacity='0.6'>default: {k.default}</Text>}
              </FormControl>
            ))}
            <Text fontSize='sm' opacity='0.7'>A key left empty takes its default. Secrets are encrypted with the local key and never shown again.</Text>
            {error && <Text color={theme === 'dark' ? 'red.300' : 'red.500'} fontSize='sm'>{error}</Text>}
          </Stack>
        </ModalBody>
        <ModalFooter gap='2'>
          <RMButton variant='outline' onClick={closeModal}>Cancel</RMButton>
          <RMButton colorScheme='blue' isLoading={isSaving} onClick={handleSave}>{isEdit ? 'Save' : 'Add'}</RMButton>
        </ModalFooter>
      </ModalContent>
    </Modal>
  )
}

function OrchestratorBlocks() {
  const { theme } = useTheme()
  const badgeVariant = theme === 'dark' ? 'solid' : 'subtle'
  const mutedColor = theme === 'dark' ? 'gray.400' : 'gray.500'
  const [list, setList] = useState({ orchestrators: [], types: {} })
  const [forbidden, setForbidden] = useState(false)
  const [error, setError] = useState('')
  const [editing, setEditing] = useState(null) // the block edited, {} to add one
  const [removeName, setRemoveName] = useState('')

  const fetchList = useCallback(async () => {
    try {
      const { data, status } = await globalClustersService.getOrchestrators()
      if (status === 403) {
        setForbidden(true)
        return
      }
      if (status >= 200 && status < 300 && data) {
        setList({ orchestrators: data.orchestrators || [], types: data.types || {} })
      } else {
        setError(typeof data === 'string' ? data : `Failed to list the orchestrators (status ${status})`)
      }
    } catch (e) {
      if (e?.response?.status === 403) {
        setForbidden(true)
        return
      }
      setError(e?.message || 'Failed to list the orchestrators')
    }
  }, [])

  useEffect(() => { fetchList() }, [fetchList])

  // returns the error, '' on success
  const call = async (fn) => {
    setError('')
    try {
      const { data, status } = await fn()
      if (status < 200 || status >= 300) {
        const msg = typeof data === 'string' ? data.trim() : `status ${status}`
        setError(msg)
        return msg
      }
      await fetchList()
      return ''
    } catch (e) {
      const msg = e?.response?.data || e?.message || 'Request failed'
      setError(String(msg))
      return String(msg)
    }
  }

  const save = async (name, spec) => {
    const err = await call(() => globalClustersService.putOrchestrator(name, spec))
    if (!err) setEditing(null)
    return err
  }

  if (forbidden) {
    return <Text as='span' color={mutedColor}>the global settings grant is needed</Text>
  }

  return (
    <Stack spacing='2' width='100%'>
      {list.orchestrators.length === 0 && <Text as='span' color={mutedColor}>no named orchestrator: each cluster uses its own flat settings</Text>}
      {list.orchestrators.map((b) => (
        <Flex key={b.name} align='center' gap='3' wrap='wrap'>
          <Text as='span' fontWeight='semibold'>{b.name}</Text>
          <Badge colorScheme='purple' variant={badgeVariant}>{b.type}</Badge>
          {b.immutable && (
            <Tooltip label='set in a configuration file: change it there' hasArrow>
              <Badge colorScheme='gray' variant={badgeVariant}>Config file</Badge>
            </Tooltip>
          )}
          <Text as='span' fontSize='sm' color={mutedColor}>
            {b.clusters?.length ? `used by ${b.clusters.join(', ')}` : 'not used'}
          </Text>
          <RMButton size='sm' variant='outline' isDisabled={b.immutable} onClick={() => setEditing(b)}>Edit</RMButton>
          <RMButton size='sm' variant='outline' isDisabled={b.immutable || b.clusters?.length > 0} onClick={() => setRemoveName(b.name)}>Remove</RMButton>
        </Flex>
      ))}
      <Flex gap='2' align='center'>
        <RMButton size='sm' onClick={() => setEditing({})}>Add an orchestrator</RMButton>
      </Flex>
      {error && <Text color={theme === 'dark' ? 'red.300' : 'red.500'} fontSize='sm'>{error}</Text>}
      {editing && (
        <OrchestratorFormModal isOpen={!!editing} closeModal={() => setEditing(null)} types={list.types}
          block={editing.name ? editing : null} onSave={save} />
      )}
      {removeName && (
        <ConfirmModal isOpen={!!removeName} closeModal={() => setRemoveName('')}
          title={`Remove the orchestrator ${removeName}?`}
          onConfirmClick={() => { call(() => globalClustersService.removeOrchestrator(removeName)); setRemoveName('') }} />
      )}
    </Stack>
  )
}

export default OrchestratorBlocks
