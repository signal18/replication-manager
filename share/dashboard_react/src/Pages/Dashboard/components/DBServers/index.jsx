import { Fragment, useState, useMemo, useCallback } from 'react'
import { useSelector } from 'react-redux'
import { HiViewGrid, HiX } from 'react-icons/hi'
import { DataTable } from '../../../../components/DataTable'
import { createColumnHelper } from '@tanstack/react-table'
import DBServerGrid from '../DBServers/DBServerGrid'
import CDCInfo from './CDCInfo'
import LinkDetails from './LinkDetails'
import RowMenu from './RowMenu'
import MonitorPanel from '../../../ClusterApp/components/Overview/MonitorPanel'
import CompareModal from '../../../../components/Modals/CompareModal'
import CDCIndexes from './CDCIndexes'
import Filters, { filterRows } from './Filters'
import CheckOrCrossIcon from '../../../../components/Icons/CheckOrCrossIcon'
import ServerName from '../../../../components/ServerName'
import { rowBadge, rowLogo, rowName, rowTableColor } from './RowCells'
import { badgeWord, stateWordOf } from '../../../../components/ServerStatus'
import { listOf, linksOf, fallbackRows } from './utils'
import RMIconButton from '../../../../components/RMIconButton'
import { Link } from 'react-router-dom'
import CopyToClipboard from '../../../../components/CopyToClipboard'
import { Box, Button, Flex, Tooltip } from '@chakra-ui/react'
import { TbAlertCircle } from 'react-icons/tb'

const columnHelper = createColumnHelper()

// the cell of a column that renders its accessor's value: ONE function for the life of the page.
// flexRender renders a cell function as a component, and the columns are built again at each poll
// (the cluster, its servers and the user come back as new objects): a cell function made inside
// them was a new component type every poll, so React mounted every cell again, the row menu with
// it, and the menu's open dialog (Edit Index, a confirmation, Show Status) closed at the first
// refresh with the form typed in it (DATA_GRID.md, Columns)
const valueCell = (info) => info.getValue()

// The servers table (MONITOR_PLUGIN.md, "The row of a monitored object"): one row per monitored
// object and per replication link, as the back end describes each (topology/rows, MonitorRow), in
// its order; one renderer, the same for every row, reading the row's fields: its logo from its
// product and flavor, the signal or its └→ (parentId) after it, its badge from its role, suffix and
// state, its replication columns, its menu from its actions. The objects a row shows (a server, an
// app) are looked up by its objectId for their own menu and details only.

// the position column's text (what its copy button copies): a GTID list one per line
const positionText = (row) => (row.positionKind === 'gtid' ? (row.position || '').split(',').join(',\r\n') : row.position || '')

// the position column's cell: the column that takes the table's free width; a GTID list of several
// domains (multi-source) fills it and wraps between its domain-server-seq triplets, at the commas,
// never inside one, never cut, never widening another column
const positionCell = (row) => {
  // an app has no replication position of its own (its links' rows carry theirs)
  if (row.kind === 'monitor_app') return null
  const parts = row.positionKind === 'gtid' ? (row.position || '').split(',').map((p) => p.trim()).filter(Boolean) : []
  return (
    <CopyToClipboard text={positionText(row)} textType='GTID'>
      {parts.length > 1 ? (
        <span className='textToCopy' style={{ whiteSpace: 'normal' }}>
          {parts.map((p, i) => (
            <Fragment key={i}>
              <span style={{ whiteSpace: 'nowrap' }}>{i < parts.length - 1 ? `${p},` : p}</span>
              {i < parts.length - 1 ? ' ' : null}
            </Fragment>
          ))}
        </span>
      ) : null}
    </CopyToClipboard>
  )
}

