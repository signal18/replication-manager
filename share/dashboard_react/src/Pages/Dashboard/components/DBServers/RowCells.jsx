import ChildMark from './ChildMark'
import RepmanSignal from '../../../../components/Icons/RepmanSignal'
import DBFlavourIcon from '../../../../components/Icons/DBFlavourIcon'
import ServerStatus, { stateWordOf } from '../../../../components/ServerStatus'
import { getColorFromServerStatus } from '../../../../utility/common'

// The cells a row of the servers table shows in the table and in its card, from the row alone
// (MonitorRow): its badge (role, suffix, state) and its logo with the signal's slot.

export const rowBadge = (row) => (
  <span title={row.ownRole ? `replica of this cluster master; in its own cluster: ${row.ownRole}` : row.title}>
    <ServerStatus state={stateWordOf(row.role, row.state)} suffix={row.roleSuffix} isBlinking={true} />
  </span>
)

// the logo, then the slot of the signal: the signal of a link between two clusters, else the └→ of
// a row hanging from another; the cell keeps its width on every row
export const rowLogo = (row, from) => (
  <span style={{ display: 'inline-flex', alignItems: 'center', gap: 2, whiteSpace: 'nowrap' }}>
    <DBFlavourIcon product={row.product} dbFlavor={row.flavor} from={from} />
    <span style={{ display: 'inline-block', width: 16 }}>
      {row.signal ? <RepmanSignal height={14} stopped={!!row.signalStopped} title={row.signalStopped || 'replication'} /> : <ChildMark row={row} size={14} />}
    </span>
  </span>
)


// the head of a row's card: the logo, the signal of a link between two clusters, the └→ of a row
// hanging from another (with the signal on a child cluster's master), each one its own piece of the
// card's header at its own size (no slot)
export const rowCardLogo = (row, isBlocking) => (
  <>
    <DBFlavourIcon product={row.product} dbFlavor={row.flavor} isBlocking={isBlocking} from='gridView' />
    {row.signal && <RepmanSignal stopped={!!row.signalStopped} title={row.signalStopped || 'replication'} />}
    <ChildMark row={row} />
  </>
)

// the colour of a row, from the state words the table and the cards have always read: the table's
// (getColorFromServerStatus: SlaveErr, SlaveLate, Suspect orange, Failed red; a CDC index link's
// SlaveIdx... words are not among them) and the cards' (the same, a CDC index link's included)
export const rowTableColor = (row) => (row?.roleSuffix === 'Idx' ? '' : getColorFromServerStatus(stateWordOf(row?.role, row?.state)))
const cardColors = { SlaveErr: 'orange', SlaveLate: 'orange', Suspect: 'orange', Failed: 'red' }
export const rowCardColor = (row) => cardColors[stateWordOf(row?.role, row?.state)] || ''


// rowName: a link row's name, "<link> (<engine>)": the link's name, then what it writes into in
// parentheses, in its product's own spelling (ColumnStore, InnoDB, DuckDB: an index's target-engine is
// read in any case from the cluster's configuration). A back end older than the link rows' engine
// (no row.engine: "<index> from <host>:<port>") is read the same way; the source stays in the title
// and the details. Any other row: its name as the back end gives it.
const engineOfProduct = { mariadb: 'InnoDB', columnstore: 'ColumnStore', duckdb: 'DuckDB', s3: 'S3', postgresql: 'PostgreSQL', memcached: 'Memcached', valkey: 'Valkey', redis: 'Redis', manticore: 'Manticore', mysql: 'MySQL' }
const engineNames = { ...engineOfProduct, innodb: 'InnoDB', aria: 'Aria', myisam: 'MyISAM', rocksdb: 'RocksDB', replication: 'replication' }
export const rowName = (row) => {
  if (row?.kind !== 'replication') return row?.name || ''
  if (row.engine) {
    const name = String(row.name || '')
    const label = name.endsWith(`(${row.engine})`) ? name.slice(0, -`(${row.engine})`.length).trim() : name.split(' from ')[0]
    return `${label} (${engineNames[String(row.engine).toLowerCase()] || row.engine})`
  }
  const label = String(row.name || '').split(' from ')[0]
  const native = row.link !== undefined && !String(row.link).startsWith('cdc:')
  const engine = native ? 'replication' : engineOfProduct[row.flavor] || engineOfProduct[row.product] || 'replication'
  return `${label} (${engine})`
}
