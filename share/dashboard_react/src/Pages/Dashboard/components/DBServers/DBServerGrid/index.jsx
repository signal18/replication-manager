import { Box, Flex, HStack, SimpleGrid, Spacer, useDisclosure, VStack, Tooltip } from '@chakra-ui/react'
import { useSelector } from 'react-redux'
import { HiCheck, HiTable, HiX } from 'react-icons/hi'
import { TbAlertCircle } from 'react-icons/tb'
import { MdCompare } from 'react-icons/md'
import TableType3 from '../../../../../components/TableType3'
import CustomIcon from '../../../../../components/Icons/CustomIcon'
import TableType2 from '../../../../../components/TableType2'
import {
  listOf,
  linksOf,
  getCurrentGtid,
  getCurrentGtidHeader,
  getDelay,
  getFailCount,
  getSlaveGtid,
  getSlaveGtidHeader,
  getUsingGtidText,
  getUsingGtidHeader,
  getVersion
} from '../utils'
import TagPill from '../../../../../components/TagPill'
import ServerName from '../../../../../components/ServerName'
import AccordionComponent from '../../../../../components/AccordionComponent'
import CDCInfo from '../CDCInfo'
import LinkDetails from '../LinkDetails'
import RowMenu from '../RowMenu'
import { rowBadge, rowCardLogo, rowCardColor, rowName } from '../RowCells'
import MonitorPanel from '../../../../ClusterApp/components/Overview/MonitorPanel'
import CDCIndexes from '../CDCIndexes'
import Filters, { filterRows } from '../Filters'
import NotFound from '../../../../../components/NotFound'
import RMIconButton from '../../../../../components/RMIconButton'
import styles from './styles.module.scss'
import parentStyles from '../../../styles.module.scss'
import CopyToClipboard from '../../../../../components/CopyToClipboard'
import { Link } from 'react-router-dom'

