import { Box, Flex, Text } from '@chakra-ui/react'
import React, { useState } from 'react'
import styles from './styles.module.scss'
import { useDispatch, useSelector } from 'react-redux'
import TableType2 from '../../components/TableType2'
import { setSetting, switchSetting } from '../../redux/settingsSlice'
import RMSwitch from '../../components/RMSwitch'
import TextForm from '../../components/TextForm'
import RMIconButton from '../../components/RMIconButton'
import CommonModal from '../../components/Modals/CommonModal'
import ConfirmModal from '../../components/Modals/ConfirmModal'
import RMButton from '../../components/RMButton'
import { clusterService } from '../../services/clusterService'
import modalStyles from '../../components/Modals/styles.module.scss'
import Markdown from 'react-markdown'
import remarkGfm from 'remark-gfm'
import { HiQuestionMarkCircle } from 'react-icons/hi'
import AnalyticChildIndexes from './AnalyticChildIndexes'

// The analytic child (CDC_CORE.md): its destination plugin and tables, the CDC core settings
// of a ColumnStore or analytic child (its source, checkpoint and merge intervals), and the
// indexes of its denormalize mode.

// a carried table of this many rows or more: a merge interval of an hour costs far less than
// applying each checkpoint to a destination without indexes (each key batch scans the table)
const MERGE_HINT_ROWS = 3000000

// selects: replication-plugin-tables (schema.table or schema.*, comma separated) takes schema.table
export function analyticChildSelects(patterns, schema, table) {
  return (patterns || '').split(',').some((p) => {
    const [s, t] = p.trim().split('.')
    return s && t && s.toLowerCase() === (schema || '').toLowerCase() && (t === '*' || t.toLowerCase() === (table || '').toLowerCase())
  })
}

