import React, { useEffect, useMemo, useRef, useState } from 'react'
import { useDispatch, useSelector } from 'react-redux'
import { useNavigate } from 'react-router-dom'
import { Checkbox, CheckboxGroup, Flex, Select, Text, Tooltip } from '@chakra-ui/react'
import { createColumnHelper } from '@tanstack/react-table'
import { globalClustersService } from '../../services/globalClustersService'
import ServerStatus, { productLevelColor, productStatusTitle } from '../../components/ServerStatus'
import { supportColor, supportText } from '../../utility/releaseSupport'
import TagPill from '../../components/TagPill'
import DataGrid, { numericSort } from '../../components/DataGrid'
import { isAutoReloadPaused } from '../../utility/autoReloadPause'
import { setCluster } from '../../redux/clusterSlice'
import { getClusterForSale, getClusterPeers } from '../../redux/globalClustersSlice'
import styles from './styles.module.scss'

// The Inventory tab of the instance view (#1843): one row per monitored object (database,
// proxy, app, CDC link) of every local cluster the user can see, from GET /api/global/inventory,
// and one row per cluster of the Clusters Peer and Clusters For Sale lists (the same redux lists
// those tabs show: a peer gives no object of its clusters, only cluster-level data).
// The first page of the dashboard on the TanStack grid model: sorting, a filter per column, a
// global search, the columns shown or hidden per browser, pagination.
// See doc/implementation/ui-components/INVENTORY_GRID.md.

// the dashboard's solid pills (TagPill), in the colour schemes its state pills use, so they read
// the same in light and dark
const KINDS = {
  database: { label: 'database', colorScheme: 'blue' },
  proxy: { label: 'proxy', colorScheme: 'green' },
  app: { label: 'app', colorScheme: 'gray' },
  cdc: { label: 'CDC link', colorScheme: 'orange' },
  peer: { label: 'cluster (peer)', colorScheme: 'gray' },
  forSale: { label: 'cluster (for sale)', colorScheme: 'gray' }
}

// the Local / Peer / For sale choice, kept per browser; none saved (a first visit, a private
// window, storage refused): Local only
const SOURCES_STORAGE_KEY = 'inventorySources'
function readSources() {
  try {
    const saved = JSON.parse(localStorage.getItem(SOURCES_STORAGE_KEY) || 'null')
    if (Array.isArray(saved)) return saved
  } catch (e) {
    /* defaults */
  }
  return ['local']
}
function writeSources(values) {
  try {
    localStorage.setItem(SOURCES_STORAGE_KEY, JSON.stringify(values))
  } catch (e) {
    /* the choice lasts the session only */
  }
}

// where a row comes from: this instance, a peer's shared cluster, a for-sale offer
const SOURCES = [
  { value: 'local', label: 'Local' },
  { value: 'peer', label: 'Peer' },
  { value: 'forSale', label: 'For sale' }
]

// a peer cluster's health as the Clusters Peer tab reads it (healthCell): unknown until known
const peerState = (c) => {
  if (c?.isFailable === undefined && c?.isDown === undefined && c?.isMasterDown === undefined) return { state: '', color: 'gray' }
  if (c.isDown || c.isMasterDown) return { state: 'DOWN', color: 'red' }
  if (!c.isFailable) return { state: 'BLOCKER', color: 'orange' }
  return { state: 'UP', color: 'green' }
}

// the Partner column of the Clusters For Sale tab (partnerOf)
const partnerOf = (c) => [c['cloud18-domain'], c['cloud18-sub-domain']].filter(Boolean).join(' / ')

const num = (v) => (v === undefined || v === null || v === '' || isNaN(v * 1) ? 0 : v * 1)

// one inventory row for a cluster of the peer or for-sale list: its plan sizing (prov-db-memory
// in MB, prov-db-disk-size in GB, as the peer tabs read them). A for-sale offer keeps no URI: the
// For Sale tab does not show the offering instance either.
const clusterRow = (c, source) => {
  const forSale = source === 'forSale'
  const st = forSale
    ? c.isProvisioned === undefined
      ? { state: '', color: 'gray' }
      : { state: c.isProvisioned ? 'PROVISIONED' : 'NOT PROVISIONED', color: c.isProvisioned ? 'green' : 'gray' }
    : peerState(c)
  return {
    source,
    kind: source,
    cluster: c['cluster-name'],
    id: c['cluster-name'],
    name: c['cluster-name'],
    host: '',
    port: '',
    engine: '',
    version: '',
    state: st.state,
    stateColor: st.color,
    topology: c.topology || '',
    uri: forSale ? '' : c['api-public-url'] || '',
    cpuCores: num(c['prov-db-cpu-cores']),
    memoryGb: Math.round((num(c['prov-db-memory']) / 1024) * 100) / 100,
    diskGb: num(c['prov-db-disk-size']),
    orchestrator: c['prov-orchestrator'] || '',
    agent: '',
    partner: partnerOf(c),
    zone: c['cloud18-infra-geo-localizations'] || '',
    tags: []
  }
}

const columnHelper = createColumnHelper()

