import React, { useEffect, useState } from 'react'
import { Badge, Box, Button, Code, Collapse, Progress, Text, VStack } from '@chakra-ui/react'
import TableType2 from '../../../../components/TableType2'
import { clusterService } from '../../../../services/clusterService'
import parentStyles from '../../styles.module.scss'
import { EditIndexModal } from '../../../Settings/AnalyticChildIndexes'

// The indexes of an analytic child (CDC_CORE.md "Modes"), on its master's card and in its expanded row:
// each one's name, where it writes (schema.table, engine, plugin), its state (its init's rows read
// against the source's estimate, or applying), its CDC work tables, its parameters (the query,
// read-only, collapsible; mode and init; partitioning; batch sizes), its source (cluster, server,
// GTID captured and applied) and the database user the plugin reads it with (its name only). Everything
// comes from the index list API (replication-plugin-index-list, its status); the editing stays in
// the index settings, linked. Read while shown, every 10 s.

const stateBadge = (s) => {
  const color = { applying: 'green', init: 'blue', waiting: 'orange', failing: 'red', stopped: 'red' }[s.state] || 'gray'
  return <Badge colorScheme={color}>{s.state}</Badge>
}

function InitProgress({ init }) {
  if (!init) return null
  if (init.waiting && !init.doneAt) {
    // the source query has not sent its first row yet (a sort or a join done whole first)
    return (
      <Text fontSize='sm' color='orange.500'>
        {init.waiting}
        {init.startedAt ? `, since ${init.startedAt}` : ''}
      </Text>
    )
  }
  const pct = init.estimate > 0 ? Math.min(100, Math.round((init.rows * 100) / init.estimate)) : null
  return (
    <Box minW={0}>
      <Text fontSize='sm'>
        {Number(init.rows).toLocaleString()} rows read{init.estimate > 0 ? ` of about ${Number(init.estimate).toLocaleString()} (${pct}%)` : ''}
        {init.doneAt ? `, done ${init.doneAt}` : init.startedAt ? `, since ${init.startedAt}` : ''}
      </Text>
      {pct !== null && !init.doneAt && <Progress size='xs' value={pct} />}
    </Box>
  )
}

// fmtEta: seconds as s, min or h
const fmtEta = (s) => (s < 120 ? `${s} s` : s < 7200 ? `${Math.round(s / 60)} min` : `${(s / 3600).toFixed(1)} h`)

const buildPhases = {
  reading: 'reading the source and loading',
  loading: 'loading',
  finishing: 'finishing (count, partitions packed or published)',
  'catching-up': 'catching up, switched in once caught up',
  waiting: 'waiting for room'
}

// BuildProgress: the version of the index being built (a first build, a reload, a reseed), from the
// index status' build: its phase and the percent of it (rows loaded against the rows expected while
// loading, partitions done against the partitions given while finishing), an ETA at the pace so far,
// and the counts behind them. The live index's own state stays in its other lines.
function BuildProgress({ build: b }) {
  if (!b) return null
  const pct = b.percent >= 0 ? b.percent : null
  const counts = []
  if (b.phase === 'finishing' && b.partsTotal) counts.push(`${b.partsDone} of ${b.partsTotal} partitions`)
  if (b.rowsKnown) counts.push(`${Number(b.rowsLoaded).toLocaleString()} rows loaded${b.rowsExpected ? ` of ${Number(b.rowsExpected).toLocaleString()}${b.readDoneAt ? '' : ' (estimate)'}` : ''}`)
  else counts.push('rows loaded unknown (its process restarted during the build)')
  if (b.rowsPerSecond) counts.push(`${Number(b.rowsPerSecond).toLocaleString()} rows/s`)
  counts.push(`checkpoint ${b.checkpointsApplied}${b.checkpointsWaiting ? `, ${b.checkpointsWaiting} waiting` : ''}`)
  return (
    <Box minW={0}>
      <Text fontSize='sm'>
        {'version '}
        {shortId(b.version)}
        {`: ${buildPhases[b.phase] || b.phase}${pct !== null ? ` ${pct}%` : ''}${b.etaSeconds ? `, about ${fmtEta(b.etaSeconds)} left` : ''}`}
        {b.waiting ? <Text as='span' color='orange.500'>{` (${b.waiting})`}</Text> : null}
      </Text>
      {pct !== null && <Progress size='sm' value={pct} hasStripe isAnimated={b.phase !== 'catching-up'} />}
      <Text fontSize='xs' color='gray.500'>
        {counts.join('; ')}
        {b.startedAt ? `; since ${b.startedAt}` : ''}
      </Text>
    </Box>
  )
}