function AnalyticChildSettings({ selectedCluster, user }) {
  const [rotateConfirm, setRotateConfirm] = useState(false)
  const [rotateResult, setRotateResult] = useState('')
  const dispatch = useDispatch()
  const schema = useSelector((state) => state.cluster?.shardSchema)
  const [action, setAction] = useState({ title: '', body: <></> })
  const [isCommonModalOpen, setIsCommonModalOpen] = useState(false)
  const conf = selectedCluster?.config || {}
  const name = selectedCluster?.name
  const readOnly = user?.grants['cluster-settings'] == false

  const openInfoModal = (title, content) => {
    setAction({ title, body: <Box className={modalStyles.infoTooltip}><Markdown remarkPlugins={[remarkGfm]}>{content}</Markdown></Box> })
    setIsCommonModalOpen(true)
  }
  const h = (content, title) => <RMIconButton icon={HiQuestionMarkCircle} onClick={() => openInfoModal(title, content)} iconFontsize='1rem' variant='ghost' style={{ opacity: 0.5, minWidth: '1.5rem', height: '1.5rem' }} />

  const big = (Array.isArray(schema) ? schema : []).filter((t) => (t?.table_rows || 0) >= MERGE_HINT_ROWS && analyticChildSelects(conf.replicationPluginTables, t.table_schema, t.table_name))

  const hDestination = `**Destination Plugin**\n\nMakes this child cluster an analytic child: the destination plugin (\`replplugin-<name>\`, installed with replication-manager) makes the copies of the tables listed in Copied Tables in its engine, at the next seed from the parent, on this cluster only (never on the parent), and feeds them from the parent's binlog.\nA table the destination cannot hold stays as it is, replicated natively, with a schema state giving the reason.\nAdds the configurator tags the plugin's manifest names. An enterprise plugin needs an enterprise plan. Empty: none.\n\nConfig: \`replication-plugin-destination\``
  const hTables = `**Copied Tables**\n\nThe tables the destination plugin copies, comma separated: \`schema.table\` or \`schema.*\`. Read at the next seed from the parent.\n\nConfig: \`replication-plugin-tables\``
  const hSource = `**Replication Plugin Source**\n\nThe parent server whose binlog the replication plugin reads.\n- \`master\`: the parent's master, followed after a failover or a switchover.\n- \`host:port\`: a dedicated replica of the parent (binlog_format ROW, binlog_row_image FULL, log_slave_updates ON, GTID). If it is lost, the plugin pauses with a state: it never moves to another server by itself.\n\nConfig: \`replication-plugin-source\``
  const hCheckpoint = `**Checkpoint Interval**\n\nSeconds of the parent's binlog per checkpoint of the replication plugin: the freshness of the copies when the merge interval is 0.\n\nConfig: \`replication-plugin-checkpoint-interval\``
  const hMerge = `**Merge Interval**\n\nYour choice of freshness against cost, for the indexes whose engine has a consolidated apply: ColumnStore and DuckDB (the staging merged by deleting the changed keys and bulk-loading the rows) and S3 (consolidated by partition: the partition touched rebuilt and swapped in). A row engine (InnoDB, Aria, TidesDB, RocksDB) applies the events as they come and needs no merge interval.\n0: each checkpoint is applied to the copies (freshness of a few seconds).\nMore: each checkpoint goes to an InnoDB staging on this cluster, merged into the copies every this many seconds.\nOn a destination without indexes every batch of keys of a checkpoint scans its table: for tables of a few million rows or more, or a busy parent, 3600 (one hour) costs far less.\nThe default of the indexes: an index with its own merge interval (the index settings) keeps it.\n\nConfig: \`replication-plugin-merge-interval\``
  const hMergeMax = `**Merge Interval Max**\n\nThe longest merge period of an index that merges its staging (ColumnStore, DuckDB, S3). The period self-tunes: it is the merge interval while the merges are quick, and twice the average merge duration (a moving average of the last merges) when they take longer, so that at most half of the time goes to merging; the next merge is counted from the end of the last one. Above this maximum the period is held here and the staging grows between merges: WARN0375 says so.\n0: 3600 s. At most 86400. Equal to the merge interval: the self-tuning is off (the period is the merge interval).\nThe default of the indexes: an index with its own maximum (the index settings) keeps it.\n\nConfig: \`replication-plugin-merge-interval-max\``
  const hPackThreads = `**Pack Threads**\n\nThe partitions of a new version packed (packed Aria) or published to S3 at once when its load ends, each written by one session into an Aria table of its own. 0: Init Threads. Aria's writes on one server do not add up past a few writers (16 at once crawled with the Aria page cache full of dirty pages): lower it when the pack is slower than the load. 0 to 64.\n\nConfig: \`replication-plugin-pack-threads\``
  const hDdlTimeout = `**DDL Timeout**\n\nSeconds one long statement on the target may run: a pack or convert ALTER, a partition's rebuild, a load table's rebuild. The target's statements are bounded by this deadline, never by a driver read timeout. 0: each statement's default (30 min a rebuild, 10 min a load table's preparation).\n\nConfig: \`replication-plugin-ddl-timeout\``
  const hSwitchTimeout = `**Switch Timeout**\n\nSeconds a version's switch (its RENAME or EXCHANGE, waiting for the readers' metadata locks) may wait on the target. 0: 600.\n\nConfig: \`replication-plugin-switch-timeout\``
  const hManticorePerPartition = `**Manticore Table Per Partition**\n\nOn (default), a Manticore index with a partitioning (partition column and period) is written into one real-time table per partition, <table>_<partition>, under a distributed table named <table> that the queries read: the partitions are written in parallel. Off, one real-time table. Applied at the index's next initial load or reload.\n\nConfig: \`replication-plugin-manticore-per-partition\``
  const hManticoreRtMem = `**Manticore RAM Chunk**\n\nEach Manticore real-time table's rt_mem_limit in MB. 0: a quarter of the app's memory over its partitions (one table: 1/32 of it), 128 MB to 2 GB. Applied at the index's next initial load or reload.\n\nConfig: \`replication-plugin-manticore-rt-mem-limit\``
  const hRebuildThreads = `**Rebuild Threads**\n\nThe partitions a destination rebuilds at once (the S3 archive), independent of the init threads (1 to 64). 1 by default: MariaDB 12.3's S3 engine crashes when several rebuilds open the same S3 table.\n\nConfig: \`replication-plugin-rebuild-threads\``
  const hRestoreBatch = `**Init Part Size (GB)**\n\nThe size of one part of an index's init, a build or a reload, in GB: a part is cut when its rows' encoded bytes reach it, whatever the rows' width (a narrow row and a JSON document differ a hundred times); the last part is smaller. The parts are spooled to disk on both sides, never held in memory; a reader loads Init Threads parts at once, one writer each, bounded by the spool's room. 1 by default, 0.01 to 4 (0.25 for 256 MB). A seed's restore checkpoint takes it up to 256 MB.\n\nConfig: \`replication-plugin-restore-batch-gb\``
  const hSpoolMax = `**Spool Max (GB)**\n\nWhen the source is read by one session (its user lacks the BACKUP privilege, or Init Threads is 1), a build reads it with one streamed SELECT, never paused: the parts it cuts wait on disk, in the spool, for their upload. This caps the spool, in GB; past it, or under 10% free space on its filesystem, the build fails with the reason in the index status and is tried again later. 64 by default. 0: one session reads the source by key ranges instead, pausing between them (slower, no spool).\n\nConfig: \`replication-plugin-spool-max-gb\``
  const hMaxPending = `**Max Pending (MB)**\n\nThe most compressed checkpoints, in MB, the publisher of an index holds in its local queue before its reader applies them; past it the publisher waits (the index status says so). It must hold two load windows (Init Threads parts each, a part of a gigabyte compressing to about a quarter), or the reader loads fewer parts at once than its threads. 0 (default): max(1024, Init Threads x 512). 64 to 1048576.\n\nConfig: \`replication-plugin-max-pending-mb\``
  const hInitWriterMem = `**Init Writer Memory (MB)**\n\nThe memory an index init's writers may take on the target at once: the plugin runs at most this over the engine's cost per writer (a MyRocks load session counts 160 MB in one transaction, 64 MB when it commits every MyRocks Commit Rows rows), never more than Init Threads; the index status says so when it bounds them. 0 (default): an eighth of the database's memory.\n\nConfig: \`replication-plugin-init-writer-memory-mb\``
  const hSortKeyMem = `**Sort Key Memory (MB)**\n\nThe memory the sort of one version part by its index's Sort key may take in its replication plugin (32 bytes a row: 256 MB holds about 8M rows; one part sorted at a time). A part with more rows is sorted in runs of what it holds, each sorted alone, and the index status says so (WARN0385): raise this, or lower Init Part Size. 256 by default (0: 256).\n\nConfig: \`replication-plugin-sort-key-memory-mb\``
  const hRocksdbCommitRows = `**MyRocks Commit Rows**\n\nA new version's parts (a build or a reload) loaded into a MyRocks table commit every this many rows: rocksdb_commit_in_the_middle and rocksdb_bulk_load_size are set on the load's session only, and given back after. In one transaction per part MyRocks holds the whole part in memory and writes it at the commit, so the writers' commits never group and a load writes as one stream (a version took 2.5 times InnoDB's time); small commits group, and a writer costs about a third of the memory, so more writers fit in Init Writer Memory. A part cut by a failure leaves rows in the new version's table only, never the live one: the part is applied again with its keys deleted first, and the version's count is checked against the source before it goes live. The live changes keep one transaction each. 0: one transaction per part. 1000 by default (a commit under 1 MB, which MyRocks writes together with the others').\n\nConfig: \`replication-plugin-rocksdb-commit-rows\``
  const hLoadPkOrder = `**Load In Primary Key Order**\n\nA build loads each partition of a new version into a table of its own. On, that table has one writer at a time (the build's writers work on different partitions), so its rows land on contiguous pages: a scan that reads from disk then uses InnoDB's read-ahead. Off, a large part's rows of one partition are loaded in slices at once, which interleaves their pages (a cold scan of a 7.4M-row partition took 16 s instead of 3 s). On by default.\n\nConfig: \`replication-plugin-load-pk-order\``
  const hColumnstoreCpimport = `**ColumnStore Versions By cpimport**\n\nA ColumnStore index's new version (a build or a reload) is loaded by cpimport on the database node instead of LOAD DATA: the plugin streams the rows to the server's jobs, which run cpimport (about ten times faster: LOAD DATA feeds ColumnStore row by row from one server thread). The jobs check the node first (/dev/shm of 1 GB or more, the ColumnStore ports, cpimport in the engines bundle); when the check fails the version is loaded with LOAD DATA and the server shows why. A load that breaks builds the version again with LOAD DATA. Needs the API jobs mode. Off by default.\n\nConfig: \`replication-plugin-columnstore-cpimport\``
  const hInitLanes = `**Read The Init In Lanes**\n\nWhen a build reads its source with several sessions, it reads lanes of the index's driving key at once: one lane per partition of the destination when it is partitioned by that key's leading column (a warehouse range), else equal spans of the key, each lane in key order. A part then holds the rows of several partitions, and the child writes them at once, one writer per partition. Off, the key is read in order, so the parts of one partition come one after the other and the child writes one or two partitions at a time. On by default.\n\nConfig: \`replication-plugin-init-lanes\``
  const hLoadPkRebuild = `**Rebuild In Primary Key Order**\n\nOn, each InnoDB partition table of a new version is also rebuilt in primary-key order (ALTER TABLE ... FORCE, Init Threads at once) before it joins the version: a second write of the whole version, which took longer than the load itself on a slow disk. Other engines are never rebuilt (RocksDB keeps its rows in key order itself; an Aria or S3 table is read in file order). Off by default.\n\nConfig: \`replication-plugin-load-pk-rebuild\``
  const hIndexPkOnly = `**Index Target Primary Key Only**\n\nOn (default), a denormalized index's table on the target is made with its primary key only. When a joined table changes (a customer, an item), the publisher finds on the source the index rows it reaches, through the index's first table (its foreign key column, which must be indexed on the source), and sends them as deletes by primary key before the new rows: the target is never searched by another key. Every row then writes one key instead of one per joined table, which is what bounds the load of a large index. An index the source cannot resolve this way (a join through another table, an outer join, a foreign key without an index on the source) keeps one lookup key per joined table, and its status says why. Off, every index keeps those keys, as before. A table keeps the keys it was made with until its next reload; after turning this off, reload the indexes made without them.\n\nConfig: \`replication-plugin-index-pk-only\``
  const hThreads = `**Init Threads**\n\nThe workers that load an index's init on this child, one partition of its destination each at a time (1 to 64).\n\nConfig: \`replication-plugin-threads\``

  const dataObject = [
    { clusterSetting: 'replication-plugin-destination', key: 'Destination Plugin', help: h(hDestination, 'Destination Plugin'), value: (<TextForm value={conf.replicationPluginDestination} regexPattern={'^[A-Za-z0-9_-]*$'} confirmTitle={'Confirm replication-plugin-destination to '} onSave={(v) => dispatch(setSetting({ clusterName: name, setting: 'replication-plugin-destination', value: v }))} />) },
    { clusterSetting: 'replication-plugin-tables', key: 'Copied Tables', help: h(hTables, 'Copied Tables'), value: (<TextForm value={conf.replicationPluginTables} regexPattern={'^([^.,\\s]+\\.[^.,\\s]+)(\\s*,\\s*[^.,\\s]+\\.[^.,\\s]+)*$'} confirmTitle={'Confirm replication-plugin-tables to '} onSave={(v) => dispatch(setSetting({ clusterName: name, setting: 'replication-plugin-tables', value: v }))} />) },
    { clusterSetting: 'replication-plugin-source', key: 'Replication Plugin Source', help: h(hSource, 'Replication Plugin Source'), value: (<TextForm value={conf.replicationPluginSource || 'master'} confirmTitle={'Confirm replication-plugin-source to '} onSave={(v) => dispatch(setSetting({ clusterName: name, setting: 'replication-plugin-source', value: v }))} />) },
    { clusterSetting: 'replication-plugin-checkpoint-interval', key: 'Checkpoint Interval (s)', help: h(hCheckpoint, 'Checkpoint Interval'), value: (<TextForm value={String(conf.replicationPluginCheckpointInterval ?? 10)} regexPattern={'^[1-9][0-9]*$'} confirmTitle={'Confirm replication-plugin-checkpoint-interval to '} onSave={(v) => dispatch(setSetting({ clusterName: name, setting: 'replication-plugin-checkpoint-interval', value: v }))} />) },
    { clusterSetting: 'replication-plugin-threads', key: 'Init Threads', help: h(hThreads, 'Init Threads'), value: (<TextForm value={String(conf.replicationPluginThreads || 2)} regexPattern={'^([1-9]|[1-5][0-9]|6[0-4])$'} confirmTitle={'Confirm replication-plugin-threads to '} onSave={(v) => dispatch(setSetting({ clusterName: name, setting: 'replication-plugin-threads', value: v }))} />) },
    { clusterSetting: 'replication-plugin-restore-batch-gb', key: 'Init Part Size (GB)', help: h(hRestoreBatch, 'Init Part Size'), value: (<TextForm value={String(conf.replicationPluginRestoreBatchGb || 1)} regexPattern={'^(0\\.0[1-9]|0\\.[1-9][0-9]?|[1-3](\\.[0-9]{1,2})?|4(\\.0{1,2})?)$'} confirmTitle={'Confirm replication-plugin-restore-batch-gb to '} onSave={(v) => dispatch(setSetting({ clusterName: name, setting: 'replication-plugin-restore-batch-gb', value: v }))} />) },
    { clusterSetting: 'replication-plugin-spool-max-gb', key: 'Spool Max (GB)', help: h(hSpoolMax, 'Spool Max'), value: (<TextForm value={String(conf.replicationPluginSpoolMaxGb ?? 64)} regexPattern={'^[0-9]+(\\.[0-9]{1,2})?$'} confirmTitle={'Confirm replication-plugin-spool-max-gb to '} onSave={(v) => dispatch(setSetting({ clusterName: name, setting: 'replication-plugin-spool-max-gb', value: v }))} />) },
    { clusterSetting: 'replication-plugin-init-writer-memory-mb', key: 'Init Writer Memory (MB)', help: h(hInitWriterMem, 'Init Writer Memory'), value: (<TextForm value={String(conf.replicationPluginInitWriterMemoryMb || 0)} regexPattern={'^[0-9]{1,7}$'} confirmTitle={'Confirm replication-plugin-init-writer-memory-mb to '} onSave={(v) => dispatch(setSetting({ clusterName: name, setting: 'replication-plugin-init-writer-memory-mb', value: v }))} />) },
    { clusterSetting: 'replication-plugin-sort-key-memory-mb', key: 'Sort Key Memory (MB)', help: h(hSortKeyMem, 'Sort Key Memory'), value: (<TextForm value={String(conf.replicationPluginSortKeyMemoryMb ?? 256)} regexPattern={'^[0-9]{1,5}$'} confirmTitle={'Confirm replication-plugin-sort-key-memory-mb to '} onSave={(v) => dispatch(setSetting({ clusterName: name, setting: 'replication-plugin-sort-key-memory-mb', value: v }))} />) },
    { clusterSetting: 'replication-plugin-rocksdb-commit-rows', key: 'MyRocks Commit Rows', help: h(hRocksdbCommitRows, 'MyRocks Commit Rows'), value: (<TextForm value={String(conf.replicationPluginRocksdbCommitRows ?? 1000)} regexPattern={'^[0-9]{1,8}$'} confirmTitle={'Confirm replication-plugin-rocksdb-commit-rows to '} onSave={(v) => dispatch(setSetting({ clusterName: name, setting: 'replication-plugin-rocksdb-commit-rows', value: v }))} />) },
    { clusterSetting: 'replication-plugin-max-pending-mb', key: 'Max Pending (MB)', help: h(hMaxPending, 'Max Pending'), value: (<TextForm value={String(conf.replicationPluginMaxPendingMb || 0)} regexPattern={'^(0|6[4-9]|[7-9][0-9]|[1-9][0-9]{2,6})$'} confirmTitle={'Confirm replication-plugin-max-pending-mb to '} onSave={(v) => dispatch(setSetting({ clusterName: name, setting: 'replication-plugin-max-pending-mb', value: v }))} />) },
    { clusterSetting: 'replication-plugin-load-pk-order', key: 'Load In Primary Key Order', help: h(hLoadPkOrder, 'Load In Primary Key Order'), value: (<RMSwitch isChecked={conf.replicationPluginLoadPkOrder} isDisabled={readOnly} confirmTitle={'Confirm switch settings for replication-plugin-load-pk-order?'} onChange={() => dispatch(switchSetting({ clusterName: name, setting: 'replication-plugin-load-pk-order' }))} />) },
    { clusterSetting: 'replication-plugin-columnstore-cpimport', key: 'ColumnStore Versions By cpimport', help: h(hColumnstoreCpimport, 'ColumnStore Versions By cpimport'), value: (<RMSwitch isChecked={conf.replicationPluginColumnstoreCpimport} isDisabled={readOnly} confirmTitle={'Confirm switch settings for replication-plugin-columnstore-cpimport?'} onChange={() => dispatch(switchSetting({ clusterName: name, setting: 'replication-plugin-columnstore-cpimport' }))} />) },
    { clusterSetting: 'replication-plugin-init-lanes', key: 'Read The Init In Lanes', help: h(hInitLanes, 'Read The Init In Lanes'), value: (<RMSwitch isChecked={conf.replicationPluginInitLanes} isDisabled={readOnly} confirmTitle={'Confirm switch settings for replication-plugin-init-lanes?'} onChange={() => dispatch(switchSetting({ clusterName: name, setting: 'replication-plugin-init-lanes' }))} />) },
    { clusterSetting: 'replication-plugin-load-pk-rebuild', key: 'Rebuild In Primary Key Order', help: h(hLoadPkRebuild, 'Rebuild In Primary Key Order'), value: (<RMSwitch isChecked={conf.replicationPluginLoadPkRebuild} isDisabled={readOnly} confirmTitle={'Confirm switch settings for replication-plugin-load-pk-rebuild?'} onChange={() => dispatch(switchSetting({ clusterName: name, setting: 'replication-plugin-load-pk-rebuild' }))} />) },
    { clusterSetting: 'replication-plugin-index-pk-only', key: 'Index Target Primary Key Only', help: h(hIndexPkOnly, 'Index Target Primary Key Only'), value: (<RMSwitch isChecked={conf.replicationPluginIndexPkOnly} isDisabled={readOnly} confirmTitle={'Confirm switch settings for replication-plugin-index-pk-only?'} onChange={() => dispatch(switchSetting({ clusterName: name, setting: 'replication-plugin-index-pk-only' }))} />) },
    { clusterSetting: 'replication-plugin-pack-threads', key: 'Pack Threads', help: h(hPackThreads, 'Pack Threads'), value: (<TextForm value={String(conf.replicationPluginPackThreads || 0)} regexPattern={'^([0-9]|[1-5][0-9]|6[0-4])$'} confirmTitle={'Confirm replication-plugin-pack-threads to '} onSave={(v) => dispatch(setSetting({ clusterName: name, setting: 'replication-plugin-pack-threads', value: v }))} />) },
    { clusterSetting: 'replication-plugin-ddl-timeout', key: 'DDL Timeout', help: h(hDdlTimeout, 'DDL Timeout'), value: (<TextForm value={String(conf.replicationPluginDdlTimeout || 0)} regexPattern={'^[0-9]{1,5}$'} confirmTitle={'Confirm replication-plugin-ddl-timeout to '} onSave={(v) => dispatch(setSetting({ clusterName: name, setting: 'replication-plugin-ddl-timeout', value: v }))} />) },
    { clusterSetting: 'replication-plugin-switch-timeout', key: 'Switch Timeout', help: h(hSwitchTimeout, 'Switch Timeout'), value: (<TextForm value={String(conf.replicationPluginSwitchTimeout || 0)} regexPattern={'^[0-9]{1,5}$'} confirmTitle={'Confirm replication-plugin-switch-timeout to '} onSave={(v) => dispatch(setSetting({ clusterName: name, setting: 'replication-plugin-switch-timeout', value: v }))} />) },
    { clusterSetting: 'replication-plugin-manticore-per-partition', key: 'Manticore Table Per Partition', help: h(hManticorePerPartition, 'Manticore Table Per Partition'), value: (<RMSwitch isChecked={conf.replicationPluginManticorePerPartition} isDisabled={readOnly} confirmTitle={'Confirm switch settings for replication-plugin-manticore-per-partition?'} onChange={() => dispatch(switchSetting({ clusterName: name, setting: 'replication-plugin-manticore-per-partition' }))} />) },
    { clusterSetting: 'replication-plugin-manticore-rt-mem-limit', key: 'Manticore RAM Chunk', help: h(hManticoreRtMem, 'Manticore RAM Chunk'), value: (<TextForm value={String(conf.replicationPluginManticoreRtMemLimit || 0)} regexPattern={'^[0-9]{1,5}$'} confirmTitle={'Confirm replication-plugin-manticore-rt-mem-limit to '} onSave={(v) => dispatch(setSetting({ clusterName: name, setting: 'replication-plugin-manticore-rt-mem-limit', value: v }))} />) },
    { clusterSetting: 'replication-plugin-rebuild-threads', key: 'Rebuild Threads', help: h(hRebuildThreads, 'Rebuild Threads'), value: (<TextForm value={String(conf.replicationPluginRebuildThreads || 1)} regexPattern={'^([1-9]|[1-5][0-9]|6[0-4])$'} confirmTitle={'Confirm replication-plugin-rebuild-threads to '} onSave={(v) => dispatch(setSetting({ clusterName: name, setting: 'replication-plugin-rebuild-threads', value: v }))} />) },
    {
      clusterSetting: 'replication-plugin-merge-interval',
      key: 'Merge Interval (s)',
      help: h(hMerge, 'Merge Interval'),
      value: (
        <Box>
          <TextForm value={String(conf.replicationPluginMergeInterval ?? 0)} regexPattern={'^[0-9]+$'} confirmTitle={'Confirm replication-plugin-merge-interval to '} onSave={(v) => dispatch(setSetting({ clusterName: name, setting: 'replication-plugin-merge-interval', value: v }))} />
          {conf.replicationPluginDestination && !conf.replicationPluginMergeInterval && big.length > 0 && (
            <Text fontSize='sm' color='orange.500'>
              {`${big.map((t) => `${t.table_schema}.${t.table_name}`).join(', ')}: over ${MERGE_HINT_ROWS / 1000000} million rows, a merge interval of 3600 (one hour) costs far less than applying each checkpoint`}
            </Text>
          )}
        </Box>
      )
    },
    { clusterSetting: 'replication-plugin-merge-interval-max', key: 'Merge Interval Max (s)', help: h(hMergeMax, 'Merge Interval Max'), value: (<TextForm value={String(conf.replicationPluginMergeIntervalMax || 3600)} regexPattern={'^[0-9]+$'} confirmTitle={'Confirm replication-plugin-merge-interval-max to '} onSave={(v) => dispatch(setSetting({ clusterName: name, setting: 'replication-plugin-merge-interval-max', value: v }))} />) }
  ]

  return (
    <>
      <Flex justify='space-between' gap='0'>
        <TableType2 dataArray={dataObject} className={styles.tableWithHelp} helpColumn={true} />
      </Flex>
      {conf.replicationPluginDestination && <AnalyticChildIndexes clusterName={name} readOnly={readOnly} />}
      {conf.replicationPluginDestination && (
        <Flex gap='2' mt='2' align='center' wrap='wrap'>
          <RMButton isDisabled={user?.grants?.['cluster-replication'] == false} onClick={() => setRotateConfirm(true)}>Rotate Spider Link Passwords</RMButton>
          {rotateResult && <Text fontSize='sm'>{rotateResult}</Text>}
        </Flex>
      )}
      {rotateConfirm && (
        <ConfirmModal
          isOpen={rotateConfirm}
          closeModal={() => setRotateConfirm(false)}
          title={'Give every Spider link of this child (the fronts of S3, packed Aria and sliced indexes, the parallel views) a new password? Each front reading through a key is locked, its key made again, then the front flushed: none keeps the old password. The passwords are never shown.'}
          onConfirmClick={async () => {
            setRotateConfirm(false)
            try {
              const { data, status } = await clusterService.rotateSpiderLinks(name)
              setRotateResult(status === 200 ? `Rotated: ${Object.entries(data || {}).map(([s, k]) => `${s} (${k.length} keys)`).join(', ') || 'no link'}` : String(data || `HTTP ${status}`))
            } catch (e) {
              setRotateResult(String(e?.message || 'Request failed'))
            }
          }}
        />
      )}
      <CommonModal isOpen={isCommonModalOpen} closeModal={() => setIsCommonModalOpen(false)} title={action.title} body={action.body} size='xl' />
    </>
  )
}

export default AnalyticChildSettings
