import { Box, Flex, HStack, SimpleGrid, Spacer, useDisclosure, VStack, Tooltip } from '@chakra-ui/react'
import { useSelector } from 'react-redux'
import ServerMenu from '../ServerMenu'
import { HiCheck, HiTable, HiX, HiLink } from 'react-icons/hi'
import { TbAlertCircle } from 'react-icons/tb'
import { MdCompare } from 'react-icons/md'
import TableType3 from '../../../../../components/TableType3'
import CustomIcon from '../../../../../components/Icons/CustomIcon'
import TableType2 from '../../../../../components/TableType2'
import {
  channelsOf,
  feedsOf,
  replicationType,
  externalClusterLabel,
  getCurrentGtid,
  getCurrentGtidHeader,
  getDelay,
  getFailCount,
  getSlaveGtid,
  getSlaveGtidHeader,
  getUsingGtid,
  getUsingGtidHeader,
  getVersion,
  getServerDisplayName
} from '../utils'
import TagPill from '../../../../../components/TagPill'
import DBFlavourIcon from '../../../../../components/Icons/DBFlavourIcon'
import ServerName from '../../../../../components/ServerName'
import AccordionComponent from '../../../../../components/AccordionComponent'
import NotFound from '../../../../../components/NotFound'
import ServerStatus from '../../../../../components/ServerStatus'
import ExternalReplicaMenu from '../ExternalReplicaMenu'
import RMIconButton from '../../../../../components/RMIconButton'
import styles from './styles.module.scss'
import parentStyles from '../../../styles.module.scss'
import CopyToClipboard from '../../../../../components/CopyToClipboard'
import { Link } from 'react-router-dom'