function Query({ sql }) {
  const [open, setOpen] = useState(false)
  if (!sql) return '-'
  return (
    <Box minW={0}>
      <Button size='xs' variant='link' onClick={() => setOpen(!open)}>
        {open ? 'hide the query' : 'show the query'}
      </Button>
      <Collapse in={open}>
        <Code display='block' whiteSpace='pre-wrap' fontSize='xs' p={2} sx={{ overflowWrap: 'anywhere' }}>
          {sql.replace(/\s+(FROM|JOIN|LEFT JOIN|WHERE|GROUP BY|ORDER BY)\s+/gi, '\n$1 ')}
        </Code>
      </Collapse>
    </Box>
  )
}

// fmtMs: a duration in ms as ms, s or min
const fmtMs = (ms) => (ms < 1000 ? `${ms} ms` : ms < 120000 ? `${(ms / 1000).toFixed(1)} s` : `${(ms / 60000).toFixed(1)} min`)

// shortId: a version's UUID cut to its first 8 digits, the whole one in the title
const shortId = (u) => (u ? <span title={u}>{u.slice(0, 8)}</span> : '-')

// Versions: each destination table's versions (CDC_S3_STREAM.md "versions"): the one clients read,
// the one being built (its checkpoint, its GTID applied, its init done or not, what it waits for),
// the previous one kept for a rollback.
function Versions({ versions }) {
  if (!versions || versions.length === 0) return '-'
  return (
    <VStack align='stretch' spacing={1} minW={0}>
      {versions.map((v) => (
        <Text key={`${v.schema}.${v.table}`} fontSize='sm' sx={{ overflowWrap: 'anywhere' }}>
          {`${v.schema}.${v.table}: current `}
          {shortId(v.current?.uuid)}
          {v.current?.at ? ` (since ${v.current.at})` : ''}
          {v.building ? (
            <>
              {'; building '}
              {shortId(v.building.uuid)}
              {` at checkpoint ${v.building.seq || 0}${v.building.applied ? `, applied ${v.building.applied}` : ''}, init ${v.building.initDone ? 'done' : 'running'}`}
              {v.building.waiting ? <Text as='span' color='orange.500'>{`, waiting: ${v.building.waiting}`}</Text> : null}
            </>
          ) : null}
          {v.old ? (
            <>
              {'; previous '}
              {shortId(v.old)}
              {` kept for a rollback, dropped at the next checkpoint${v.oldDropAt ? ` or at ${v.oldDropAt} at the latest` : ''}`}
            </>
          ) : null}
        </Text>
      ))}
    </VStack>
  )
}

