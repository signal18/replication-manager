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
  // a link row: the position its link has applied
  if (rowData?.kind === 'replication_link') return rowData.linkPosition || ''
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

// The replications running into this cluster from a parent cluster (a native channel from the
// parent's master, a CDC index link, an S3 feed) are rows of the servers table, right under the
// master they apply to, as replica rows: one row per link, its state from the back end (the
// replication's state: Slave, SlaveLate, SlaveErr for a channel; SlaveIdx, SlaveIdxLate,
// SlaveIdxErr for a CDC index link), its threads, its delay and the position it has applied.
const val = (v) => (v && typeof v === 'object' ? (v.Valid ? v.String : '') : v || '')

// isParentLink: a replication of a server of clusterName whose source is another cluster
export const isParentLink = (r, clusterName) =>
  (!!r?.sourceCluster && r.sourceCluster !== clusterName) || r?.transport === 's3'

// linkDisplayName: a link's name as a row shows it: its index for a CDC index link
// (cdc:index-<index>), its channel otherwise, and where it comes from
export const linkDisplayName = (r) => {
  const conn = val(r?.connectionName)
  const name = conn.replace(/^cdc:(index-|feed-|publish-)?/, '') || 'default'
  const from = r?.sourceServer || [val(r?.masterHost), val(r?.masterPort)].filter(Boolean).join(':')
  return from ? `${name} from ${from}` : name
}

// linkPosition: the position a link has applied: its GTID, else its file:position
export const linkPosition = (r) =>
  val(r?.gtidSlavePos) || [val(r?.relayMasterLogFile), val(r?.execMasterLogPos)].filter(Boolean).join(':')

// parentLinkRows: the rows of server's links from a parent cluster
export const parentLinkRows = (server, clusterName) => {
  const links = linksOf(server).filter((r) => isParentLink(r, clusterName))
  // every link's name: the menu's stop and start act on all of the server's links from its parent
  const siblings = links.map((r) => val(r.connectionName).replace(/^cdc:(index-|feed-|publish-)?/, '') || 'default')
  return links.map((r) => {
      const name = linkDisplayName(r)
      const stopped = val(r.slaveIoRunning) !== 'Yes' || val(r.slaveSqlRunning) !== 'Yes'
      return {
        kind: 'replication_link',
        isLinkRow: true,
        // a link into an app (monitor_app): a CDC destination, -Cdc on its badge
        appLink: server.kind === 'monitor_app',
        id: `${server.id}:${val(r.connectionName)}`,
        serverId: server.id,
        name,
        host: name,
        url: name,
        // the back end's state of the link; an older back end: the replicas' rule on its threads
        state: r.state || (stopped ? 'SlaveErr' : 'Slave'),
        isSlave: true,
        replications: [r],
        linkPosition: linkPosition(r),
        dbVersion: server.dbVersion,
        failCount: 0,
        failSuspectHeartbeat: server.failSuspectHeartbeat,
        readOnly: '',
        prefered: false,
        ignored: false,
        // its menu (ExternalReplicaMenu): the server it replicates into, of this cluster; an app has
        // no replication action (no serverId: its status only)
        external: {
          name: siblings[links.indexOf(r)],
          server: server.url,
          cluster: clusterName,
          ...(server.kind === 'monitor_app' ? {} : { serverId: server.id }),
          plugin: r.plugin,
          pluginLabel: r.pluginLabel,
          transport: r.transport,
          state: r.state,
          gtid: linkPosition(r)
        },
        siblings
      }
    })
}

// childLinkRow: a child cluster's master as the parent's table shows it: a replica of the parent's
// master (anything parent to child is a Slave). Its status is the worst of its links' states as the
// back end words them for this cluster's replicas (externalReplicas: Slave, SlaveLate, SlaveErr), its
// own Failed / Suspect / Maintenance first; its role in its own cluster (ownState) for the title.
const childStateRank = { Failed: 0, Suspect: 1, Maintenance: 2, SlaveErr: 3, SlaveLate: 4, Slave: 5 }
export const childLinkRow = (server, externals) => {
  const states = (externals || []).filter((e) => e?.serverId && e.serverId === server.id).map((e) => e.state)
  if (['Failed', 'Suspect', 'Maintenance'].includes(server.state)) states.push(server.state)
  const state = states.sort((a, b) => (childStateRank[a] ?? 6) - (childStateRank[b] ?? 6))[0]
  return state ? { ...server, ownState: server.state, state, isVirtualMaster: false } : server
}

// statusSuffix: the badge suffix of a row (ServerStatus), in the form of -VMaster: -Cdc for a CDC
// link to another instance (monitor_cdc) or into an app (a link row under a monitor_app); an index
// link's -Idx comes with its state (SlaveIdx)
export const statusSuffix = (row) =>
  row?.kind === 'monitor_cdc' || (row?.kind === 'replication_link' && row?.appLink) ? '-Cdc' : ''
