import ChildMark from './ChildMark'
import RepmanSignal from '../../../../components/Icons/RepmanSignal'
import DBFlavourIcon from '../../../../components/Icons/DBFlavourIcon'
import ServerStatus, { stateWordOf } from '../../../../components/ServerStatus'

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


// rowName: the row's name as the back end gives it. A back end older than the link rows' engine
// (no row.engine: "<index> from <host>:<port>") is read the same way: the link's name and what it
// writes into in parentheses, its product's; the source stays in the title and the details.
const engineOfProduct = { mariadb: 'InnoDB', columnstore: 'ColumnStore', duckdb: 'DuckDB', s3: 'S3', postgresql: 'PostgreSQL', memcached: 'Memcached', valkey: 'Valkey', redis: 'Redis', manticore: 'Manticore', mysql: 'MySQL' }
export const rowName = (row) => {
  if (row?.kind !== 'replication' || row.engine) return row?.name || ''
  const label = String(row.name || '').split(' from ')[0]
  const native = row.link !== undefined && !String(row.link).startsWith('cdc:')
  const engine = native ? 'replication' : engineOfProduct[row.flavor] || engineOfProduct[row.product] || 'replication'
  return `${label} (${engine})`
}
