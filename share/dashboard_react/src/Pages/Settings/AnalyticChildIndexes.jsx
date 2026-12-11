import {
  Badge,
  Flex,
  FormControl,
  FormHelperText,
  FormLabel,
  Input,
  Select,
  SimpleGrid,
  Modal,
  ModalBody,
  ModalCloseButton,
  ModalContent,
  ModalFooter,
  ModalHeader,
  ModalOverlay,
  Stack,
  Text,
  Textarea
} from '@chakra-ui/react'
import React, { useCallback, useEffect, useState } from 'react'
import RMButton from '../../components/RMButton'
import ConfirmModal from '../../components/Modals/ConfirmModal'
import { clusterService } from '../../services/clusterService'

// The indexes of an analytic child (CDC_CORE.md "Modes"): an index of a denormalizing query,
// run on the source, and the denormalized table it fills on this child (the plugin derives the
// query's tables and their primary keys from the query itself), or an index of tables copied as
// they are (table mode). Either one partitioned on the child when its destination needs it.

const NAME = /^[a-z0-9][a-z0-9_-]{0,63}$/
const IDENT = /^[^`./]{1,64}$/
const ID_STEPS = ['1M', '2M', '5M', '10M', '20M', '50M']
const TABLE = /^[^`./\s]{1,64}\.[^`./\s]{1,64}$/
// the target engines written into an app of the cluster (target-app), not into the child's database
// the engines a sort key helps (wire.SortKeyRefusal): the column stores
const SORT_ENGINES = ['columnstore', 'duckdb', 's3', 'aria-packed']
// a sort key: 1 to 8 column names separated by commas or spaces
const SORT_KEY = /^[A-Za-z0-9_$]{1,64}(\s*[, ]\s*[A-Za-z0-9_$]{1,64}){0,7}$/
const APP_ENGINES = ['manticore', 'valkey', 'redis', 'memcached', 'elasticsearch', 'kafka', 'rabbitmq', 'clickhouse']
// the CDC core's capability table (wire.DestinationFormats): the formats of each kind of destination,
// its default first; the payloads it takes
const FORMATS = { sql: ['columns', 'json', 'msgpack', 'avro'], valkey: ['json', 'msgpack', 'avro', 'columns'], memcached: ['json', 'msgpack', 'avro'], kafka: ['json', 'msgpack', 'avro'], rabbitmq: ['json', 'msgpack', 'avro'], elasticsearch: ['columns'], manticore: ['columns'], clickhouse: ['columns'] }
const EVENT_KINDS = ['sql', 'valkey', 'memcached', 'kafka', 'rabbitmq', 'elasticsearch']
const kindOf = (form) => {
  const e = engineOf(form)
  if (e === 'redis') return 'valkey'
  return FORMATS[e] ? e : 'sql'
}
const engineOf = (form) => String(form.targetEngine || '').toLowerCase()

// viewsOK: the parallel views text is empty or a JSON list of objects with a name and measures
const viewsOK = (t) => {
  if (!String(t || '').trim()) return true
  try {
    const v = JSON.parse(t)
    return Array.isArray(v) && v.every((x) => x && typeof x.name === 'string' && Array.isArray(x.measures) && x.measures.length > 0)
  } catch (e) {
    return false
  }
}

export function IndexFormModal({ isOpen, closeModal, index, onSave }) {
  const initial = index ? { ...index, tables: (index.tables || []).join(', '), mergeInterval: index.mergeInterval ?? '', mergeIntervalMax: index.mergeIntervalMax ?? '', docId: index.docId ? 'on' : 'off', viewsText: index.views && index.views.length ? JSON.stringify(index.views, null, 2) : '' } : null
  const [form, setForm] = useState(initial || { name: '', mode: 'index', tables: '', init: '', slaveSchema: '', slaveTable: '', sql: '', maxKeysPerBatch: 0, rangeStep: 0, partitionColumn: '', partitionPeriod: '', partitionsAhead: 0, partitionPurgeAfterDays: 0, targetEngine: '', shadowReloadEngine: '', sortKey: '', mergeInterval: '', mergeIntervalMax: '', docId: 'on' })
  const [saving, setSaving] = useState(false)
  const set = (k) => (e) => setForm({ ...form, [k]: e.target.value })
  const tableMode = form.mode === 'table'
  const tables = String(form.tables || '').split(',').map((t) => t.trim()).filter(Boolean)
  const partitioned = !!form.partitionColumn || !!form.partitionPeriod
  const idRange = ID_STEPS.includes(String(form.partitionPeriod || '').toUpperCase())
  const purge = parseInt(form.partitionPurgeAfterDays, 10) || 0
  const valid =
    NAME.test(form.name) &&
    IDENT.test(form.slaveSchema) &&
    (tableMode
      ? tables.length > 0 && tables.every((t) => TABLE.test(t)) && (!form.slaveTable || (IDENT.test(form.slaveTable) && tables.length === 1))
      : IDENT.test(form.slaveTable) && /^\s*select\b/i.test(form.sql)) &&
    (!partitioned || (IDENT.test(form.partitionColumn) && !!form.partitionPeriod)) &&
    /^[0-9]*$/.test(String(form.partitionPurgeAfterDays ?? '')) &&
    (String(form.slice ?? '') === '' || (/^[0-9]+$/.test(String(form.slice)) && parseInt(form.slice, 10) <= 65535)) &&
    (String(form.mergeInterval ?? '') === '' || (/^[0-9]+$/.test(String(form.mergeInterval)) && parseInt(form.mergeInterval, 10) <= 86400)) &&
    (String(form.mergeIntervalMax ?? '') === '' || (/^[0-9]+$/.test(String(form.mergeIntervalMax)) && parseInt(form.mergeIntervalMax, 10) <= 86400)) &&
    !(idRange && purge > 0) &&
    (!String(form.sortKey || '').trim() || (SORT_ENGINES.includes(engineOf(form)) && SORT_KEY.test(String(form.sortKey).trim()))) &&
    viewsOK(form.viewsText)
  const save = async () => {
    setSaving(true)
    const int = (v) => parseInt(v, 10) || 0
    await onSave({
      ...form,
      mode: tableMode ? 'table' : '',
      tables: tableMode ? tables : [],
      sql: tableMode ? '' : form.sql,
      init: tableMode ? form.init : '',
      maxKeysPerBatch: int(form.maxKeysPerBatch),
      rangeStep: int(form.rangeStep),
      slice: tableMode ? 0 : int(form.slice),
      partitionsAhead: int(form.partitionsAhead),
      partitionPurgeAfterDays: idRange || ['clickhouse', 'manticore'].includes(engineOf(form)) ? 0 : int(form.partitionPurgeAfterDays),
      // empty: the child's replication-plugin-merge-interval
      mergeInterval: String(form.mergeInterval ?? '') === '' ? undefined : int(form.mergeInterval),
      // empty: the child's replication-plugin-merge-interval-max
      mergeIntervalMax: String(form.mergeIntervalMax ?? '') === '' ? undefined : int(form.mergeIntervalMax),
      // a table copy keeps its own key: no document id
      docId: tableMode ? undefined : form.docId === 'on',
      // the parallel views (JSON list of {name, group, measures, where}); empty: none
      views: tableMode || !String(form.viewsText || '').trim() ? undefined : JSON.parse(form.viewsText),
      viewsText: undefined,
      // the columns each version part is sorted by (a column store only); empty: the source's order
      sortKey: SORT_ENGINES.includes(engineOf(form)) && String(form.sortKey || '').trim() ? String(form.sortKey).trim() : undefined,
      targetApp: APP_ENGINES.includes(engineOf(form)) ? form.targetApp : undefined,
      // a key-value destination: the life of each key (empty or 0: no expiry); Memcached over several apps: the ring
      targetTtl: ['valkey', 'redis', 'memcached'].includes(engineOf(form)) && String(form.targetTtl ?? '') !== '' ? int(form.targetTtl) : undefined,
      targetVnodes: engineOf(form) === 'memcached' && String(form.targetVnodes ?? '') !== '' ? int(form.targetVnodes) : undefined,
      // the CDC core's settings: empty, the destination's default (columns or json, row)
      targetFormat: FORMATS[kindOf(form)].includes(form.targetFormat) ? form.targetFormat : undefined,
      targetPayload: EVENT_KINDS.includes(kindOf(form)) && form.targetPayload === 'event' ? 'event' : undefined,
      targetName: ['elasticsearch', 'kafka', 'rabbitmq'].includes(engineOf(form)) && form.targetName ? form.targetName : undefined,
      targetRoutingKey: engineOf(form) === 'rabbitmq' && form.targetRoutingKey === 'id' ? 'id' : undefined,
      targetSchemaRegistry: engineOf(form) === 'kafka' && form.targetFormat === 'avro' && form.targetSchemaRegistry ? form.targetSchemaRegistry : undefined
    })
    setSaving(false)
  }
  return (
    <Modal isOpen={isOpen} onClose={closeModal} size='3xl'>
      <ModalOverlay />
      <ModalContent>
        <ModalHeader>{index ? `Index ${index.name}` : 'Add an index'}</ModalHeader>
        <ModalCloseButton />
        <ModalBody>
          <Stack spacing='3'>
            <Flex gap='3'>
              <FormControl isRequired>
                <FormLabel>Name</FormLabel>
                <Input value={form.name} isDisabled={!!index} onChange={set('name')} placeholder='order-lines' />
              </FormControl>
              <FormControl>
                <FormLabel>Mode</FormLabel>
                <Select value={tableMode ? 'table' : 'index'} onChange={set('mode')}>
                  <option value='index'>index: a denormalizing query</option>
                  <option value='table'>table: tables copied as they are</option>
                </Select>
              </FormControl>
            </Flex>
            <Flex gap='3'>
              <FormControl isRequired>
                <FormLabel>Schema on the child</FormLabel>
                <Input value={form.slaveSchema} onChange={set('slaveSchema')} placeholder={tableMode ? 'logs_partitioned' : 'analytics'} />
              </FormControl>
              <FormControl isRequired={!tableMode}>
                <FormLabel>{tableMode ? 'Table name on the child (one table only)' : 'Denormalized table'}</FormLabel>
                <Input value={form.slaveTable} onChange={set('slaveTable')} placeholder={tableMode ? 'the source name' : 'order_lines'} />
              </FormControl>
            </Flex>
            {tableMode ? (
              <Flex gap='3'>
                <FormControl isRequired>
                  <FormLabel>Tables</FormLabel>
                  <Input value={form.tables} onChange={set('tables')} placeholder='logs.access, logs.audit' fontFamily='mono' />
                  <FormHelperText>schema.table, comma separated: each one copied with its primary key into the schema on the child.</FormHelperText>
                </FormControl>
                <FormControl>
                  <FormLabel>Init</FormLabel>
                  <Select value={form.init || 'select'} onChange={set('init')}>
                    <option value='select'>select: a consistent snapshot, range by range</option>
                    <option value='backup'>backup: the parent's latest split dump</option>
                  </Select>
                  <FormHelperText>The backup puts no load on the parent; it must not be older than the feed.</FormHelperText>
                </FormControl>
              </Flex>
            ) : (
              <FormControl isRequired>
                <FormLabel>Denormalizing query</FormLabel>
                <Textarea value={form.sql} onChange={set('sql')} rows={10} fontFamily='mono' fontSize='sm'
                  placeholder={'SELECT o.o_w_id, o.o_d_id, o.o_id, c.c_id, c.c_last, ...\nFROM tpcc.orders o\nJOIN tpcc.customer c ON ...'} />
                <FormHelperText>Run on the source. Inner joins; every table written with its schema, and the primary key columns of every table it reads returned, each under one name: they form the primary key of the denormalized table.</FormHelperText>
              </FormControl>
            )}
            <SimpleGrid columns={{ base: 1, md: 2 }} spacing='3' alignItems='start'>
              <FormControl>
                <FormLabel>Partition column</FormLabel>
                <Input value={form.partitionColumn} onChange={set('partitionColumn')} placeholder='created_at' />
                <FormHelperText>When the destination is partitioned: a DATE, DATETIME or TIMESTAMP column for a time period, an INT or BIGINT column for an id range (1M, 2M ... 50M). NOT NULL in both cases.</FormHelperText>
              </FormControl>
              <FormControl>
                <FormLabel>Partition period</FormLabel>
                <Select value={form.partitionPeriod} onChange={set('partitionPeriod')}>
                  <option value=''>none</option>
                  <option value='day'>day</option>
                  <option value='week'>week</option>
                  <option value='month'>month</option>
                  <option value='year'>year</option>
                  {ID_STEPS.map((s) => (
                    <option key={s} value={s}>{`${s} ids`}</option>
                  ))}
                </Select>
                <FormHelperText>A time period on a DATE, DATETIME or TIMESTAMP column; a range of ids on an INT or BIGINT column.</FormHelperText>
              </FormControl>
              <FormControl>
                <FormLabel>Partitions ahead</FormLabel>
                <Input value={form.partitionsAhead} onChange={set('partitionsAhead')} placeholder='0' />
                <FormHelperText>Made before they are needed. 0: 3.</FormHelperText>
              </FormControl>
              <FormControl>
                <FormLabel>Purge after (days)</FormLabel>
                <Input value={form.partitionPurgeAfterDays} isDisabled={idRange || ['clickhouse', 'manticore'].includes(engineOf(form))} onChange={set('partitionPurgeAfterDays')} placeholder='0' />
                <FormHelperText>0: never. Drops the partitions whose whole period ended that many days ago; older rows are no longer written. Time periods only.</FormHelperText>
              </FormControl>
            </SimpleGrid>
            <SimpleGrid columns={{ base: 1, md: 2 }} spacing='3' alignItems='start'>
              <FormControl>
                <FormLabel>Target engine</FormLabel>
                <Input value={form.targetEngine} onChange={set('targetEngine')} placeholder='InnoDB' />
                {engineOf(form) === 'clickhouse' && (
                  <FormHelperText>ClickHouse (enterprise): written into the ClickHouse app named below, not into this child's database. A reload is loaded beside the table and swapped in at its end (EXCHANGE TABLES); no partition purge yet.</FormHelperText>
                )}
                {['s3files', 'parquet'].includes(engineOf(form)) && (
                  <FormHelperText>Parquet files (enterprise, preview): written as Parquet files into the bucket of the cluster's Parquet Files S3 Provider (Settings, S3 CDC Stream), &lt;prefix&gt;/&lt;schema&gt;/&lt;table&gt;/, read merge-on-read by DuckDB (the view reader.duckdb.sql written beside) or a lakehouse tool. S3-compatible storage only, no compaction yet.</FormHelperText>
                )}
                {engineOf(form) === 'aria-packed' && (
                  <FormHelperText>Packed Aria (enterprise): each partition an Aria table packed by aria_pack, read-only and compressed, behind a Spider front; a changed partition is rebuilt from its delta and packed again by the database jobs (task ariapack). Partitioned indexes only.</FormHelperText>
                )}
              </FormControl>
              <FormControl>
                <FormLabel>Reload engine</FormLabel>
                <Input value={form.shadowReloadEngine || ''} onChange={set('shadowReloadEngine')} placeholder='the target engine' />
                <FormHelperText>Empty: a new version (a build, a reload) is loaded in the target engine. Set (InnoDB): loaded in it, then each table moved to the target engine before the switch.</FormHelperText>
              </FormControl>
              {SORT_ENGINES.includes(engineOf(form)) && (
                <FormControl>
                  <FormLabel>Sort key</FormLabel>
                  <Input value={form.sortKey || ''} onChange={set('sortKey')} placeholder='i_id' />
                  <FormHelperText>Columns of the index's rows, separated by commas (at most 8): each part of a new version (a build, a reload) is sorted by them in replication-manager before it is loaded, never by an ORDER BY on the source. The column store then keeps each value together: a string dictionary and the extents' min and max far smaller (an item id: the items' names grouped). Empty: the source's primary-key order. Taken at the next reload; the live changes are not sorted. Not with a reload engine.</FormHelperText>
                </FormControl>
              )}
              {APP_ENGINES.includes(engineOf(form)) && (
                <FormControl>
                  <FormLabel>Target app</FormLabel>
                  <Input value={form.targetApp || ''} onChange={set('targetApp')} placeholder={engineOf(form) === 'memcached' ? 'memcached1, memcached2' : engineOf(form) + '1'} />
                  <FormHelperText>{engineOf(form) === 'manticore'
                    ? 'The Manticore app of this cluster (template manticore) the index is written into: a real-time table named after the slave table, or with a partition column and period, one real-time table per partition under a distributed table named after the slave table (no partition purge yet).'
                    : engineOf(form) === 'elasticsearch'
                    ? 'The Elasticsearch app of this cluster (template elasticsearch, its ELASTIC_PASSWORD secret) the index is written into: one document per row, _id the document id.'
                    : engineOf(form) === 'kafka'
                    ? 'The Kafka app of this cluster (template kafka, an enterprise plugin) the index is written into: one message per document changed, key the document id, a tombstone on a delete.'
                    : engineOf(form) === 'rabbitmq'
                    ? 'The RabbitMQ app of this cluster (template rabbitmq) the index is published to: one persistent message per document changed on the exchange, a delete with an empty body and the header rm-op delete.'
                    : engineOf(form) === 'clickhouse'
                    ? 'The ClickHouse app of this cluster (template clickhouse, its CLICKHOUSE_PASSWORD secret, an enterprise plugin) the index is written into: a ReplacingMergeTree table named after the slave table in the slave schema, keyed on the index\'s primary key, partitioned by the partition column and period above when set (an index or a table copy). Read it exactly with FINAL.'
                    : engineOf(form) === 'memcached'
                      ? 'The Memcached app of this cluster the index is written into, or several separated by commas (a cluster of memcache: each key on one of them by consistent hashing). One key per row: <slave table>:<document id>, the row as JSON.'
                      : 'The Valkey app of this cluster the index is written into (its VALKEY_PASSWORD secret for AUTH). One key per row: <slave table>:<document id>, the row as JSON.'}</FormHelperText>
                </FormControl>
              )}
              {['valkey', 'redis', 'memcached'].includes(engineOf(form)) && (
                <FormControl>
                  <FormLabel>Key TTL (seconds)</FormLabel>
                  <Input value={form.targetTtl ?? ''} onChange={set('targetTtl')} placeholder='0 (no expiry)' />
                  <FormHelperText>How long each key lives; empty or 0: it never expires. On Memcached, which may evict a key, a TTL bounds how long a row deleted while its reverse key was evicted can stay.</FormHelperText>
                </FormControl>
              )}
              {['elasticsearch', 'kafka', 'rabbitmq'].includes(engineOf(form)) && (
                <FormControl>
                  <FormLabel>{engineOf(form) === 'kafka' ? 'Topic' : engineOf(form) === 'rabbitmq' ? 'Exchange' : 'Elasticsearch index'}</FormLabel>
                  <Input value={form.targetName || ''} onChange={set('targetName')} placeholder={engineOf(form) === 'rabbitmq' ? 'repman-cdc' : String(form.slaveTable || '').toLowerCase() || 'the slave table'} />
                  <FormHelperText>{engineOf(form) === 'rabbitmq' ? 'Empty: repman-cdc (a durable topic exchange, declared when missing).' : 'Empty: the slave table (lowercased).'} Lowercase letters, digits, . _ -</FormHelperText>
                </FormControl>
              )}
              {engineOf(form) === 'rabbitmq' && (
                <FormControl>
                  <FormLabel>Routing key</FormLabel>
                  <Select value={form.targetRoutingKey === 'id' ? 'id' : 'table'} onChange={set('targetRoutingKey')}>
                    <option value='table'>table (the slave table)</option>
                    <option value='id'>id (the document id)</option>
                  </Select>
                </FormControl>
              )}
              {engineOf(form) === 'memcached' && (
                <FormControl>
                  <FormLabel>Ring points per app</FormLabel>
                  <Input value={form.targetVnodes ?? ''} onChange={set('targetVnodes')} placeholder='160' />
                  <FormHelperText>The consistent hashing (ketama) of several Memcached apps: the points of each app on the ring. Empty: 160.</FormHelperText>
                </FormControl>
              )}
              <FormControl>
                <FormLabel>Range step</FormLabel>
                <Input value={form.rangeStep} onChange={set('rangeStep')} placeholder='0' />
                <FormHelperText>Rows per range of a select init (the source read in ranges of its key, one snapshot). 0: 10000.</FormHelperText>
              </FormControl>
              {!tableMode && (
                <FormControl>
                  <FormLabel>Max keys per batch</FormLabel>
                  <Input value={form.maxKeysPerBatch} onChange={set('maxKeysPerBatch')} placeholder='0' />
                  <FormHelperText>The changed keys one unpack restricts the query to; more are split, never dropped. 0: 10000.</FormHelperText>
                </FormControl>
              )}
              {!tableMode && (
                <FormControl>
                  <FormLabel>Slice</FormLabel>
                  <Input value={form.slice ?? ''} onChange={set('slice')} placeholder='0' />
                  <FormHelperText>Several indexes into one destination table: each takes a slice (1 to 65535, unique for the table, kept once given) and fills its own table (destination table_s&lt;slice&gt;, its rows carrying cdc_source); the clients read the destination table, a front over every slice made by replication-manager. Empty or 0: the index fills its table alone.</FormHelperText>
                </FormControl>
              )}
              <FormControl>
                <FormLabel>Merge interval</FormLabel>
                <Input value={form.mergeInterval} onChange={set('mergeInterval')} placeholder={['columnstore', 'duckdb', 's3', 'aria-packed'].includes(String(form.targetEngine || '').toLowerCase()) ? '60 (a column store accumulates, never 0)' : "the child's"} />
                <FormHelperText>Seconds between two merges of this index's InnoDB staging into its table, up to 86400. 0: every checkpoint applied directly (live). Empty: the child's Merge Interval. A column store (DuckDB, S3) deletes by scanning: merging it hourly (3600) costs far less, while the other indexes stay live.</FormHelperText>
              </FormControl>
              <FormControl>
                <FormLabel>Merge interval max</FormLabel>
                <Input value={form.mergeIntervalMax} onChange={set('mergeIntervalMax')} placeholder="the child's (3600)" />
                <FormHelperText>The longest merge period, up to 86400 seconds. The period self-tunes to twice the average merge duration when merges take longer than the merge interval, up to this; above it the staging grows (WARN0375). Equal to the merge interval: self-tuning off. Empty: the child's Merge Interval Max.</FormHelperText>
              </FormControl>
              {!tableMode && (
                <FormControl>
                  <FormLabel>Document id</FormLabel>
                  <Select value={form.docId} onChange={set('docId')}>
                    <option value='on'>on</option>
                    <option value='off'>off</option>
                  </Select>
                  <FormHelperText>Each row carries replication_manager_doc_id, its primary key as one 64-bit number (one integer key as is, else the first 64 bits of the MD5 of the key: CONV(LEFT(MD5(CONCAT_WS('|', key...)),16),16,10)), the same in every engine, to match rows across engines and with Manticore. Collisions are detected (WARN0376). Changing it fills the index again.</FormHelperText>
                </FormControl>
              )}
            </SimpleGrid>
            {!tableMode && (
              <FormControl isInvalid={!viewsOK(form.viewsText)}>
                <FormLabel>Parallel views (JSON)</FormLabel>
                <Textarea value={form.viewsText || ''} onChange={set('viewsText')} rows={5} fontFamily='mono' fontSize='sm'
                  placeholder={'[{"name": "by_day", "group": ["DATE(entry_d) AS dy"], "measures": ["COUNT(*) AS cnt", "SUM(amount) AS amt"]}]'} />
                <FormHelperText>Named aggregate queries over this index's table, each made by replication-manager into v_name (a view), f_name (its function) and p_name (CALL, for results too large for one JSON value) in the index's schema: one GROUP BY per partition run at once over the target's connection keys (Spider), the partials merged exactly. group: columns or expressions AS alias; measures: COUNT, SUM, MIN, MAX or AVG of an expression AS alias (no DISTINCT); where: an optional condition. Empty: none.</FormHelperText>
              </FormControl>
            )}
            {FORMATS[kindOf(form)].length > 1 || EVENT_KINDS.includes(kindOf(form)) ? (
              <Flex gap='3'>
                <FormControl>
                  <FormLabel>Format</FormLabel>
                  <Select value={FORMATS[kindOf(form)].includes(form.targetFormat) ? form.targetFormat : FORMATS[kindOf(form)][0]} onChange={set('targetFormat')} isDisabled={FORMATS[kindOf(form)].length < 2}>
                    {FORMATS[kindOf(form)].map((f) => (<option key={f} value={f}>{f}</option>))}
                  </Select>
                  <FormHelperText>The shape of the stored value: {FORMATS[kindOf(form)].join(', ')} (the first is the default). json is the public format; msgpack and avro come with the enterprise plugins. On a database: columns, or a key-value table (json, msgpack, avro); Valkey columns: a hash per row.</FormHelperText>
                </FormControl>
                <FormControl>
                  <FormLabel>Payload</FormLabel>
                  <Select value={form.targetPayload === 'event' ? 'event' : 'row'} onChange={set('targetPayload')} isDisabled={!EVENT_KINDS.includes(kindOf(form))}>
                    <option value='row'>row</option>
                    <option value='event'>event</option>
                  </Select>
                  <FormHelperText>row: the row itself (default). event: {'{op, id, table, gtid, ts, row}'}; on a database, a changelog table (one row per change).</FormHelperText>
                </FormControl>
                {engineOf(form) === 'kafka' && form.targetFormat === 'avro' && (
                  <FormControl>
                    <FormLabel>Schema registry</FormLabel>
                    <Input value={form.targetSchemaRegistry || ''} onChange={set('targetSchemaRegistry')} placeholder='http://registry:8081' />
                    <FormHelperText>Empty: the schema on the topic &lt;topic&gt;-schema, each value an Avro single-object encoding.</FormHelperText>
                  </FormControl>
                )}
              </Flex>
            ) : null}
          </Stack>
        </ModalBody>
        <ModalFooter gap='2'>
          <RMButton variant='outline' onClick={closeModal}>Cancel</RMButton>
          <RMButton colorScheme='blue' isLoading={saving} isDisabled={!valid} onClick={save}>{index ? 'Save' : 'Add'}</RMButton>
        </ModalFooter>
      </ModalContent>
    </Modal>
  )
}

// EditIndexModal opens the index form (IndexFormModal) on the index named indexName, read from the
// index list, saved through the same put as the settings' Edit (the dashboard's row menu and index
// card); an error of the read or the save is said in the form's place.
export function EditIndexModal({ clusterName, indexName, closeModal }) {
  const [index, setIndex] = useState(null)
  const [error, setError] = useState('')
  useEffect(() => {
    let alive = true
    clusterService
      .getReplicationPluginIndexList(clusterName)
      .then(({ data }) => {
        if (!alive) return
        const found = (data?.indexes || []).find((i) => i.name === indexName)
        if (data?.pinned) setError('The indexes are set by a config file (replication-plugin-index): edit them there.')
        else if (found) setIndex(found)
        else setError(`No index ${indexName} in this cluster.`)
      })
      .catch((e) => alive && setError(String(e?.response?.data || e?.message || 'Request failed')))
    return () => {
      alive = false
    }
  }, [clusterName, indexName])
  const save = async (idx) => {
    try {
      await clusterService.putReplicationPluginIndex(clusterName, idx)
      closeModal()
    } catch (e) {
      setError(String(e?.response?.data || e?.message || 'Request failed'))
      setIndex(null)
    }
  }
  if (error) {
    return (
      <Modal isOpen onClose={closeModal}>
        <ModalOverlay />
        <ModalContent>
          <ModalHeader>Index {indexName}</ModalHeader>
          <ModalCloseButton />
          <ModalBody>
            <Text color='red.500'>{error}</Text>
          </ModalBody>
        </ModalContent>
      </Modal>
    )
  }
  return index ? <IndexFormModal isOpen closeModal={closeModal} index={index} onSave={save} /> : null
}

// stateBadge: an index's state as its status gives it (applying: its init done; init: loading)
const indexBadge = (s, ready) => {
  if (!s) return ready ? <Badge colorScheme='green'>ready</Badge> : <Badge colorScheme='orange'>init pending</Badge>
  const color = { applying: 'green', init: 'blue', waiting: 'orange', failing: 'red', stopped: 'red' }[s.state] || 'gray'
  // its init's progress (initProgress): waiting for the source query's first row, or the rows read
  const init = s.initProgress
  if (s.state === 'init' && init?.waiting) {
    return (
      <Badge colorScheme='orange' title={init.waiting}>
        {init.waiting}
      </Badge>
    )
  }
  const label = s.state === 'applying' ? 'ready' : s.state === 'init' && init?.estimate > 0 ? `init ${Math.min(100, Math.round((init.rows * 100) / init.estimate))}%` : s.state
  return <Badge colorScheme={color}>{label}</Badge>
}

function AnalyticChildIndexes({ clusterName, readOnly }) {
  const [list, setList] = useState({ indexes: [], ready: [], pinned: false })
  const [error, setError] = useState('')
  const [editing, setEditing] = useState(null)
  const [removeName, setRemoveName] = useState('')

  const load = useCallback(async () => {
    try {
      const { data } = await clusterService.getReplicationPluginIndexList(clusterName)
      setList(data)
      setError('')
    } catch (e) {
      setError(String(e?.response?.data || e?.message || 'Request failed'))
    }
  }, [clusterName])

  // read again every 10 s: the states move (an init ends, a reload starts); read once, the list kept
  // what the page saw at its opening (every index "init pending" after a restart)
  useEffect(() => {
    load()
    const t = setInterval(load, 10000)
    return () => clearInterval(t)
  }, [load])

  const call = async (fn) => {
    try {
      await fn()
      setError('')
      await load()
      return true
    } catch (e) {
      setError(String(e?.response?.data || e?.message || 'Request failed'))
      return false
    }
  }
  const save = async (index) => {
    if (await call(() => clusterService.putReplicationPluginIndex(clusterName, index))) setEditing(null)
  }
  const canManage = !readOnly && !list.pinned

  return (
    <Stack spacing='2' mt='4'>
      <Flex justify='space-between' align='center'>
        <Text fontWeight='bold'>Indexes</Text>
        <RMButton size='sm' isDisabled={!canManage} onClick={() => setEditing({})}>Add an index</RMButton>
      </Flex>
      <Text fontSize='sm'>An index of a query keeps its result, run on the parent, in a denormalized table on this child; an index of tables copies them as they are into its schema on this child. Each one is filled once (its init: a consistent snapshot, or for a table the parent's latest split dump), then kept up to date from the parent's binlog, partitioned by its period when it has a partition column. Removing an index leaves its tables on the child.</Text>
      {list.pinned && <Text fontSize='sm'>The indexes are set by a config file (replication-plugin-index).</Text>}
      {error && <Text fontSize='sm' color='red.500'>{error}</Text>}
      {(list.indexes || []).map((idx) => (
        <Flex key={idx.name} gap='3' align='center' borderWidth='1px' borderRadius='md' p='2'>
          <Text fontWeight='semibold' minW='10rem'>{idx.name}</Text>
          <Text fontFamily='mono' fontSize='sm' flex='1'>
            {idx.mode === 'table' ? `${(idx.tables || []).join(', ')} → ${idx.slaveSchema}${idx.slaveTable ? '.' + idx.slaveTable : ''}` : `${idx.slaveSchema}.${idx.slaveTable}`}
            {idx.partitionColumn ? ` (by ${idx.partitionPeriod} of ${idx.partitionColumn}${idx.partitionPurgeAfterDays ? `, purged after ${idx.partitionPurgeAfterDays} days` : ''})` : ''}
          </Text>
          {idx.sortKey && <Badge title='each version part sorted by these columns'>{`sorted by ${idx.sortKey}`}</Badge>}
          {idx.docId && <Badge>doc id</Badge>}
          {indexBadge((list.status || []).find((s) => s.name === idx.name), (list.ready || []).includes(idx.name))}
          <RMButton size='sm' variant='outline' isDisabled={!canManage} onClick={() => setEditing(idx)}>Edit</RMButton>
          <RMButton size='sm' variant='outline' isDisabled={!canManage} onClick={() => setRemoveName(idx.name)}>Remove</RMButton>
        </Flex>
      ))}
      {editing && <IndexFormModal isOpen={!!editing} closeModal={() => setEditing(null)} index={editing.name ? editing : null} onSave={save} />}
      {removeName && (
        <ConfirmModal isOpen={!!removeName} closeModal={() => setRemoveName('')}
          title={`Remove the index ${removeName}? Its denormalized table stays on the child.`}
          onConfirmClick={() => { call(() => clusterService.removeReplicationPluginIndex(clusterName, removeName)); setRemoveName('') }} />
      )}
    </Stack>
  )
}

export default AnalyticChildIndexes