export const cdcIndexRows = (s) => {
  const part = s.partitionColumn
    ? `${s.partitionColumn} by ${s.partitionPeriod || '-'}, ${s.partitionsAhead || 0} ahead${s.partitionPurgeAfterDays ? `, purged after ${s.partitionPurgeAfterDays} days` : ''}`
    : 'none (one table)'
  return [
    { key: 'State', value: <Box>{stateBadge(s)} {s.error ? <Text as='span' fontSize='sm' color='red.500'>{s.error}</Text> : null}</Box> },
    ...(s.initProgress ? [{ key: 'Init', value: <InitProgress init={s.initProgress} /> }] : []),
    ...(s.build ? [{ key: 'Build', value: <BuildProgress build={s.build} /> }] : []),
    { key: 'Destination', value: `${s.destinationTable} (${s.targetEngine || 'InnoDB'}), written by ${s.plugin || '-'}${s.applyPlugin ? `, ${s.targetEngine || 'its engine'} applied by ${s.applyPlugin} (enterprise)` : ''}` },
    { key: 'Mode / init', value: `${s.mode || 'index'} / ${s.init || 'select'}` },
    { key: 'Query', value: <Query sql={s.sql} /> },
    { key: 'Partitioning', value: part },
    { key: 'Merge', value: s.mergeEvery ? `every ${s.mergeEvery} s through its InnoDB staging${s.lastMerge ? `, last ${s.lastMerge}` : ''}${s.nextMerge ? `, next ${s.nextMerge}` : ''}` : 'live: each checkpoint applied directly' },
    ...(s.mergeEvery
      ? [
          {
            key: 'Merge period',
            value: (
              <Text as='span' fontSize='sm' color={s.mergeBehind ? 'orange.500' : undefined}>
                {`${s.mergePeriodMs ? `${fmtMs(s.mergePeriodMs)} now` : 'not running'} (min ${s.mergeEvery} s, max ${s.mergeEveryMax || s.mergeEvery} s${s.mergeEveryMax && s.mergeEveryMax <= s.mergeEvery ? ', self-tuning off' : ''})`}
                {`; last merge took ${s.lastMergeTookMs ? fmtMs(s.lastMergeTookMs) : '-'}, average ${s.mergeAvgMs ? fmtMs(s.mergeAvgMs) : '-'}`}
                {s.mergeBehind ? '; the merges cannot keep up at the maximum: the staging grows (WARN0375)' : ''}
              </Text>
            )
          }
        ]
      : []),
    { key: 'Waiting', value: `${s.waitingMb ?? 0} MB not applied yet` },
    { key: 'Versions', value: <Versions versions={s.versions} /> },
    ...(s.versionWaiting
      ? [{ key: 'Version build waits', value: <Text as='span' fontSize='sm' color='orange.500'>{`${s.versionWaiting} (WARN0378)`}</Text> }]
      : []),
    ...(s.versionNote ? [{ key: 'Last version dropped / aborted', value: <Text as='span' fontSize='sm'>{s.versionNote}</Text> }] : []),
    ...(s.reloadRequired
      ? [{ key: 'Reload required', value: <Text as='span' fontSize='sm' color='orange.500'>{s.reloadRequired}</Text> }]
      : []),
    ...(s.pkOnlyRefused
      ? [{ key: 'Target keys', value: <Text as='span' fontSize='sm' color='orange.500'>{`one lookup key per joined table kept (primary key only refused): ${s.pkOnlyRefused}`}</Text> }]
      : []),
    ...(s.sortKeyNote
      ? [{ key: 'Sort key', value: <Text as='span' fontSize='sm' color='orange.500'>{`${s.sortKeyNote} (WARN0385)`}</Text> }]
      : []),
    ...(s.sourceReaders
      ? [
          {
            key: 'Source readers',
            value: <Text as='span' fontSize='sm' color={s.sourceReadNote ? 'orange.500' : undefined}>{`${s.sourceReaders} session(s) at one point of the binary log${s.sourceLanes ? `, ${s.sourceLanes} lanes of the key read at once` : ''}${s.sourceReadNote ? `: ${s.sourceReadNote}` : ''}`}</Text>
          }
        ]
      : []),
    ...(s.stages && s.stages.length
      ? [
          {
            key: 'Build stages',
            value: (
              <Text as='span' fontSize='sm'>
                {s.stages.map((t) => `${t.stage} ${fmtMs(t.ms)} (${t.count})`).join('; ')}
              </Text>
            )
          }
        ]
      : []),
    {
      key: 'In flight',
      value: `${s.inFlight ? `${s.inFlight} checkpoints loaded at once by the reader` : 'reader: -'}; ${s.pushInFlight ? `${s.pushInFlight} uploads at once by the publisher` : 'publisher: -'} (self-tuned, at most replication-plugin-threads-max)`
    },
    { key: 'Keys per batch / range step', value: `${s.maxKeysPerBatch || 10000} / ${s.rangeStep || 10000}` },
    { key: 'Source', value: `${s.sourceCluster || '-'}${s.sourceHost ? ` (${s.sourceHost})` : ''}` },
    { key: 'GTID captured / applied', value: `${s.capturedGtid || '-'} / ${s.appliedGtid || '-'}` },
    { key: 'Runs as / started by', value: 'this replication-manager (the child and its parent are on this instance: no Cloud18 account)' },
    { key: 'Source user', value: s.sourceUser ? `${s.sourceUser}${s.sourceUserIs ? `, ${s.sourceUserIs}` : ''}` : '-' },
    { key: 'Work tables', value: <Text fontSize='sm' sx={{ overflowWrap: 'anywhere' }}>{(s.workTables || []).join(', ')} (in replication_manager_schema, made at the first change after the init, as its engine needs them)</Text> }
  ]
}

function CDCIndexes({ clusterName, onOpenSettings, gridColor = '', user }) {
  const [status, setStatus] = useState(null)
  const [editing, setEditing] = useState('')
  const canEdit = user?.grants?.['cluster-settings'] != false
  useEffect(() => {
    let alive = true
    const read = async () => {
      try {
        const { data } = await clusterService.getReplicationPluginIndexList(clusterName)
        if (alive) setStatus(Array.isArray(data?.status) ? data.status : [])
      } catch (e) {
        if (alive) setStatus([])
      }
    }
    read()
    const t = setInterval(read, 10000)
    return () => {
      alive = false
      clearInterval(t)
    }
  }, [clusterName])
  if (!status || status.length === 0) return null
  return (
    <VStack align='stretch' spacing={3} width='100%' minW={0}>
      {onOpenSettings && (
        <Button size='xs' variant='link' alignSelf='flex-start' onClick={onOpenSettings}>
          Edit the indexes (settings, Analytic Child)
        </Button>
      )}
      {status.map((s) => (
        <Box key={s.name} minW={0}>
          <Text fontWeight='bold' fontSize='sm'>
            Index {s.name}
            {user && (
              <Button size='xs' variant='link' ml={3} isDisabled={!canEdit} onClick={() => setEditing(s.name)}>
                Edit index
              </Button>
            )}
          </Text>
          <TableType2
            dataArray={cdcIndexRows(s)}
            templateColumns='30% minmax(0, 1fr)'
            className={parentStyles.table}
            labelClassName={`${parentStyles.rowLabel} ${parentStyles[gridColor] || ''}`}
            valueClassName={parentStyles.rowValue}
          />
        </Box>
      ))}
      {editing && <EditIndexModal clusterName={clusterName} indexName={editing} closeModal={() => setEditing('')} />}
    </VStack>
  )
}

export default CDCIndexes
