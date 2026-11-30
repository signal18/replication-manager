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

// isLinkMarked: the signal icon after the engine logo: a server of another cluster this master
// replicates towards, or a link of a replication plugin (its type, from the back end, not native)
export const isLinkMarked = (row) =>
  !!row?.isExternal ||
  (!!row?.replicationType && row.replicationType !== 'native') ||
  // the receiving side: a server fed by a replication plugin (a CDC feed from its parent)
  feedsOf(row).length > 0
