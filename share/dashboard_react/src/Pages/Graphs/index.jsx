import React, { useRef, useState, useEffect } from 'react'
import { useSelector } from 'react-redux'
import '../../styles/_graphite.scss'
import styles from '../../styles/Graphs.module.scss';
import { Flex } from '@chakra-ui/react'
import { getUnitRatios, dbuAxes, apuAxes, diskBytesPerUnit } from '../../utility/unitRatios'
import Graphite from '../../components/Graphite'
import Dropdown from '../../components/Dropdown'
import ChartLatchTracing from '../../components/ChartLatchTracing';
import ChartMultiMetric from '../../components/ChartMultiMetric';
import ChartGroupedDBU from '../../components/ChartGroupedDBU';
import ChartBarStack from '../../components/ChartBarStack'
import ChartTimeSeriesLine from '../../components/ChartTimeSeriesLine';
import MonitorGraphs from '../../components/MonitorGraphs'
import RMIconButton from '../../components/RMIconButton'
import AccordionComponent from '../../components/AccordionComponent'
import { HiCog } from 'react-icons/hi'

// One collapsible section of the page (Workload / Resources / InnoDB / Memory). Module-level
// on purpose: defined inside Graphs it would be a new component type on every render and
// React would unmount/remount every chart (and their cubism contexts) each tick.
function GraphSection({ heading, children }) {
  return (
    <AccordionComponent
      className={styles.section}
      heading={heading}
      body={<Flex className={styles.graphs}>{children}</Flex>}
    />
  )
}

// The names of the product monitors in the type selector (the API gives the plugin's word:
// redis, rustfs...); a product not listed shows its word capitalised.
const productNames = {
  clickhouse: 'ClickHouse',
  elasticsearch: 'Elasticsearch',
  manticore: 'Manticore',
  memcached: 'Memcached',
  redis: 'Valkey',
  rustfs: 'RustFS',
  kafka: 'Kafka',
  rabbitmq: 'RabbitMQ',
  php: 'PHP'
}
const productName = (p) => productNames[p] || (p ? p.charAt(0).toUpperCase() + p.slice(1) : 'Apps')

