import {
  Box,
  Checkbox,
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
  Radio,
  RadioGroup,
  Stack,
  Text,
  Textarea
} from '@chakra-ui/react'
import React, { useEffect, useRef, useState } from 'react'
import { useDispatch, useSelector } from 'react-redux'
import RMButton from '../RMButton'
import { useTheme } from '../../ThemeProvider'
import parentStyles from './styles.module.scss'
import { clusterService } from '../../services/clusterService'
import { createChildCluster, logicalBackup, selectClusterS3Providers } from '../../redux/clusterSlice'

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

// The kinds of child, by replication plugin type, come from the back end with each plan
// (plan.childTypes: value = the replication plugin, label = its manifest's, help, cdc, topology,
// staging, enabled, reason), a refused plan included: a kind whose plugin is not on this instance,
// or that the plan does not grant, stays listed, disabled, with its reason. A kind is a replication
// plugin type, never a storage engine: the engine is chosen per index. Before the first plan
// answers, only the native kind is offered.
const NATIVE_KIND = { value: 'repl-mariadb-mariadb-native', label: 'Native', help: 'Replicates live from the parent\'s master.', enabled: true, staging: true }

// an index of index mode, as the child's replication-plugin-index holds it (the config's keys); its
// engine is a MariaDB engine, the plugin that writes it chosen by the back end (never picked here),
// partitioning an option of a row-store engine (CDC_CORE.md)
const newIndex = () => ({ name: '', sql: '', slaveSchema: '', slaveTable: '', targetEngine: '', partitioned: false, partitionColumn: '', partitionPeriod: '' })

