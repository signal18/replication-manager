import {
  Box,
  FormControl,
  FormHelperText,
  FormLabel,
  Input,
  Modal,
  ModalBody,
  ModalCloseButton,
  ModalContent,
  ModalFooter,
  ModalHeader,
  ModalOverlay,
  NumberInput,
  NumberInputField,
  Select,
  Stack,
  Text
} from '@chakra-ui/react'
import React, { useEffect, useState } from 'react'
import { useDispatch, useSelector } from 'react-redux'
import RMButton from '../RMButton'
import { useTheme } from '../../ThemeProvider'
import parentStyles from './styles.module.scss'
import { clusterService } from '../../services/clusterService'
import { createChildCluster, selectClusterS3Providers } from '../../redux/clusterSlice'

// Staging (#1988) or child (#1997) cluster of a cluster, kind staging or child. A
// staging cluster detaches a replica for the dev team; a child keeps replicating live,
// to test a migration (another release) under the parent's writes.
// The plan (confirm false) is asked first and
// shown: what will be created, or why it is refused (no logical backup on the parent
// first). Name, image and database count are optional: empty means the parent's.
// Changing a field drops the plan: Create needs a Check of what will be sent.
// A child can take another topology (#2012): columnstore makes a ColumnStore child, its
// tables converted at the seed, with the ColumnStore image and one database (the UM).
// Analytic makes an analytic child: the chosen tables made at the seed by a destination plugin,
// which feeds them from the parent's binlog.