// The cards view of the servers table: the same rows (MonitorRow, topology/rows), the same
// renderer's pieces (rowLogo, rowBadge, RowMenu); a card adds what its object shows: a server's
// replication blocks, information, variables and leader status, an app's monitor, a link's details.
function DBServerGrid({
  rows,
  serverOf,
  appOf,
  cardOf,
  clusterMasterId,
  clusterName,
  conf,
  user,
  showTableView,
  openCompareModal,
  hasMariadbGtid,
  hasMysqlGtid,
  isIndexChild = false,
  onOpenAnalyticSettings,
  defaultOpenAll = false
}) {
  const isDesktop = useSelector((state) => state.common.isDesktop)
  // an analytic (CDC) child: its mode, the tables it copies or its named indexes, on its master's card
  const clusterConfig = useSelector((state) => state.cluster.clusterData?.config)
  const cdcIndexes = listOf(clusterConfig?.replicationPluginIndexes).map((x) => x?.name)
  const cdcMode = clusterConfig?.replicationPluginDestination
    ? cdcIndexes.length > 0
      ? `CDC ${clusterConfig.replicationPluginDestination}, index mode: ${cdcIndexes.join(', ')}`
      : `CDC ${clusterConfig.replicationPluginDestination}, table mode: ${clusterConfig.replicationPluginTables || 'no table'}`
    : ''

  const { isOpen: isServiceInfoOpen, onToggle: onServiceInfoToggle } = useDisclosure({ defaultIsOpen: false })
  const { isOpen: isReplicationVarOpen, onToggle: onReplicationVarToggle } = useDisclosure({ defaultIsOpen: defaultOpenAll })
  const { isOpen: isLeaderStatusOpen, onToggle: onLeaderStatusToggle } = useDisclosure({ defaultIsOpen: defaultOpenAll })
  const { isOpen: isReplicationStatusOpen, onToggle: onReplicationStatusToggle } = useDisclosure({
    defaultIsOpen: true
  })

  return (
    <SimpleGrid columns={{ base: 1, sm: 1, md: 2, lg: 3 }} spacing={2} spacingY={6} spacingX={6} marginTop='4px'>
      {listOf(rows).map((row) => {
          const server = serverOf(row)
          const app = appOf(row)
          // the sections of a card read the object it shows (cardOf: a server, a child cluster's
          // master, an app, or a link as one replication of the server or app it runs into), as the
          // cards always showed them
          const card = cardOf ? cardOf(row) : server
          const rowData = card || {}
          const filtered = server || (row.kind === 'monitor_rdbms' ? card : null)
          const replicationTags = typeof rowData.replicationTags === 'string' && rowData.replicationTags.length > 0 ? rowData.replicationTags.split(' ') : []
          const gridColor = rowCardColor(row)
          // a card's name: a link's (rowName), else its object's host:port
          const cardName = row.kind === 'replication' ? rowName(row) : row.title || rowName(row)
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
            <VStack width='100%' key={row.id} className={styles.card}>
              <Flex as='header' width='100%' className={`${styles.header} ${styles[gridColor]}`} align='center'>
                {/* a server's, an app's or a child cluster's master's card opens its page, as it always did */}
                {server || app || row.kind === 'monitor_rdbms' ? (
                  <Link to={app ? `/clusters/${clusterName}/apps/${row.objectId}` : `/clusters/${clusterName}/${row.objectId}`}>
                    <HStack>
                      {rowCardLogo(row, gridColor.length > 0)}
                      <ServerName as='h4' name={cardName} isBlocking={gridColor.length > 0} />
                    </HStack>
                  </Link>
                ) : (
                  <HStack>
                    {rowCardLogo(row, gridColor.length > 0)}
                    <ServerName as='h4' name={cardName} isBlocking={gridColor.length > 0} />
                  </HStack>
                )}
                <Spacer />
                {/* on every card, as it always was; it compares a server only */}
                <RMIconButton
                  icon={MdCompare}
                  onClick={() => server && openCompareModal(server)}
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
                <RowMenu
                  row={row}
                  server={server}
                  app={app}
                  clusterName={clusterName}
                  clusterMasterId={clusterMasterId}
                  user={user}
                  isDesktop={isDesktop}
                  conf={conf}
                  from='gridView'
                  openCompareModal={openCompareModal}
                  {...(gridColor.length > 0 ? { colorScheme: gridColor } : {})}
                />
              </Flex>

              <Flex direction='column' width='100%' mb={2} gap='0' className={`${styles.body} ${styles[gridColor]}`}>
                {/* the link to the parent (or to this child) stopped: the back end's state, in words */}
                {cdcMode && server && row.objectId === clusterMasterId && (
                  <Box px='2' pt='2' fontSize='sm' whiteSpace='normal'>
                    {cdcMode}
                  </Box>
                )}
                {row.signalStopped && (
                  <Box px='2' pt='2' color='red.500' fontSize='sm' whiteSpace='normal'>
                    {row.signalStopped}
                  </Box>
                )}
                <Flex gap='1' wrap='wrap' p='2'>
                  {rowBadge(row)}
                  {row.configDiff && (
                    <Tooltip label="Config differences detected between deployed and generated configuration. Click to view Variables tab." placement="top">
                      <Link to={`/clusters/${clusterName}/${row.objectId}`} state={{ openTab: 'Variables' }}>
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
                {/* an app with the Replicator capability (monitor_app): its product monitor's panel */}
                {row.monitor && (
                  <AccordionComponent
                    headerClassName={`${styles.accordionHeader} ${styles[gridColor]}`}
                    panelClassName={styles.accordionPanel}
                    heading={'Monitor'}
                    body={<MonitorPanel monitor={row.monitor} />}
                  />
                )}
                {/* a replication running into this cluster from its parent: its ends, position, errors */}
                {row.details && (
                  <AccordionComponent
                    headerClassName={`${styles.accordionHeader} ${styles[gridColor]}`}
                    panelClassName={styles.accordionPanel}
                    isOpen={isReplicationStatusOpen}
                    onToggle={onReplicationStatusToggle}
                    heading={'Link'}
                    body={<LinkDetails details={row.details} gridColor={gridColor} />}
                  />
                )}
                {/* a CDC link (monitor_cdc): its CDC info section, beside its replication view */}
                {row.cdcInfo && (
                  <AccordionComponent
                    headerClassName={`${styles.accordionHeader} ${styles[gridColor]}`}
                    panelClassName={styles.accordionPanel}
                    isOpen={isReplicationStatusOpen}
                    onToggle={onReplicationStatusToggle}
                    heading={'CDC info'}
                    body={<CDCInfo info={row.cdcInfo} remote={row.remote} gridColor={gridColor} />}
                  />
                )}
                {/* what the server's replication leaves out: binlog filters, channel filters, the publish pattern */}
                {filtered && filterRows(filtered, serverOf({ actions: ['server'], objectId: clusterMasterId }), clusterConfig).length > 0 && (
                  <AccordionComponent
                    headerClassName={`${styles.accordionHeader} ${styles[gridColor]}`}
                    panelClassName={styles.accordionPanel}
                    isOpen={isReplicationStatusOpen}
                    onToggle={onReplicationStatusToggle}
                    heading={'Filters'}
                    body={<Filters row={filtered} master={serverOf({ actions: ['server'], objectId: clusterMasterId })} conf={clusterConfig} gridColor={gridColor} />}
                  />
                )}
                {/* an analytic child's master: its indexes, each with its CDC parameters and state */}
                {isIndexChild && server && row.objectId === clusterMasterId && (
                  <AccordionComponent
                    headerClassName={`${styles.accordionHeader} ${styles[gridColor]}`}
                    panelClassName={styles.accordionPanel}
                    isOpen={isReplicationStatusOpen}
                    onToggle={onReplicationStatusToggle}
                    heading={'CDC indexes'}
                    body={<CDCIndexes clusterName={clusterName} onOpenSettings={onOpenAnalyticSettings} gridColor={gridColor} user={user} />}
                  />
                )}
                {/* its object's replication blocks, its information, variables and leader status */}
                {card && (linksOf(rowData).length > 0 ? (
                  linksOf(rowData).map((replication, index) => {
                    // a replication is a replication (#2473): a CDC feed is this same block, its
                    // capture and apply as the IO and SQL threads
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
                          ) : null
                      }
                    ]

                    const replicationTableData2 = [
                      {
                        key: 'Master',
                        value: `${replication?.masterHost?.String} ${replication?.masterPort?.String}`
                      },
                      // the card shows the GTID mode in full (Slave_Pos, Current_Pos, or MySQL's
                      // executed set); the servers table shows it as a check
                      {
                        key: getUsingGtidHeader(hasMariadbGtid, hasMysqlGtid),
                        value: getUsingGtidText(rowData, hasMariadbGtid, hasMysqlGtid)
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
                          <HStack spacing={1}>
                            <span>
                              {replication.connectionName.String
                                ? `Replication Status (${replication.connectionName.String})`
                                : 'Unnamed Replication Status'}
                            </span>
                          </HStack>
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
                              value: getUsingGtidText(rowData, hasMariadbGtid, hasMysqlGtid)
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
                ))}
                {card && (
                  <>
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
                  </>
                )}
              </Flex>
            </VStack>
          )
        })}
    </SimpleGrid>
  )
}

export default DBServerGrid
