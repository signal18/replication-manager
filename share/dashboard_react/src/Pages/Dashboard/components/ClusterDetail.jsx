import React, { useEffect, useState } from 'react'
import Card from '../../../components/Card'
import { Box, Flex, Text, Wrap } from '@chakra-ui/react'
import TagPill from '../../../components/TagPill'
import { useDispatch, useSelector } from 'react-redux'
import TableType2 from '../../../components/TableType2'
import ConfirmModal from '../../../components/Modals/ConfirmModal'
import {
  bootstrapMasterSlave,
  bootstrapMasterSlaveNoGtid,
  bootstrapMultiMaster,
  bootstrapMultiMasterRing,
  bootstrapMultiTierSlave,
  cancelRollingReprov,
  cancelRollingRestart,
  configDiscoverDB,
  configDynamic,
  configReload,
  failOverCluster,
  monitorAllSchemas,
  provisionCluster,
  reloadCertificates,
  resetFailOverCounter,
  resetSLA,
  rollingAction,
  rollingOptimize,
  rotateCertificates,
  rotateDBCredential,
  switchOverCluster,
  toggleTraffic,
  toggleTrafficStaging,
  unProvisionCluster,
  startClusterServices,
  stopClusterServices
} from '../../../redux/clusterSlice'
import NewServerModal from '../../../components/Modals/NewServerModal'
import PeerAppImportModal from '../../../components/Modals/PeerAppImportModal'
import parentStyles from '../styles.module.scss'
import CopyTextModal from '../../../components/Modals/CopyTextModal'
import SetCredentialsModal from '../../../components/Modals/SetCredentialsModal'
import NewClusterModal from '../../../components/Modals/NewClusterModal'
import CreateStagingModal from '../../../components/Modals/CreateStagingModal'
import RMIconButton from '../../../components/RMIconButton'
import { HiCog } from 'react-icons/hi'
import { clusterService } from '../../../services/clusterService'
import { clearClusterRequest } from '../../../redux/commonSlice'
import { orchestratorLabel } from '../../../utility/orchestrator'

