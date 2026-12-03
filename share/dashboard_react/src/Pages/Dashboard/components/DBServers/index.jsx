import { useState, useMemo, useCallback } from 'react'
import { useSelector } from 'react-redux'
import { HiViewGrid } from 'react-icons/hi'
import { DataTable } from '../../../../components/DataTable'
import { createColumnHelper } from '@tanstack/react-table'
import ServerMenu from './ServerMenu'
import DBServerGrid from '../DBServers/DBServerGrid'
import CDCInfo from './CDCInfo'
import ChildMark from './ChildMark'
import LinkDetails from './LinkDetails'
import MonitorPanel from '../../../ClusterApp/components/Overview/MonitorPanel'
import CompareModal from '../../../../components/Modals/CompareModal'
import { asLinkRow, linksFrom, channelsOf, linksOf, isLinkMarked, isLinkStopped, linkStoppedText, getDelay, getFailCount, getServerDisplayName, getServerTableName, getServerGtid, getUsingGtid } from './utils'
import RepmanSignal from '../../../../components/Icons/RepmanSignal'
import ExternalReplicaMenu from './ExternalReplicaMenu'
import CDCIndexes from './CDCIndexes'
import Filters, { filterRows } from './Filters'
import CustomIcon from '../../../../components/Icons/CustomIcon'
import CheckOrCrossIcon from '../../../../components/Icons/CheckOrCrossIcon'
import DBFlavourIcon from '../../../../components/Icons/DBFlavourIcon'
import ServerName from '../../../../components/ServerName'
import ServerStatus from '../../../../components/ServerStatus'
import RMIconButton from '../../../../components/RMIconButton'
import { Link } from 'react-router-dom'
import CopyToClipboard from '../../../../components/CopyToClipboard'
import { Tooltip } from '@chakra-ui/react'
import { TbAlertCircle } from 'react-icons/tb'

const columnHelper = createColumnHelper()