function CreateStagingModal({ selectedCluster, kind: initialKind = 'child', canStage = true, isOpen, closeModal }) {
  // the replication plugin type of the child, and the staging option of the Native type
  const [childType, setChildType] = useState(NATIVE_KIND.value)
  const [staging, setStaging] = useState(initialKind === 'staging')
  const [childTypes, setChildTypes] = useState([NATIVE_KIND])
  const typeOf = (v) => childTypes.find((k) => k.value === v)
  const nativeValue = (childTypes.find((k) => k.staging) || NATIVE_KIND).value
  const stagingType = !!typeOf(childType)?.staging
  const kind = stagingType && staging ? 'staging' : 'child'
  const cdcType = !!typeOf(childType)?.cdc
  const topology = typeOf(childType)?.topology || (cdcType ? 'analytic' : '')
  const destination = cdcType ? childType : ''
  // a CDC child copies tables as they are (table mode) or fills named denormalized indexes
  const [mode, setMode] = useState('table')
  const [indexes, setIndexes] = useState([newIndex()])
  const setIndex = (i, field, value) => {
    setIndexes(indexes.map((x, n) => (n === i ? { ...x, [field]: value } : x)))
    setPlan(null)
  }
  // the engines of the MariaDB child, from the back end (InnoDB, Aria, TidesDB, RocksDB, ColumnStore, DuckDB, S3,
  // packed Aria), each enabled or with its reason
  const enginesOf = () => typeOf(childType)?.engines || []
  const engineValueOf = (x) =>
    x.engine || enginesOf().find((e) => e.targetEngine.toLowerCase() === (x.targetEngine || 'InnoDB').toLowerCase())?.value || ''
  const engineOf = (x) => enginesOf().find((k) => k.value === engineValueOf(x))
  const setEngine = (i, value) => {
    const e = enginesOf().find((k) => k.value === value)
    setIndexes(
      indexes.map((x, n) =>
        n === i
          ? e?.partitionable
            ? { ...x, engine: value, targetEngine: e.targetEngine }
            : { ...x, engine: value, targetEngine: e ? e.targetEngine : '', partitioned: false, partitionColumn: '', partitionPeriod: '' }
          : x
      )
    )
    setPlan(null)
  }
  // the request's index: the config's keys only, the partition keys when the option is on
  const indexRequest = (x) => ({
    name: x.name,
    sql: x.sql,
    slaveSchema: x.slaveSchema,
    slaveTable: x.slaveTable,
    targetEngine: x.targetEngine,
    partitionColumn: x.partitioned ? x.partitionColumn : '',
    partitionPeriod: x.partitioned ? x.partitionPeriod : ''
  })
  const dispatch = useDispatch()
  const { theme } = useTheme()
  const parent = selectedCluster?.name
  const [name, setName] = useState('')
  const [dbImage, setDbImage] = useState(selectedCluster?.config?.provDbDockerImg || '')
  const [dbCount, setDbCount] = useState(initialKind === 'staging' ? 3 : 2)
  // DBU of each database, 0 = the parent's; the plan raises an analytic child to 4, a ColumnStore one to 2
  const [dbu, setDbu] = useState(0)
  const [tables, setTables] = useState('')
  // the parent's S3 provider copied as the child's S3 engine backend (prov-db-s3-provider, s3 tag)
  const [s3Provider, setS3Provider] = useState('')
  const loadedS3Providers = useSelector(selectClusterS3Providers)
  const s3Providers = selectedCluster?.clusterS3Providers || loadedS3Providers
  // the choice 'analytic' is a child of the usual topology with a destination plugin (CDC_CORE.md);
  // the plan gives the image of the plugin's manifest
  const analytic = topology === 'analytic'
  const request = () => ({
    name,
    dbImage,
    dbCount: Number(dbCount) || 0,
    dbu: Number(dbu) || 0,
    topology: analytic ? '' : topology,
    destination: analytic ? destination : '',
    tables: analytic && mode === 'table' ? tables : '',
    mode: analytic ? mode : '',
    indexes: analytic && mode === 'index' ? indexes.map(indexRequest) : [],
    s3Provider: kind === 'child' ? s3Provider : ''
  })
  const changeType = (t, stage = staging) => {
    setChildType(t)
    setPlan(null)
    if (typeOf(t)?.topology === 'columnstore') {
      setDbImage('signal18/mariadb-columnstore:11.8')
      setDbCount(1)
    } else if (typeOf(t)?.cdc) {
      setDbImage('')
      setDbCount(1)
    } else {
      setDbImage(selectedCluster?.config?.provDbDockerImg || '')
      setDbCount(stage ? 3 : 2)
    }
  }
  const [plan, setPlan] = useState(null)
  const [refusal, setRefusal] = useState('')
  // the way past a refusal ({kind, label, help, serverId, setting, immutable}) and the notes of the
  // plan computed before it, so the form shows its options while refused
  const [refusalAction, setRefusalAction] = useState(null)
  const [refusedNotes, setRefusedNotes] = useState([])
  const [loading, setLoading] = useState(false)
  // a logical backup taken from the refusal: the plan is asked again until it is done
  const [backupStarted, setBackupStarted] = useState(null)
  const backupTimer = useRef(null)

  const askPlan = async () => {
    setLoading(true)
    setPlan(null)
    setRefusal('')
    setRefusalAction(null)
    setRefusedNotes([])
    let action = null
    try {
      const { data, status } = await clusterService.createChildCluster(parent, kind, { ...request(), confirm: false })
      const kinds = data?.childTypes
      if (Array.isArray(kinds) && kinds.length > 0) {
        setChildTypes(kinds)
        // the kinds are the back end's: a value it does not list falls back to its native kind
        if (!kinds.find((k) => k.value === childType)) {
          setChildType((kinds.find((k) => k.staging) || kinds[0]).value)
        }
      }
      if (status === 200) {
        setPlan(data)
      } else {
        // a refused plan: {refusal, childTypes, action, plan}
        const why = typeof data === 'string' ? data : data?.refusal
        setRefusal(why && why.trim() ? why.trim() : `HTTP ${status}`)
        action = data?.action || null
        setRefusalAction(action)
        setRefusedNotes(data?.plan?.notes || [])
      }
    } catch (e) {
      setRefusal(e?.message || String(e))
    }
    setLoading(false)
    return action
  }

  // Take a logical backup now: the parent's backup server's backup-logical action, then the plan
  // asked again every 20 s until the refusal is no longer the missing backup (30 min at most)
  const takeBackup = (serverId) => {
    dispatch(logicalBackup({ clusterName: parent, serverId }))
    const started = Date.now()
    setBackupStarted(started)
    clearInterval(backupTimer.current)
    backupTimer.current = setInterval(async () => {
      const a = await askPlan()
      if (a?.kind !== 'logical-backup' || Date.now() - started > 30 * 60 * 1000) {
        clearInterval(backupTimer.current)
        setBackupStarted(null)
      }
    }, 20000)
  }
  useEffect(() => () => clearInterval(backupTimer.current), [])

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
        <ModalHeader>{`New child cluster of ${parent}`}</ModalHeader>
        <ModalCloseButton />
        <ModalBody>
          <Stack spacing={3}>
            <FormControl>
              <FormLabel fontSize='sm'>Name</FormLabel>
              <Input id='staging-name' size='sm' value={name} placeholder={`${parent}-${kind}`} onChange={(e) => { setName(e.target.value); setPlan(null) }} />
            </FormControl>
            <FormControl>
              <FormLabel fontSize='sm'>Replication type</FormLabel>
              <Select id='child-type' size='sm' value={childType} onChange={(e) => changeType(e.target.value)}>
                {childTypes.map((k) => (
                  <option key={k.value} value={k.value} disabled={!k.enabled}>
                    {k.label}{k.enabled ? '' : ` (${k.reason})`}
                  </option>
                ))}
              </Select>
              <FormHelperText fontSize='xs'>{typeOf(childType)?.help}</FormHelperText>
            </FormControl>
            {stagingType && (
              <FormControl>
                <Checkbox id='child-staging' size='sm' isChecked={staging} isDisabled={!canStage} onChange={(e) => { setStaging(e.target.checked); changeType(nativeValue, e.target.checked) }}>
                  Staging: one replica detached as the server the dev team tests on (3 databases)
                </Checkbox>
              </FormControl>
            )}
            {analytic && (
              <>
                <FormControl>
                  <FormLabel fontSize='sm'>Mode</FormLabel>
                  <RadioGroup id='child-mode' size='sm' value={mode} onChange={(v) => { setMode(v); setPlan(null) }}>
                    <Stack direction='row' spacing={4}>
                      <Radio value='table'>Tables, copied as they are</Radio>
                      <Radio value='index'>Named indexes (denormalizing queries)</Radio>
                    </Stack>
                  </RadioGroup>
                </FormControl>
                {mode === 'table' && (
                  <FormControl>
                    <FormLabel fontSize='sm'>Tables (schema.table or schema.*, comma separated)</FormLabel>
                    <Input id='child-tables' size='sm' value={tables} placeholder='shop.orders, shop.*' onChange={(e) => { setTables(e.target.value); setPlan(null) }} />
                    <FormHelperText fontSize='xs'>Each table keeps its schema and name on the child.</FormHelperText>
                  </FormControl>
                )}
                {mode === 'index' &&
                  indexes.map((x, i) => (
                    <Stack key={i} spacing={1} borderWidth='1px' borderRadius='md' p={2}>
                      <Input size='sm' value={x.name} placeholder='index name (not all)' onChange={(e) => setIndex(i, 'name', e.target.value)} />
                      <Textarea size='sm' rows={3} value={x.sql} placeholder='SELECT ... FROM shop.orders o JOIN shop.lines l ON ...' onChange={(e) => setIndex(i, 'sql', e.target.value)} />
                      <Stack direction='row' spacing={2}>
                        <Input size='sm' value={x.slaveSchema} placeholder='destination schema' onChange={(e) => setIndex(i, 'slaveSchema', e.target.value)} />
                        <Input size='sm' value={x.slaveTable} placeholder='destination table' onChange={(e) => setIndex(i, 'slaveTable', e.target.value)} />
                      </Stack>
                      <Stack direction='row' spacing={2}>
                        {enginesOf().length > 0 ? (
                          <Select size='sm' value={engineValueOf(x)} onChange={(e) => setEngine(i, e.target.value)}>
                            {enginesOf().map((k) => (
                              <option key={k.value} value={k.value} disabled={!k.enabled}>
                                {k.label}{k.enabled ? '' : ` (${k.reason})`}
                              </option>
                            ))}
                          </Select>
                        ) : (
                          <Input size='sm' value={x.targetEngine} placeholder='engine (empty: InnoDB)' onChange={(e) => setIndex(i, 'targetEngine', e.target.value)} />
                        )}
                        {engineOf(x)?.partitionable && (
                          <Checkbox size='sm' isChecked={!!x.partitioned} onChange={(e) => setIndex(i, 'partitioned', e.target.checked)}>
                            Partitioned
                          </Checkbox>
                        )}
                      </Stack>
                      {engineOf(x)?.partitionable && x.partitioned && (
                        <Stack direction='row' spacing={2}>
                          <Input size='sm' value={x.partitionColumn} placeholder='partition column (a date or an id of the result)' onChange={(e) => setIndex(i, 'partitionColumn', e.target.value)} />
                          <Select size='sm' value={x.partitionPeriod} onChange={(e) => setIndex(i, 'partitionPeriod', e.target.value)}>
                            <option value=''>partition period</option>
                            {['day', 'week', 'month', 'year', '1M', '2M', '5M', '10M', '20M', '50M'].map((v) => (
                              <option key={v} value={v}>{v}</option>
                            ))}
                          </Select>
                        </Stack>
                      )}
                      {indexes.length > 1 && (
                        <RMButton size='small' variant='outline' onClick={() => { setIndexes(indexes.filter((_, n) => n !== i)); setPlan(null) }}>
                          Remove
                        </RMButton>
                      )}
                    </Stack>
                  ))}
                {mode === 'index' && (
                  <RMButton size='small' variant='outline' onClick={() => { setIndexes([...indexes, newIndex()]); setPlan(null) }}>
                    Add an index
                  </RMButton>
                )}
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
                <FormHelperText fontSize='xs'>Copied into the child and set as the backend of its MariaDB S3 engine (s3 tag added). Required by an index in S3.</FormHelperText>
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
              {refusalAction && (
                <Stack spacing={1} mt={1}>
                  {refusalAction.kind === 'logical-backup' && (
                    <RMButton size='small' variant='outline' isDisabled={!!backupStarted} onClick={() => takeBackup(refusalAction.serverId)}>
                      {backupStarted ? 'Logical backup running, checking again every 20 s…' : refusalAction.label}
                    </RMButton>
                  )}
                  <Text fontSize='xs'>{refusalAction.help}</Text>
                </Stack>
              )}
              {refusal && refusedNotes.map((n) => (
                <Text key={n} fontSize='xs' color='orange.500'>
                  {n}
                </Text>
              ))}
              {plan && (
                <Stack spacing={1}>
                  <Text>
                    <b>{plan.name}</b> on {plan.orchestrator}{plan.topology ? `, topology ${plan.topology}` : ''}{plan.destination ? (plan.mode === 'index' ? `, ${plan.destination}, indexes ${(plan.indexNames || []).join(', ')}` : `, ${plan.destination} copies of ${plan.tables}`) : ''}: {plan.dbCount} × {plan.dbImage}, {plan.dbuPerNode} DBU per node, proxy{' '}
                    {plan.proxy || 'none'}
                  </Text>
                  <Text>
                    GTID domain {plan.domain}. Its master replicates from {plan.parent} through the channel{' '}
                    {`'${plan.sourceName || ''}'`} (the parent's), its own replicas through '{plan.ownSourceName}'. The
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
