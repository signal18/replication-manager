import { useState, useMemo, useCallback } from 'react'
import { useSelector } from 'react-redux'
import { HiViewGrid } from 'react-icons/hi'
import { DataTable } from '../../../../components/DataTable'
import { createColumnHelper } from '@tanstack/react-table'
import ServerMenu from './ServerMenu'
import DBServerGrid from '../DBServers/DBServerGrid'
import CompareModal from '../../../../components/Modals/CompareModal'
import { linksOf, externalReplicaName, getCurrentGtid, getDelay, getFailCount, getServerDisplayName, getSlaveGtid, getUsingGtid } from './utils'
import ExternalReplicaMenu from './ExternalReplicaMenu'
import { useTheme } from '../../../../ThemeProvider'
import CustomIcon from '../../../../components/Icons/CustomIcon'
import { HiChevronDown, HiChevronRight, HiStatusOnline } from 'react-icons/hi'
import CheckOrCrossIcon from '../../../../components/Icons/CheckOrCrossIcon'
import DBFlavourIcon from '../../../../components/Icons/DBFlavourIcon'
import ServerName from '../../../../components/ServerName'
import ServerStatus from '../../../../components/ServerStatus'
import RMIconButton from '../../../../components/RMIconButton'
import { Link } from 'react-router-dom'
import CopyToClipboard from '../../../../components/CopyToClipboard'
import { Box, Image, Tooltip } from '@chakra-ui/react'
import { TbAlertCircle } from 'react-icons/tb'

const columnHelper = createColumnHelper()

