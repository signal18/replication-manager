import { useState, useMemo, useCallback } from 'react'
import { useSelector } from 'react-redux'
import { HiViewGrid } from 'react-icons/hi'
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
import { rowBadge, rowLogo, rowName } from './RowCells'
import { listOf, fallbackRows } from './utils'
import RMIconButton from '../../../../components/RMIconButton'
import { Link } from 'react-router-dom'
import CopyToClipboard from '../../../../components/CopyToClipboard'
import { Box, Tooltip } from '@chakra-ui/react'
import { TbAlertCircle } from 'react-icons/tb'

const columnHelper = createColumnHelper()

// The servers table (MONITOR_PLUGIN.md, "The row of a monitored object"): one row per monitored
// object and per replication link, as the back end describes each (topology/rows, MonitorRow), in
// its order; one renderer, the same for every row, reading the row's fields: its logo from its
// product and flavor, the signal or its └→ (parentId) after it, its badge from its role, suffix and
// state, its replication columns, its menu from its actions. The objects a row shows (a server, an
// app) are looked up by its objectId for their own menu and details only.

// the position column's text: a GTID list one per line
const positionText = (row) => (row.positionKind === 'gtid' ? (row.position || '').split(',').join(',\r\n') : row.position || '')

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

  // an analytic child: its indexes show on its master (CDCIndexes)
  const isIndexChild = !!conf?.replicationPluginDestination
  const positionKind = rows.find((r) => r?.positionKind)?.positionKind || 'gtid'
  const hasMariadbGtid = positionKind === 'gtid'
  const hasMysqlGtid = positionKind === 'mysql-gtid'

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

  // a row's name: its object's page (a server's, an app's), else its details
  const nameCell = (info) => {
    const row = info.row.original
    const name = <span title={row.title}><ServerName name={rowName(row)} /></span>
    if (serverOf(row)) return <Link to={`/clusters/${clusterName}/${row.objectId}`}>{name}</Link>
    if (appOf(row)) return <Link to={`/clusters/${clusterName}/apps/${row.objectId}`}>{name}</Link>
    return (
      <span role='button' style={{ cursor: 'pointer' }} title={`${row.title}: show its details`} onClick={info.row.getToggleExpandedHandler()}>
        {name}
      </span>
    )
  }

  const columns = useMemo(
    () => [
      columnHelper.accessor(
        (row) => (
          <RowMenu row={row} server={serverOf(row)} app={appOf(row)} clusterName={clusterName} clusterMasterId={clusterMasterId} user={user} isDesktop={isDesktop} conf={conf} from='tableView' openCompareModal={openCompareModal} />
        ),
        {
          cell: (info) => info.getValue(),
          id: 'options',
          header: () => <RMIconButton onClick={showGridView} icon={HiViewGrid} tooltip='Show grid view' />
        }
      ),
      columnHelper.accessor((row) => rowLogo(row), {
        cell: (info) => info.getValue(),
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
        cell: (info) => info.getValue(),
        header: 'Fail Cnt',
        width: '44px',
        minWidth: '44px',
        maxWidth: '44px',
        id: 'failCount'
      }),
      columnHelper.accessor((row) => <CheckOrCrossIcon isValid={row.maintenance} isInvalid={false} />, {
        cell: (info) => info.getValue(),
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
          cell: (info) => info.getValue(),
          header: 'Cfg Diff',
          id: 'cfgDiff',
          maxWidth: '40px',
          width: '40px'
        }
      ),
      columnHelper.accessor((row) => rowBadge(row), {
        cell: (info) => info.getValue(),
        header: 'Status',
        width: '80px',
        minWidth: '80px',
        maxWidth: '80px',
        id: 'status'
      }),
      columnHelper.accessor((row) => <CopyToClipboard text={positionText(row)} textType='GTID' />, {
        cell: (info) => info.getValue(),
        header: () => (hasMariadbGtid ? 'GTID' : !hasMysqlGtid ? 'File:Pos' : ''),
        id: 'gtid',
        width: '50%',
        minWidth: '250px'
      }),
      columnHelper.accessor((row) => (row.delay === undefined || row.delay === null ? '' : row.delay), {
        cell: (info) => info.getValue(),
        header: 'Delay',
        width: '56px',
        minWidth: '56px',
        maxWidth: '56px',
        id: 'delay'
      }),
      columnHelper.accessor((row) => <CheckOrCrossIcon isValid={row.preferred} isInvalid={row.ignored} variant='thumb' />, {
        cell: (info) => info.getValue(),
        header: 'Prf Ign',
        maxWidth: '40px',
        width: '40px',
        id: 'prfIgn'
      }),
      columnHelper.accessor(
        (row) =>
          hasMysqlGtid ? row.usingGtid : <CheckOrCrossIcon isValid={hasMariadbGtid && !!row.usingGtid && row.usingGtid.toLowerCase() !== 'no'} isInvalid={false} />,
        {
          cell: (info) => info.getValue(),
          header: () => (hasMysqlGtid ? 'Executed GTID Set' : 'Use GTID'),
          width: '48px',
          minWidth: '48px',
          maxWidth: '48px',
          id: 'usingGtid'
        }
      ),
      columnHelper.accessor((row) => <CheckOrCrossIcon isValid={row.io === 'Yes'} isInvalid={!!row.io} />, {
        cell: (info) => info.getValue(),
        header: 'IO Thr',
        id: 'ioThr',
        maxWidth: '40px',
        width: '40px'
      }),
      columnHelper.accessor((row) => <CheckOrCrossIcon isValid={row.sql === 'Yes'} isInvalid={!!row.sql} />, {
        cell: (info) => info.getValue(),
        header: 'SQL Thr',
        id: 'sqlThr',
        maxWidth: '40px',
        width: '40px'
      }),
      columnHelper.accessor((row) => <CheckOrCrossIcon isValid={row.readOnly} isInvalid={false} />, {
        cell: (info) => info.getValue(),
        header: 'Ro Sts',
        id: 'roSts',
        maxWidth: '40px',
        width: '40px'
      }),
      columnHelper.accessor((row) => <CheckOrCrossIcon isValid={row.ignoredRO} isInvalid={false} />, {
        cell: (info) => info.getValue(),
        header: 'Ign RO',
        id: 'ignRO',
        maxWidth: '40px',
        width: '40px'
      }),
      columnHelper.accessor((row) => <CheckOrCrossIcon isValid={row.eventScheduler} isInvalid={false} />, {
        cell: (info) => info.getValue(),
        header: 'Evt Sch',
        id: 'evtSch',
        maxWidth: '40px',
        width: '40px'
      }),
      columnHelper.accessor((row) => <CheckOrCrossIcon isValid={row.semiSyncMaster} isInvalid={false} />, {
        cell: (info) => info.getValue(),
        header: 'Mst Syn',
        id: 'mstSyn',
        maxWidth: '40px',
        width: '40px'
      }),
      columnHelper.accessor((row) => <CheckOrCrossIcon isValid={row.semiSyncSlave} isInvalid={false} />, {
        cell: (info) => info.getValue(),
        header: 'Rep Syn',
        id: 'repSyn',
        maxWidth: '40px',
        width: '40px'
      })
    ],
    [hasMariadbGtid, hasMysqlGtid, clusterName, conf, clusterMasterId, isDesktop, user, openCompareModal, showGridView, serverOf, appOf]
  )

  // the details of a row, from what it carries: a link's, a CDC link's info, an app's monitor; a
  // server's filters and, on an analytic child's master, its indexes
  const renderDetails = (row) => {
    const server = serverOf(row)
    const master = clusterServers.find((s) => s?.id === clusterMasterId)
    const filters = !!server && filterRows(server, master, conf).length > 0
    const indexes = isIndexChild && !!server && row.objectId === clusterMasterId
    if (!row.details && !row.cdcInfo && !row.monitor && !filters && !indexes) return null
    return (
      <>
        {row.details && <LinkDetails details={row.details} />}
        {row.cdcInfo && <CDCInfo info={row.cdcInfo} remote={row.remote} />}
        {row.monitor && <MonitorPanel monitor={row.monitor} />}
        {filters && <Filters row={server} master={master} conf={conf} />}
        {indexes && <CDCIndexes clusterName={clusterName} onOpenSettings={onOpenAnalyticSettings} />}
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
        <DataTable data={rows} columns={columns} renderDetails={renderDetails} />
      ) : (
        <DBServerGrid
          rows={rows}
          serverOf={serverOf}
          appOf={appOf}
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
