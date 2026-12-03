import { createElement } from 'react'
import CheckOrCrossIcon from '../../../../components/Icons/CheckOrCrossIcon'
import { gtidstring } from '../../../../utility/common'

// a server's replications are one list: its native channels, then the CDC feeds writing into it
// (kind 'cdc'); the channel columns read the channels, the feed block the feeds
export const channelsOf = (rowData) => (rowData?.replications || []).filter((r) => r.kind !== 'cdc')
export const feedsOf = (rowData) => (rowData?.replications || []).filter((r) => r.kind === 'cdc')
// linksOf: every replication of a server, its native channels then its plugin feeds, one block
// each in the grid (a replication is a replication)
export const linksOf = (rowData) => [...channelsOf(rowData), ...feedsOf(rowData)]

// The server card shows the detail: the replica's GTID mode as MariaDB reports it
// (Slave_Pos, Current_Pos), or MySQL's executed GTID set.
export const getUsingGtidText = (rowData, hasMariadbGtid, hasMysqlGtid) => {
  if (hasMariadbGtid) {
    return linksOf(rowData).length > 0 ? linksOf(rowData)[0].usingGtid?.String : ''
  } else if (hasMysqlGtid) {
    return rowData.gtidExecuted
  }
}

// In the servers table, Using GTID is a yes/no: which position MariaDB replicates from
// (Slave_Pos or Current_Pos) does not matter there; the card shows the detail. A MariaDB replica whose channel uses GTID gets the green check, any
// other server nothing. MySQL keeps its executed GTID set (a value, not a mode).
export const getUsingGtid = (rowData, hasMariadbGtid, hasMysqlGtid) => {
  if (hasMariadbGtid) {
    const mode = linksOf(rowData).length > 0 ? linksOf(rowData)[0].usingGtid?.String : ''
    return createElement(CheckOrCrossIcon, { isValid: !!mode && mode.toLowerCase() !== 'no', isInvalid: false })
  } else if (hasMysqlGtid) {
    return rowData.gtidExecuted
  }
}

export const getCurrentGtid = (rowData, hasMariadbGtid, hasMysqlGtid) => {
  let result = ''
  if (hasMariadbGtid) {
    result = gtidstring(rowData.currentGtid)
  }

  if (!hasMariadbGtid && !hasMysqlGtid) {
    if (rowData.isSlave && channelsOf(rowData).length > 0) {
      result += channelsOf(rowData)[0].masterLogFile.String
    } else {
      result += rowData.binaryLogFile
    }
  }

  const array = result.split(', ')
  return array.join(',\r\n')
}

export const getSlaveGtid = (rowData, hasMariadbGtid, hasMysqlGtid) => {
  let result = ''
  if (hasMariadbGtid) {
    result = gtidstring(rowData.slaveGtid)
  }
  if (!hasMariadbGtid && !hasMysqlGtid) {
    if (rowData.isSlave && channelsOf(rowData).length > 0) {
      result += channelsOf(rowData)[0].execMasterLogPos.String
    } else {
      result += rowData.binaryLogPos
    }
  }
  const array = result.split(', ')
  return array.join(',\r\n')
}

export const getUsingGtidHeader = (hasMariadbGtid, hasMysqlGtid) => {
  return `${hasMariadbGtid ? 'Using GTID' : ''} ${hasMariadbGtid && hasMysqlGtid ? '/' : ''} ${hasMysqlGtid ? 'Executed GTID Set' : ''}`
}

// The one GTID column of the servers table: a replica shows where it is (its slave
// position), any other server what it has written (its current GTID); without GTID, the
// binary log file:position the same way. The grid card keeps both, current and slave.
export const getServerGtid = (rowData, hasMariadbGtid, hasMysqlGtid) => {
  if (!hasMariadbGtid && !hasMysqlGtid) {
    return `${getCurrentGtid(rowData, false, false)}:${getSlaveGtid(rowData, false, false)}`
  }
  return rowData.isSlave
    ? getSlaveGtid(rowData, hasMariadbGtid, hasMysqlGtid)
    : getCurrentGtid(rowData, hasMariadbGtid, hasMysqlGtid)
}