function DBServers({ selectedCluster, user }) {
  const isDesktop = useSelector((state) => state.common.isDesktop)
  const clusterServers = useSelector((state) => state.cluster.clusterServers)
  const clusterMasterId = useSelector((state) => state.cluster.clusterMaster?.id)

  const [viewType, setViewType] = useState('table')
  const [isCompareModalOpen, setIsCompareModalOpen] = useState(false)
  const [compareServer, setCompareServer] = useState(null)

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
          selectedCluster?.name ? (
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
          <Link to={`/clusters/${selectedCluster?.name}/${row?.id}`}>
            <DBFlavourIcon dbFlavor={row.dbVersion.flavor} />
          </Link>
        ),
        {
          cell: (info) => info.getValue(),
          header: 'Db',
          maxWidth: 40,
          id: 'dbFlavor'
        }
      ),
      columnHelper.accessor(
        (row) => (
          <Link to={`/clusters/${selectedCluster?.name}/${row?.id}`}>
            <ServerName name={getServerDisplayName(row)} />
          </Link>
        ),
        {
          cell: (info) => info.getValue(),
          header: 'Server',
          width: 280,
          id: 'serverName'
        }
      ),

      columnHelper.accessor((row) => <ServerStatus state={row?.state} isVirtualMaster={row?.isVirtualMaster} isBlinking={true} />, {
        cell: (info) => info.getValue(),
        header: 'Status',
        id: 'status'
      }),
      columnHelper.accessor((row) => getUsingGtid(row, hasMariadbGtid, hasMysqlGtid), {
        cell: (info) => info.getValue(),
        header: () => {
          return `${hasMariadbGtid ? 'Using GTID' : ''} ${hasMariadbGtid && hasMysqlGtid ? '/' : ''} ${hasMysqlGtid ? 'Executed GTID Set' : ''}`
        },
        id: 'usingGtid'
      }),
      columnHelper.accessor(
        (row) => {
          const gtids = getCurrentGtid(row, hasMariadbGtid, hasMysqlGtid)
          return <CopyToClipboard text={gtids} textType='GTID' />
        },
        {
          cell: (info) => info.getValue(),
          header: () => {
            return hasMariadbGtid ? 'Current GTID' : !hasMariadbGtid && !hasMysqlGtid ? 'File' : ''
          },
          id: 'currentGtid',
          minWidth: () => {
            return hasMysqlGtid ? 0 : 250
          }
        }
      ),
      columnHelper.accessor(
        (row) => <CopyToClipboard text={getSlaveGtid(row, hasMariadbGtid, hasMysqlGtid)} textType='GTID' />,
        {
          cell: (info) => info.getValue(),
          header: () => {
            return hasMariadbGtid ? 'Slave GTID' : !hasMariadbGtid && !hasMysqlGtid ? 'Pos' : ''
          },
          id: 'slaveGtid',
          minWidth: () => {
            return hasMysqlGtid ? 0 : 250
          }
        }
      ),
      columnHelper.accessor((row) => getDelay(row), {
        cell: (info) => info.getValue(),
        header: 'Delay',
        id: 'delay'
      }),
      columnHelper.accessor((row) => getFailCount(row), {
        cell: (info) => info.getValue(),
        header: 'Fail Cnt',
        id: 'failCount'
      }),
      columnHelper.accessor(
        (row) => <CheckOrCrossIcon isValid={row.prefered} isInvalid={row.ignored} variant='thumb' />,
        {
          cell: (info) => info.getValue(),
          header: 'Prf Ign',
          maxWidth: 40,
          id: 'prfIgn'
        }
      ),
      columnHelper.accessor((row) => <CheckOrCrossIcon isValid={row.isMaintenance} isInvalid={false} />, {
        cell: (info) => info.getValue(),
        header: 'In Mnt',
        id: 'inMaintenance'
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
          maxWidth: 40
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
          maxWidth: 40
        }
      ),
      columnHelper.accessor((row) => <CheckOrCrossIcon isValid={row.readOnly == 'ON'} isInvalid={false} />, {
        cell: (info) => info.getValue(),
        header: 'Ro Sts',
        id: 'roSts',
        maxWidth: 40
      }),
      columnHelper.accessor((row) => <CheckOrCrossIcon isValid={row.ignoredRO} isInvalid={false} />, {
        cell: (info) => info.getValue(),
        header: 'Ign RO',
        id: 'ignRO',
        maxWidth: 40
      }),
      columnHelper.accessor((row) => <CheckOrCrossIcon isValid={row.eventScheduler} isInvalid={false} />, {
        cell: (info) => info.getValue(),
        header: 'Evt Sch',
        id: 'evtSch',
        maxWidth: 40
      }),
      columnHelper.accessor((row) => <CheckOrCrossIcon isValid={row.semiSyncMasterStatus} isInvalid={false} />, {
        cell: (info) => info.getValue(),
        header: 'Mst Syn',
        id: 'mstSyn',
        maxWidth: 40
      }),
      columnHelper.accessor((row) => <CheckOrCrossIcon isValid={row.semiSyncSlaveStatus} isInvalid={false} />, {
        cell: (info) => info.getValue(),
        header: 'Rep Syn',
        id: 'repSyn',
        maxWidth: 40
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
        maxWidth: 40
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
    ]
  )

  // the master's replicas in other clusters and the S3 publish (#2473): a row each, its own
  // values in the columns that apply to a replica, a dash in the others
  const externalReplicas = selectedCluster?.externalReplicas || []
  const tableData = useMemo(
    () => [...(clusterServers || []), ...externalReplicas.map((e, i) => ({ ...e, isExternal: true, id: `external-${i}` }))],
    [clusterServers, externalReplicas]
  )
  const { theme } = useTheme()
  const externalCtx = { theme, clusterName: selectedCluster?.name, publishEnabled: !!selectedCluster?.config?.replicationPluginPublishEnabled, user }
  const tableColumns = useMemo(
    () =>
      columns.map((c) => ({
        ...c,
        accessorFn: c.accessorFn ? (row, i) => (row.isExternal ? null : c.accessorFn(row, i)) : c.accessorFn,
        cell: (info) => (info.row.original.isExternal ? externalCell(c.id, info.row.original, externalCtx) : c.cell ? c.cell(info) : info.getValue())
      })),
    [columns, selectedCluster?.name, selectedCluster?.config?.replicationPluginPublishEnabled, user]
  )

  return clusterServers?.length > 0 ? (
    <>
      {viewType === 'table' ? (
        <DataTable data={tableData} columns={tableColumns} />
      ) : (
        <DBServerGrid
          allDBServers={clusterServers}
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
          showTerminal={selectedCluster?.config?.terminalSessionEnabled}
          externalReplicas={selectedCluster?.externalReplicas || []}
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

// externalCell is a column's value for an external replica: a replica of the master in another
// cluster (or the S3 publish), shown with what a replica shows, a dash elsewhere
function externalCell(id, e, ctx) {
  switch (id) {
    case 'options':
      return <ExternalReplicaMenu e={e} clusterName={ctx.clusterName} publishEnabled={ctx.publishEnabled} user={ctx.user} from='tableView' />
    case 'dbFlavor':
      return (
        <Box display='inline-flex' alignItems='center' gap='2px'>
          <DBFlavourIcon dbFlavor={e.flavor} />
          <CustomIcon icon={HiStatusOnline} fontSize='0.9rem' />
        </Box>
      )
    case 'serverName':
      return <ExternalServerCell e={e} />
    case 'status':
      return <ServerStatus state={e.state} />
    case 'slaveGtid':
      return <CopyToClipboard text={e.gtid || ''} textType='GTID' />
    case 'delay':
      return e.lagSeconds
    case 'ioThr':
      return <CheckOrCrossIcon isValid={e.copyRunning} isInvalid={true} />
    case 'sqlThr':
      return <CheckOrCrossIcon isValid={e.applyRunning} isInvalid={true} />
    case 'prfIgn':
      // shown ignored, as a child cluster's server: not an election candidate
      return <CheckOrCrossIcon isValid={false} isInvalid={true} variant='thumb' />
    default:
      return null
  }
}

// ExternalServerCell: an external replica's Server cell: <uri>/<cluster>/<plugin>, and its details in an expandable part of its row (plugin, transport and bucket path,
// account, destination server, checkpoints, last seen, the link to its instance)
function ExternalServerCell({ e }) {
  const [open, setOpen] = useState(false)
  return (
    <Box textAlign='left'>
      <Box as='button' onClick={() => setOpen(!open)} whiteSpace='nowrap' display='flex' alignItems='center' gap='4px'>
        <CustomIcon icon={open ? HiChevronDown : HiChevronRight} fontSize='0.9rem' />
        <ServerName name={externalReplicaName(e)} />
      </Box>
      {open && (
        <Box fontSize='xs' lineHeight='1.4' mt='1' ml='4'>
          <div>{`plugin ${e.pluginLabel || ''}${e.plugin ? ` (${e.plugin})` : ''}`}</div>
          {e.transport && <div>{`transport ${String(e.transport).toUpperCase()}${e.destination ? `, ${e.destination}` : ''}`}</div>}
          {e.account && <div>{`runs as ${e.account}`}</div>}
          {e.server && <div>{`server ${e.server}`}</div>}
          {e.lagCheckpoints > 0 && <div>{`${e.lagCheckpoints} checkpoints behind`}</div>}
          {e.lastSeen && <div>{`last seen ${e.lastSeen}`}</div>}
          {e.link && <a href={e.link} target='_blank' rel='noreferrer'>{`open on ${e.link.replace(/^https?:\/\//, '')}`}</a>}
        </Box>
      )}
    </Box>
  )
}

export default DBServers