function CreateStagingModal({ selectedCluster, kind = 'staging', isOpen, closeModal }) {
  const dispatch = useDispatch()
  const { theme } = useTheme()
  const parent = selectedCluster?.name
  const [name, setName] = useState('')
  const [dbImage, setDbImage] = useState(selectedCluster?.config?.provDbDockerImg || '')
  const [dbCount, setDbCount] = useState(kind === 'staging' ? 3 : 2)
  // DBU of each database, 0 = the parent's; the plan raises an analytic child to 4, a ColumnStore one to 2
  const [dbu, setDbu] = useState(0)
  const [topology, setTopology] = useState('')
  const [destination, setDestination] = useState('')
  const [tables, setTables] = useState('')
  // the parent's S3 provider copied as the child's S3 engine backend (prov-db-s3-provider, s3 tag)
  const [s3Provider, setS3Provider] = useState('')
  const loadedS3Providers = useSelector(selectClusterS3Providers)
  const s3Providers = selectedCluster?.clusterS3Providers || loadedS3Providers
  // the choice 'analytic' is a child of the usual topology with a destination plugin (CDC_CORE.md);
  // the plan gives the image of the plugin's manifest
  const analytic = topology === 'analytic'
  const request = () => ({ name, dbImage, dbCount: Number(dbCount) || 0, dbu: Number(dbu) || 0, topology: analytic ? '' : topology, destination: analytic ? destination : '', tables: analytic ? tables : '', s3Provider: kind === 'child' ? s3Provider : '' })
  const changeTopology = (t) => {
    setTopology(t)
    setPlan(null)
    if (t === 'columnstore') {
      setDbImage('signal18/mariadb-columnstore:11.8')
      setDbCount(1)
    } else if (t === 'analytic') {
      setDbImage('')
      setDbCount(1)
    } else {
      setDbImage(selectedCluster?.config?.provDbDockerImg || '')
      setDbCount(2)
    }
  }
  const [plan, setPlan] = useState(null)
  const [refusal, setRefusal] = useState('')
  const [loading, setLoading] = useState(false)

  const askPlan = async () => {
    setLoading(true)
    setPlan(null)
    setRefusal('')
    try {
      const { data, status } = await clusterService.createChildCluster(parent, kind, { ...request(), confirm: false })
      if (status === 200) {
        setPlan(data)
      } else {
        setRefusal(typeof data === 'string' && data.trim() ? data.trim() : `HTTP ${status}`)
      }
    } catch (e) {
      setRefusal(e?.message || String(e))
    }
    setLoading(false)
  }

  useEffect(() => {
    if (isOpen && parent) {
      askPlan()
    }
  }, [isOpen, parent])

  const create = () => {
    dispatch(createChildCluster({ clusterName: parent, kind, ...request() }))
    closeModal()
  }

  return (
    <Modal isOpen={isOpen} size={'lg'} onClose={closeModal}>
      <ModalOverlay />
      <ModalContent className={theme === 'light' ? parentStyles.modalLightContent : parentStyles.modalDarkContent}>
        <ModalHeader>{`New ${kind} cluster of ${parent}`}</ModalHeader>
        <ModalCloseButton />
        <ModalBody>
          <Stack spacing={3}>
            <FormControl>
              <FormLabel fontSize='sm'>Name</FormLabel>
              <Input id='staging-name' size='sm' value={name} placeholder={`${parent}-${kind}`} onChange={(e) => { setName(e.target.value); setPlan(null) }} />
            </FormControl>
            {kind === 'child' && (
              <FormControl>
                <FormLabel fontSize='sm'>Topology</FormLabel>
                <Select id='child-topology' size='sm' value={topology} onChange={(e) => changeTopology(e.target.value)}>
                  <option value=''>Same as a usual child</option>
                  <option value='columnstore'>ColumnStore (tables converted at the seed)</option>
                  <option value='analytic'>Analytic copies (chosen tables made by a destination plugin)</option>
                </Select>
              </FormControl>
            )}
            {kind === 'child' && analytic && (
              <>
                <FormControl>
                  <FormLabel fontSize='sm'>Destination plugin (replplugin-&lt;name&gt;)</FormLabel>
                  <Input id='child-destination' size='sm' value={destination} placeholder='duckdb' list='child-destinations' onChange={(e) => { setDestination(e.target.value); setPlan(null) }} />
                  <datalist id='child-destinations'>
                    <option value='duckdb'>DuckDB: columnar copies in MariaDB's DuckDB engine, image ghcr.io/mariadb/duckdb at the parent's release, 1 database</option>
                    <option value='innodb'>InnoDB: copies and denormalized tables kept InnoDB</option>
                  </datalist>
                  <FormHelperText fontSize='xs'>duckdb: a DuckDB analytic child (enterprise plugin). The plan below says whether the plugin is installed and granted.</FormHelperText>
                </FormControl>
                <FormControl>
                  <FormLabel fontSize='sm'>Tables (schema.table or schema.*, comma separated)</FormLabel>
                  <Input id='child-tables' size='sm' value={tables} placeholder='shop.orders, shop.*' onChange={(e) => { setTables(e.target.value); setPlan(null) }} />
                </FormControl>
              </>
            )}
            {kind === 'child' && (
              <FormControl>
                <FormLabel fontSize='sm'>S3 engine provider (an S3 provider of the parent)</FormLabel>
                <Select id='child-s3-provider' size='sm' value={s3Provider} onChange={(e) => { setS3Provider(e.target.value); setPlan(null) }}>
                  <option value=''>none</option>
                  {s3Providers.map((p) => (
                    <option key={p.name} value={p.name}>{p.name}{p.bucket ? ` (${p.bucket})` : ' (no bucket)'}</option>
                  ))}
                </Select>
                <FormHelperText fontSize='xs'>Copied into the child and set as the backend of its MariaDB S3 engine (s3 tag added). Required by a destination that writes S3 tables.</FormHelperText>
              </FormControl>
            )}
            <FormControl>
              <FormLabel fontSize='sm'>Database image (empty: the parent's)</FormLabel>
              <Input id='staging-db-image' size='sm' value={dbImage} onChange={(e) => { setDbImage(e.target.value); setPlan(null) }} />
            </FormControl>
            <FormControl>
              <FormLabel fontSize='sm'>Databases</FormLabel>
              <NumberInput id='staging-db-count' size='sm' min={1} max={5} value={dbCount} onChange={(v) => { setDbCount(v); setPlan(null) }} maxW='120px'>
                <NumberInputField />
              </NumberInput>
            </FormControl>
            <FormControl>
              <FormLabel fontSize='sm'>DBU per database (0: the parent's; an analytic child has at least 4)</FormLabel>
              <NumberInput id='staging-dbu' size='sm' min={0} max={64} value={dbu} onChange={(v) => { setDbu(v); setPlan(null) }} maxW='120px'>
                <NumberInputField />
              </NumberInput>
            </FormControl>
            <Box fontSize='sm'>
              {loading && <Text>Checking…</Text>}
              {refusal && <Text color='red.500'>Refused: {refusal}</Text>}
              {plan && (
                <Stack spacing={1}>
                  <Text>
                    <b>{plan.name}</b> on {plan.orchestrator}{plan.topology ? `, topology ${plan.topology}` : ''}{plan.destination ? `, ${plan.destination} copies of ${plan.tables}` : ''}: {plan.dbCount} × {plan.dbImage}, {plan.dbuPerNode} DBU per node, proxy{' '}
                    {plan.proxy || 'none'}
                  </Text>
                  <Text>
                    GTID domain {plan.domain}. Its master replicates from {plan.parent} through the channel{' '}
                    {plan.sourceName ? `'${plan.sourceName}'` : 'default'} (the parent's), its own replicas through '{plan.ownSourceName}'. The
                    parent's monitoring and replication accounts and {plan.backupLogicalType} backups.
                  </Text>
                  <Text>
                    Seeded from {plan.backup}, data only: it keeps its own system tables and release.
                    {kind === 'staging' ? ' One replica is then detached as the staging server.' : ' Every node keeps replicating from the parent.'}
                  </Text>
                  {(plan.notes || []).map((n) => (
                    <Text key={n} color='orange.500'>
                      {n}
                    </Text>
                  ))}
                </Stack>
              )}
            </Box>
          </Stack>
        </ModalBody>
        <ModalFooter gap={3} margin='auto'>
          <RMButton colorScheme='blue' size='medium' variant='outline' onClick={askPlan}>
            Check
          </RMButton>
          <RMButton size='medium' onClick={create} isDisabled={!plan || loading}>
            Create
          </RMButton>
        </ModalFooter>
      </ModalContent>
    </Modal>
  )
}

export default CreateStagingModal