export const getCurrentGtidHeader = (hasMariadbGtid, hasMysqlGtid) => {
  return hasMariadbGtid ? 'Current GTID' : !hasMariadbGtid && !hasMysqlGtid ? 'File' : ''
}

export const getSlaveGtidHeader = (hasMariadbGtid, hasMysqlGtid) => {
  return hasMariadbGtid ? 'Slave GTID' : !hasMariadbGtid && !hasMysqlGtid ? 'Pos' : ''
}

export const getDelay = (rowData) => {
  return linksOf(rowData).length > 0 && linksOf(rowData)[0].secondsBehindMaster.Int64
}

export const getFailCount = (rowData) => {
  return `${rowData.failCount}/${rowData.failSuspectHeartbeat}`
}

export const getVersion = (rowData) => {
  return `${rowData.dbVersion.flavor} ${rowData.dbVersion.major} ${rowData.dbVersion.minor} ${rowData.dbVersion.release}`
}

// host:port of a server, with the port repman monitors it on when that is another
// one: db-servers-monitor-extra-port, MariaDB extra_port (#2150)
// The servers table names a server by its host alone: the port says nothing more, except
// when two servers of the cluster share a host. The card keeps host:port.
export const getServerTableName = (rowData, servers) => {
  const shared = (servers || []).filter((s) => s?.host === rowData?.host).length > 1
  if (shared || !rowData?.port) return getServerDisplayName(rowData)
  return rowData?.monitorPort && rowData.monitorPort !== rowData.port
    ? `${rowData.host} (monitored on :${rowData.monitorPort})`
    : rowData?.host
}

export const getServerDisplayName = (rowData) =>
  rowData?.monitorPort && rowData.monitorPort !== rowData.port
    ? `${rowData.host}:${rowData.port} (monitored on :${rowData.monitorPort})`
    : rowData?.port ? `${rowData?.host}:${rowData?.port}` : rowData?.host

// isLinkMarked: the signal after the engine logo: a replication link between two clusters
// (parent and child), whatever its plugin; the back end's crossClusterLink, nothing derived here
export const isLinkMarked = (row) => !!row?.crossClusterLink

// linkStoppedWarning: the open WARN0368 of row (a server of this cluster whose link to its
// parent cluster stopped), from the cluster's alerts; undefined when none
export const linkStoppedWarning = (row, alerts) =>
  row?.url ? (alerts?.warnings || []).find((w) => w?.number === `WARN0368@${row.url}`) : undefined

// isLinkStopped: the signal turns red and blinks while the back end says the link stopped: the
// external replica's SlaveErr (the parent's side, the state of any stopped replica), or WARN0368
// on the child's master. Nothing computed here
export const isLinkStopped = (row, alerts) =>
  isLinkMarked(row) && (row.state === 'SlaveErr' || !!row.parentLinkStopped || !!linkStoppedWarning(row, alerts))

// linkStoppedText: what the signal's title and the card say about a stopped link
export const linkStoppedText = (row, alerts) => {
  if (!isLinkStopped(row, alerts)) return ''
  const w = linkStoppedWarning(row, alerts)
  if (w) return w.desc
  // a child cluster's master: its own cluster's WARN0368, as the back end set it on the server
  if (row.parentLinkStopped) return row.parentLinkStopped
  const e = row.external
  return `Replication of ${e?.server || row.name} from this cluster stopped${e?.lastError ? `: ${e.lastError}` : ''}`
}