function Graphs({ selectedCluster, onOpenSettings }) {
  const qpsRef = useRef()
  const coreRef = useRef()
  const netRef = useRef()
  const sbmRef = useRef()
  const ihlRef = useRef()
  const irvef = useRef()



  const [hourOptions, setHourOptions] = useState([
    { name: '1 hour', value: 360 },
    { name: '2 hours', value: 720 },
    { name: '3 hours', value: 1080 },
    { name: '4 hours', value: 1440 },
    { name: '6 hours', value: 2160 },
    { name: '8 hours', value: 2880 },
    { name: '12 hours', value: 4320 }
  ])

  const [stepOptions, setStepOptions] = useState([
    { name: '5 seconds', value: 5e3 },
    { name: '10 seconds', value: 1e4 },
    { name: '15 seconds', value: 1.5e4 },
    { name: '30 seconds', value: 3e4 },
    { name: '1 minute', value: 6e4 },
    { name: '2 minutes', value: 1.2e5 }
  ])
  const [selectedHour, setSelectedHour] = useState({ name: '2 hours', value: 720 })
  const [selectedStep, setSelectedStep] = useState({ name: '10 seconds', value: 1e4 })
  // What is drawn: the monitor type (databases, proxies, or an app product) and one member of it
  // or all of them. 'databases' + 'all' is the page as it always was.
  const [selectedType, setSelectedType] = useState('databases')
  const [selectedMember, setSelectedMember] = useState('all')
  //console.log("selectedCluster:", selectedCluster);
  const [context, setContext] = useState(null)

  // Scope every graphite target to the servers of the selected cluster. carbonHost is the mirror
  // of the back end's one graphite cleaner (cluster GraphiteToken: ` and ? dropped, . ( ) < ' " :
  // to -, space and / to _), on the upper-cased name as the DB HOSTNAME is written. Without this
  // the page used the bare 'mysql.*' wildcard, so maxSeries/sumSeries aggregated across the WHOLE
  // fleet and a cluster's graph showed another cluster's numbers (#1756).
  const carbonHost = (h) =>
    (h || '').toUpperCase().replace(/[`?]/g, '').replace(/[.()<'":]/g, '-').replace(/[ /]/g, '_')
  // Scope a whole-fleet 'mysql.*' to THIS cluster by its NAME, which is embedded in
  // every carbon host id ('DB<n>-<CLUSTER>-SVC-CLOUD18'): match 'mysql.*-<CLUSTER>-*'.
  // ONE wildcard pattern -- NOT a '{a,b,c}' brace, which go-graphite expands into several
  // SEPARATE series that ChartMultiMetric (one series per target) cannot parse -> blank
  // graph (#1756 regression). So maxSeries/sumSeries aggregate to ONE series. It also
  // filters by cluster ALWAYS, with NO dependency on the (possibly not-yet-loaded) server
  // list, so it never falls back to the unscoped whole-fleet '*' that mixes clusters.
  const clusterToken = carbonHost(selectedCluster?.name || '')
  // The carbon host of each server of THIS cluster, as repman names its series (graphiteHost,
  // #2063): the cluster-name wildcard below only matches OpenSVC hosts (DB1-<CLUSTER>-SVC-...),
  // an on-premise host (LXC-MARIADB-01, an IP in db-servers-hosts) never carries the cluster
  // name, so every mysql.* graph was empty there. Sorted and joined so the target string stays
  // the same between refreshes (the charts refetch when it changes). Inside maxSeries/sumSeries
  // a {a,b} list still returns ONE series (checked on the embedded graphite), and aliasByNode
  // one per server, as with the wildcard.
  const clusterServers = useSelector((state) =>
    state?.cluster?.clusterData?.name === selectedCluster?.name ? state?.cluster?.clusterServers : null)
  const clusterApps = useSelector((state) =>
    state?.cluster?.clusterData?.name === selectedCluster?.name ? state?.cluster?.clusterApps : null)
  const clusterProxies = useSelector((state) =>
    state?.cluster?.clusterData?.name === selectedCluster?.name ? state?.cluster?.clusterProxies : null)

  // The monitor types present in the cluster, each with its members. Apps and proxies are listed
  // only when their monitor declares graphs (the API's `graphs`, cluster/monitor_graphs.go): an
  // app probed by its port alone has nothing to draw.
  const typeMembers = { databases: (clusterServers || []).filter((s) => s?.graphiteHost).map((s) => ({ name: s.name || s.host, value: s.graphiteHost })) }
  const typeOptions = [{ name: 'Databases', value: 'databases' }]
  const proxiesDrawn = (clusterProxies || []).filter((p) => p?.graphs?.metrics?.length)
  if (proxiesDrawn.length > 0) {
    typeOptions.push({ name: 'Proxies', value: 'proxies' })
    typeMembers.proxies = proxiesDrawn.map((p) => ({ name: p.name || p.id, value: p.id, graphs: p.graphs }))
  }
  const appsByProduct = {}
  ;(clusterApps || []).forEach((a) => {
    if (!a?.graphs?.metrics?.length) return
    const product = a.monitor?.product || a.config?.appMonitorMode || ''
    ;(appsByProduct[product] = appsByProduct[product] || []).push({ name: a.name, value: a.name, graphs: a.graphs })
  })
  Object.keys(appsByProduct).sort((a, b) => productName(a).localeCompare(productName(b))).forEach((product) => {
    typeOptions.push({ name: productName(product), value: `app:${product}` })
    typeMembers[`app:${product}`] = appsByProduct[product].sort((a, b) => a.name.localeCompare(b.name))
  })
  // a type gone (another cluster selected, the app deleted): back to the databases
  const graphType = typeMembers[selectedType] ? selectedType : 'databases'
  const members = typeMembers[graphType] || []
  const member = members.find((m) => m.value === selectedMember) ? selectedMember : 'all'
  const memberOptions = [{ name: 'All', value: 'all' }, ...members.map((m) => ({ name: m.name, value: m.value }))]
  // one database server alone: its own series instead of the cluster's aggregate
  const oneServer = graphType === 'databases' && member !== 'all' ? member : ''
  // The servers whose token is known: graphiteHost is empty until a server's variables load,
  // and stays empty for a server down since repman started, which writes no series anyway
  // (requiring every token would bring back the empty on-prem graphs for one dead server).
  // A token with a graphite glob character ({ } [ ] * , ?) would break the {a,b} list: the
  // wildcard then.
  const tokens = (clusterServers || []).map((srv) => srv?.graphiteHost).filter(Boolean)
  const tokensUsable = tokens.length > 0 && !tokens.some((h) => /[{}[\]*,?]/.test(h))
  const hostTokens = tokensUsable ? [...new Set(tokens)].sort().join(',') : ''
  // until then, the cluster-name wildcard: never the whole fleet (#1756)
  const mysqlHosts = oneServer
    ? `mysql.${oneServer}`
    : !hostTokens
    ? `mysql.*-${clusterToken}-*`
    : hostTokens.includes(',') ? `mysql.{${hostTokens}}` : `mysql.${hostTokens}`
  // a PostgreSQL cluster: its own workload charts, no InnoDB/mutex/memory sections
  const isPostgres = !!selectedCluster?.isPostgres
  // mysql.* (DB stats) keeps the old scheme, mysql.<host>: scoped to this cluster's hosts (mysqlHosts).
  // dbu.* (DB resource) and apu.* (Compute) use the newer scheme: cluster as its own segment with
  // the RAW cluster name, matching what repman emits (dbu.<cluster>.<host> / apu.<cluster>.<unit>)
  // -- identical string both sides, no Go/JS sanitiser.
  const scope = (s) =>
    typeof s === 'string' && clusterToken
      ? s
          .replaceAll('mysql.*', mysqlHosts)
          // dbu.<cluster>.<host>: the host is the same token as mysql.<host> (graphiteHostname)
          .replaceAll('dbu.*', `dbu.${selectedCluster?.name}.${oneServer || '*'}`)
          .replaceAll('apu.*', `apu.${selectedCluster?.name}.*`)
          // bku.<cluster>.<series>: no per-unit segment (the BKU is per cluster), so the wildcard
          // is the cluster itself, not a level under it.
          .replaceAll('bku.*', `bku.${selectedCluster?.name}`)
          .replaceAll('bau.*', `bau.${selectedCluster?.name}`)
          .replaceAll('gwu.*', `gwu.${selectedCluster?.name}`)
          // net.<cluster>.<kind>.<unit>.<series> and the cluster total net.<cluster>.mbps
          .replaceAll('net.*', `net.${selectedCluster?.name}`)
      : s
  const scopeAll = (a) => (Array.isArray(a) ? a.map(scope) : a)

  // Mb/s axes print plain decimals: the default SI formatter turns 0.1 Mb/s into "100m",
  // which reads as 100 M at a glance (Stéphane saw "a lot of in" on a 0.05 Mb/s belair).
  const mbpsTick = (v) => (v >= 100 ? String(Math.round(v)) : v >= 1 ? v.toFixed(1) : v.toFixed(3).replace(/\.?0+$/, ''))

  const cfg = selectedCluster?.config || {}
  // The plan line = prov-service-plan-dbu, the materialized service-plan DBU (Σ per-node
  // deployment plans = prov-db-dbu x #nodes), recomputed each tick. The GUI just READS it.
  const planDbu = parseInt(cfg.provServicePlanDbu) || 1
  // The configured line = cluster.configDbu, the technical prov-db-* allocation projected to
  // DBU (per-node pivot x #nodes), refreshed each tick by repman. Distinct from the plan: a
  // dynamic over-plan grow moves this line, never the plan.
  const configDbu = Number(selectedCluster?.configDbu) || 0
  // The BKU plan line = prov-db-bku, the per-cluster backup storage reservation (1 BKU = 20 GB).
  const planBku = parseInt(cfg.provDbBku) || 0
  // Unit ratios from the server (resource-manager-ratio-*): the charts' only source.
  const ratios = getUnitRatios(selectedCluster)
  const storageUnitBytes = diskBytesPerUnit(ratios.storage)

  // Window (seconds) and refresh cadence for the d3 line charts, from the same
  // hour/step selectors that drive the cubism graphs.
  const windowSec = Math.max(60, Math.round((selectedHour.value * selectedStep.value) / 1000))
  const refreshMs = selectedStep.value

  // Seconds -> human duration, for the replication-delay Y axis (values are seconds,
  // labelled 1s/1m/1h/1d up to the 6-day cap).
  const fmtDur = (s) => {
    if (s < 60) return `${Math.round(s)}s`
    if (s < 3600) return `${Math.round(s / 60)}m`
    if (s < 86400) return `${Math.round(s / 3600)}h`
    return `${Math.round(s / 86400)}d`
  }

  useEffect(() => {
  if (typeof window === 'undefined' || !window.cubism) return;

  const newContext = window.cubism.context()
    .serverDelay(0)  // Match your working components
    .clientDelay(0)
    .step(selectedStep.value)
    .size(selectedHour.value);

  // Critical change: Start the context immediately
  newContext.start();


  setContext(newContext);

  return () => {
    newContext.stop();
    setContext(null);
  };
}, [selectedHour.value, selectedStep.value]);

    return (
    <Flex className={styles.graphContainer}>
      <Flex className={styles.filters}>
        {onOpenSettings && (
          <RMIconButton icon={HiCog} tooltip='Graph Settings' onClick={onOpenSettings} size='sm' variant='ghost' />
        )}
        <Dropdown
          label={'Last N hours'}
          options={hourOptions}
          selectedValue={selectedHour.value}
          onChange={(value) => {
            setSelectedHour(value)
          }}
        />
        <Dropdown
          label={'Steps'}
          options={stepOptions}
          selectedValue={selectedStep.value}
          onChange={(value) => {
            setSelectedStep(value)
          }}
        />
        <Dropdown
          label={'Monitor type'}
          options={typeOptions}
          selectedValue={graphType}
          onChange={(option) => {
            setSelectedType(option.value)
            setSelectedMember('all')
          }}
        />
        <Dropdown
          key={graphType}
          label={'Show'}
          options={memberOptions}
          selectedValue={member}
          onChange={(option) => setSelectedMember(option.value)}
        />
      </Flex>
      {/* An app product or the proxies: the graphs their monitor declares, nothing else. */}
      {graphType !== 'databases' && (
        <GraphSection heading={typeOptions.find((t) => t.value === graphType)?.name || 'Graphs'}>
          <MonitorGraphs
            members={member === 'all' ? members : members.filter((m) => m.value === member)}
            windowSec={windowSec}
            refreshMs={refreshMs}
            className={`${styles.graph}  ${styles[`width${selectedHour.value}`]}`}
          />
        </GraphSection>
      )}
      {/* Sections mirror what a DBA reads top-down: what the workload does, how replication
          keeps up, what it costs in units, what InnoDB is doing about it, and where the memory went. Each section is
          an accordion; a collapsed section still keeps its charts mounted (Chakra keeps the
          panel in the DOM), so the cubism contexts are not re-created on toggle. */}
      { context && graphType === 'databases' && (
      <>
      {isPostgres ? (
      <GraphSection heading='Workload (PostgreSQL)'>
        {/* PostgreSQL has no query counter: QUERIES is transactions committed + rolled back
            (pg_stat_database xact_commit + xact_rollback), the series a sysbench run moves. */}
        <ChartTimeSeriesLine
          title='Transactions/s — commits vs rollbacks'
          yLabel='transactions/s'
          logScale
          cap={1e6}
          windowSec={windowSec}
          refreshMs={refreshMs}
          targets={[
            { target: scope('sumSeries(perSecond(mysql.*.mysql_global_status_com_commit))'), label: 'Commits' },
            { target: scope('sumSeries(perSecond(mysql.*.mysql_global_status_com_rollback))'), label: 'Rollbacks' }
          ]}
          className={`${styles.graph} ${styles.qpsGraph} ${styles[`width${selectedHour.value}`]}`}
        />
        <ChartTimeSeriesLine
          title='Tuples/s — inserted, updated, deleted, returned'
          yLabel='tuples/s'
          logScale
          cap={1e7}
          windowSec={windowSec}
          refreshMs={refreshMs}
          targets={[
            { target: scope('sumSeries(perSecond(mysql.*.mysql_global_status_com_insert))'), label: 'Inserted' },
            { target: scope('sumSeries(perSecond(mysql.*.mysql_global_status_com_update))'), label: 'Updated' },
            { target: scope('sumSeries(perSecond(mysql.*.mysql_global_status_com_delete))'), label: 'Deleted' },
            { target: scope('sumSeries(perSecond(mysql.*.mysql_global_status_rows_sent))'), label: 'Returned' }
          ]}
          className={`${styles.graph}  ${styles[`width${selectedHour.value}`]}`}
        />
        <ChartTimeSeriesLine
          title='Backends — active / connected'
          yLabel='backends'
          logScale
          logBase={2}
          cap={1024}
          windowSec={windowSec}
          refreshMs={refreshMs}
          targets={[
            { target: scope('sumSeries(mysql.*.mysql_global_status_threads_running)'), label: 'Active' },
            { target: scope('sumSeries(mysql.*.mysql_global_status_threads_connected)'), label: 'Connected' }
          ]}
          className={`${styles.graph}  ${styles[`width${selectedHour.value}`]}`}
        />
        <ChartTimeSeriesLine
          title='Buffer cache — blocks hit vs read from disk, per second'
          yLabel='blocks/s'
          logScale
          cap={1e7}
          windowSec={windowSec}
          refreshMs={refreshMs}
          targets={[
            { target: scope('sumSeries(perSecond(mysql.*.mysql_global_status_blks_hit))'), label: 'Cache hit' },
            { target: scope('sumSeries(perSecond(mysql.*.mysql_global_status_blks_read))'), label: 'Disk read' }
          ]}
          className={`${styles.graph}  ${styles[`width${selectedHour.value}`]}`}
        />
        <ChartTimeSeriesLine
          title='Temp files bytes/s and deadlocks'
          yLabel='per second'
          logScale
          cap={1e9}
          windowSec={windowSec}
          refreshMs={refreshMs}
          targets={[
            { target: scope('sumSeries(perSecond(mysql.*.mysql_global_status_temp_bytes))'), label: 'Temp bytes' },
            { target: scope('sumSeries(perSecond(mysql.*.mysql_global_status_deadlocks))'), label: 'Deadlocks' }
          ]}
          className={`${styles.graph}  ${styles[`width${selectedHour.value}`]}`}
        />
        <ChartTimeSeriesLine
          title='Schema size'
          yLabel='GB'
          windowSec={windowSec}
          refreshMs={refreshMs}
          targets={[
            { target: scope('scale(maxSeries(mysql.*.workload_table_size_bytes), 9.313225746154785e-10)'), label: 'Tables' },
            { target: scope('scale(maxSeries(mysql.*.workload_index_size_bytes), 9.313225746154785e-10)'), label: 'Indexes' }
          ]}
          className={`${styles.graph}  ${styles[`width${selectedHour.value}`]}`}
        />
      </GraphSection>
      ) : (
      <GraphSection heading='Workload'>
        <ChartTimeSeriesLine
          title='Qps'
          yLabel='queries/s'
          logScale
          cap={1e6}
          windowSec={windowSec}
          refreshMs={refreshMs}
          targets={[{ target: scope('sumSeries(perSecond(mysql.*.mysql_global_status_queries))'), label: 'Qps' }]}
          className={`${styles.graph} ${styles.qpsGraph} ${styles[`width${selectedHour.value}`]}`}
        />
        {/* threads_connected joined threads_running in whitelist.conf.minimal; a cluster
            materialised before that keeps its whitelist.conf until the template is reapplied
            (graphite-whitelist-template setting), so the Connected line can be empty there. */}
        <ChartTimeSeriesLine
          title='Threads running / connected'
          yLabel='threads'
          logScale
          logBase={2}
          cap={1024}
          windowSec={windowSec}
          refreshMs={refreshMs}
          targets={[
            { target: scope('sumSeries(mysql.*.mysql_global_status_threads_running)'), label: 'Running' },
            { target: scope('sumSeries(mysql.*.mysql_global_status_threads_connected)'), label: 'Connected' }
          ]}
          className={`${styles.graph}  ${styles[`width${selectedHour.value}`]}`}
        />
        {/* The four remaining Top-page gauges (ClusterWorkload.jsx) over time. Same sources:
            Cpu TP = busy thread-pool threads / prov-db-cpu-cores (MariaDB thread pool),
            Cpu US = userstats CPU time, Tables/Indexes = DictTables bytes from the master. */}
        <ChartTimeSeriesLine
          title='Cpu thread pool'
          yLabel='% of cores'
          cap={100}
          windowSec={windowSec}
          refreshMs={refreshMs}
          targets={[{ target: scope('maxSeries(mysql.*.workload_cpu_thread_pool_pct)'), label: 'Cpu TP' }]}
          className={`${styles.graph}  ${styles[`width${selectedHour.value}`]}`}
        />
        <ChartTimeSeriesLine
          title='Cpu user stats'
          yLabel='cpu time'
          logScale
          cap={10000}
          windowSec={windowSec}
          refreshMs={refreshMs}
          targets={[{ target: scope('maxSeries(mysql.*.workload_cpu_user_stats)'), label: 'Cpu US' }]}
          className={`${styles.graph}  ${styles[`width${selectedHour.value}`]}`}
        />
        <ChartTimeSeriesLine
          title='Network in / out'
          yLabel='bytes/s'
          logScale
          cap={100e9}
          windowSec={windowSec}
          refreshMs={refreshMs}
          targets={[
            { target: scope('sumSeries(perSecond(mysql.*.mysql_global_status_bytes_received))'), label: 'In' },
            { target: scope('sumSeries(perSecond(mysql.*.mysql_global_status_bytes_sent))'), label: 'Out' }
          ]}
          className={`${styles.graph}  ${styles[`width${selectedHour.value}`]}`}
        />
        <ChartTimeSeriesLine
          title='Schema size'
          yLabel='GB'
          windowSec={windowSec}
          refreshMs={refreshMs}
          targets={[
            { target: scope('scale(maxSeries(mysql.*.workload_table_size_bytes), 9.313225746154785e-10)'), label: 'Tables' },
            { target: scope('scale(maxSeries(mysql.*.workload_index_size_bytes), 9.313225746154785e-10)'), label: 'Indexes' }
          ]}
          className={`${styles.graph}  ${styles[`width${selectedHour.value}`]}`}
        />
        {/* The Top page per-instance header graphs over time: one line per bar, summed over the
            cluster's instances (mysql.<host>.top_<graph>_<metric>, per-tick deltas computed by
            ServerMonitor.TopHeader -- the very numbers the Top page draws). */}
        <ChartMultiMetric
         context={context}
         metricPaths={scopeAll([
           'sumSeries(mysql.*.top_queries_questions)',
           'sumSeries(mysql.*.top_queries_selects)',
           'sumSeries(mysql.*.top_queries_inserts)',
           'sumSeries(mysql.*.top_queries_updates)',
           'sumSeries(mysql.*.top_queries_deletes)'
         ])}
         height={300}
         className={`${styles.graph} ${styles.multiMetricGraph}`}
         title="Queries — per tick (Top page: Queries)"
       />
        <ChartMultiMetric
         context={context}
         metricPaths={scopeAll([
           'sumSeries(mysql.*.top_rows_reads)',
           'sumSeries(mysql.*.top_rows_writes)',
           'sumSeries(mysql.*.top_rows_updates)',
           'sumSeries(mysql.*.top_rows_deletes)'
         ])}
         height={300}
         className={`${styles.graph} ${styles.multiMetricGraph}`}
         title="Rows — handler calls per tick (Top page: Rows)"
       />
        <ChartMultiMetric
         context={context}
         metricPaths={scopeAll([
           'sumSeries(mysql.*.top_transactions_commits)',
           'sumSeries(mysql.*.top_transactions_binlog)',
           'sumSeries(mysql.*.top_transactions_binlog_group)'
         ])}
         height={300}
         className={`${styles.graph} ${styles.multiMetricGraph}`}
         title="Transactions — per tick (Top page: Transactions)"
       />
      </GraphSection>
      )}

      {isPostgres && (
      <GraphSection heading='WAL and vacuum (PostgreSQL)'>
        <ChartTimeSeriesLine
          title='WAL written — bytes/s and records/s'
          yLabel='per second'
          logScale
          cap={1e9}
          windowSec={windowSec}
          refreshMs={refreshMs}
          targets={[
            { target: scope('sumSeries(perSecond(mysql.*.mysql_global_status_wal_bytes))'), label: 'Bytes' },
            { target: scope('sumSeries(perSecond(mysql.*.mysql_global_status_wal_records))'), label: 'Records' },
            { target: scope('sumSeries(perSecond(mysql.*.mysql_global_status_wal_fpi))'), label: 'Full page images' }
          ]}
          className={`${styles.graph}  ${styles[`width${selectedHour.value}`]}`}
        />
        <ChartTimeSeriesLine
          title='Checkpoints — timed vs requested per second, buffers written/s'
          yLabel='per second'
          logScale
          cap={1e6}
          windowSec={windowSec}
          refreshMs={refreshMs}
          targets={[
            { target: scope('sumSeries(perSecond(mysql.*.mysql_global_status_checkpoints_timed))'), label: 'Timed' },
            { target: scope('sumSeries(perSecond(mysql.*.mysql_global_status_checkpoints_req))'), label: 'Requested' },
            { target: scope('sumSeries(perSecond(mysql.*.mysql_global_status_checkpoint_buffers_written))'), label: 'Buffers written' },
            { target: scope('sumSeries(perSecond(mysql.*.mysql_global_status_wal_buffers_full))'), label: 'WAL buffers full' }
          ]}
          className={`${styles.graph}  ${styles[`width${selectedHour.value}`]}`}
        />
        <ChartTimeSeriesLine
          title='Tuples — live vs dead (vacuum backlog)'
          yLabel='tuples'
          logScale
          cap={1e10}
          windowSec={windowSec}
          refreshMs={refreshMs}
          targets={[
            { target: scope('maxSeries(mysql.*.mysql_global_status_n_live_tup)'), label: 'Live' },
            { target: scope('maxSeries(mysql.*.mysql_global_status_n_dead_tup)'), label: 'Dead' }
          ]}
          className={`${styles.graph}  ${styles[`width${selectedHour.value}`]}`}
        />
        <ChartTimeSeriesLine
          title='Vacuum and analyze runs per second — manual vs auto'
          yLabel='runs/s'
          logScale
          cap={1e3}
          windowSec={windowSec}
          refreshMs={refreshMs}
          targets={[
            { target: scope('sumSeries(perSecond(mysql.*.mysql_global_status_vacuum_count))'), label: 'Vacuum' },
            { target: scope('sumSeries(perSecond(mysql.*.mysql_global_status_autovacuum_count))'), label: 'Autovacuum' },
            { target: scope('sumSeries(perSecond(mysql.*.mysql_global_status_analyze_count))'), label: 'Analyze' },
            { target: scope('sumSeries(perSecond(mysql.*.mysql_global_status_autoanalyze_count))'), label: 'Autoanalyze' }
          ]}
          className={`${styles.graph}  ${styles[`width${selectedHour.value}`]}`}
        />
      </GraphSection>
      )}

      <GraphSection heading='Replication'>
        <ChartTimeSeriesLine
          title='Replication delay — the most behind replica'
          yLabel='behind master'
          logScale
          cap={518400}
          yTickValues={[1, 10, 60, 600, 3600, 21600, 86400, 259200, 518400]}
          yTickFormat={fmtDur}
          windowSec={windowSec}
          refreshMs={refreshMs}
          targets={[{ target: scope('maxSeries(mysql.*.mysql_slave_status_seconds_behind_master)'), label: 'Delay' }]}
          className={`${styles.graph}  ${styles[`width${selectedHour.value}`]}`}
        />
        {/* Replication parallelism: the binlog group commit size is the concurrency the master's
            binlog offers to conservative/optimistic parallel replication (1.0 = commits never
            overlap, nothing to parallelise) against the workers configured to consume it. */}
        {!isPostgres && (
        <ChartMultiMetric
         context={context}
         metricPaths={scopeAll([
           'maxSeries(mysql.*.replication_group_commit_size)',
           'maxSeries(mysql.*.replication_parallel_threads)'
         ])}
         height={300}
         className={`${styles.graph} ${styles.multiMetricGraph}`}
         title="Replication parallelism — binlog group commit size (commit concurrency, MariaDB only) vs parallel workers"
       />
        )}
      </GraphSection>

      <GraphSection heading='Resources'>
        <ChartGroupedDBU
         context={context}
         dbuPaths={{
           cpu: scope('sumSeries(dbu.*.dbu_cpu)'),
           mem: scope('sumSeries(dbu.*.dbu_mem)'),
           io: scope('sumSeries(dbu.*.dbu_io)'),
           disk: scope('sumSeries(dbu.*.dbu_disk)')
         }}
         servicePaths={{
           cpu: scope('sumSeries(dbu.*.service_cpu)'),
           mem: scope('sumSeries(dbu.*.service_mem)'),
           io: scope('sumSeries(dbu.*.service_io)'),
           disk: scope('sumSeries(dbu.*.service_disk)')
         }}
         axes={dbuAxes(ratios.database)}
         pivotPath={scope('sumSeries(dbu.*.dbu)')}
         planDbu={oneServer ? 0 : planDbu}
         configDbu={oneServer ? 0 : configDbu}
         height={300}
         className={`${styles.graph} ${styles.multiMetricGraph}`}
         title={oneServer
           ? 'Consumed DBU of this server — real → DBU per axis (the plan lines are the cluster\'s: not drawn)'
           : 'Consumed DBU — real → DBU per axis (plan = service plan, configured = prov-db-*)'}
       />
        {/* The cluster's own units (Compute, failover apps, backups, archive, gateway) belong to
            no database server: drawn for the whole cluster only. */}
        {!oneServer && (<>
        {/* Compute (APU) — proxies + apps. Reuses the grouped-unit chart: the apu_* series
            already carry the server-side Compute projection, so we pass them as the billed
            bars and leave servicePaths empty (the real→unit overlay uses DBU ratios, N/A here).
            No IO axis (Compute has no IOPS lock). Cluster-scoped: apu.* is rewritten to
            apu.<CTOKEN>.* by scope(), matching the cluster token repman now emits, so a
            multi-cluster instance no longer mixes clusters. Plan line = prov-service-plan-apu
            (the materialized service-plan APU = Σ proxy+app deployment plans). */}
        <ChartGroupedDBU
         context={context}
         dbuPaths={{
           cpu: scope('sumSeries(apu.*.apu_cpu)'),
           mem: scope('sumSeries(apu.*.apu_mem)'),
           disk: scope('sumSeries(apu.*.apu_disk)')
         }}
         servicePaths={{}}
         axes={apuAxes(ratios.compute)}
         pivotPath={scope('sumSeries(apu.*.apu)')}
         unit='APU'
         planDbu={parseInt(cfg.provServicePlanApu) || 0}
         height={300}
         className={`${styles.graph} ${styles.multiMetricGraph}`}
         title="Consumed APU — proxies + apps (Compute; plan = service-plan APU)"
       />
        {/* Failover apps (stateful, app-stateful) — measured on the DBU track by their sensor
            (apu.<cluster>.<app>.dbu, the same cgroup maxima projected with the database ratio), billed
            on their own line of the statement (stateful_dbu) and shown on the Resources page as
            "stateful apps": without this chart a cluster of stateful apps read 0 here (its Compute
            APU chart excludes them) while both other views counted them. Plan line = their DBU
            reservation (statefulUnits.plan). */}
        {Number(selectedCluster?.statefulUnits?.plan) > 0 && (
          <ChartGroupedDBU
           context={context}
           axes={[{ key: 'dbu', label: 'Failover apps', ratio: 1, light: '#8b5cf6', dark: '#a78bfa' }]}
           unit='DBU'
           dbuPaths={{ dbu: scope('sumSeries(apu.*.dbu)') }}
           servicePaths={{}}
           pivotPath=''
           planDbu={Number(selectedCluster?.statefulUnits?.plan) || 0}
           height={300}
           className={`${styles.graph} ${styles.multiMetricGraph}`}
           title="Consumed DBU — failover apps (stateful; plan = their DBU reservation)"
         />
        )}
        {/* Backup (BKU) — per-cluster LOCAL backup storage: the last backup of each server on
            the cluster's pool + the restic archive when its repository is a local path.
            bku.<cluster>.local is already in BKU (20 GB); local_bytes gives the real→unit
            overlay. Plan line = prov-db-bku. Over-commit (local above the plan) is billed,
            never blocked, at cloud18-marketplace-bku-price per BKU. */}
        <ChartGroupedDBU
         context={context}
         axes={[
           { key: 'local', label: 'Local backups', ratio: storageUnitBytes, light: '#37a06f', dark: '#4dc088' },
           // the extra physical disk replicated for failover apps: billed in the same BKU as the
           // local backups (BackupUnits.ConsumedUnits = ceil(local) + app disk), so the graph
           // shows what the statement bills, not the backups alone
           { key: 'app_disk', label: 'Failover app disks', ratio: storageUnitBytes, light: '#3b7dd8', dark: '#5b9cf0' },
         ]}
         unit='BKU'
         dbuPaths={{ local: scope('sumSeries(bku.*.local)'), app_disk: scope('sumSeries(bku.*.app_disk)') }}
         servicePaths={{ local: scope('sumSeries(bku.*.local_bytes)'), app_disk: scope('sumSeries(bku.*.app_disk_bytes)') }}
         pivotPath=''
         planDbu={planBku}
         height={300}
         className={`${styles.graph} ${styles.multiMetricGraph}`}
         title="Backup storage — BKU (local backups + failover app disks, as billed; plan = prov-db-bku)"
       />
        {/* Backup archive (BAU) — what restic holds OFF the cluster on S3/SFTP, after
            deduplication. Same 20 GB unit, NO plan (no plan line): tracked and billed on
            usage at cloud18-marketplace-bau-price, unless the cluster's remote repository is
            the client's own storage (cloud18-marketplace-bau-client-storage: tracked, not
            priced). */}
        <ChartGroupedDBU
         context={context}
         axes={[
           { key: 'remote', label: 'Remote archive', ratio: storageUnitBytes, light: '#3f8fd0', dark: '#5aa8e6' },
         ]}
         unit='BAU'
         dbuPaths={{ remote: scope('sumSeries(bau.*.units)') }}
         servicePaths={{ remote: scope('sumSeries(bau.*.bytes)') }}
         pivotPath=''
         planDbu={0}
         height={300}
         className={`${styles.graph} ${styles.multiMetricGraph}`}
         title="Backup archive — BAU (remote restic archive on S3/SFTP; no plan, billed on usage)"
       />
        {selectedCluster?.gatewayUnits && (
        <ChartGroupedDBU
         context={context}
         axes={[
           { key: 'egress', label: 'Gateway traffic', ratio: (selectedCluster?.gatewayUnits?.unitMbit || 100), light: '#d08a3f', dark: '#e6a85a' },
         ]}
         unit='GWU'
         dbuPaths={{ egress: scope('sumSeries(gwu.*.units)') }}
         servicePaths={{ egress: scope('sumSeries(gwu.*.mbps)') }}
         pivotPath=''
         planDbu={selectedCluster?.gatewayUnits?.plan ?? 0}
         height={300}
         className={`${styles.graph} ${styles.multiMetricGraph}`}
         title="Gateway network — GWU (Mb/s in + out through the Cloud18 gateways; 1 GWU = unit Mb/s; plan = gateway capacity / clusters present)"
       />
        )}
        </>)}
        {/* Internal network: what each unit moves on its own interface, both directions, in
            Mb/s -- the pod eth0 under an orchestrator, the host NICs on premise, read by the
            same jobs scripts that push the cgroup maxima (cluster_net.go). Monitoring only:
            no unit, no plan, no price. IN and OUT are two charts, never summed (Stéphane),
            each stacked per service so the top of the stack is the cluster. */}
        <ChartTimeSeriesLine
          title='Internal network IN — Mb/s received per service, stacked (top of the stack = cluster)'
          yLabel='Mb/s in'
          yTickFormat={mbpsTick}
          stacked
          windowSec={windowSec}
          refreshMs={refreshMs}
          targets={[
            { target: scope('net.*.database.*.rx_mbps'), expand: true, labelNode: 3, label: 'db' },
            { target: scope('net.*.proxy.*.rx_mbps'), expand: true, labelNode: 3, label: 'proxy' },
            { target: scope('net.*.app.*.rx_mbps'), expand: true, labelNode: 3, label: 'app' }
          ]}
          className={`${styles.graph}  ${styles[`width${selectedHour.value}`]}`}
        />
        <ChartTimeSeriesLine
          title='Internal network OUT — Mb/s sent per service, stacked (top of the stack = cluster)'
          yLabel='Mb/s out'
          yTickFormat={mbpsTick}
          stacked
          windowSec={windowSec}
          refreshMs={refreshMs}
          targets={[
            { target: scope('net.*.database.*.tx_mbps'), expand: true, labelNode: 3, label: 'db' },
            { target: scope('net.*.proxy.*.tx_mbps'), expand: true, labelNode: 3, label: 'proxy' },
            { target: scope('net.*.app.*.tx_mbps'), expand: true, labelNode: 3, label: 'app' }
          ]}
          className={`${styles.graph}  ${styles[`width${selectedHour.value}`]}`}
        />
        {/* cgroup waits (dbu.<cluster>.<host>.wait_*): what the consumption above never shows,
            whether the service WAITED -- the quota refusing cycles (cpu.stat throttling) and
            the PSI stalls on cpu, io, memory -- as fractions of wall time, one line per server
            (aliasByNode on the host segment, no sumSeries: the primary and its replica read
            apart, the chart draws one line per server). Collected to decide the
            SQL-side concurrency before any cgroup grow (#1904). */}
        <ChartMultiMetric
         context={context}
         metricPaths={scopeAll([
           'aliasByNode(dbu.*.wait_cpu_throttled, 2)',
           'aliasByNode(dbu.*.wait_cpu_throttled_periods, 2)',
           'aliasByNode(dbu.*.wait_cpu_psi_some, 2)',
           'aliasByNode(dbu.*.wait_cpu_psi_full, 2)'
         ])}
         height={300}
         className={`${styles.graph} ${styles.multiMetricGraph}`}
         title="CPU waits — quota throttling and CPU pressure (fraction of time, per server)"
       />
        <ChartMultiMetric
         context={context}
         metricPaths={scopeAll([
           'aliasByNode(dbu.*.wait_io_psi_some, 2)',
           'aliasByNode(dbu.*.wait_io_psi_full, 2)',
           'aliasByNode(dbu.*.wait_mem_psi_some, 2)',
           'aliasByNode(dbu.*.wait_mem_psi_full, 2)'
         ])}
         height={300}
         className={`${styles.graph} ${styles.multiMetricGraph}`}
         title="IO and memory waits — pressure stalls (fraction of time, per server)"
       />
        {/* Concurrency under semi-sync (mysql.<host>.concurrency_* / semisync_*): the thread
            pool the engine runs with and the acknowledgment wait the cgroup cannot see (a task
            asleep on a socket is no stall), per server -- the pair the thread pool rule sizes
            from (#1902), to read a pool change against the wait it is meant to overlap. */}
        <ChartMultiMetric
         context={context}
         metricPaths={scopeAll([
           'aliasByNode(mysql.*.concurrency_thread_pool_size, 1)',
           'aliasByNode(mysql.*.concurrency_threadpool_threads, 1)',
           'aliasByNode(mysql.*.semisync_wait_cores, 1)'
         ])}
         height={300}
         className={`${styles.graph} ${styles.multiMetricGraph}`}
         title="Concurrency under semi-sync — thread pool size, pool threads, acknowledgment wait in cores (per server)"
       />
      </GraphSection>

      {!isPostgres && (
      <GraphSection heading='InnoDB'>
        <ChartMultiMetric
         context={context}
         metricPaths={scopeAll([
           'maxSeries(mysql.*.mysql_global_status_innodb_checkpoint_age)',
           'maxSeries(mysql.*.mysql_global_variables_innodb_log_file_size)'
         ])}
         height={300}
         className={`${styles.graph} ${styles.multiMetricGraph}`}
         title="InnoDB Redo Log Status"
       />
       <Graphite
         chartRef={ihlRef}
         size={selectedHour.value}
         step={selectedStep.value}
         context={context}
        maxExtent={100000}
         title={'InnodbHistoryListLenght'}
         target={scope('maxSeries(mysql.*.engine_innodb_history_list_lenght_inside_innodb)')}
         className={`${styles.graph}  ${styles[`width${selectedHour.value}`]}`}
       />
       <Graphite
         chartRef={irvef}
         size={selectedHour.value}
         step={selectedStep.value}
         context={context}
         maxExtent={100000}
         title={'InnodbReadViews'}
         target={scope('maxSeries(mysql.*.engine_innodb_read_views_open_inside_innodb)')}
         className={`${styles.graph}  ${styles[`width${selectedHour.value}`]}`}
       />
        <ChartLatchTracing
          context={context}
          title={'Mutex waits per second'}
          metricPaths={scopeAll([
            'sumSeries(perSecond(mysql.*.mysql_global_status_wait_synch_mutex_innodb_buf_pool_mutex))',
            'sumSeries(perSecond(mysql.*.mysql_global_status_wait_synch_mutex_innodb_buf_dblwr_mutex))',
            'sumSeries(perSecond(mysql.*.mysql_global_status_wait_synch_mutex_innodb_fil_system_mutex))',
            'sumSeries(perSecond(mysql.*.mysql_global_status_wait_synch_mutex_innodb_flush_list_mutex))',
            'sumSeries(perSecond(mysql.*.mysql_global_status_wait_synch_mutex_innodb_lock_wait_mutex))',
            'sumSeries(perSecond(mysql.*.mysql_global_status_wait_synch_mutex_innodb_trx_sys_mutex))'
          ])}
          className={`${styles.graph} ${styles[`width${selectedHour.value}`]}`}
          isVisible={selectedCluster.config.monitoringPerformanceSchemaMutex}
        />
        <ChartLatchTracing
          context={context}
          title={'Latch waits per second'}
         metricPaths={scopeAll([
         'sumSeries(perSecond(mysql.*.mysql_global_status_wait_synch_rwlock_innodb_btr_search_latch))',
         'sumSeries(perSecond(mysql.*.mysql_global_status_wait_synch_rwlock_innodb_fil_space_latch))',
         'sumSeries(perSecond(mysql.*.mysql_global_status_wait_synch_rwlock_innodb_trx_purge_latch))',
         'sumSeries(perSecond(mysql.*.mysql_global_status_wait_synch_rwlock_innodb_trx_rseg_latch))',
         'sumSeries(perSecond(mysql.*.mysql_global_status_wait_synch_rwlock_innodb_lock_latch))',
         'sumSeries(perSecond(mysql.*.mysql_global_status_wait_synch_rwlock_innodb_log_latch))'
         ])}
          className={`${styles.graph} ${styles[`width${selectedHour.value}`]}`}
          isVisible={selectedCluster.config.monitoringPerformanceSchemaLatch}
        />
      </GraphSection>
      )}

      {!isPostgres && (
      <GraphSection heading='Memory'>
        <ChartMultiMetric
         context={context}
         metricPaths={scopeAll([
           'sumSeries(mysql.*.top_swap_tmp_tables)',
           'sumSeries(mysql.*.top_swap_binary_logs)',
           'sumSeries(mysql.*.top_swap_sorts)'
         ])}
         height={300}
         className={`${styles.graph} ${styles.multiMetricGraph}`}
         title="Swap — spills to disk per tick (Top page: Swap)"
       />
        <ChartMultiMetric
         context={context}
         metricPaths={scopeAll([
           'sumSeries(mysql.*.top_cache_miss_innodb)',
           'sumSeries(mysql.*.top_cache_miss_aria)',
           'sumSeries(mysql.*.top_cache_miss_myisam)',
           'sumSeries(mysql.*.top_cache_miss_myrocks)'
         ])}
         height={300}
         className={`${styles.graph} ${styles.multiMetricGraph}`}
         title="Cache miss — engine cache misses per tick (Top page: Cache Miss)"
       />
        <ChartBarStack
          context={context}
          title={'Memory'}
          metricPaths={scopeAll([
            'maxSeries(mysql.*.mysql_global_status_performance_schema_memory)',
            'maxSeries(mysql.*.mysql_global_status_memory_used)',
            'maxSeries(mysql.*.mysql_global_status_innodb_buffer_pool_bytes_data)',
            'maxSeries(mysql.*.mysql_global_status_aria_pagecache_bytes_data)'
          ])}
          className={`${styles.graph} ${styles.qpsGraph} ${styles[`width${selectedHour.value}`]}`}
        />
      </GraphSection>
      )}
      </>
      )}
    </Flex>
  )
}

export default Graphs
