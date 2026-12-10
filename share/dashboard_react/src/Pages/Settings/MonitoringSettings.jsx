import { Box, Flex } from '@chakra-ui/react'
import React, { useState } from 'react'
import styles from './styles.module.scss'
import RMSwitch from '../../components/RMSwitch'
import { useDispatch, useSelector } from 'react-redux'
import TableType2 from '../../components/TableType2'
import TabItems from '../../components/TabItems'
import SectionFrame from '../../components/SectionFrame'
import { setSetting, switchSetting } from '../../redux/settingsSlice'
import TextForm from '../../components/TextForm'
import NumberInput from '../../components/NumberInput'
import RMSlider from '../../components/Sliders/RMSlider'
import CommonModal from '../../components/Modals/CommonModal'
import modalStyles from '../../components/Modals/styles.module.scss'
import Markdown from 'react-markdown'
import remarkGfm from 'remark-gfm'
import { HiQuestionMarkCircle } from 'react-icons/hi'
import RMIconButton from '../../components/RMIconButton'

function MonitoringSettings({ selectedCluster, user, openConfirmModal, part }) {
  const dispatch = useDispatch()
  const [action, setAction] = useState({ title: '', body: <></> })
  const [isCommonModalOpen, setIsCommonModalOpen] = useState(false)

  const openInfoModal = (title, content) => {
    setAction({ title, body: <Box className={modalStyles.infoTooltip}><Markdown remarkPlugins={[remarkGfm]}>{content}</Markdown></Box> })
    setIsCommonModalOpen(true)
  }

  const h = (content, title) => (
    <RMIconButton icon={HiQuestionMarkCircle} onClick={() => openInfoModal(title, content)} iconFontsize='1rem' variant='ghost' style={{ opacity: 0.5, minWidth: '1.5rem', height: '1.5rem' }} />
  )

  const [tab, setTab] = useState(0)
  const { settings: { monPauseLoading, monCaptureLoading, monSchemaChangeLoading, monInnoDBLoading, monVarDiffLoading, monProcessListLoading, captureTriggerLoading, monIgnoreErrLoading, monBinlogEventsLoading } } = useSelector((state) => state)

  const sw = (setting, configKey, loading) =>
    <RMSwitch confirmTitle={`Confirm switch settings for ${setting}?`} onChange={() => dispatch(switchSetting({ clusterName: selectedCluster?.name, setting }))} isDisabled={user?.grants['cluster-settings'] == false} isChecked={selectedCluster?.config?.[configKey]} loading={loading} />

  const hAppProduct = `**App Product Monitors**\n\nChecks the apps whose \`app-monitor-mode\` names a product (\`redis\` for Valkey and Redis, \`memcached\`, \`manticore\`, \`elasticsearch\`, \`kafka\`, \`rabbitmq\`, \`clickhouse\`, \`php\`) with that product's monitor plugin: version, memory, hit ratio, clients, persistence and replication, with their states.\nOff: these apps are probed on their port only.\n\nConfig: \`monitor-app-product\``
  const hPause = `**Monitoring Pause**\n\nTemporarily suspends all monitoring cycles for this cluster.\nUseful during planned maintenance windows to avoid spurious alerts or unintended failovers.\n\nConfig: \`monitoring-pause\``
  const hResolveServerIP = `**Monitoring Resolve Server IP**\n\nRe-resolves a database server's hostname to an IP on every reconnect after an outage, keeping the server's tracked IP current.\n\nUsed by \`haproxy-mode: externalcheck\` (HAProxy's external-check scripts report a resolved IP, not the configured hostname) and \`haproxy-mode: runtimeapi\` (drives HAProxy's Runtime API with a real, current IP). Matters most on Kubernetes, where a pod restart hands out a brand-new address; OpenSVC/Docker addresses are typically stable across restarts.\n\nOnly triggers on a down-to-up transition, not every monitoring tick. Disable to skip this DNS lookup entirely.\n\nConfig: \`monitoring-resolve-server-ip\``
  const hCapture = `**Monitoring Capture On Error**\n\nCaptures a full diagnostic snapshot every time an error state is detected.\nThe snapshot includes SHOW FULL PROCESSLIST, SHOW ENGINE INNODB STATUS, and replication status.\nSnapshots are written to JSON files in the cluster working directory.\n\nConfig: \`monitoring-capture\``
  const hCaptureTrigger = `**Monitoring Capture On Error Trigger**\n\nComma-separated list of error codes that restrict when a capture snapshot is taken.\nLeave empty to capture on every error state transition.\n\nExample: \`ERR00001,ERR00002\`\n\nConfig: \`monitoring-capture-trigger\``
  const hIgnoreErrors = `**Monitoring Ignore Error List**\n\nComma-separated list of error or warning codes that replication-manager will silently suppress.\n\nExample: \`WARN0001,ERR00042\`\n\nConfig: \`monitoring-ignore-errors\``
  const hSchema = `**Monitoring Schema**\n\nTracks DDL changes (CREATE, ALTER, DROP) on all schemas.\nRequires Monitoring Schema Columns and/or Monitoring Schema Indexes to also be enabled for full coverage.\n\nConfig: \`monitoring-schema-change\``
  const hSchemaColumns = `**Monitoring Schema Columns**\n\nIncludes column-level changes in the schema diff.\nRequires Monitoring Schema to be enabled.\n\nConfig: \`monitoring-schema-columns\``
  const hSchemaIndexes = `**Monitoring Schema Indexes**\n\nIncludes index-level changes in the schema diff.\nRequires Monitoring Schema to be enabled.\n\nConfig: \`monitoring-schema-indexes\``
  const hSchemaEvents = `**Monitoring Schema Events**\n\nIncludes scheduled database events (MySQL/MariaDB EVENT objects) in the schema diff: an event missing on a replica, only on a replica, with a different definition (CRC64), definer, or enabled/disabled status is reported in the schema warnings (WARN0164) and in the Scheduled Database Events section of the Schema tab. Event definitions are compared by checksum and never shown. Not supported for PostgreSQL.\nRequires Monitoring Schema to be enabled; replicas are compared with Monitoring Schema On Replicas.\n\nConfig: \`monitoring-schema-events\``
  const hSchemaEventsPageSize = `**Monitoring Schema Events Page Size**\n\nMaximum number of scheduled database events returned by one schema-scan query. Replication-manager reads every page up to the configured event maximum.\nDefault: **1000**.\n\nConfig: \`monitoring-schema-events-page-size\``
  const hSchemaEventsMax = `**Monitoring Schema Events Maximum**\n\nMaximum scheduled database events retained for one server's schema snapshot. If a server has more events, its collection is unavailable and it is not compared, preventing a partial drift result or unbounded monitor storage.\nDefault and maximum: **10000**.\n\nConfig: \`monitoring-schema-events-max\``
  const hSchemaIgnore = `**Monitoring Schema Ignore Tables**\n\nComma-separated list of tables (in \`schema.table\` format) to exclude from schema change monitoring.\n\nExample: \`mydb.audit_log,mydb.temp_import\`\n\nConfig: \`monitoring-schema-ignore-tables\``
  const hSchemaScanTimeout = `**Monitoring Schema Scan Timeout**\n\nMaximum time in seconds to wait for a schema metadata query to complete.\nDefault: **30 seconds**. Increase for servers with very large numbers of tables.\n\nConfig: \`monitoring-schema-scan-timeout\``
  const hDnsTimeout = `**Database Servers DNS Timeout**\n\nMaximum time in seconds to wait when resolving a database server hostname to an IP address.\nBounds the failure path only: a flaky or unreachable DNS server fails fast instead of retrying across all configured nameservers.\nDefault: **5 seconds**.\n\nConfig: \`db-servers-dns-timeout\``
  const hMonitorExtraPort = `**Database Servers Monitor Extra Port**\n\nPort of replication-manager's own connections to the databases, for MariaDB \`extra_port\`: repman keeps monitoring when \`max_connections\` is reached.\nOnly repman's connections move: proxies, replication and the backup tools keep the port of \`db-servers-hosts\`, the one applications use.\nWhen the extra port refuses (not enabled on a node, or \`extra_max_connections\` reached), repman monitors on the service port for a minute and raises WARN0267.\nSize \`extra_max_connections\` for repman's connections.\nDefault: **0**, the port of \`db-servers-hosts\`.\n\nConfig: \`db-servers-monitor-extra-port\``
  const hVarDiff = `**Monitoring Variable Diff**\n\nCompares global variables between master and slaves to detect configuration drift across servers (spatial diff).\n\nConfig: \`monitoring-variable-diff\``
  const hVarChange = `**Monitoring Variable Change**\n\nDetects when a server variable changes over time on any server (temporal diff, e.g. someone runs SET GLOBAL).\nDistinct from Variable Diff which compares master vs slaves.\n\nConfig: \`monitoring-variable-change\``
  const hVarChangeScript = `**Monitoring Variable Change Script**\n\nExternal script called when a variable change is detected.\nReceives cluster name and server URL as arguments, variable diff on stdin.\n\nConfig: \`monitoring-variable-change-script\``
  const hVarChangeIgnore = `**Monitoring Variable Change Ignore**\n\nComma-separated list of variable names to exclude from temporal change detection.\nMerged with auto-detected variables from GLOBAL_VALUE_ORIGIN on MariaDB 10.1+ and performance_schema.variables_info on MySQL 8.0+.\n\nConfig: \`monitoring-variable-change-ignore\``
  const hAddMonitorScript = `**Monitoring Add Monitor Script**\n\nYour own gate on every monitor added to this cluster, database, proxy or app, run before the monitor exists. Arguments: cluster, type (database|proxy|app), name (host:port or the app name), version (the declared image tag), units. Environment: \`REPMAN_MONITOR_TYPE\`, \`REPMAN_MONITOR_NAME\`, \`REPMAN_MONITOR_HOST\`, \`REPMAN_MONITOR_PORT\`, \`REPMAN_MONITOR_VERSION\`, \`REPMAN_MONITOR_FLAVOR\`, \`REPMAN_RESOURCE_CORES\`, \`REPMAN_RESOURCE_MEMORY_MB\`, \`REPMAN_RESOURCE_DISK_GB\`, \`REPMAN_RESOURCE_IOPS\`, \`REPMAN_RESOURCE_UNIT\` (dbu or apu), \`REPMAN_RESOURCE_UNITS\`.\n\nA non-zero exit refuses the add and the first line printed is the reason returned to the API, GUI and assistant; a script that does not answer within 30 s refuses too. Empty: no script.\n\nConfig: \`monitoring-add-monitor-script\``
  const hDropMonitorScript = `**Monitoring Drop Monitor Script**\n\nRun after a database, proxy or app monitor is dropped from this cluster, with the same arguments and environment as the add script, the version being the one the monitor observed. Informative only: its exit code is logged, the drop stands.\n\nConfig: \`monitoring-drop-monitor-script\``
  const hSchemaChangeScript = `**Monitoring Schema Change Script**\n\nExternal script called when a table is created, altered, or dropped.\nReceives cluster, server, schema, table, change type as arguments, column diff on stdin.\n\nConfig: \`monitoring-schema-change-script\``
  const hProcesslist = `**Monitoring Processlist**\n\nEnables collection of SHOW FULL PROCESSLIST on every monitoring cycle.\nRelated: Inactive (include Sleep connections), Transactions (include innodb_trx), Information Schema (use I_S).\n\nConfig: \`monitoring-processlist\``
  const hProcesslistIS = `**Monitoring Processlist Information Schema**\n\nCollects processlist from \`information_schema.processlist\` instead of SHOW FULL PROCESSLIST.\nAvoids the PROCESS privilege restriction on MySQL 8.0+.\n\nConfig: \`monitoring-processlist-information-schema\``
  const hProcesslistInactive = `**Monitoring Processlist Inactive**\n\nIncludes idle connections (Command = Sleep) in the collected processlist.\nDisabled by default to reduce noise.\n\nConfig: \`monitoring-processlist-inactive\``
  const hProcesslistTx = `**Monitoring Processlist Transactions**\n\nJoins active InnoDB transaction details from \`information_schema.innodb_trx\` into the processlist view.\n\nConfig: \`monitoring-processlist-transactions\``
  const hInnoDB = `**Monitoring InnoDB Status**\n\nEnables periodic collection of SHOW ENGINE INNODB STATUS output.\nUseful for diagnosing lock contention, deadlocks, and buffer pool pressure.\n\nConfig: \`monitoring-innodb-status\``
  const hMutex = `**Monitoring InnoDB Mutex**\n\nCollects mutex wait metrics from Performance Schema for InnoDB mutex instruments.\nRequires Performance Schema to be enabled.\n\nConfig: \`monitoring-performance-schema-mutex\``
  const hLatch = `**Monitoring InnoDB Latch**\n\nCollects read-write lock (latch) wait metrics from Performance Schema for InnoDB rw-lock instruments.\nHigh latch waits indicate concurrency bottlenecks.\n\nConfig: \`monitoring-performance-schema-latch\``
  const hPFSMemory = `**Monitoring Performance Schema Memory**\n\nCollects memory instrument metrics from \`performance_schema.memory_summary_global_by_event_name\`.\nExposes per-subsystem memory consumption in the GUI graphs.\n\nConfig: \`monitoring-performance-schema-memory\``
  const hPFSInstruments = `**Monitoring Performance Schema Instruments**\n\nCollects instrument enable/disable state from \`performance_schema.setup_instruments\`.\nUseful to audit which Performance Schema instruments are active on each server.\n\nConfig: \`monitoring-performance-schema-instruments\``
  const hPFSQueries = `**Monitoring Performance Schema Queries**\n\nPeriodic snapshot of \`events_statements_summary_by_digest\`.\nAt each period the digest table is read then truncated, writing a timestamped JSONL snapshot file.\nRequires \`performance_schema = ON\`.\n\nConfig: \`monitoring-performance-schema-queries\``
  const hPFSPeriod = `**Monitoring Performance Schema Queries Period (hours)**\n\nHow many hours between consecutive PFS digest snapshot flushes.\nDefault: **1 hour**.\n\nConfig: \`monitoring-performance-schema-queries-period\``
  const hPFSExplain = `**Monitoring Performance Schema Queries Explain**\n\nRuns EXPLAIN for each query template captured during a PFS snapshot.\nNew templates are prioritised; existing plans are refreshed oldest-first.\nPlans persisted to \`pfs_explain_cache.jsonl\`.\n\nConfig: \`monitoring-performance-schema-queries-explain\``
  const hPFSDelay = `**Monitoring Performance Schema Queries Explain Delay (ms)**\n\nMilliseconds to sleep between consecutive EXPLAIN calls to spread optimizer load.\nDefault: **200 ms**. Set to 0 to disable throttling.\n\nConfig: \`monitoring-performance-schema-queries-explain-delay\``
  const hPFSPurge = `**Monitoring Performance Schema Queries Explain Purge Period (days)**\n\nAge in days after which a cached explain plan is evicted from memory and disk.\nDefault: **30 days**. Set to 0 to keep plans forever.\n\nConfig: \`monitoring-performance-schema-queries-explain-purge-period\``
  const hPFS = `**Monitoring Performance Schema**\n\nMaster switch for Performance Schema based monitoring (Top-Queries digest capture, mutex/latch, memory, instruments).\nTurn OFF to stop the PFS captures live on the next monitoring tick.\n\nConfig: \`monitoring-performance-schema\``
  const hPFSInterval = `**Monitoring Performance Schema Queries Interval (ticks)**\n\nHow often the live Top-Queries digest capture runs, in monitoring ticks (modulo). 0 = disabled.\nThrottles the capture so it does not run on every tick.\n\nConfig: \`monitoring-performance-schema-queries-interval\``

  const hBinlogEvents = `**Monitoring Binlog Events**\n\nEnables incremental scanning of the server binary log for QUERY events.\nRequired by the binlog security plugins (cleartext-password detection, credit-card leak detection).\nUses a persistent BinlogSyncer connection — no extra polling load.\n\nConfig: \`monitoring-binlog-events\``
  const hBinlogEventLogLength = `**Monitoring Binlog Event Log Length**\n\nNumber of QUERY events to keep in the in-memory ring buffer fed to log plugins on each evaluation cycle.\nDefault: **256**. Increase for high-throughput servers where the DDL/DML rate is high.\n\nConfig: \`monitoring-binlog-event-log-length\``

  const hRepStatCapture = `**Monitoring Replication Statistics**\n\nEnables collection of replication lag measurements at regular intervals averaged per hour.\nUsed to detect degrading replica performance over time.\nRequired for Failover Candidate Rate Using Statistics to function.\n\nConfig: \`delay-stat-capture\``
  const hRepStatRotate = `**Monitoring Replication Statistics Rotate**\n\nNumber of hours of delay statistics to retain before rotating.\nDefault: 24 hours. Maximum: 72 hours.\n\nConfig: \`delay-stat-rotate\``

  // the Monitoring settings in tabs (#2268); the labels without the repeated "Monitoring"
  const groups = [
    {
      name: 'General',
      rows: [
        { clusterSetting: 'monitoring-pause', key: 'Monitoring Pause', help: h(hPause, 'Monitoring Pause'), value: sw('monitoring-pause', 'monitoringPause', monPauseLoading) },
        { clusterSetting: 'monitoring-innodb-status', key: 'InnoDB Status', help: h(hInnoDB, 'Monitoring InnoDB Status'), value: sw('monitoring-innodb-status', 'monitoringInnoDBStatus', monInnoDBLoading) },
        { clusterSetting: 'monitoring-add-monitor-script', key: 'Add Monitor Script', help: h(hAddMonitorScript, 'Monitoring Add Monitor Script'), value: <TextForm value={selectedCluster?.config?.monitoringAddMonitorScript} confirmTitle={`Confirm change 'monitoring-add-monitor-script' to: `} onSave={(v) => dispatch(setSetting({ clusterName: selectedCluster?.name, setting: 'monitoring-add-monitor-script', value: v.length === 0 ? '{undefined}' : v }))} /> },
        { clusterSetting: 'monitoring-drop-monitor-script', key: 'Drop Monitor Script', help: h(hDropMonitorScript, 'Monitoring Drop Monitor Script'), value: <TextForm value={selectedCluster?.config?.monitoringDropMonitorScript} confirmTitle={`Confirm change 'monitoring-drop-monitor-script' to: `} onSave={(v) => dispatch(setSetting({ clusterName: selectedCluster?.name, setting: 'monitoring-drop-monitor-script', value: v.length === 0 ? '{undefined}' : v }))} /> }
      ]
    },
    {
      name: 'Capture',
      rows: [
        { clusterSetting: 'monitor-app-product', key: 'App Product Monitors', help: h(hAppProduct, 'App Product Monitors'), value: sw('monitor-app-product', 'monitorAppProduct') },
        { clusterSetting: 'monitoring-capture', key: 'Capture On Error', help: h(hCapture, 'Monitoring Capture On Error'), value: sw('monitoring-capture', 'monitoringCapture', monCaptureLoading) },
        { clusterSetting: 'monitoring-capture-trigger', key: 'Capture On Error Trigger', help: h(hCaptureTrigger, 'Monitoring Capture On Error Trigger'), value: <TextForm value={selectedCluster?.config?.monitoringCaptureTrigger} confirmTitle={`Confirm change 'monitoring-capture-trigger' to `} onSave={(v) => dispatch(setSetting({ clusterName: selectedCluster?.name, setting: 'monitoring-capture-trigger', value: v.length === 0 ? '{undefined}' : v }))} /> },
        { clusterSetting: 'monitoring-ignore-errors', key: 'Ignore Error List', help: h(hIgnoreErrors, 'Monitoring Ignore Error List'), value: <TextForm value={selectedCluster?.config?.monitoringIgnoreErrors} confirmTitle={`Confirm change 'monitoring-ignore-errors' to: `} onSave={(v) => dispatch(setSetting({ clusterName: selectedCluster?.name, setting: 'monitoring-ignore-errors', value: v.length === 0 ? '{undefined}' : v }))} /> }
      ]
    },
    {
      name: 'Schema',
      rows: [
        { clusterSetting: 'monitoring-schema-change', key: 'Schema', help: h(hSchema, 'Monitoring Schema'), value: sw('monitoring-schema-change', 'monitoringSchemaChange', monSchemaChangeLoading) },
        { clusterSetting: 'monitoring-schema-columns', key: 'Schema Columns', help: h(hSchemaColumns, 'Monitoring Schema Columns'), value: sw('monitoring-schema-columns', 'monitoringSchemaColumns', monSchemaChangeLoading) },
        { clusterSetting: 'monitoring-schema-indexes', key: 'Schema Indexes', help: h(hSchemaIndexes, 'Monitoring Schema Indexes'), value: sw('monitoring-schema-indexes', 'monitoringSchemaIndexes', monSchemaChangeLoading) },
        { clusterSetting: 'monitoring-schema-events', key: 'Schema Events', help: h(hSchemaEvents, 'Monitoring Schema Events'), value: sw('monitoring-schema-events', 'monitoringSchemaEvents', monSchemaChangeLoading) },
        { clusterSetting: 'monitoring-schema-events-page-size', key: 'Schema Events Page Size', help: h(hSchemaEventsPageSize, 'Monitoring Schema Events Page Size'), value: <NumberInput value={selectedCluster?.config?.monitoringSchemaEventsPageSize} min={1} max={10000} showEditButton={true} showConfirmModal={true} confirmTitle={`Confirm change 'monitoring-schema-events-page-size' to: `} onConfirm={(v) => dispatch(setSetting({ clusterName: selectedCluster?.name, setting: 'monitoring-schema-events-page-size', value: v.length === 0 ? '1000' : v }))} /> },
        { clusterSetting: 'monitoring-schema-events-max', key: 'Schema Events Maximum', help: h(hSchemaEventsMax, 'Monitoring Schema Events Maximum'), value: <NumberInput value={selectedCluster?.config?.monitoringSchemaEventsMax} min={1} max={10000} showEditButton={true} showConfirmModal={true} confirmTitle={`Confirm change 'monitoring-schema-events-max' to: `} onConfirm={(v) => dispatch(setSetting({ clusterName: selectedCluster?.name, setting: 'monitoring-schema-events-max', value: v.length === 0 ? '10000' : v }))} /> },
        { clusterSetting: 'monitoring-schema-ignore-tables', key: 'Schema Ignore Tables', help: h(hSchemaIgnore, 'Monitoring Schema Ignore Tables'), value: <TextForm value={selectedCluster?.config?.monitoringSchemaIgnoreTables} confirmTitle={`Confirm change 'monitoring-schema-ignore-tables' to: `} onSave={(v) => dispatch(setSetting({ clusterName: selectedCluster?.name, setting: 'monitoring-schema-ignore-tables', value: v.length === 0 ? '&nbsp;' : v }))} /> },
        { clusterSetting: 'monitoring-schema-scan-timeout', key: 'Schema Scan Timeout', help: h(hSchemaScanTimeout, 'Monitoring Schema Scan Timeout'), value: <NumberInput value={selectedCluster?.config?.monitoringSchemaScanTimeout} showEditButton={true} showConfirmModal={true} confirmTitle={`Confirm change 'monitoring-schema-scan-timeout' to: `} onConfirm={(v) => dispatch(setSetting({ clusterName: selectedCluster?.name, setting: 'monitoring-schema-scan-timeout', value: v.length === 0 ? '30' : v }))} /> },
        { clusterSetting: 'monitoring-schema-change-script', key: 'Schema Change Script', help: h(hSchemaChangeScript, 'Monitoring Schema Change Script'), value: <TextForm value={selectedCluster?.config?.monitoringSchemaChangeScript} confirmTitle={`Confirm change 'monitoring-schema-change-script' to: `} onSave={(v) => dispatch(setSetting({ clusterName: selectedCluster?.name, setting: 'monitoring-schema-change-script', value: v.length === 0 ? '{undefined}' : v }))} /> }
      ]
    },
    {
      name: 'Performance Schema',
      rows: [
        { clusterSetting: 'monitoring-performance-schema', key: 'Enabled', help: h(hPFS, 'Monitoring Performance Schema'), value: sw('monitoring-performance-schema', 'monitoringPerformanceSchema') },
        { clusterSetting: 'monitoring-performance-schema-memory', key: 'Memory', help: h(hPFSMemory, 'Monitoring Performance Schema Memory'), value: sw('monitoring-performance-schema-memory', 'monitoringPerformanceSchemaMemory') },
        { clusterSetting: 'monitoring-performance-schema-instruments', key: 'Instruments', help: h(hPFSInstruments, 'Monitoring Performance Schema Instruments'), value: sw('monitoring-performance-schema-instruments', 'monitoringPerformanceIntruments') },
        { clusterSetting: 'monitoring-performance-schema-mutex', key: 'InnoDB Mutex', help: h(hMutex, 'Monitoring InnoDB Mutex'), value: sw('monitoring-performance-schema-mutex', 'monitoringPerformanceSchemaMutex', monProcessListLoading) },
        { clusterSetting: 'monitoring-performance-schema-latch', key: 'InnoDB Latch', help: h(hLatch, 'Monitoring InnoDB Latch'), value: sw('monitoring-performance-schema-latch', 'monitoringPerformanceSchemaLatch', monProcessListLoading) },
        { clusterSetting: 'monitoring-performance-schema-queries', key: 'Queries', help: h(hPFSQueries, 'Monitoring Performance Schema Queries'), value: sw('monitoring-performance-schema-queries', 'monitoringPerformanceSchemaQueries') },
        { clusterSetting: 'monitoring-performance-schema-queries-period', key: 'Queries Period', help: h(hPFSPeriod, 'PFS Queries Period'), value: <NumberInput value={selectedCluster?.config?.monitoringPerformanceSchemaQueriesPeriod} min={1} max={168} showEditButton={true} showConfirmModal={true} confirmTitle={`Confirm change 'monitoring-performance-schema-queries-period' to: `} onConfirm={(v) => dispatch(setSetting({ clusterName: selectedCluster?.name, setting: 'monitoring-performance-schema-queries-period', value: v.length === 0 ? '1' : v }))} /> },
        { clusterSetting: 'monitoring-performance-schema-queries-interval', key: 'Queries Interval', help: h(hPFSInterval, 'PFS Queries Interval'), value: <NumberInput value={selectedCluster?.config?.monitoringPerformanceSchemaQueriesInterval} min={0} max={3600} showEditButton={true} showConfirmModal={true} confirmTitle={`Confirm change 'monitoring-performance-schema-queries-interval' to: `} onConfirm={(v) => dispatch(setSetting({ clusterName: selectedCluster?.name, setting: 'monitoring-performance-schema-queries-interval', value: v.length === 0 ? '30' : v }))} /> },
        { clusterSetting: 'monitoring-performance-schema-queries-explain', key: 'Queries Explain', help: h(hPFSExplain, 'PFS Queries Explain'), value: sw('monitoring-performance-schema-queries-explain', 'monitoringPerformanceSchemaQueriesExplain') },
        { clusterSetting: 'monitoring-performance-schema-queries-explain-delay', key: 'Queries Explain Delay', help: h(hPFSDelay, 'PFS Queries Explain Delay'), value: <NumberInput value={selectedCluster?.config?.monitoringPerformanceSchemaQueriesExplainDelay} min={0} max={5000} step={50} showEditButton={true} showConfirmModal={true} confirmTitle={`Confirm change 'monitoring-performance-schema-queries-explain-delay' to: `} onConfirm={(v) => dispatch(setSetting({ clusterName: selectedCluster?.name, setting: 'monitoring-performance-schema-queries-explain-delay', value: v.length === 0 ? '200' : v }))} /> },
        { clusterSetting: 'monitoring-performance-schema-queries-explain-purge-period', key: 'Queries Explain Purge', help: h(hPFSPurge, 'PFS Queries Explain Purge Period'), value: <NumberInput value={selectedCluster?.config?.monitoringPerformanceSchemaQueriesExplainPurgePeriod} min={0} max={365} showEditButton={true} showConfirmModal={true} confirmTitle={`Confirm change 'monitoring-performance-schema-queries-explain-purge-period' to: `} onConfirm={(v) => dispatch(setSetting({ clusterName: selectedCluster?.name, setting: 'monitoring-performance-schema-queries-explain-purge-period', value: v.length === 0 ? '30' : v }))} /> }
      ]
    },
    {
      name: 'Processlist',
      rows: [
        { clusterSetting: 'monitoring-processlist', key: 'Processlist', help: h(hProcesslist, 'Monitoring Processlist'), value: sw('monitoring-processlist', 'monitoringProcesslist', monProcessListLoading) },
        { clusterSetting: 'monitoring-processlist-information-schema', key: 'Processlist Information Schema', help: h(hProcesslistIS, 'Monitoring Processlist Information Schema'), value: sw('monitoring-processlist-information-schema', 'monitoringProcesslistInformationSchema', monProcessListLoading) },
        { clusterSetting: 'monitoring-processlist-inactive', key: 'Processlist Inactive', help: h(hProcesslistInactive, 'Monitoring Processlist Inactive'), value: sw('monitoring-processlist-inactive', 'monitoringProcesslistInactive', monProcessListLoading) },
        { clusterSetting: 'monitoring-processlist-transactions', key: 'Processlist Transactions', help: h(hProcesslistTx, 'Monitoring Processlist Transactions'), value: sw('monitoring-processlist-transactions', 'monitoringProcesslistTransactions', monProcessListLoading) }
      ]
    },
    {
      name: 'Variables',
      rows: [
        { clusterSetting: 'monitoring-variable-diff', key: 'Variable Diff', help: h(hVarDiff, 'Monitoring Variable Diff'), value: sw('monitoring-variable-diff', 'monitoringVariableDiff', monVarDiffLoading) },
        { clusterSetting: 'monitoring-variable-change', key: 'Variable Change', help: h(hVarChange, 'Monitoring Variable Change'), value: sw('monitoring-variable-change', 'monitoringVariableChange', monVarDiffLoading) },
        { clusterSetting: 'monitoring-variable-change-script', key: 'Variable Change Script', help: h(hVarChangeScript, 'Monitoring Variable Change Script'), value: <TextForm value={selectedCluster?.config?.monitoringVariableChangeScript} confirmTitle={`Confirm change 'monitoring-variable-change-script' to: `} onSave={(v) => dispatch(setSetting({ clusterName: selectedCluster?.name, setting: 'monitoring-variable-change-script', value: v.length === 0 ? '{undefined}' : v }))} /> },
        { clusterSetting: 'monitoring-variable-change-ignore', key: 'Variable Change Ignore', help: h(hVarChangeIgnore, 'Monitoring Variable Change Ignore'), value: <TextForm value={selectedCluster?.config?.monitoringVariableChangeIgnore} confirmTitle={`Confirm change 'monitoring-variable-change-ignore' to: `} onSave={(v) => dispatch(setSetting({ clusterName: selectedCluster?.name, setting: 'monitoring-variable-change-ignore', value: v.length === 0 ? '{undefined}' : v }))} /> }
      ]
    },
    {
      name: 'Replication',
      rows: [
        {
          key: 'Binlog Events', value: [
            { clusterSetting: 'monitoring-binlog-events', key: 'Binlog Events', help: h(hBinlogEvents, 'Monitoring Binlog Events'), value: sw('monitoring-binlog-events', 'monitoringBinlogEvents', monBinlogEventsLoading) },
            { clusterSetting: 'monitoring-binlog-event-log-length', key: 'Binlog Event Log Length', help: h(hBinlogEventLogLength, 'Monitoring Binlog Event Log Length'), value: <NumberInput value={selectedCluster?.config?.monitoringBinlogEventLogLength} min={32} max={4096} showEditButton={true} showConfirmModal={true} confirmTitle={`Confirm change 'monitoring-binlog-event-log-length' to: `} onConfirm={(v) => dispatch(setSetting({ clusterName: selectedCluster?.name, setting: 'monitoring-binlog-event-log-length', value: v.length === 0 ? '256' : v }))} /> },
          ]
        },
        { clusterSetting: 'delay-stat-capture', key: 'Replication Statistics', help: h(hRepStatCapture, 'Monitoring Replication Statistics'), value: sw('delay-stat-capture', 'delayStatCapture') },
        { clusterSetting: 'delay-stat-rotate', key: 'Replication Statistics Rotate', help: h(hRepStatRotate, 'Monitoring Replication Statistics Rotate'), value: (<RMSlider value={selectedCluster?.config?.delayStatRotate} max={72} showMarkAtInterval={12} confirmTitle='Confirm change replication statistics rotate to: ' onChange={(val) => dispatch(setSetting({ clusterName: selectedCluster?.name, setting: 'delay-stat-rotate', value: val }))} />) }
      ]
    }
  ]

  // how repman reaches the servers: shown in Setup > Connect (#2268)
  const connectRows = [
    { clusterSetting: 'monitoring-resolve-server-ip', key: 'Resolve Server IP', help: h(hResolveServerIP, 'Monitoring Resolve Server IP'), value: sw('monitoring-resolve-server-ip', 'monitoringResolveServerIP') },
    { clusterSetting: 'db-servers-dns-timeout', key: 'Database Servers DNS Timeout', help: h(hDnsTimeout, 'Database Servers DNS Timeout'), value: <NumberInput value={selectedCluster?.config?.dbServersDnsTimeout} min={1} max={300} showEditButton={true} showConfirmModal={true} confirmTitle={`Confirm change 'db-servers-dns-timeout' to: `} onConfirm={(v) => dispatch(setSetting({ clusterName: selectedCluster?.name, setting: 'db-servers-dns-timeout', value: v.length === 0 ? '5' : v }))} /> },
    { clusterSetting: 'db-servers-monitor-extra-port', key: 'Database Servers Monitor Extra Port', help: h(hMonitorExtraPort, 'Database Servers Monitor Extra Port'), value: <NumberInput value={selectedCluster?.config?.dbServersMonitorExtraPort} min={0} max={65535} showEditButton={true} showConfirmModal={true} confirmTitle={`Confirm change 'db-servers-monitor-extra-port' to: `} onConfirm={(v) => dispatch(setSetting({ clusterName: selectedCluster?.name, setting: 'db-servers-monitor-extra-port', value: v.length === 0 ? '0' : v }))} /> }
  ]

  if (part === 'connect') {
    return (
      <>
        <Flex justify='space-between' gap='0'>
          <TableType2 dataArray={connectRows} className={styles.tableWithHelp} helpColumn={true} />
        </Flex>
        <CommonModal isOpen={isCommonModalOpen} closeModal={() => setIsCommonModalOpen(false)} title={action.title} body={action.body} size='xl' />
      </>
    )
  }

  return (
    <>
      <TabItems
        options={groups.map((g) => g.name)}
        tabIndex={Math.min(tab, groups.length - 1)}
        onChange={setTab}
        tabContents={groups.map((g) => (
          // each tab's rows in a frame, as every settings section (#2268)
          <SectionFrame key={g.name} title={g.name}>
            <Flex justify='space-between' gap='0'>
              <TableType2 dataArray={g.rows} className={styles.tableWithHelp} helpColumn={true} />
            </Flex>
          </SectionFrame>
        ))}
      />
      <CommonModal isOpen={isCommonModalOpen} closeModal={() => setIsCommonModalOpen(false)} title={action.title} body={action.body} size='xl' />
    </>
  )
}

export default MonitoringSettings