function DBServerGrid({
  allDBServers,
  clusterMasterId,
  clusterName,
  backupPhysicalType,
  backupLogicalType,
  backupRestic,
  orchestrator,
  user,
  showTableView,
  showTerminal,
  openCompareModal,
  hasMariadbGtid,
  hasMysqlGtid,
  externalReplicas = [],
  publishEnabled = false,
  defaultOpenAll = false
}) {
  const isDesktop = useSelector((state) => state.common.isDesktop)

  const { isOpen: isServiceInfoOpen, onToggle: onServiceInfoToggle } = useDisclosure({ defaultIsOpen: false })
  const { isOpen: isReplicationVarOpen, onToggle: onReplicationVarToggle } = useDisclosure({ defaultIsOpen: defaultOpenAll })
  const { isOpen: isLeaderStatusOpen, onToggle: onLeaderStatusToggle } = useDisclosure({ defaultIsOpen: defaultOpenAll })
  const { isOpen: isReplicationStatusOpen, onToggle: onReplicationStatusToggle } = useDisclosure({
    defaultIsOpen: true
  })

  return (
    <SimpleGrid columns={{ base: 1, sm: 1, md: 2, lg: 3 }} spacing={2} spacingY={6} spacingX={6} marginTop='4px'>
      {allDBServers?.length > 0 &&
        allDBServers.map((rowData) => {
          const replicationTags = rowData.replicationTags?.length > 0 ? rowData.replicationTags.split(' ') : []
          let gridColor = ''
          switch (rowData.state) {
            case 'SlaveErr':
              gridColor = 'orange'
              break
            case 'SlaveLate':
              gridColor = 'orange'
              break
            case 'Suspect':
              gridColor = 'orange'
              break
            case 'Failed':
              gridColor = 'red'
              break
          }
          const serverInfoData = [
            {
              key: 'Version',
              value: getVersion(rowData)
            },
            {
              key: 'Internal Id',
              value: rowData.id
            },
            {
              key: 'Fail Count',
              value: getFailCount(rowData)
            }
          ]
          const replicationVariables = [
            {
              key: 'DB Server Id',
              value: rowData.serverId
            },
            {
              key: 'Queue size',
              value: rowData?.slaveVariables?.slaveParallelMaxQueued
            },
            {
              key: 'Threads',
              value: rowData?.slaveVariables?.slaveParallelThreads
            },
            {
              key: 'Workers',
              value: rowData?.slaveVariables?.slaveParallelWorkers
            }
          ]

          const leaderStatus = [
            {
              key: 'Current log',
              value: rowData.binaryLogFile
            },
            {
              key: 'Oldest log',
              value: rowData.binaryLogFileOldest
            },
            {
              key: 'First log at',
              value: rowData.binaryLogOldestTimestamp
            }
          ]

          return (
            <VStack width='100%' key={rowData.id} className={styles.card}>
              <Flex as='header' width='100%' className={`${styles.header} ${styles[gridColor]}`} align='center'>
                <Link to={`/clusters/${clusterName}/${rowData?.id}`}>
                  <HStack>
                    <DBFlavourIcon
                      dbFlavor={rowData.dbVersion.flavor}
                      isBlocking={gridColor.length > 0}
                      from='gridView'
                    />
                    <ServerName as='h4' name={getServerDisplayName(rowData)} isBlocking={gridColor.length > 0} />
                  </HStack>
                </Link>
                <Spacer />

                <RMIconButton
                  icon={MdCompare}
                  onClick={() => openCompareModal(rowData)}
                  marginRight={2}
                  tooltip='Compare servers'
                  {...(gridColor.length > 0 ? { colorScheme: gridColor } : {})}
                />

                <RMIconButton
                  icon={HiTable}
                  onClick={showTableView}
                  marginRight={2}
                  tooltip='Show table view'
                  {...(gridColor.length > 0 ? { colorScheme: gridColor } : {})}
                />

                <ServerMenu
                  from='gridView'
                  clusterMasterId={clusterMasterId}
                  row={rowData}
                  clusterName={clusterName}
                  backupLogicalType={backupLogicalType}
                  backupPhysicalType={backupPhysicalType}
                  backupRestic={backupRestic}
                  orchestrator={orchestrator}
                  isDesktop={isDesktop}
                  user={user}
                  openCompareModal={openCompareModal}
                  showTerminal={showTerminal}
                  {...(gridColor.length > 0 ? { colorScheme: gridColor } : {})}
                />
              </Flex>

              <Flex direction='column' width='100%' mb={2} gap='0' className={`${styles.body} ${styles[gridColor]}`}>
                <Flex gap='1' wrap='wrap' p='2'>
                  <ServerStatus state={rowData.state} isVirtualMaster={rowData.isVirtualMaster} isBlinking={true} />
                  {rowData.hasConfigDiff && (
                    <Tooltip label="Config differences detected between deployed and generated configuration. Click to view Variables tab." placement="top">
                      <Link to={`/clusters/${clusterName}/${rowData?.id}`} state={{ openTab: 'Variables' }}>
                        <TagPill colorScheme='orange' text={<HStack spacing={1}><TbAlertCircle /><span>Config Diff</span></HStack>} style={{ cursor: 'pointer' }} />
                      </Link>
                    </Tooltip>
                  )}
                  {replicationTags
                    .filter((tag) => tag === 'READ_ONLY' || tag === 'NO_READ_ONLY')
                    .map((tag, index) => (
                      <TagPill key={index} colorScheme={tag.startsWith('NO_') ? 'red' : 'green'} text={tag} />
                    ))}
                </Flex>
                {channelsOf(rowData).length > 0 ? (
                  channelsOf(rowData).map((replication, index) => {
                    const replicationTableData = [
                      {
                        key: 'IO Thread',
                        value:
                          replication.slaveIoRunning?.String == 'Yes' ? (
                            <CustomIcon icon={HiCheck} color='green' />
                          ) : (
                            <CustomIcon icon={HiX} color='red' />
                          )
                      },
                      {
                        key: 'SQL Thread',
                        value:
                          replication.slaveSqlRunning?.String == 'Yes' ? (
                            <CustomIcon icon={HiCheck} color='green' />
                          ) : (
                            <CustomIcon icon={HiX} color='red' />
                          )
                      },
                      {
                        key: 'Semi Sync',
                        value:
                          (rowData.state === 'Slave' && rowData.semiSyncSlaveStatus) ||
                          (rowData.state === 'Master' && rowData.semiSyncMasterStatus) ? (
                            <CustomIcon icon={HiCheck} color='green' />
                          ) : (
                            <CustomIcon icon={HiX} color='red' />
                          )
                      }
                    ]

                    const replicationTableData2 = [
                      {
                        key: 'Master',
                        value: `${replication?.masterHost?.String} ${replication?.masterPort?.String}`
                      },
                      {
                        key: getUsingGtidHeader(hasMariadbGtid, hasMysqlGtid),
                        value: getUsingGtid(rowData, hasMariadbGtid, hasMysqlGtid)
                      },
                      {
                        key: getCurrentGtidHeader(hasMariadbGtid, hasMysqlGtid),
                        value: (
                          <CopyToClipboard
                            text={getCurrentGtid(rowData, hasMariadbGtid, hasMysqlGtid)}
                            // copyIconPosition='end'
                            textType='GTID'
                          />
                        )
                      },
                      {
                        key: getSlaveGtidHeader(hasMariadbGtid, hasMysqlGtid),
                        value: (
                          <CopyToClipboard
                            text={getSlaveGtid(rowData, hasMariadbGtid, hasMysqlGtid)}
                            // copyIconPosition='end'
                            textType='GTID'
                          />
                        )
                      },
                      {
                        key: 'Delay',
                        value: getDelay(rowData)
                      },
                      {
                        key: 'Master last event',
                        value: (
                          <CopyToClipboard text={replication?.masterLastEventTime?.String || ''} />
                        )
                      },
                      {
                        key: 'Slave last event',
                        value: (
                          <CopyToClipboard text={replication?.slaveLastEventTime?.String || ''} />
                        )
                      },
                      {
                        key: 'Master-Slave diff',
                        value: replication?.masterSlaveTimeDiff?.Valid ? replication?.masterSlaveTimeDiff?.Int64 : ''
                      },
                      {
                        key: 'SQL error',
                        value: replication?.lastSqlError?.String
                      },
                      {
                        key: 'IO error',
                        value: replication?.lastIoError?.String
                      }
                    ]
                    return (
                      <AccordionComponent
                        key={index}
                        headerClassName={`${styles.accordionHeader} ${styles[gridColor]}`}
                        panelClassName={styles.accordionPanel}
                        isOpen={isReplicationStatusOpen}
                        onToggle={onReplicationStatusToggle}
                        heading={
                          replication.connectionName.String
                            ? `Replication Status (${replicationType(replication)}, ${replication.connectionName.String})`
                            : `Replication Status (${replicationType(replication)})`
                        }
                        body={
                          <Flex key={index} direction='column' mt={1}>
                            <TableType3
                              dataArray={replicationTableData}
                              isBlocking={gridColor.length > 0}
                              color={gridColor}
                            />
                            <TableType2
                              dataArray={replicationTableData2}
                              templateColumns='30% auto'
                              className={parentStyles.table}
                              labelClassName={`${parentStyles.rowLabel} ${parentStyles[gridColor]}`}
                              valueClassName={parentStyles.rowValue}
                            />
                          </Flex>
                        }
                      />
                    )
                  })
                ) : (
                  <AccordionComponent
                    headerClassName={`${styles.accordionHeader} ${styles[gridColor]}`}
                    panelClassName={styles.accordionPanel}
                    isOpen={isReplicationStatusOpen}
                    onToggle={onReplicationStatusToggle}
                    heading={'No Replication Status'}
                    body={
                      <Flex direction='column' mt={4} minHeight='295px' align='center' justify='flex-start'>
                        <NotFound text={'No replication status data found'} />
                        <TableType2
                          dataArray={[
                            {
                              key: getUsingGtidHeader(hasMariadbGtid, hasMysqlGtid),
                              value: getUsingGtid(rowData, hasMariadbGtid, hasMysqlGtid)
                            },
                            {
                              key: getCurrentGtidHeader(hasMariadbGtid, hasMysqlGtid),
                              value: (
                                <CopyToClipboard
                                  text={getCurrentGtid(rowData, hasMariadbGtid, hasMysqlGtid)}
                                  // copyIconPosition='end'
                                  textType='GTID'
                                />
                              )
                            },
                            {
                              key: getSlaveGtidHeader(hasMariadbGtid, hasMysqlGtid),
                              value: (
                                <CopyToClipboard
                                  text={getSlaveGtid(rowData, hasMariadbGtid, hasMysqlGtid)}
                                  // copyIconPosition='end'
                                  textType='GTID'
                                />
                              )
                            }
                          ]}
                          templateColumns='30% auto'
                          className={parentStyles.table}
                          labelClassName={`${parentStyles.rowLabel} ${parentStyles[gridColor]}`}
                          valueClassName={parentStyles.rowValue}
                        />
                      </Flex>
                    }
                  />
                )}
                {feedsOf(rowData).length > 0 &&
                  feedsOf(rowData).map((feed, index) => {
                    const running = (v) =>
                      v == 'Yes' ? <CustomIcon icon={HiCheck} color='green' /> : <CustomIcon icon={HiX} color='red' />
                    return (
                      <AccordionComponent
                        key={`feed-${index}`}
                        headerClassName={`${styles.accordionHeader} ${styles[gridColor]}`}
                        panelClassName={styles.accordionPanel}
                        isOpen={isReplicationStatusOpen}
                        onToggle={onReplicationStatusToggle}
                        heading={`Replication Status (${replicationType(feed)}, ${feed.connectionName?.String})`}
                        body={
                          <Flex direction='column' mt={1}>
                            <TableType2
                              dataArray={[
                                { key: 'Type', value: <TagPill colorScheme='blue' text={replicationType(feed)} /> },
                                { key: 'Source', value: `${feed.masterHost?.String} ${feed.masterPort?.String}` },
                                { key: 'Capture', value: running(feed.slaveIoRunning?.String) },
                                { key: 'Apply', value: running(feed.slaveSqlRunning?.String) },
                                { key: 'Delay', value: feed.secondsBehindMaster?.Valid ? feed.secondsBehindMaster.Int64 : '' },
                                { key: 'GTID captured', value: <CopyToClipboard text={feed.gtidIoPos?.String || ''} textType='GTID' /> },
                                { key: 'GTID applied', value: <CopyToClipboard text={feed.gtidSlavePos?.String || ''} textType='GTID' /> },
                                { key: 'State', value: feed.slaveSQLRunningState?.String },
                                { key: 'Capture error', value: feed.lastIoError?.String },
                                { key: 'Apply error', value: feed.lastSqlError?.String }
                              ]}
                              templateColumns='30% auto'
                              className={parentStyles.table}
                              labelClassName={`${parentStyles.rowLabel} ${parentStyles[gridColor]}`}
                              valueClassName={parentStyles.rowValue}
                            />
                          </Flex>
                        }
                      />
                    )
                  })}
                <AccordionComponent
                  heading={'Server Information'}
                  headerClassName={`${styles.accordionHeader} ${styles[gridColor]}`}
                  panelClassName={styles.accordionPanel}
                  isOpen={isServiceInfoOpen}
                  onToggle={onServiceInfoToggle}
                  body={
                    <TableType2
                      dataArray={serverInfoData}
                      templateColumns='30% auto'
                      className={parentStyles.table}
                      labelClassName={`${parentStyles.rowLabel} ${parentStyles[gridColor]}`}
                      valueClassName={parentStyles.rowValue}
                    />
                  }
                />

                <AccordionComponent
                  heading={'Replication Variables'}
                  headerClassName={`${styles.accordionHeader} ${styles[gridColor]}`}
                  panelClassName={styles.accordionPanel}
                  isOpen={isReplicationVarOpen}
                  onToggle={onReplicationVarToggle}
                  body={
                    <Flex direction='column'>
                      <Flex gap='1' wrap='wrap' p='2'>
                        {replicationTags
                          .filter((tag) => tag.length > 0)
                          .map((tag, index) => (
                            <TagPill key={index} colorScheme={tag.startsWith('NO_') ? 'red' : 'green'} text={tag} />
                          ))}
                      </Flex>
                      <TableType2
                        dataArray={replicationVariables}
                        templateColumns='30% auto'
                        className={parentStyles.table}
                        labelClassName={`${parentStyles.rowLabel} ${parentStyles[gridColor]}`}
                        valueClassName={parentStyles.rowValue}
                      />
                    </Flex>
                  }
                />
                <AccordionComponent
                  heading={'Leader status'}
                  headerClassName={`${styles.accordionHeader} ${styles[gridColor]}`}
                  panelClassName={styles.accordionPanel}
                  isOpen={isLeaderStatusOpen}
                  onToggle={onLeaderStatusToggle}
                  body={
                    <TableType2
                      dataArray={leaderStatus}
                      templateColumns='30% auto'
                      className={parentStyles.table}
                      labelClassName={`${parentStyles.rowLabel} ${parentStyles[gridColor]}`}
                      valueClassName={parentStyles.rowValue}
                    />
                  }
                />
              </Flex>
            </VStack>
          )
        })}
      {/* the master's replicas in other clusters and the S3 publish (#2473): a card each, as a replica */}
      {externalReplicas.map((e, i) => {
        // the state words of this cluster's replicas (Slave, SlaveLate, SlaveErr, Suspect), the same colors
        const gridColor = e.state === 'Slave' ? '' : e.state === 'Failed' ? 'red' : 'orange'
        const running = (v) => (v ? <CustomIcon icon={HiCheck} color='green' /> : <CustomIcon icon={HiX} color='red' />)
        return (
          <VStack width='100%' key={`external-${i}`} className={styles.card}>
            <Flex as='header' width='100%' className={`${styles.header} ${styles[gridColor]}`} align='center'>
              <HStack>
                {/* the engine's logo, as any server of that engine, with a link mark: it lives in another cluster */}
                <Box position='relative'>
                  <DBFlavourIcon dbFlavor={e.flavor} isBlocking={gridColor.length > 0} from='gridView' />
                  <Box position='absolute' bottom='-2px' right='-4px'><CustomIcon icon={HiLink} fontSize='0.8rem' /></Box>
                </Box>
                <ServerName as='h4' name={e.server || 'no subscriber yet'} isBlocking={gridColor.length > 0} />
                <TagPill colorScheme='blue' text={replicationType(e)} />
              </HStack>
              <Spacer />
              <ExternalReplicaMenu e={e} clusterName={clusterName} publishEnabled={publishEnabled} user={user} />
            </Flex>
            <Flex direction='column' width='100%' mb={2}>
              <AccordionComponent
                headerClassName={`${styles.accordionHeader} ${styles[gridColor]}`}
                panelClassName={styles.accordionPanel}
                isOpen={isReplicationStatusOpen}
                onToggle={onReplicationStatusToggle}
                heading={`Replication Status (${replicationType(e)}${e.name ? `, ${e.name}` : ''})`}
                body={
                  <TableType2
                    dataArray={[
                      { key: 'Type', value: <TagPill colorScheme='blue' text={replicationType(e)} /> },
                      { key: 'Cluster', value: externalClusterLabel(e) || '-' },
                      ...(e.server ? [{ key: 'Server', value: e.server }] : []),
                      ...(e.destination ? [{ key: 'Destination', value: e.destination }] : []),
                      { key: 'State', value: <ServerStatus state={e.state} /> },
                      { key: 'Copy', value: running(e.copyRunning) },
                      { key: 'Apply', value: running(e.applyRunning) },
                      { key: 'Delay', value: e.lagSeconds },
                      { key: 'GTID', value: <CopyToClipboard text={e.gtid || ''} textType='GTID' /> },
                      ...(e.lagCheckpoints ? [{ key: 'Checkpoints behind', value: e.lagCheckpoints }] : []),
                      ...(e.lastSeen ? [{ key: 'Last seen', value: e.lastSeen }] : []),
                      ...(e.link ? [{ key: 'Open', value: <a href={e.link} target='_blank' rel='noreferrer'>{`open on ${e.link.replace(/^https?:\/\//, '')}`}</a> }] : []),
                      { key: 'Last error', value: e.lastError }
                    ]}
                    templateColumns='30% auto'
                    className={parentStyles.table}
                    labelClassName={`${parentStyles.rowLabel} ${parentStyles[gridColor]}`}
                    valueClassName={parentStyles.rowValue}
                  />
                }
              />
            </Flex>
          </VStack>
        )
      })}
    </SimpleGrid>
  )
}

export default DBServerGrid