function ClusterDetail({ selectedCluster, user, readOnly = false, onOpenSettings }) {
  const dispatch = useDispatch()
  const isDesktop = useSelector((state) => state.common.isDesktop)
  const monitor = useSelector((state) => state.globalClusters.monitor)
  const clusterMaster = useSelector((state) => state.cluster.clusterMaster)
  const clusterServers = useSelector((state) => state.cluster.clusterServers)
  const clusterProxies = useSelector((state) => state.cluster.clusterProxies)
  const menuActionsLoading = useSelector((state) => state.cluster.loadingStates.menuActions)
  const rollingActionLoading = useSelector((state) => state.cluster.loadingStates.rollingAction)
  const baseURL = useSelector((state) => state?.auth?.baseURL)
  const clusterRequest = useSelector((state) => state.common.clusterRequest)

  const [isConfirmModalOpen, setIsConfirmModalOpen] = useState(false)
  const [isNewServerModalOpen, setIsNewServerModalOpen] = useState(false)
  const [newServerType, setNewServerType] = useState('') // a type the opener set (Vigie: app)
  const [newServerPrefill, setNewServerPrefill] = useState(null) // the values Vigie's chat asked
  const [isPeerAppImportModalOpen, setIsPeerAppImportModalOpen] = useState(false)
  const [isNewClusterModalOpen, setIsNewClusterModalOpen] = useState(false)
  const [childClusterKind, setChildClusterKind] = useState('')
  const [isCredentialModalOpen, setIsCredentialModalOpen] = useState(false)
  const [isClipboardModalOpen, setIsClipboardModalOpen] = useState(false)
  const [clipboardText, setClipboardText] = useState('')
  const [confirmHandler, setConfirmHandler] = useState(null)
  const [confirmTitle, setConfirmTitle] = useState('')
  const [confirmBody, setConfirmBody] = useState('')
  const [credentialType, setCredentialType] = useState('')
  const confirmBootrapMessage = 'Bootstrap operation will destroy your existing replication setup. \n Are you sure?'

  // Vigie's "Create an app in <cluster>" and "Add a server to <cluster>": this cluster's New server
  // window, its type set when asked (app), as the New Monitor menu opens it; the request is done then
  useEffect(() => {
    if (!clusterRequest?.dialog || !selectedCluster?.name || clusterRequest.cluster !== selectedCluster.name) return
    if (clusterRequest.dialog === 'new-child' || clusterRequest.dialog === 'new-staging') {
      // the New Child Cluster window (MCP tools cluster-create-child, cluster-create-staging)
      setChildClusterKind(clusterRequest.dialog === 'new-child' ? 'child' : 'staging')
    } else {
      setNewServerType(clusterRequest.type || '')
      setNewServerPrefill(clusterRequest.prefill || null)
      setIsNewServerModalOpen(true)
    }
    dispatch(clearClusterRequest(clusterRequest.id))
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [clusterRequest?.id, selectedCluster?.name])

  const openConfirmModal = () => {
    setConfirmBody('')
    setIsConfirmModalOpen(true)
  }
  const closeConfirmModal = () => {
    setIsConfirmModalOpen(false)
    setIsClipboardModalOpen(false)
    setConfirmHandler(null)
    setConfirmTitle('')
    setConfirmBody('')
    setClipboardText('')
  }

  const g = user?.grants ?? {}
  const isVisitor = !!user?.roles?.['visitor']

  const menuOptions = [
    {
      name: 'HA',
      subMenu: [
        {
          name: 'Reset Failover Counter',
          isDisabled: !g['cluster-settings'],
          onClick: () => {
            openConfirmModal()
            setConfirmTitle('Reset failover counter?')
            setConfirmHandler(() => () => dispatch(resetFailOverCounter({ clusterName: selectedCluster?.name })))
          }
        },
        {
          name: 'Rotate SLA',
          isDisabled: !g['cluster-reset-sla'],
          onClick: () => {
            openConfirmModal()
            setConfirmTitle('Reset SLA?')
            setConfirmHandler(() => () => dispatch(resetSLA({ clusterName: selectedCluster?.name })))
          }
        },
        {
          name: 'Toggle Traffic',
          isDisabled: !g['cluster-traffic'],
          onClick: () => {
            openConfirmModal()
            setConfirmTitle('Toggle traffic?')
            setConfirmHandler(() => () => dispatch(toggleTraffic({ clusterName: selectedCluster?.name })))
          }
        },
        ...(selectedCluster.config?.topologyStaging ? [{
          name: 'Toggle Traffic Staging',
          isDisabled: !g['cluster-traffic'],
          onClick: () => {
            openConfirmModal()
            setConfirmTitle('Toggle traffic staging?')
            setConfirmHandler(() => () => dispatch(toggleTrafficStaging({ clusterName: selectedCluster?.name })))
          }
        }] : []),
        ...(!isVisitor && !readOnly && clusterMaster?.state === 'Failed' && g['cluster-failover']
          ? [
            {
              name: 'Failover',
              onClick: () => {
                openConfirmModal()
                setConfirmTitle('Confirm failover?')
                setConfirmHandler(() => () => dispatch(failOverCluster({ clusterName: selectedCluster?.name })))
              }
            }
          ]
          : !isVisitor && !readOnly && clusterMaster?.state !== 'Failed' && g['cluster-switchover']
          ? [
            {
              name: 'Switchover',
              onClick: () => {
                openConfirmModal()
                setConfirmTitle('Confirm switchover?')
                setConfirmHandler(
                  () => () => dispatch(switchOverCluster({ clusterName: selectedCluster?.name }))
                )
              }
            }
          ]
          : [])
      ]
    },
    {
      name: 'Provision',
      subMenu: [
        {
          name: 'Sharded Cluster (Spider)',
          isDisabled: !g['cluster-create'],
          onClick: () => {
            setIsNewClusterModalOpen(true)
          }
        },
        {
          // #1997 and #1988: one entry, the kinds by replication plugin type in the modal (Native,
          // with its Staging option, MariaDB CDC, ColumnStore native); the modal shows the
          // server's plan or its refusal before anything is created
          name: 'New Child Cluster',
          isDisabled: !(g['cluster-replication'] || g['cluster-staging']) || !(g['cluster-create'] || g['prov-cluster']) || !!selectedCluster?.config?.topologyStaging,
          onClick: () => {
            setChildClusterKind(g['cluster-replication'] ? 'child' : 'staging')
          }
        },
        {
          name: 'New Monitor',
          isDisabled: !g['cluster-create-monitor'],
          onClick: () => {
            setIsNewServerModalOpen(true)
          }
        },
        {
          name: 'Import App Monitor',
          isDisabled: !g['cluster-create-monitor'] && !g['app-deployment'],
          onClick: () => {
            setIsPeerAppImportModalOpen(true)
          }
        },
        {
          name: 'Provision Cluster',
          isDisabled: !g['prov-cluster'],
          onClick: () => {
            openConfirmModal()
            setConfirmTitle('Provision cluster?')
            setConfirmHandler(() => () => dispatch(provisionCluster({ clusterName: selectedCluster?.name })))
          }
        },
        {
          // every failed service (databases, then proxies, then apps), each with its own start;
          // a service the user may not start is skipped, and said
          name: 'Start Cluster Services',
          isDisabled: !(g['db-start'] || g['proxy-start'] || g['app-start']),
          onClick: () => {
            openConfirmModal()
            setConfirmTitle('Start the failed services of the cluster?')
            setConfirmHandler(() => () => dispatch(startClusterServices({ clusterName: selectedCluster?.name })))
          }
        },
        {
          // the failover held first (failover-mode manual inside an intervention), then the apps,
          // the proxies, the replicas and the master last; a start of the services lifts the hold
          name: 'Stop Cluster Services',
          isDisabled: !(g['db-stop'] || g['proxy-stop'] || g['app-stop']),
          onClick: () => {
            openConfirmModal()
            setConfirmTitle(
              `Stop every service of ${selectedCluster?.name}? Its failover is held until you start the services again; the master stops last.`
            )
            setConfirmHandler(() => () => dispatch(stopClusterServices({ clusterName: selectedCluster?.name })))
          }
        },
        {
          name: 'Unprovision Cluster',
          isDisabled: !g['prov-cluster-unprovision'],
          onClick: () => {
            openConfirmModal()
            setConfirmTitle('Unprovision cluster?')
            setConfirmHandler(() => () => dispatch(unProvisionCluster({ clusterName: selectedCluster?.name })))
          }
        }
      ]
    },
    {
      name: 'Credentials',
      subMenu: [
        {
          name: 'Set Database Credentials',
          isDisabled: !g['cluster-settings'],
          onClick: () => {
            setIsCredentialModalOpen(true)
            setCredentialType('db-servers-credential')
          }
        },
        {
          name: 'Set Replication Credentials',
          isDisabled: !g['cluster-settings'],
          onClick: () => {
            setIsCredentialModalOpen(true)
            setCredentialType('replication-credential')
          }
        },
        {
          name: 'Set DBA Credentials',
          isDisabled: !g['cluster-settings'],
          onClick: () => {
            setIsCredentialModalOpen(true)
            setCredentialType('cloud18-dba-user-credentials')
          }
        },
        {
          name: 'Set Sponsor DB Credentials',
          isDisabled: !g['cluster-settings'],
          onClick: () => {
            setIsCredentialModalOpen(true)
            setCredentialType('cloud18-sponsor-user-credentials')
          }
        },
        {
          name: 'Set ProxySQL Credentials',
          isDisabled: !g['cluster-settings'],
          onClick: () => {
            setIsCredentialModalOpen(true)
            setCredentialType('proxysql-servers-credential')
          }
        },
        {
          name: 'Set Maxscale Credentials',
          isDisabled: !g['cluster-settings'],
          onClick: () => {
            setIsCredentialModalOpen(true)
            setCredentialType('maxscale-servers-credential')
          }
        },
        {
          name: 'Set Sharding Proxy Credentials',
          isDisabled: !g['cluster-settings'],
          onClick: () => {
            setIsCredentialModalOpen(true)
            setCredentialType('shardproxy-servers-credential')
          }
        },
        {
          name: 'Rotate Database Credentials',
          // refused by repman (CanRotatePasswords, #2042): the reason shows on hover
          isDisabled: !g['cluster-rotate-passwords'] || !!selectedCluster?.rotatePasswordsRefusal,
          disabledReason: selectedCluster?.rotatePasswordsRefusal ? `Refused: ${selectedCluster.rotatePasswordsRefusal}` : undefined,
          onClick: () => {
            openConfirmModal()
            setConfirmTitle('Rotate database credentials?')
            setConfirmHandler(() => () => dispatch(rotateDBCredential({ clusterName: selectedCluster?.name })))
          }
        }
      ]
    },
    {
      name: 'Maintenance',
      subMenu: [
        {
          name: 'Run Monitor Schema',
          isDisabled: !selectedCluster?.config?.monitoringSchemaChange || !g['cluster-sharding'],
          onClick: () => {
            openConfirmModal()
            setConfirmTitle('Run monitor schema for all databases?')
            setConfirmHandler(() => () => dispatch(monitorAllSchemas({ clusterName: selectedCluster?.name })))
          }
        },
        {
          name: 'Rolling Optimize',
          isDisabled: !g['cluster-rolling'],
          onClick: () => {
            openConfirmModal()
            setConfirmTitle('Rolling optimize?')
            setConfirmHandler(() => () => dispatch(rollingOptimize({ clusterName: selectedCluster?.name })))
          }
        },
        {
          name: 'Rolling Jobs Upgrade',
          isDisabled: !g['cluster-rolling'] || rollingActionLoading,
          onClick: () => {
            openConfirmModal()
            setConfirmTitle('Rolling jobs upgrade?')
            setConfirmHandler(() => () => dispatch(rollingAction({ clusterName: selectedCluster?.name, action: 'jobs-upgrade' })))
          }
        },
        {
          name: 'Rolling Restart',
          isDisabled: !g['cluster-rolling'] || rollingActionLoading,
          onClick: () => {
            openConfirmModal()
            setConfirmTitle('Rolling restart?')
            setConfirmHandler(() => () => dispatch(rollingAction({ clusterName: selectedCluster?.name, action: 'restart' })))
          }
        },
        {
          name: 'Rolling Reprov',
          isDisabled: !g['cluster-rolling'] || rollingActionLoading,
          onClick: () => {
            openConfirmModal()
            setConfirmTitle('Rolling reprovision?')
            setConfirmBody('Each server will be unprovisioned then re-provisioned one by one, starting with replicas before the primary. The cluster remains available throughout.')
            setConfirmHandler(() => () => dispatch(rollingAction({ clusterName: selectedCluster?.name, action: 'reprov' })))
          }
        },
        ...[
          ['Rolling Upgrade', 'patch', 'the declared image resolved by the image list (a line moves to its newest release)'],
          ['Rolling Upgrade Next Minor', 'next-minor', 'the next line of the same major'],
          ['Rolling Upgrade Next Major', 'next-major', 'the first line of the next major'],
          ['Rolling Upgrade Last LTS', 'last-lts', 'the highest long-term line'],
          ['Rolling Downgrade Previous Minor', 'previous-minor', 'the line below in the same major'],
          ['Rolling Downgrade Previous Major', 'previous-major', 'the highest line of the previous major (a reprov from the last logical backup)']
        ].map(([name, target, meaning]) => ({
          name,
          isDisabled: !g['cluster-rolling'] || rollingActionLoading,
          onClick: async () => {
            // Ask the plan first, so the confirm says the release, the mechanic and the warnings.
            let title = `${name}?`
            let body = `Target: ${meaning}.`
            try {
              const { data: plan } = await clusterService.rollingUpgradePlan(selectedCluster?.name, target)
              title = `${name}: ${plan.currentLine} to ${plan.targetImage} (${plan.mechanic})?`
              body = `${meaning}. prov-db-image after: ${plan.declaredAfter}. Order: ${(plan.order || []).join(', ')}.` + ((plan.warnings || []).length ? ' Warnings: ' + plan.warnings.join(' | ') : '')
            } catch (e) {
              body = `${meaning}. The plan is refused: ${e?.response?.data || e?.message || e}`
            }
            openConfirmModal()
            setConfirmTitle(title)
            setConfirmBody(body)
            setConfirmHandler(() => () => dispatch(rollingAction({ clusterName: selectedCluster?.name, action: 'upgrade', target })))
          }
        })),
        {
          name: 'Rotate Certificates',
          isDisabled: !g['cluster-certificates-rotate'],
          onClick: () => {
            openConfirmModal()
            setConfirmTitle('Rotate certificates?')
            setConfirmHandler(() => () => dispatch(rotateCertificates({ clusterName: selectedCluster?.name })))
          }
        },
        {
          name: 'Reload Certificates',
          isDisabled: !g['cluster-certificates-reload'],
          onClick: () => {
            openConfirmModal()
            setConfirmTitle('Reload certificates?')
            setConfirmHandler(() => () => dispatch(reloadCertificates({ clusterName: selectedCluster?.name })))
          }
        },
        {
          name: 'Cancel Rolling Restart',
          isDisabled: !g['cluster-rolling'],
          onClick: () => {
            openConfirmModal()
            setConfirmTitle('Cancel Rolling Restart?')
            setConfirmHandler(() => () => dispatch(cancelRollingRestart({ clusterName: selectedCluster?.name })))
          }
        },
        {
          name: 'Cancel Rolling Reprove',
          isDisabled: !g['cluster-rolling'],
          onClick: () => {
            openConfirmModal()
            setConfirmTitle('Cancel Rolling Reprove?')
            setConfirmHandler(() => () => dispatch(cancelRollingReprov({ clusterName: selectedCluster?.name })))
          }
        }
      ]
    },
    {
      name: 'Replication Bootstrap',
      subMenu: [
        {
          name: 'Master Slave',
          isDisabled: !g['cluster-replication'],
          onClick: () => {
            openConfirmModal()
            setConfirmTitle(confirmBootrapMessage)
            setConfirmHandler(() => () => dispatch(bootstrapMasterSlave({ clusterName: selectedCluster?.name })))
          }
        },
        {
          name: 'Master Slave Positional',
          isDisabled: !g['cluster-replication'],
          onClick: () => {
            openConfirmModal()
            setConfirmTitle(confirmBootrapMessage)
            setConfirmHandler(() => () => dispatch(bootstrapMasterSlaveNoGtid({ clusterName: selectedCluster?.name })))
          }
        },
        {
          name: 'Multi Master',
          isDisabled: !g['cluster-replication'],
          onClick: () => {
            openConfirmModal()
            setConfirmTitle(confirmBootrapMessage)
            setConfirmHandler(() => () => dispatch(bootstrapMultiMaster({ clusterName: selectedCluster?.name })))
          }
        },
        {
          name: 'Multi Master Ring',
          isDisabled: !g['cluster-replication'],
          onClick: () => {
            openConfirmModal()
            setConfirmTitle(confirmBootrapMessage)
            setConfirmHandler(() => () => dispatch(bootstrapMultiMasterRing({ clusterName: selectedCluster?.name })))
          }
        },
        {
          name: 'Multi Tier Slave',
          isDisabled: !g['cluster-replication'],
          onClick: () => {
            openConfirmModal()
            setConfirmTitle(confirmBootrapMessage)
            setConfirmHandler(() => () => dispatch(bootstrapMultiTierSlave({ clusterName: selectedCluster?.name })))
          }
        }
      ]
    },
    {
      name: 'Config',
      subMenu: [
        {
          name: 'Reload',
          isDisabled: !g['cluster-settings'],
          onClick: () => {
            openConfirmModal()
            setConfirmTitle('Confirm reload config?')
            setConfirmHandler(() => () => dispatch(configReload({ clusterName: selectedCluster?.name })))
          }
        },
        {
          name: 'Database discover config',
          isDisabled: !g['cluster-settings'],
          onClick: () => {
            openConfirmModal()
            setConfirmTitle('Confirm database discover config?')
            setConfirmHandler(() => () => dispatch(configDiscoverDB({ clusterName: selectedCluster?.name })))
          }
        },
        {
          name: 'Database apply dynamic config',
          isDisabled: !g['db-config-flag'],
          onClick: () => {
            openConfirmModal()
            setConfirmTitle('Confirm database apply config?')
            setConfirmHandler(() => () => dispatch(configDynamic({ clusterName: selectedCluster?.name })))
          }
        }
      ]
    },
    {
      name: 'Debug',
      subMenu: [
        {
          name: 'Clusters',
          isDisabled: !g['cluster-debug'],
          onClick: () => {
            setIsClipboardModalOpen(true)
            setClipboardText(JSON.stringify(selectedCluster))
            setConfirmTitle('Json of selected cluster')
          }
        },
        {
          name: 'Servers',
          isDisabled: !g['cluster-debug'],
          onClick: () => {
            setIsClipboardModalOpen(true)
            setClipboardText(JSON.stringify(clusterServers))
            setConfirmTitle('Json of database servers')
          }
        },
        {
          name: 'Proxies',
          isDisabled: !g['cluster-debug'],
          onClick: () => {
            setIsClipboardModalOpen(true)
            setClipboardText(JSON.stringify(clusterProxies))
            setConfirmTitle('Json of proxy servers')
          }
        }
      ]
    }
  ]

  const dataObject = [
    { key: 'Name', value: selectedCluster?.name },
    { key: 'Orchestrator', value: orchestratorLabel(selectedCluster) },
    // its parent clusters: of this replication-manager (cluster head) or of another one, the
    // source of its S3 feed ("<cluster> on <uri>")
    ...(selectedCluster?.parents?.length > 0 ? [{ key: 'Parent', value: selectedCluster.parents.map((p) => p.label).join(', ') }] : []),
    {
      key: 'Status',
      value: (
        <Wrap>
          {
            <>
              {selectedCluster?.config?.testInjectTraffic && <TagPill type='success' text='PrxTraffic' />}
              {selectedCluster?.config?.testInjectTrafficStaging && <TagPill type='success' text='PrxTrafficStaging' />}
              {selectedCluster?.config?.monitoringPause && <TagPill colorScheme='red' isBlinking={true} text='NotMonitored' />}
              {selectedCluster?.isProvision ? <TagPill colorScheme='green' text='IsProvision' /> : <TagPill colorScheme='orange' text='NeedProvision' />}
              {selectedCluster?.isNeedDatabasesRollingRestart && <TagPill colorScheme='orange' text='NeedRollingRestart' />}
              {selectedCluster?.isNeedDatabasesRollingReprov && <TagPill colorScheme='orange' text='NeedRollingReprov' />}
              {selectedCluster?.isNeedDatabasesRestart && <TagPill colorScheme='orange' text='NeedDabaseRestart' />}
              {selectedCluster?.isNeedDatabasesReprov && <TagPill colorScheme='orange' text='NeedDatabaseReprov' />}
              {selectedCluster?.isNeedProxiesRestart && <TagPill colorScheme='orange' text='NeedProxyRestart' />}
              {selectedCluster?.isNeedProxiesReprov && <TagPill colorScheme='orange' text='NeedProxyReprov' />}
              {selectedCluster?.isConfigPathChange && <TagPill colorScheme='orange' text='DBConfigPathChanged' />}
              {selectedCluster?.isNotMonitoring && <TagPill colorScheme='orange' text='UnMonitored' />}
              {selectedCluster?.isCapturing && <TagPill colorScheme='orange' text='Capturing' />}
              {selectedCluster?.isNeedAppsReprov && <TagPill colorScheme='orange' text='NeedAppsReprov' />}
            </>
          }
        </Wrap>
      )
    }
  ]

  return (
    <>
      <Card
        width={isDesktop ? '50%' : '100%'}
        header={
          <>
            <Text>Cluster</Text>
            <Box ml='auto' display='flex' gap={1} alignItems='center'>
              {selectedCluster?.activePassiveStatus === 'A' ? (
                <TagPill colorScheme='green' text={'Active'} />
              ) : selectedCluster?.activePassiveStatus === 'S' ? (
                <TagPill colorScheme='orange' text={'Standby'} isBlinking={true} />
              ) : null}
              {selectedCluster?.config?.arbitrationExternal && (
                <TagPill
                  colorScheme={selectedCluster?.isFailedArbitrator ? 'red' : 'green'}
                  text='ARB'
                />
              )}
            </Box>
          </>
        }
        body={
          <TableType2
            dataArray={dataObject}
            className={`${parentStyles.table} ${parentStyles.clusterDetailTable}`}
            labelClassName={`${parentStyles.rowLabel} ${parentStyles.ClusterDetailRow}`}
            valueClassName={`${parentStyles.rowValue} ${parentStyles.ClusterDetailRow}`}
          />
        }
        headerAction='menu'
        isLoading={menuActionsLoading}
        menuOptions={menuOptions}
        extraHeaderActions={onOpenSettings ? <RMIconButton icon={HiCog} tooltip='Topology Settings' onClick={onOpenSettings} size='xs' variant='ghost' /> : null}
      />
      {isConfirmModalOpen && (
        <ConfirmModal
          isOpen={isConfirmModalOpen}
          closeModal={closeConfirmModal}
          title={confirmTitle}
          body={confirmBody || undefined}
          onConfirmClick={() => {
            confirmHandler()
            closeConfirmModal()
          }}
        />
      )}

      {isClipboardModalOpen && (
        <CopyTextModal
          isOpen={isClipboardModalOpen}
          text={clipboardText}
          closeModal={closeConfirmModal}
          title={confirmTitle}
          showPrettyJsonCheckbox={true}
        />
      )}

      {childClusterKind && (
        <CreateStagingModal selectedCluster={selectedCluster} kind={childClusterKind} canStage={!!g['cluster-staging']} isOpen={!!childClusterKind} closeModal={() => setChildClusterKind('')} />
      )}
      {isNewClusterModalOpen && (
        <NewClusterModal 
        plans={monitor?.servicePlans} 
        orchestrators={monitor?.serviceOrchestrators} 
        defaultOrchestrator={monitor?.defaultOrchestrator || monitor?.config?.provOrchestrator} 
        isOpen={isNewClusterModalOpen} 
        clusterHead={selectedCluster?.name}
        closeModal={() => setIsNewClusterModalOpen(false)} />
      )}

      {isNewServerModalOpen && (
        <NewServerModal
          clusterName={selectedCluster?.name}
          isOpen={isNewServerModalOpen}
          initialType={newServerType}
          initialValues={newServerPrefill}
          closeModal={() => {
            setIsNewServerModalOpen(false)
            setNewServerType('')
            setNewServerPrefill(null)
          }}
        />
      )}
      {isPeerAppImportModalOpen && (
        <PeerAppImportModal
          clusterName={selectedCluster?.name}
          isOpen={isPeerAppImportModalOpen}
          closeModal={() => setIsPeerAppImportModalOpen(false)}
        />
      )}
      {isCredentialModalOpen && (
        <SetCredentialsModal
          clusterName={selectedCluster?.name}
          isOpen={isCredentialModalOpen}
          type={credentialType}
          closeModal={() => {
            setIsCredentialModalOpen(false)
            setCredentialType('')
          }}
        />
      )}
    </>
  )
}

export default ClusterDetail
