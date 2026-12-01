import React, { useEffect, useMemo, useRef, useState } from 'react'
import { useDispatch, useSelector } from 'react-redux'
import { useNavigate } from 'react-router-dom'
import {
  Box,
  Button,
  Checkbox,
  CheckboxGroup,
  Flex,
  Input,
  Menu,
  MenuButton,
  MenuItemOption,
  MenuList,
  MenuOptionGroup,
  Table,
  Tbody,
  Td,
  Text,
  Th,
  Thead,
  Tooltip,
  Tr
} from '@chakra-ui/react'
import {
  createColumnHelper,
  flexRender,
  getCoreRowModel,
  getFilteredRowModel,
  getPaginationRowModel,
  getSortedRowModel,
  useReactTable
} from '@tanstack/react-table'
import { HiArrowNarrowDown, HiArrowNarrowUp, HiViewBoards } from 'react-icons/hi'
import { globalClustersService } from '../../services/globalClustersService'
import { DataTablePagination } from '../../components/DataTable'
import tableStyles from '../../components/DataTable/styles.module.scss'
import SearchBox from '../../components/SearchBox'
import ServerStatus from '../../components/ServerStatus'
import TagPill from '../../components/TagPill'
import { isAutoReloadPaused } from '../../utility/autoReloadPause'
import { setCluster } from '../../redux/clusterSlice'
import { getClusterForSale, getClusterPeers } from '../../redux/globalClustersSlice'
import AccordionComponent from '../../components/AccordionComponent'
import styles from './styles.module.scss'

// The Inventory tab of the instance view (#1843): one row per monitored object (database,
// proxy, app, CDC link) of every local cluster the user can see, from GET /api/global/inventory,
// and one row per cluster of the Clusters Peer and Clusters For Sale lists (the same redux lists
// those tabs show: a peer gives no object of its clusters, only cluster-level data).
// The first page of the dashboard on the TanStack grid model: sorting, a filter per column, a
// global search, the columns shown or hidden per browser, pagination.
// See doc/implementation/ui-components/INVENTORY_GRID.md.

const COLUMNS_STORAGE_KEY = 'inventoryColumnVisibility'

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
    node: '',
    partner: partnerOf(c),
    zone: c['cloud18-infra-geo-localizations'] || '',
    tags: []
  }
}

const PAGE_SIZE_OPTIONS = [
  { name: 'show 25', value: 25 },
  { name: 'show 50', value: 50 },
  { name: 'show 100', value: 100 },
  { name: 'show 250', value: 250 }
]

// the per-browser column choice; storage may be absent or refuse (private window): defaults then
function readColumnVisibility() {
  try {
    return JSON.parse(localStorage.getItem(COLUMNS_STORAGE_KEY) || '{}') || {}
  } catch (e) {
    return {}
  }
}

function writeColumnVisibility(visibility) {
  try {
    localStorage.setItem(COLUMNS_STORAGE_KEY, JSON.stringify(visibility))
  } catch (e) {
    /* the choice lasts the session only */
  }
}