function DBServers({ selectedCluster, user, onOpenAnalyticSettings }) {
  const isDesktop = useSelector((state) => state.common.isDesktop)
  // lists from the API only (listOf): an answer that is not a list renders nothing, never a crash
  const backendRows = useSelector((state) => state.cluster.clusterRows)
  const rowsError = useSelector((state) => state.cluster.clusterRowsError)
  const clusterServers = listOf(useSelector((state) => state.cluster.clusterServers))
  const clusterApps = listOf(useSelector((state) => state.cluster.clusterApps))
  // the back end's rows; unavailable (an error, a replication-manager without topology/rows), the
  // servers and apps as rows (fallbackRows), the error said above the table: never an empty table
  const rows = useMemo(
    () => (Array.isArray(backendRows) ? backendRows : rowsError ? fallbackRows(clusterServers, clusterApps) : []),
    [backendRows, rowsError, clusterServers, clusterApps]
  )
  const clusterMasterId = useSelector((state) => state.cluster.clusterMaster?.id)
  const conf = selectedCluster?.config
  const clusterName = selectedCluster?.name

  const [viewType, setViewType] = useState('table')
  const [isCompareModalOpen, setIsCompareModalOpen] = useState(false)
  const [compareServer, setCompareServer] = useState(null)

  // the objects a row shows, for their own menu and details
  const serverOf = useCallback((row) => (listOf(row?.actions).includes('server') ? clusterServers.find((s) => s.id === row.objectId) : null), [clusterServers])
  const appOf = useCallback((row) => (listOf(row?.actions).includes('app') ? clusterApps.find((a) => a.id === row.objectId) : null), [clusterApps])

  // the object a row's card shows (DBServerGrid): a server, a child cluster's master (childServers),
  // an app (monitoredApps, with its replications), or a link as the one replication of the server or
  // app it runs into, as the cards always showed them
  const childServers = listOf(selectedCluster?.childServers)
  const monitoredApps = listOf(selectedCluster?.monitoredApps)
  const cardOf = useCallback(
    (row) => {
      const connName = (r) => (r?.connectionName && typeof r.connectionName === 'object' ? r.connectionName.String : r?.connectionName) || ''
      if (row?.kind === 'monitor_rdbms') return clusterServers.find((s) => s?.id === row.objectId) || childServers.find((s) => s?.id === row.objectId) || null
      if (row?.kind === 'monitor_app') return monitoredApps.find((a) => a?.id === row.objectId) || null
      if (row?.kind === 'replication') {
        const parent = clusterServers.find((s) => s?.id === row.parentId) || monitoredApps.find((a) => a?.id === row.parentId)
        const r = linksOf(parent).find((x) => connName(x) === row.link)
        if (!parent || !r) return null
        return { id: row.id, replications: [r], dbVersion: parent.dbVersion, failCount: 0, failSuspectHeartbeat: parent.failSuspectHeartbeat, isSlave: true }
      }
      return serverOf(row)
    },
    [clusterServers, childServers, monitoredApps, serverOf]
  )

  // an analytic child: its indexes show on its master (CDCIndexes)
  const isIndexChild = !!conf?.replicationPluginDestination
  const positionKind = rows.find((r) => r?.positionKind)?.positionKind || 'gtid'
  const hasMariadbGtid = positionKind === 'gtid'
  const hasMysqlGtid = positionKind === 'mysql-gtid'

  // the status column: 80 px; 112 px only while a badge has a word that does not fit 80 px on its own
  // line (SLAVE_ERROR, SLAVE_LATE...), so that badge keeps its text inside it
  // (a link loading or reloading its index: LOADING, RELOADING)
  const statusWidth = rows.some((r) => r.loading || badgeWord(stateWordOf(r.role, r.state)).length > 7) ? '112px' : '80px'

  const showGridView = useCallback(() => setViewType('grid'), [])
  const showTableView = useCallback(() => setViewType('table'), [])
  const openCompareModal = useCallback((rowData) => {
    setIsCompareModalOpen(true)
    setCompareServer(rowData)
  }, [])
  const closeCompareModal = useCallback(() => {
    setIsCompareModalOpen(false)
    setCompareServer(null)
  }, [])

  // a row's logo and name open its object's page (a server's, an app's; a child cluster's master
  // as a server of this cluster, as they always did), else its details
  const rowCell = (info, content) => {
    const row = info.row.original
    if (serverOf(row) || row.kind === 'monitor_rdbms') return <Link to={`/clusters/${clusterName}/${row.objectId}`}>{content}</Link>
    if (appOf(row)) return <Link to={`/clusters/${clusterName}/apps/${row.objectId}`}>{content}</Link>
    // the table's row toggles its details on a click too: the click stops here, or it toggled twice
    // (opened and closed at once)
    const toggle = info.row.getToggleExpandedHandler()
    return (
      <span
        role='button'
        style={{ cursor: 'pointer' }}
        title={`${row.title}: show its details`}
        onClick={(e) => {
          e.stopPropagation()
          toggle()
        }}>
        {content}
      </span>
    )
  }
  const nameCell = (info) => {
    const row = info.row.original
    return rowCell(info, <span title={row.title}><ServerName name={rowName(row)} /></span>)
  }

  const columns = useMemo(
    () => [
      columnHelper.accessor(
        (row) => (
          <RowMenu row={row} server={serverOf(row)} app={appOf(row)} clusterName={clusterName} clusterMasterId={clusterMasterId} user={user} isDesktop={isDesktop} conf={conf} from='tableView' openCompareModal={openCompareModal} />
        ),
        {
          cell: valueCell,
          id: 'options',
          header: () => <RMIconButton onClick={showGridView} icon={HiViewGrid} tooltip='Show grid view' />
        }
      ),
      columnHelper.accessor((row) => rowLogo(row), {
        cell: (info) => rowCell(info, info.getValue()),
        header: 'Db',
        // in px: Chakra reads a bare 64 as its size token 64 (16rem = 256px)
        maxWidth: '64px',
        width: '64px',
        minWidth: '64px',
        id: 'dbFlavor'
      }),
      columnHelper.accessor((row) => rowName(row), {
        cell: (info) => nameCell(info),
        header: 'Server',
        // Server and GTID share the free width
        width: '50%',
        minWidth: '280px',
        id: 'serverName'
      }),
      columnHelper.accessor((row) => row.failCount, {
        cell: valueCell,
        header: 'Fail Cnt',
        width: '44px',
        minWidth: '44px',
        maxWidth: '44px',
        id: 'failCount'
      }),
      columnHelper.accessor((row) => <CheckOrCrossIcon isValid={row.maintenance} isInvalid={false} />, {
        cell: valueCell,
        header: 'In Mnt',
        id: 'inMaintenance',
        maxWidth: '40px',
        width: '40px'
      }),
      columnHelper.accessor(
        (row) =>
          row.configDiff ? (
            <Tooltip label='Config differences detected between deployed and generated configuration. Click to view Variables tab.' placement='top'>
              <Link to={`/clusters/${clusterName}/${row.objectId}`} state={{ openTab: 'Variables' }}>
                <TbAlertCircle color='orange' size={20} style={{ cursor: 'pointer' }} />
              </Link>
            </Tooltip>
          ) : (
            <CheckOrCrossIcon isValid={true} />
          ),
        {
          cell: valueCell,
          header: 'Cfg Diff',
          id: 'cfgDiff',
          maxWidth: '40px',
          width: '40px'
        }
      ),
      columnHelper.accessor((row) => rowBadge(row), {
        cell: valueCell,
        header: 'Status',
        width: statusWidth,
        minWidth: statusWidth,
        maxWidth: statusWidth,
        id: 'status'
      }),
      columnHelper.accessor((row) => positionCell(row), {
        cell: valueCell,
        // left-aligned, header and cells (the header cell's centring is the table's !important rule)
        header: () => <Box as='div' textAlign='left'>{hasMariadbGtid ? 'GTID' : !hasMysqlGtid ? 'File:Pos' : ''}</Box>,
        textAlign: 'left',
        id: 'gtid',
        width: '50%',
        minWidth: '250px'
      }),
      columnHelper.accessor((row) => (row.delay === undefined || row.delay === null ? '' : row.delay), {
        cell: valueCell,
        header: 'Delay',
        width: '56px',
        minWidth: '56px',
        maxWidth: '56px',
        id: 'delay'
      }),
      // preferred / ignored for the election: a database server's; an app is never a candidate, its
      // cell stays empty (as the columns to its right)
      columnHelper.accessor((row) => (row.kind === 'monitor_app' ? null : <CheckOrCrossIcon isValid={row.preferred} isInvalid={row.ignored} variant='thumb' />), {
        cell: valueCell,
        header: 'Prf Ign',
        maxWidth: '40px',
        width: '40px',
        id: 'prfIgn'
      }),
      columnHelper.accessor(
        (row) =>
          hasMysqlGtid ? row.usingGtid : <CheckOrCrossIcon isValid={hasMariadbGtid && !!row.usingGtid && row.usingGtid.toLowerCase() !== 'no'} isInvalid={false} />,
        {
          cell: valueCell,
          header: () => (hasMysqlGtid ? 'Executed GTID Set' : 'Use GTID'),
          width: '48px',
          minWidth: '48px',
          maxWidth: '48px',
          id: 'usingGtid'
        }
      ),
      columnHelper.accessor((row) => <CheckOrCrossIcon isValid={row.io === 'Yes'} isInvalid={!!row.io} />, {
        cell: valueCell,
        header: 'IO Thr',
        id: 'ioThr',
        maxWidth: '40px',
        width: '40px'
      }),
      columnHelper.accessor((row) => <CheckOrCrossIcon isValid={row.sql === 'Yes'} isInvalid={!!row.sql} />, {
        cell: valueCell,
        header: 'SQL Thr',
        id: 'sqlThr',
        maxWidth: '40px',
        width: '40px'
      }),
      columnHelper.accessor((row) => <CheckOrCrossIcon isValid={row.readOnly} isInvalid={false} />, {
        cell: valueCell,
        header: 'Ro Sts',
        id: 'roSts',
        maxWidth: '40px',
        width: '40px'
      }),
      columnHelper.accessor((row) => <CheckOrCrossIcon isValid={row.ignoredRO} isInvalid={false} />, {
        cell: valueCell,
        header: 'Ign RO',
        id: 'ignRO',
        maxWidth: '40px',
        width: '40px'
      }),
      columnHelper.accessor((row) => <CheckOrCrossIcon isValid={row.eventScheduler} isInvalid={false} />, {
        cell: valueCell,
        header: 'Evt Sch',
        id: 'evtSch',
        maxWidth: '40px',
        width: '40px'
      }),
      columnHelper.accessor((row) => <CheckOrCrossIcon isValid={row.semiSyncMaster} isInvalid={false} />, {
        cell: valueCell,
        header: 'Mst Syn',
        id: 'mstSyn',
        maxWidth: '40px',
        width: '40px'
      }),
      columnHelper.accessor((row) => <CheckOrCrossIcon isValid={row.semiSyncSlave} isInvalid={false} />, {
        cell: valueCell,
        header: 'Rep Syn',
        id: 'repSyn',
        maxWidth: '40px',
        width: '40px'
      })
    ],
    [statusWidth, hasMariadbGtid, hasMysqlGtid, clusterName, conf, clusterMasterId, isDesktop, user, openCompareModal, showGridView, serverOf, appOf]
  )

  // the details of a row, from what it carries: a link's, a CDC link's info, an app's monitor; a
  // server's filters and, on an analytic child's master, its indexes
  const renderDetails = (row, close) => {
    const server = serverOf(row)
    const master = clusterServers.find((s) => s?.id === clusterMasterId)
    const filters = !!server && filterRows(server, master, conf).length > 0
    const indexes = isIndexChild && !!server && row.objectId === clusterMasterId
    if (!row.details && !row.cdcInfo && !row.monitor && !filters && !indexes) return null
    return (
      <>
        {close && (
          <Flex justify='flex-end'>
            <Button size='xs' variant='ghost' leftIcon={<HiX />} onClick={close} aria-label='Close the details'>
              Close
            </Button>
          </Flex>
        )}
        {row.details && <LinkDetails details={row.details} />}
        {row.cdcInfo && <CDCInfo info={row.cdcInfo} remote={row.remote} />}
        {row.monitor && <MonitorPanel monitor={row.monitor} />}
        {filters && <Filters row={server} master={master} conf={conf} />}
        {indexes && <CDCIndexes clusterName={clusterName} onOpenSettings={onOpenAnalyticSettings} user={user} />}
      </>
    )
  }

  return rows.length > 0 || rowsError ? (
    <>
      {rowsError && (
        <Box px='2' py='1' color='orange.500' fontSize='sm'>
          The rows of this table could not be read ({rowsError}): its servers and apps only, without their replication links.
        </Box>
      )}
      {viewType === 'table' ? (
        <DataTable data={rows} columns={columns} renderDetails={renderDetails} rowColor={rowTableColor} />
      ) : (
        <DBServerGrid
          rows={rows}
          serverOf={serverOf}
          appOf={appOf}
          cardOf={cardOf}
          clusterMasterId={clusterMasterId}
          clusterName={clusterName}
          conf={conf}
          user={user}
          showTableView={showTableView}
          openCompareModal={openCompareModal}
          hasMariadbGtid={hasMariadbGtid}
          hasMysqlGtid={hasMysqlGtid}
          isIndexChild={isIndexChild}
          onOpenAnalyticSettings={onOpenAnalyticSettings}
        />
      )}

      {isCompareModalOpen && (
        <CompareModal
          isOpen={isCompareModalOpen}
          closeModal={closeCompareModal}
          allDBServers={clusterServers}
          compareServer={compareServer}
          hasMariadbGtid={hasMariadbGtid}
          hasMysqlGtid={hasMysqlGtid}
        />
      )}
    </>
  ) : null
}

export default DBServers