const sizeCell = (info) => (info.getValue() ? info.getValue().toLocaleString(undefined, { maximumFractionDigits: 2 }) : '')

function Inventory({ onOpenCluster, onOpenTab, showPeers = false, showForSale = false }) {
  const navigate = useNavigate()
  const dispatch = useDispatch()
  const clusters = useSelector((state) => state.globalClusters.clusters)
  const clusterPeers = useSelector((state) => state.globalClusters.clusterPeers)
  const clusterForSale = useSelector((state) => state.globalClusters.clusterForSale)
  const ownUri = useSelector((state) => state.globalClusters.monitor?.config?.apiPublicUrl)
  const sourceOptions = SOURCES.filter((o) => o.value === 'local' || (o.value === 'peer' ? showPeers : showForSale))
  const [sources, setSourcesState] = useState(readSources)
  const setSources = (values) => {
    setSourcesState(values)
    writeSources(values)
  }
  const refreshInterval = useSelector((state) => state.cluster.refreshInterval)
  const [items, setItems] = useState([])
  const [error, setError] = useState(null)
  const [loaded, setLoaded] = useState(false)
  const loadedRef = useRef(false)

  // own fetch on the dashboard's refresh interval, as the Resources tab; skipped while the
  // auto-reload is paused
  useEffect(() => {
    let alive = true
    const load = async () => {
      if (loadedRef.current && isAutoReloadPaused()) return
      // the lists of the Clusters Peer and Clusters For Sale tabs, by their own thunks
      if (showPeers) dispatch(getClusterPeers({}))
      if (showForSale) dispatch(getClusterForSale({}))
      try {
        const res = await globalClustersService.getGlobalInventory()
        if (alive) {
          setItems(Array.isArray(res.data) ? res.data : [])
          setError(null)
          loadedRef.current = true
          setLoaded(true)
        }
      } catch (e) {
        if (alive) {
          setError('Failed to load the inventory')
          setLoaded(true)
        }
      }
    }
    load()
    const seconds = refreshInterval > 0 ? refreshInterval : 10
    const id = setInterval(load, seconds * 1000)
    return () => {
      alive = false
      clearInterval(id)
    }
  }, [refreshInterval, showPeers, showForSale])

  // the agent filter: one agent picked in the list of the agents present ('' = all), exact match
  const [agentFilter, setAgentFilter] = useState('')
  const agentOptions = useMemo(() => [...new Set(items.map((it) => it.agent).filter(Boolean))].sort(), [items])

  // local objects, then the peer and for-sale clusters, as the source filter selects
  const rows = useMemo(() => {
    const out = []
    // without the Peer and For sale tabs there is no choice to make: always the local rows
    if (sources.includes('local') || !(showPeers || showForSale)) {
      items.forEach((it) => out.push({ ...it, source: 'local', uri: it.uri || ownUri || '' }))
    }
    if (showPeers && sources.includes('peer')) {
      ;(clusterPeers || []).forEach((c) => c?.['cluster-name'] && out.push(clusterRow(c, 'peer')))
    }
    if (showForSale && sources.includes('forSale')) {
      ;(clusterForSale || []).forEach((c) => c?.['cluster-name'] && out.push(clusterRow(c, 'forSale')))
    }
    return agentFilter ? out.filter((r) => r.agent === agentFilter) : out
  }, [items, clusterPeers, clusterForSale, sources, showPeers, showForSale, ownUri, agentFilter])

  const columns = useMemo(
    () => [
      columnHelper.accessor('cluster', { header: 'Cluster' }),
      columnHelper.accessor((row) => KINDS[row.kind]?.label || row.kind, {
        id: 'kind',
        header: 'Kind',
        cell: (info) => (
          <TagPill text={info.getValue()} colorScheme={KINDS[info.row.original.kind]?.colorScheme || 'gray'} />
        )
      }),
      columnHelper.accessor('name', { header: 'Name' }),
      columnHelper.accessor('host', { header: 'Host' }),
      columnHelper.accessor('port', { header: 'Port', sortingFn: numericSort }),
      columnHelper.accessor('engine', { header: 'Engine' }),
      columnHelper.accessor('version', { header: 'Version', sortingFn: 'alphanumeric' }),
      columnHelper.accessor('state', {
        header: 'State',
        cell: (info) => (
          <Flex gap={1} justify='center' wrap='nowrap' title={productStatusTitle(info.row.original.status, info.row.original.statusLevel) || undefined}>
            {/* an app's product status adds no pill: when it is not good, its state badge turns
                orange or red and its tooltip says the product's word */}
            {info.row.original.source === 'local' ? (
              <ServerStatus state={info.getValue()} level={info.row.original.statusLevel} />
            ) : info.getValue() ? (
              <TagPill text={info.getValue()} colorScheme={productLevelColor(info.row.original.statusLevel) || info.row.original.stateColor} />
            ) : null}
            {info.row.original.isMaintenance && <TagPill text='MAINTENANCE' colorScheme='orange' />}
          </Flex>
        )
      }),
      columnHelper.accessor('topology', { header: 'Topology' }),
      // numbers from the API (cores, GB), sorted as numbers; 0 = not provisioned, shown empty
      columnHelper.accessor('cpuCores', { header: 'CPU', sortingFn: numericSort, cell: sizeCell }),
      columnHelper.accessor('memoryGb', { header: 'Memory (GB)', sortingFn: numericSort, cell: sizeCell }),
      columnHelper.accessor('diskGb', { header: 'Disk (GB)', sortingFn: numericSort, cell: sizeCell }),
      columnHelper.accessor('orchestrator', { header: 'Orchestrator' }),
      // the orchestrator agent the object runs on; its OS, cores and memory in the tooltip
      columnHelper.accessor('agent', {
        header: 'Agent',
        cell: (info) => {
          const r = info.row.original
          const details = [r.agentOs, r.agentCpuCores ? `${r.agentCpuCores} cores` : '', r.agentMemoryGb ? `${r.agentMemoryGb} GB` : '']
            .filter(Boolean)
            .join(' · ')
          return details ? (
            <Tooltip label={details} openDelay={300}>
              <Text as='span'>{info.getValue()}</Text>
            </Tooltip>
          ) : (
            info.getValue() || ''
          )
        }
      }),
      columnHelper.accessor((row) => row.partner || '', { id: 'partner', header: 'Partner' }),
      columnHelper.accessor((row) => row.zone || '', { id: 'zone', header: 'Zone' }),
      // one line, cut with an ellipsis, the whole list in the tooltip; the filter reads the full text
      columnHelper.accessor((row) => (row.tags || []).join(', '), {
        id: 'tags',
        header: 'Tags',
        enableSorting: false,
        cell: (info) =>
          info.getValue() ? (
            <Tooltip label={info.getValue()} openDelay={300}>
              <Text className={styles.ellipsis}>{info.getValue()}</Text>
            </Tooltip>
          ) : null
      }),
      // the release support of its version (LTS, end of support, newest of its line, next LTS)
      columnHelper.accessor((row) => supportText(row.support), {
        id: 'support',
        header: 'Support',
        cell: (info) =>
          info.getValue() ? (
            <Tooltip label={info.getValue()} openDelay={300}>
              <Text className={styles.ellipsis} color={`${supportColor(info.row.original.support)}.500`}>
                {info.getValue()}
              </Text>
            </Tooltip>
          ) : null
      }),
      columnHelper.accessor('uri', {
        header: 'URI',
        cell: (info) => <Text className={styles.ellipsis}>{(info.getValue() || '').replace(/^https?:\/\//, '').replace(/\/+$/, '')}</Text>
      })
    ],
    []
  )

  // a row opens its object's page: a database server's or an app's own page; a proxy or a CDC
  // link has none, so its cluster's dashboard, where it is listed
  const openRow = (row) => {
    if (row.source === 'peer' || row.source === 'forSale') {
      // a peer's cluster is entered from its own tab (login to the peer, subscription)
      if (onOpenTab) onOpenTab(row.source === 'peer' ? 'Clusters Peer' : 'Clusters For Sale')
    } else if (row.kind === 'database') {
      navigate(`/clusters/${row.cluster}/${row.id}`)
    } else if (row.kind === 'app') {
      navigate(`/clusters/${row.cluster}/apps/${row.id}`)
    } else if (onOpenCluster) {
      // as a click in the cluster list: the cluster's list entry first, then its dashboard
      const clusterItem = clusters?.find((c) => c.name === row.cluster) || { name: row.cluster }
      dispatch(setCluster({ data: clusterItem }))
      onOpenCluster(clusterItem)
    }
  }

  return (
    <DataGrid
      heading='Inventory'
      data={rows}
      columns={columns}
      storageKey='inventoryColumnVisibility'
      initialSorting={[{ id: 'cluster', desc: false }]}
      getRowId={(row) => `${row.source}/${row.cluster}/${row.kind}/${row.id}`}
      singleLineRows
      onRowClick={openRow}
      rowTitle={(row) =>
        row.source !== 'local' ? 'Open its tab' : row.kind === 'database' || row.kind === 'app' ? 'Open its page' : 'Open its cluster'
      }
      countLabel='objects'
      emptyText={loaded ? 'No object found' : 'Loading…'}
      error={error}
      toolbar={
        <>
          {agentOptions.length > 0 && (
            <Select
              size='sm'
              borderRadius='full'
              width='auto'
              aria-label='Agent'
              value={agentFilter}
              onChange={(e) => setAgentFilter(e.target.value)}>
              <option value=''>All agents</option>
              {agentOptions.map((a) => (
                <option key={a} value={a}>
                  {a}
                </option>
              ))}
            </Select>
          )}
          {sourceOptions.length > 1 && (
            <CheckboxGroup value={sources} onChange={setSources}>
              <Flex gap={3} className={styles.sources}>
                {sourceOptions.map((o) => (
                  <Checkbox key={o.value} value={o.value} size='sm'>
                    {o.label}
                  </Checkbox>
                ))}
              </Flex>
            </CheckboxGroup>
          )}
        </>
      }
    />
  )
}

export default Inventory