// A link row: a server or an app of another cluster that replicates from this cluster's master (a
// child cluster's master, an app fed by a CDC link) is a slave of this master in this cluster's
// table and cards, as a regular replica is. Its own role (the master of its cluster, an app) stays
// on its own pages; here it reads as a replica:
//   - its replications: only its links from this cluster, the worst first, so the replication
//     columns (IO/SQL threads, delay, GTID) read the link that needs attention;
//   - its state: the worst of its links' states as the back end words them for this cluster's
//     replicas (externalReplicas: Slave, SlaveLate, SlaveErr), its own Failed / Suspect /
//     Maintenance first (a link to a server that is down is not running);
//   - its position: the GTID its link has applied (gtidSlavePos), in the GTID column.
// A CDC link (monitor_cdc) is already a replica row in the back end: unchanged.
const linkStateRank = { Failed: 0, Suspect: 1, Maintenance: 2, SlaveErr: 3, SlaveLate: 4, Slave: 5 }
const rankOf = (state) => linkStateRank[state] ?? 6
const linkIsStopped = (l) => l?.slaveIoRunning?.String !== 'Yes' || l?.slaveSqlRunning?.String !== 'Yes' || !!l?.lastIoError?.String || !!l?.lastSqlError?.String
// an app's link has no external replica entry yet (no CDC destination into an app exists today):
// its state by the replicas' rule on its threads, as externalReplicaState words it
const linkRowState = (l) => (linkIsStopped(l) ? 'SlaveErr' : 'Slave')
// the worst link first: a stopped one, then the greatest delay, then the one furthest behind in the
// same GTID domain (a CDC apply reports its delay coarsely: its position says more)
const behind = (a, b) => {
  const ga = gtidListOf(a?.gtidSlavePos?.String)
  const gb = gtidListOf(b?.gtidSlavePos?.String)
  if (ga.length !== 1 || gb.length !== 1 || ga[0].domainId !== gb[0].domainId) return 0
  return Number(ga[0].seqNo) - Number(gb[0].seqNo)
}
const worstLinkFirst = (a, b) =>
  Number(linkIsStopped(b)) - Number(linkIsStopped(a)) ||
  (b?.secondsBehindMaster?.Int64 || 0) - (a?.secondsBehindMaster?.Int64 || 0) ||
  behind(a, b)

// gtidListOf: a GTID position as MariaDB writes it (0-1-10,1-2-20) in the GTID list the API uses
export const gtidListOf = (pos) =>
  (pos || '')
    .split(',')
    .map((g) => g.trim().split('-'))
    .filter((p) => p.length === 3)
    .map(([domainId, serverId, seqNo]) => ({ domainId, serverId, seqNo }))

// linksFrom: row's links whose source is the cluster clusterName
export const linksFrom = (row, clusterName) => linksOf(row).filter((l) => l?.sourceCluster === clusterName)

// asLinkRow: row as a slave of this cluster's master (see above); externals: the cluster's
// externalReplicas. ownState keeps the row's role in its own cluster, for the status's title.
export const asLinkRow = (row, clusterName, externals) => {
  const mine = linksFrom(row, clusterName)
  const links = [...(mine.length > 0 ? mine : linksOf(row))].sort(worstLinkFirst)
  const states = (externals || []).filter((e) => e?.serverId && e.serverId === row.id).map((e) => e.state)
  if (states.length === 0) states.push(...links.map(linkRowState))
  if (['Failed', 'Suspect', 'Maintenance'].includes(row.state)) states.push(row.state)
  const state = states.sort((a, b) => rankOf(a) - rankOf(b))[0] || row.state
  const lead = linksOf({ replications: links })[0]
  return {
    ...row,
    isLinkRow: true,
    ownState: row.state,
    state,
    isSlave: true,
    // a replica of this master: no -VMaster on its badge (its own cluster's virtual master, in the title)
    isVirtualMaster: false,
    replications: links,
    slaveGtid: lead?.gtidSlavePos?.String ? gtidListOf(lead.gtidSlavePos.String) : row.slaveGtid
  }
}