// one text match for the column filters and the global search: the cell's text contains the
// typed text, case ignored
const textFilter = (row, columnId, filterValue) => {
  const value = row.getValue(columnId)
  if (value == null) return false
  return String(Array.isArray(value) ? value.join(' ') : value)
    .toLowerCase()
    .includes(String(filterValue).toLowerCase())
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
  const [sources, setSources] = useState(SOURCES.map((o) => o.value))
  const refreshInterval = useSelector((state) => state.cluster.refreshInterval)
  const [items, setItems] = useState([])
  const [error, setError] = useState(null)
  const [loaded, setLoaded] = useState(false)
  const loadedRef = useRef(false)
  const [sorting, setSorting] = useState([{ id: 'cluster', desc: false }])
  const [columnFilters, setColumnFilters] = useState([])
  const [globalFilter, setGlobalFilter] = useState('')
  const [columnVisibility, setColumnVisibility] = useState(readColumnVisibility)
  const [pagination, setPagination] = useState({ pageIndex: 0, pageSize: 50 })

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

  // local objects, then the peer and for-sale clusters, as the source filter selects
  const rows = useMemo(() => {
    const out = []
    if (sources.includes('local')) {
      items.forEach((it) => out.push({ ...it, source: 'local', uri: it.uri || ownUri || '' }))
    }
    if (showPeers && sources.includes('peer')) {
      ;(clusterPeers || []).forEach((c) => c?.['cluster-name'] && out.push(clusterRow(c, 'peer')))
    }
    if (showForSale && sources.includes('forSale')) {
      ;(clusterForSale || []).forEach((c) => c?.['cluster-name'] && out.push(clusterRow(c, 'forSale')))
    }
    return out
  }, [items, clusterPeers, clusterForSale, sources, showPeers, showForSale, ownUri])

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
      columnHelper.accessor('port', { header: 'Port', sortingFn: 'alphanumeric' }),
      columnHelper.accessor('engine', { header: 'Engine' }),
      columnHelper.accessor('version', { header: 'Version', sortingFn: 'alphanumeric' }),
      columnHelper.accessor('state', {
        header: 'State',
        cell: (info) => (
          <Flex gap={1} justify='center' wrap='nowrap'>
            {info.row.original.source === 'local' ? (
              <ServerStatus state={info.getValue()} />
            ) : info.getValue() ? (
              <TagPill text={info.getValue()} colorScheme={info.row.original.stateColor} />
            ) : null}
            {info.row.original.isMaintenance && <TagPill text='MAINTENANCE' colorScheme='orange' />}
          </Flex>
        )
      }),
      columnHelper.accessor('topology', { header: 'Topology' }),
      // numbers from the API (cores, GB), sorted as numbers; 0 = not provisioned, shown empty
      columnHelper.accessor('cpuCores', { header: 'CPU', sortingFn: 'basic', cell: sizeCell }),
      columnHelper.accessor('memoryGb', { header: 'Memory (GB)', sortingFn: 'basic', cell: sizeCell }),
      columnHelper.accessor('diskGb', { header: 'Disk (GB)', sortingFn: 'basic', cell: sizeCell }),
      columnHelper.accessor('orchestrator', { header: 'Orchestrator' }),
      columnHelper.accessor('node', { header: 'Node' }),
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
      columnHelper.accessor('uri', {
        header: 'URI',
        cell: (info) => <Text className={styles.ellipsis}>{(info.getValue() || '').replace(/^https?:\/\//, '').replace(/\/+$/, '')}</Text>
      })
    ],
    []
  )

  const table = useReactTable({
    data: rows,
    columns,
    defaultColumn: { filterFn: textFilter },
    globalFilterFn: textFilter,
    state: { sorting, columnFilters, globalFilter, columnVisibility, pagination },
    onSortingChange: setSorting,
    onColumnFiltersChange: setColumnFilters,
    onGlobalFilterChange: setGlobalFilter,
    onColumnVisibilityChange: (updater) => {
      setColumnVisibility((prev) => {
        const next = typeof updater === 'function' ? updater(prev) : updater
        writeColumnVisibility(next)
        return next
      })
    },
    onPaginationChange: setPagination,
    autoResetPageIndex: false,
    enableSortingRemoval: false,
    getRowId: (row) => `${row.source}/${row.cluster}/${row.kind}/${row.id}`,
    getCoreRowModel: getCoreRowModel(),
    getSortedRowModel: getSortedRowModel(),
    getFilteredRowModel: getFilteredRowModel(),
    getPaginationRowModel: getPaginationRowModel()
  })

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

  const hideableColumns = table.getAllLeafColumns().filter((c) => c.getCanHide())
  const visibleIds = hideableColumns.filter((c) => c.getIsVisible()).map((c) => c.id)
  const filteredCount = table.getFilteredRowModel().rows.length

  return (
    <Box className={styles.inventory}>
      <Flex className={styles.toolbar} gap={2} wrap='wrap' align='center'>
        <SearchBox
          className={styles.search}
          size='sm'
          value={globalFilter}
          placeholder='Search every column'
          onChange={(value) => {
            setGlobalFilter(value)
            table.setPageIndex(0)
          }}
          onSearch={() => {}}
        />
        <Menu closeOnSelect={false}>
          <MenuButton as={Button} size='sm' borderRadius='full' leftIcon={<HiViewBoards />} variant='outline'>
            Columns
          </MenuButton>
          <MenuList maxH='60vh' overflowY='auto' zIndex={10}>
            <MenuOptionGroup
              type='checkbox'
              value={visibleIds}
              onChange={(values) => {
                const next = {}
                hideableColumns.forEach((c) => {
                  next[c.id] = values.includes(c.id)
                })
                table.setColumnVisibility(next)
              }}>
              {hideableColumns.map((c) => (
                <MenuItemOption key={c.id} value={c.id}>
                  {typeof c.columnDef.header === 'string' ? c.columnDef.header : c.id}
                </MenuItemOption>
              ))}
            </MenuOptionGroup>
          </MenuList>
        </Menu>
        {(columnFilters.length > 0 || globalFilter) && (
          <Button
            size='sm'
            borderRadius='full'
            variant='ghost'
            onClick={() => {
              setColumnFilters([])
              setGlobalFilter('')
            }}>
            Clear filters
          </Button>
        )}
        {sourceOptions.length > 1 && (
          <CheckboxGroup
            value={sources}
            onChange={(values) => {
              setSources(values)
              table.setPageIndex(0)
            }}>
            <Flex gap={3} className={styles.sources}>
              {sourceOptions.map((o) => (
                <Checkbox key={o.value} value={o.value} size='sm'>
                  {o.label}
                </Checkbox>
              ))}
            </Flex>
          </CheckboxGroup>
        )}
        <Text fontSize='sm' className={styles.count}>
          {filteredCount === rows.length ? `${rows.length} objects` : `${filteredCount} of ${rows.length} objects`}
        </Text>
      </Flex>
      {error && (
        <Text color='red.500' fontSize='sm' mb={2}>
          {error}
        </Text>
      )}
      {/* the rounded card of the other lists (Clusters Local): header band and bordered panel */}
      <AccordionComponent
        heading='Inventory'
        allowToggle={false}
        panelClassName={styles.tableWrapper}
        body={
        <Table size='sm' className={tableStyles.table}>
          <Thead>
            {table.getHeaderGroups().map((headerGroup) => (
              <React.Fragment key={headerGroup.id}>
                <Tr className={tableStyles.headerRow}>
                  {headerGroup.headers.map((header) => {
                    const canSort = header.column.getCanSort()
                    return (
                      <Th
                        key={header.id}
                        className={`${tableStyles.tableHeader} ${canSort ? tableStyles.sortableColumn : ''}`}
                        onClick={canSort ? header.column.getToggleSortingHandler() : undefined}>
                        {flexRender(header.column.columnDef.header, header.getContext())}
                        {{
                          asc: <HiArrowNarrowUp className={tableStyles.sortIcon} />,
                          desc: <HiArrowNarrowDown className={tableStyles.sortIcon} />
                        }[header.column.getIsSorted()] ?? null}
                      </Th>
                    )
                  })}
                </Tr>
                <Tr className={tableStyles.headerRow}>
                  {headerGroup.headers.map((header) => (
                    <Th key={header.id} className={`${tableStyles.tableHeader} ${styles.filterCell}`}>
                      <Input
                        size='xs'
                        borderRadius='full'
                        value={header.column.getFilterValue() ?? ''}
                        placeholder='filter'
                        aria-label={`Filter ${header.column.columnDef.header}`}
                        onChange={(e) => {
                          header.column.setFilterValue(e.target.value || undefined)
                          table.setPageIndex(0)
                        }}
                      />
                    </Th>
                  ))}
                </Tr>
              </React.Fragment>
            ))}
          </Thead>
          <Tbody>
            {table.getRowModel().rows.length === 0 ? (
              <Tr className={tableStyles.nodataRow}>
                <Td className={tableStyles.tableColumn} colSpan={table.getVisibleLeafColumns().length || 1}>
                  {loaded ? 'No object found' : 'Loading…'}
                </Td>
              </Tr>
            ) : (
              table.getRowModel().rows.map((row, index) => (
                <Tr
                  key={row.id}
                  className={`${styles.row} ${index % 2 === 1 ? tableStyles.tableColumnEven : ''}`}
                  onClick={() => openRow(row.original)}
                  title={
                    row.original.source !== 'local'
                      ? 'Open its tab'
                      : row.original.kind === 'database' || row.original.kind === 'app'
                        ? 'Open its page'
                        : 'Open its cluster'
                  }>
                  {row.getVisibleCells().map((cell) => (
                    <Td key={cell.id} className={`${tableStyles.tableColumn} ${styles.cell}`}>
                      {flexRender(cell.column.columnDef.cell, cell.getContext())}
                    </Td>
                  ))}
                </Tr>
              ))
            )}
          </Tbody>
        </Table>
        }
      />
      {filteredCount > PAGE_SIZE_OPTIONS[0].value && <DataTablePagination table={table} pageSizeOptions={PAGE_SIZE_OPTIONS} />}
    </Box>
  )
}

export default Inventory
