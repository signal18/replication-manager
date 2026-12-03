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
import { parentLinkRows, childLinkRow, statusSuffix, channelsOf, linksOf, isLinkMarked, isLinkStopped, linkStoppedText, getDelay, getFailCount, getServerDisplayName, getServerTableName, getServerGtid, getUsingGtid } from './utils'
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
  // a replication running into this cluster (a link row): └→ in the Db column's signal slot (ChildMark)

  const serverName = (info) => {
    const row = info.row.original
    // a replication running into this cluster from its parent (parentLinkRows): not a server, its
    // name opens its details
    if (row?.kind === 'monitor_cdc' || row?.kind === 'replication_link') {
      return (
        <span role='button' style={{ cursor: 'pointer' }} title={row.kind === 'monitor_cdc' ? 'CDC link: show its CDC info' : 'replication link: show its details'} onClick={info.row.getToggleExpandedHandler()}>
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
          // a link row (a replication into this cluster): the replication menu of its server's links
          row.kind === 'replication_link' ? (
            <ExternalReplicaMenu e={row.external} siblings={row.siblings} clusterName={selectedCluster?.name} user={user} from='tableView' />
          ) : row.kind === 'monitor_app' ? null : selectedCluster?.name && row.isExternal ? (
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
            {/* the signal's slot: the signal, or on a link row (a replication into this cluster) its
                └→, fitted to the signal's slot (16 px wide, 14 px high) */}
            <span style={{ display: 'inline-block', width: 16 }}>{isLinkMarked(row) ? (
                <RepmanSignal height={14} stopped={isLinkStopped(row, clusterAlerts)} title={linkStoppedText(row, clusterAlerts) || 'replication'} />
              ) : row.isLinkRow ? <ChildMark row={row} size={10} /> : null}</span>
          </span>
        ),
        {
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
          cell: (info) => serverName(info),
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
      // a child's master (childLinkRow): its role in its own cluster in the title
      columnHelper.accessor((row) => (
        <span title={row?.ownState ? `replica of this cluster master; in its own cluster: ${row.ownState}` : undefined}>
          <ServerStatus state={row?.state} isVirtualMaster={row?.isVirtualMaster} suffix={statusSuffix(row)} isBlinking={true} />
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
  // instances (monitor_cdc), each with the link the menu acts on
  const tableData = useMemo(() => {
    const links = selectedCluster?.externalReplicas || []
    // a child's master is a replica of this cluster's master here: its status is its link's
    // (childLinkRow), its own role in its title
    const children = (selectedCluster?.childServers || []).map((s) => ({ ...childLinkRow(s, links), isExternal: true, external: links.find((e) => e.serverId === s.id) || { cluster: '', server: s.url } }))
    const cdc = (selectedCluster?.cdcLinks || []).map((l) => ({ ...l, isExternal: true, external: l.link }))
    // a child's master is also among this cluster's servers (added from the child, ignored, so a
    // failover here repoints its link: AddChildServers): shown once, by its child row
    const childUrls = new Set((selectedCluster?.childServers || []).map((s) => s.url))
    const own = (clusterServers || []).filter((s) => !(s.sourceClusterName && s.sourceClusterName !== selectedCluster?.name && childUrls.has(s.url)))
    // the apps whose monitor plugin replicates (a Valkey and its replicas, monitor_app): the same
    // rows, their role and replication from the back end
    // an app is a master in its own right: under it, the replications running into it from a parent
    // (its CDC links, App.ReplicationLinks), one replica row each, as under the database master
    const apps = (selectedCluster?.monitoredApps || []).flatMap((a) => [a, ...parentLinkRows(a, selectedCluster?.name)])
    // the linked rows hang from the master: right under it, before the master's own replicas
    const linked = [...children, ...cdc]
    const at = own.findIndex((s) => s.id === clusterMasterId)
    if (at < 0) return [...own, ...linked, ...apps]
    // the replications running into this cluster's master from its parent, one replica row each,
    // right under it (a CDC child: one per index link)
    const fromParent = parentLinkRows(own[at], selectedCluster?.name)
    return [...own.slice(0, at + 1), ...fromParent, ...linked, ...own.slice(at + 1), ...apps]
  }, [selectedCluster?.name, clusterServers, selectedCluster?.childServers, selectedCluster?.cdcLinks, selectedCluster?.externalReplicas, selectedCluster?.monitoredApps, clusterMasterId])

  return tableData.length > 0 ? (
    <>
      {viewType === 'table' ? (
        <DataTable data={tableData} columns={columns} renderDetails={(row) => {
            if (row?.cdcInfo) return <CDCInfo info={row.cdcInfo} remote={row.remote} />
            if (row?.kind === 'replication_link') return <LinkDetails row={row} />
            if (row?.kind === 'monitor_app') return row.monitor ? <MonitorPanel monitor={row.monitor} /> : null
            const master = (clusterServers || []).find((s) => s.id === clusterMasterId)
            const indexes = isIndexChild && row?.id === clusterMasterId
            const filters = filterRows(row, master, selectedCluster?.config).length > 0
            if (!indexes && !filters) return null
            return (
              <>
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
