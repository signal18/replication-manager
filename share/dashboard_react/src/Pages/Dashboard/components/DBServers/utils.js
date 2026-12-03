import { createElement } from 'react'
import CheckOrCrossIcon from '../../../../components/Icons/CheckOrCrossIcon'
import { gtidstring } from '../../../../utility/common'

// a server's replications are one list: its native channels, then the CDC feeds writing into it
// (kind 'cdc'); the channel columns read the channels, the feed block the feeds
// a list from the API, or none: an answer that is not a list (an error's text) is read as empty
export const listOf = (x) => (Array.isArray(x) ? x : [])
export const channelsOf = (rowData) => listOf(rowData?.replications).filter((r) => r?.kind !== 'cdc')
export const feedsOf = (rowData) => listOf(rowData?.replications).filter((r) => r?.kind === 'cdc')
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

export const getCurrentGtidHeader = (hasMariadbGtid, hasMysqlGtid) => {
  return hasMariadbGtid ? 'Current GTID' : !hasMariadbGtid && !hasMysqlGtid ? 'File' : ''
}

export const getSlaveGtidHeader = (hasMariadbGtid, hasMysqlGtid) => {
  return hasMariadbGtid ? 'Slave GTID' : !hasMariadbGtid && !hasMysqlGtid ? 'Pos' : ''
}

export const getDelay = (rowData) => {
  return linksOf(rowData).length > 0 && linksOf(rowData)[0]?.secondsBehindMaster?.Int64
}

export const getFailCount = (rowData) => {
  return `${rowData?.failCount}/${rowData?.failSuspectHeartbeat}`
}

export const getVersion = (rowData) => {
  const v = rowData?.dbVersion
  return v ? `${v.flavor} ${v.major} ${v.minor} ${v.release}` : ''
}

// fallbackRows: the rows of the servers table built from the servers and the apps when the back
// end's rows (topology/rows) are unavailable (a replication-manager without the route, an error):
// each server and app as its own row, in the row shape (MonitorRow), without the link rows. A
// degraded view, said in the panel; the back end's rowRoleState read in reverse.
const splitState = (st) => {
  const m = /^(Slave|Relay)(Late|Err)$/.exec(st || '')
  if (m) return [m[1], m[2] === 'Late' ? 'late' : 'error']
  if (st === 'Failed' || st === 'Suspect' || st === 'Maintenance') return ['', st.toLowerCase()]
  return [st || '', 'running']
}
export const fallbackRows = (servers, apps) => {
  const list = listOf(servers)
  const mariadb = list.some((s) => s?.haveMariadbGtid)
  const mysql = !mariadb && list.some((s) => s?.haveMysqlGtid)
  const positionKind = mariadb ? 'gtid' : mysql ? 'mysql-gtid' : 'file'
  const rows = list.map((s) => {
    const [role, state] = splitState(s?.state)
    const link = linksOf(s)[0]
    const shared = list.filter((o) => o?.host === s?.host).length > 1
    return {
      id: s.id,
      name: shared || !s.port ? `${s.host}:${s.port}` : s.host,
      title: s.port ? `${s.host}:${s.port}` : s.host,
      kind: 'monitor_rdbms',
      objectId: s.id,
      product: String(s.dbVersion?.flavor || '').toLowerCase(),
      flavor: String(s.dbVersion?.flavor || '').toLowerCase(),
      role,
      roleSuffix: s.isVirtualMaster ? 'VMaster' : '',
      state,
      io: link?.slaveIoRunning?.String || '',
      sql: link?.slaveSqlRunning?.String || '',
      delay: link ? link.secondsBehindMaster?.Int64 : undefined,
      position: mariadb ? (s.isSlave ? getSlaveGtid(s, true, false) : getCurrentGtid(s, true, false)).replace(/,\r\n/g, ',') : mysql ? '' : `${getCurrentGtid(s, false, false)}:${getSlaveGtid(s, false, false)}`,
      positionKind,
      usingGtid: mysql ? s.gtidExecuted : link?.usingGtid?.String || '',
      signal: !!s.crossClusterLink,
      signalStopped: s.parentLinkStopped || '',
      failCount: getFailCount(s),
      maintenance: !!s.isMaintenance,
      configDiff: !!s.hasConfigDiff,
      preferred: !!s.prefered,
      ignored: !!s.ignored,
      readOnly: s.readOnly === 'ON',
      ignoredRO: !!s.ignoredRO,
      eventScheduler: !!s.eventScheduler,
      semiSyncMaster: !!s.semiSyncMasterStatus,
      semiSyncSlave: !!s.semiSyncSlaveStatus,
      actions: ['server']
    }
  })
  const appRows = listOf(apps)
    .filter((a) => a?.monitor)
    .map((a) => {
      const [role, state] = splitState(a.state === 'Failed' || a.state === 'Suspect' || a.state === 'Maintenance' ? a.state : 'Master')
      return { id: a.id, name: a.host || a.name, title: a.host ? `${a.host}:${a.port}` : a.name, kind: 'monitor_app', objectId: a.id, product: String(a.monitor?.product || '').toLowerCase(), flavor: String(a.monitor?.flavor || '').toLowerCase(), role, state, failCount: `${a.failCount ?? 0}/0`, ignored: true, monitor: a.monitor, actions: ['app'] }
    })
  return [...rows, ...appRows]
}