function DBServers({ selectedCluster, user, onOpenAnalyticSettings }) {
  const isDesktop = useSelector((state) => state.common.isDesktop)
  const clusterServers = useSelector((state) => state.cluster.clusterServers)
  const clusterAlerts = useSelector((state) => state.cluster.clusterAlerts)
  const clusterMasterId = useSelector((state) => state.cluster.clusterMaster?.id)

  const [viewType, setViewType] = useState('table')
  const [isCompareModalOpen, setIsCompareModalOpen] = useState(false)
  const [compareServer, setCompareServer] = useState(null)

  // a server's name opens its page; a CDC link (monitor_cdc) is not a server: its name opens its
  // own view, the row's details (its CDC info section), its actions being in its menu
  // a row that replicates from this cluster's master through a link: └→ before its name (ChildMark)
  const serverLink = (info) => <><ChildMark row={info.row.original} />{serverName(info)}</>

  const serverName = (info) => {
    const row = info.row.original
    if (row?.kind === 'monitor_cdc') {
      return (
        <span role='button' style={{ cursor: 'pointer' }} title='CDC link: show its CDC info' onClick={info.row.getToggleExpandedHandler()}>
          {info.getValue()}
        </span>
      )
    }
    // an app with the Replicator capability (monitor_app): its page is the app's
    if (row?.kind === 'monitor_app') {
      return <Link to={`/clusters/${selectedCluster?.name}/apps/${row?.appId}`}>{info.getValue()}</Link>
    }
    return <Link to={`/clusters/${selectedCluster?.name}/${row?.id}`}>{info.getValue()}</Link>
  }

  // an analytic child: its indexes show on its master (CDCIndexes)
  const isIndexChild = !!selectedCluster?.config?.replicationPluginDestination

  const hasMariadbGtid = useMemo(
    () => clusterServers?.some((s) => s.haveMariadbGtid) ?? false,
    [clusterServers]
  )
  const hasMysqlGtid = useMemo(
    () => clusterServers?.some((s) => s.haveMysqlGtid) ?? false,
    [clusterServers]
  )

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

  const columns = useMemo(
    () => [
      columnHelper.accessor(
        (row) =>
          row.kind === 'monitor_app' ? null : selectedCluster?.name && row.isExternal ? (
            <ExternalReplicaMenu e={row.external} linkId={row.kind === 'monitor_cdc' ? row.id : ''} clusterName={selectedCluster?.name} publishEnabled={!!selectedCluster?.config?.replicationPluginPublishEnabled} user={user} from='tableView' />
          ) : selectedCluster?.name ? (
            <ServerMenu
              clusterName={selectedCluster?.name}
              clusterMasterId={clusterMasterId}
              backupLogicalType={selectedCluster?.config?.backupLogicalType}
              backupPhysicalType={selectedCluster?.config?.backupPhysicalType}
              backupRestic={selectedCluster?.config?.backupRestic}
              orchestrator={selectedCluster?.config?.provOrchestrator}
              row={row}
              user={user}
              isDesktop={isDesktop}
              showTerminal={selectedCluster?.config?.terminalSessionEnabled}
              openCompareModal={openCompareModal}
            />
          ) : null,
        {
          cell: (info) => info.getValue(),
          id: 'options',
          header: () => {
            return <RMIconButton onClick={showGridView} icon={HiViewGrid} tooltip='Show grid view' />
          }
        }
      ),
      columnHelper.accessor(
        (row) => (
          // the engine logo, followed by our signal for a link from another cluster; the cell keeps
          // the same width on every row, link or not
          <span style={{ display: 'inline-flex', alignItems: 'center', gap: 2, whiteSpace: 'nowrap' }}>
            <DBFlavourIcon dbFlavor={row.dbVersion?.flavor} />
            <span style={{ display: 'inline-block', width: 16 }}>{isLinkMarked(row) ? (
                <RepmanSignal height={14} stopped={isLinkStopped(row, clusterAlerts)} title={linkStoppedText(row, clusterAlerts) || 'replication'} />
              ) : null}</span>
          </span>
        ),
        {
          // the └→ mark is in the Server cell only
          cell: (info) => serverName(info),
          header: 'Db',
          // in px: Chakra reads a bare 64 as its size token 64 (16rem = 256px)
          maxWidth: '64px',
          width: '64px',
          minWidth: '64px',
          id: 'dbFlavor'
        }
      ),
      columnHelper.accessor(
        (row) => (
          <span title={getServerDisplayName(row)}>
            <ServerName name={getServerTableName(row, clusterServers)} />
          </span>
        ),
        {
          cell: (info) => serverLink(info),
          header: 'Server',
          // Server and GTID share the free width
          width: '50%',
          minWidth: '280px',
          id: 'serverName'
        }
      ),
      columnHelper.accessor((row) => getFailCount(row), {
        cell: (info) => info.getValue(),
        header: 'Fail Cnt',
        width: '44px',
        minWidth: '44px',
        maxWidth: '44px',
        id: 'failCount'
      }),
      columnHelper.accessor((row) => <CheckOrCrossIcon isValid={row.isMaintenance} isInvalid={false} />, {
        cell: (info) => info.getValue(),
        header: 'In Mnt',
        id: 'inMaintenance',
        maxWidth: '40px',
        width: '40px'
      }),
      columnHelper.accessor((row) => {
        if (row.hasConfigDiff) {
          return (
            <Tooltip label="Config differences detected between deployed and generated configuration. Click to view Variables tab." placement="top">
              <Link to={`/clusters/${selectedCluster?.name}/${row?.id}`} state={{ openTab: 'Variables' }}>
                <TbAlertCircle color="orange" size={20} style={{ cursor: 'pointer' }} />
              </Link>
            </Tooltip>
          )
        }
        return <CheckOrCrossIcon isValid={true} />
      }, {
        cell: (info) => info.getValue(),
        header: 'Cfg Diff',
        id: 'cfgDiff',
        maxWidth: '40px',
        width: '40px'
      }),
      // a link row reads as a replica of this master: its link's state; its role in its own cluster in the title
      columnHelper.accessor((row) => (
        <span title={row?.isLinkRow ? `replica of this cluster master; in its own cluster: ${row.ownState}` : undefined}>
          <ServerStatus state={row?.state} isVirtualMaster={row?.isVirtualMaster} isBlinking={true} />
        </span>
      ), {
        cell: (info) => info.getValue(),
        header: 'Status',
        width: '80px',
        minWidth: '80px',
        maxWidth: '80px',
        id: 'status'
      }),
      columnHelper.accessor(
        (row) => <CopyToClipboard text={getServerGtid(row, hasMariadbGtid, hasMysqlGtid)} textType='GTID' />,
        {
          cell: (info) => info.getValue(),
          header: () => {
            return hasMariadbGtid ? 'GTID' : !hasMariadbGtid && !hasMysqlGtid ? 'File:Pos' : ''
          },
          id: 'gtid',
          width: '50%',
          minWidth: '250px'
        }
      ),
      columnHelper.accessor((row) => getDelay(row), {
        cell: (info) => info.getValue(),
        header: 'Delay',
        width: '56px',
        minWidth: '56px',
        maxWidth: '56px',
        id: 'delay'
      }),
      columnHelper.accessor(
        (row) => <CheckOrCrossIcon isValid={row.prefered} isInvalid={row.ignored} variant='thumb' />,
        {
          cell: (info) => info.getValue(),
          header: 'Prf Ign',
          maxWidth: '40px',
        width: '40px',
          id: 'prfIgn'
        }
      ),
      columnHelper.accessor((row) => getUsingGtid(row, hasMariadbGtid, hasMysqlGtid), {
        cell: (info) => info.getValue(),
        header: () => (hasMysqlGtid && !hasMariadbGtid ? 'Executed GTID Set' : 'Use GTID'),
        width: '48px',
        minWidth: '48px',
        maxWidth: '48px',
        id: 'usingGtid'
      }),
      columnHelper.accessor(
        (row) => (
          <CheckOrCrossIcon
            isValid={linksOf(row).length > 0 && linksOf(row)[0].slaveIoRunning.String == 'Yes'}
            isInvalid={linksOf(row).length > 0}
          />
        ),
        {
          cell: (info) => info.getValue(),
          header: 'IO Thr',
          id: 'ioThr',
          maxWidth: '40px',
        width: '40px'
        }
      ),
      columnHelper.accessor(
        (row) => (
          <CheckOrCrossIcon
            isValid={linksOf(row).length > 0 && linksOf(row)[0].slaveSqlRunning.String == 'Yes'}
            isInvalid={linksOf(row).length > 0}
          />
        ),
        {
          cell: (info) => info.getValue(),
          header: 'SQL Thr',
          id: 'sqlThr',
          maxWidth: '40px',
        width: '40px'
        }
      ),
      columnHelper.accessor((row) => <CheckOrCrossIcon isValid={row.readOnly == 'ON'} isInvalid={false} />, {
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
      columnHelper.accessor((row) => <CheckOrCrossIcon isValid={row.semiSyncMasterStatus} isInvalid={false} />, {
        cell: (info) => info.getValue(),
        header: 'Mst Syn',
        id: 'mstSyn',
        maxWidth: '40px',
        width: '40px'
      }),
      columnHelper.accessor((row) => <CheckOrCrossIcon isValid={row.semiSyncSlaveStatus} isInvalid={false} />, {
        cell: (info) => info.getValue(),
        header: 'Rep Syn',
        id: 'repSyn',
        maxWidth: '40px',
        width: '40px'
      })
    ],
    [
      hasMariadbGtid,
      hasMysqlGtid,
      selectedCluster?.name,
      selectedCluster?.config?.backupPhysicalType,
      selectedCluster?.config?.backupLogicalType,
      selectedCluster?.config?.backupRestic,
      selectedCluster?.config?.provOrchestrator,
      selectedCluster?.config?.terminalSessionEnabled,
      clusterMasterId,
      isDesktop,
      user,
      openCompareModal,
      showGridView,
      clusterServers,
      clusterAlerts,
    ]
  )

  // the monitored objects of the master's links to other clusters (MONITOR_PLUGIN.md): the masters of
  // its child clusters of this instance (their real servers, monitor_rdbms) and its CDC links to other
  // instances (monitor_cdc), each with the link the menu acts on. Each is a replica of this master
  // here, a slave row like the others (asLinkRow): its link's state, threads, delay and position
  const tableData = useMemo(() => {
    const links = selectedCluster?.externalReplicas || []
    const children = (selectedCluster?.childServers || []).map((s) => ({ ...asLinkRow(s, selectedCluster?.name, links), isExternal: true, external: links.find((e) => e.serverId === s.id) || { cluster: '', server: s.url } }))
    const cdc = (selectedCluster?.cdcLinks || []).map((l) => ({ ...l, isExternal: true, external: l.link }))
    // a child's master is also among this cluster's servers (added from the child, ignored, so a
    // failover here repoints its link: AddChildServers): shown once, by its child row
    const childUrls = new Set((selectedCluster?.childServers || []).map((s) => s.url))
    // this cluster's servers only: the store keeps the servers of the cluster shown before until this
    // cluster's arrive (a child's, whose master is one of the links here): until then, no table,
    // never the links without their master
    const ids = selectedCluster?.dbServers
    const mine = (clusterServers || []).filter((s) => !Array.isArray(ids) || ids.includes(s.id))
    if (Array.isArray(ids) && ids.length > 0 && mine.length === 0) return []
    const own = mine.filter((s) => !(s.sourceClusterName && s.sourceClusterName !== selectedCluster?.name && childUrls.has(s.url)))
    // the apps a product monitor plugin checks (monitor_app): masters in their own right, after the
    // servers; one fed by a link from this cluster's master is a replica of it, with the other links
    const allApps = selectedCluster?.monitoredApps || []
    const fedApps = allApps.filter((a) => linksFrom(a, selectedCluster?.name).length > 0).map((a) => asLinkRow(a, selectedCluster?.name, links))
    const apps = allApps.filter((a) => linksFrom(a, selectedCluster?.name).length === 0)
    // the linked rows hang from the master: right under it, before the master's own replicas
    const linked = [...children, ...cdc, ...fedApps]
    const at = own.findIndex((s) => s.id === clusterMasterId)
    if (at < 0) return [...own, ...linked, ...apps]
    return [...own.slice(0, at + 1), ...linked, ...own.slice(at + 1), ...apps]
  }, [clusterServers, selectedCluster?.name, selectedCluster?.dbServers, selectedCluster?.childServers, selectedCluster?.cdcLinks, selectedCluster?.externalReplicas, selectedCluster?.monitoredApps, clusterMasterId])

  return tableData.length > 0 ? (
    <>
      {viewType === 'table' ? (
        <DataTable data={tableData} columns={columns} renderDetails={(row) => {
            if (row?.cdcInfo) return <CDCInfo info={row.cdcInfo} remote={row.remote} />
            if (row?.kind === 'monitor_app' && !row?.isLinkRow) return row.monitor ? <MonitorPanel monitor={row.monitor} /> : null
            const master = (clusterServers || []).find((s) => s.id === clusterMasterId)
            const indexes = isIndexChild && row?.id === clusterMasterId
            const filters = filterRows(row, master, selectedCluster?.config).length > 0
            // a link row: each of its links from this master (the row shows the worst)
            const linkRows = !!row?.isLinkRow && linksOf(row).length > 0
            if (!indexes && !filters && !linkRows) return null
            return (
              <>
                {linkRows && <LinkDetails row={row} />}
                {linkRows && row?.kind === 'monitor_app' && row.monitor && <MonitorPanel monitor={row.monitor} />}
                {filters && <Filters row={row} master={master} conf={selectedCluster?.config} />}
                {indexes && <CDCIndexes clusterName={selectedCluster?.name} onOpenSettings={onOpenAnalyticSettings} />}
              </>
            )
          }} />
      ) : (
        <DBServerGrid
          allDBServers={tableData}
          clusterMasterId={clusterMasterId}
          clusterName={selectedCluster?.name}
          backupLogicalType={selectedCluster?.config?.backupLogicalType}
          backupPhysicalType={selectedCluster?.config?.backupPhysicalType}
          backupRestic={selectedCluster?.config?.backupRestic}
          orchestrator={selectedCluster?.config?.provOrchestrator}
          user={user}
          showTableView={showTableView}
          openCompareModal={openCompareModal}
          hasMariadbGtid={hasMariadbGtid}
          hasMysqlGtid={hasMysqlGtid}
          isIndexChild={isIndexChild}
          onOpenAnalyticSettings={onOpenAnalyticSettings}
          showTerminal={selectedCluster?.config?.terminalSessionEnabled}
          publishEnabled={!!selectedCluster?.config?.replicationPluginPublishEnabled}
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
