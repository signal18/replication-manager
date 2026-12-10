import { Badge } from '@chakra-ui/react'
import ChildMark from './ChildMark'
import RepmanSignal from '../../../../components/Icons/RepmanSignal'
import DBFlavourIcon from '../../../../components/Icons/DBFlavourIcon'
import ServerStatus, { stateWordOf, productStatusTitle } from '../../../../components/ServerStatus'
import { getColorFromServerStatus } from '../../../../utility/common'

// The cells a row of the servers table shows in the table and in its card, from the row alone
// (MonitorRow): its badge (role, suffix, state) and its logo with the signal's slot.

// rowSuffix: the suffix a badge shows: a server's (-VMaster); none on a link row, whose name already
// says what carries it (mariadb-cdc/InnoDB): its badge is the plain SLAVE, SLAVE_LATE, SLAVE_ERROR
export const rowSuffix = (row) => (row?.kind === 'replication' ? '' : row?.roleSuffix || '')

export const rowBadge = (row) =>
  row.loading ? (
    loadingBadge(row.loading)
  ) : (
    // a product-monitored app keeps its role badge (MASTER: it is the master of its data); its
    // product's status shows only when it is not good, as the badge's colour and its tooltip
    <span title={productStatusTitle(row.status, row.statusLevel, row.monitor) || (row.ownRole ? `replica of this cluster master; in its own cluster: ${row.ownRole}` : row.title)}>
      <ServerStatus state={stateWordOf(row.role, row.state)} suffix={rowSuffix(row)} isBlinking={true} level={row.statusLevel} />
    </span>
  )

// statusBadge: a product's own status in one word (GREEN, LOADING, READONLY, OK...) coloured by its
// level, for the app's Monitor panel only (the rows and cards keep their role badge)
export const statusColor = (level) => (level === 'error' ? 'red' : level === 'warn' ? 'orange' : 'green')
export const statusBadge = (word, level) => (
  <span title={`its product's own status: ${word}`}>
    <Badge colorScheme={statusColor(level)} variant='solid' fontSize='0.65rem' whiteSpace='normal' lineHeight='1.2' textAlign='center'>
      {word}
    </Badge>
  </span>
)

// loadingBadge: an index link whose index is reloading (a version built beside the live one) or
// loading (its init in place), at a glance in the status cell: RELOADING 42%, its phase in the title
export const loadingBadge = (l) => {
  const word = l.kind === 'reload' ? 'RELOADING' : 'LOADING'
  const pct = l.percent >= 0 ? ` ${l.percent}%` : ''
  return (
    <span title={`${word.toLowerCase()}: ${l.phase}${l.note ? ` (${l.note})` : ''}`}>
      <Badge colorScheme='blue' variant='solid' fontSize='0.65rem' whiteSpace='normal' lineHeight='1.2' textAlign='center'>
        {word}
        {pct && <br />}
        {pct}
      </Badge>
    </span>
  )
}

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


// rowName: a link row's name, "<source host> (<plugin>)": the host it reads from without its port,
// then what carries it, its plugin's short name (repl-mariadb- dropped) followed by the engine it
// writes into when that name does not say it (mariadb-cdc/InnoDB), "replication" for a native
// channel; the link (its index) stays in the title and the details. The back end names it so
// (monitor_row.go linkKind); an older back end's name ("<index> (<engine>)", "<index> from
// <host>:<port>") is read into the same form from the row's details. Any other row: its name.
const engineOfProduct = { mariadb: 'InnoDB', columnstore: 'ColumnStore', duckdb: 'DuckDB', s3: 'S3', postgresql: 'PostgreSQL', memcached: 'Memcached', valkey: 'Valkey', redis: 'Redis', manticore: 'Manticore', mysql: 'MySQL', clickhouse: 'ClickHouse' }
const engineNames = { innodb: 'InnoDB', columnstore: 'ColumnStore', duckdb: 'DuckDB', s3: 'S3', aria: 'Aria', 'aria-packed': 'Aria packed', myisam: 'MyISAM', rocksdb: 'RocksDB' }
const pluginOfProduct = { mariadb: 'mariadb-cdc', columnstore: 'mariadb-cdc', duckdb: 'mariadb-cdc', s3: 's3-cdc', postgresql: 'postgresql-cdc', memcached: 'memcached-cdc', valkey: 'valkey-cdc', redis: 'valkey-cdc', manticore: 'manticore-cdc', elasticsearch: 'elasticsearch-cdc', kafka: 'kafka-cdc', rabbitmq: 'rabbitmq-cdc', clickhouse: 'clickhouse-cdc' }
export const rowName = (row) => {
  if (row?.kind !== 'replication') return row?.name || ''
  const name = String(row.name || '')
  const d = row.details || {}
  const from = String(d.from || (name.includes(' from ') ? name.split(' from ')[1] : ''))
  const host = from.replace(/\s*\(.*\)$/, '').replace(/:\d+$/, '')
  if (!host || name.startsWith(`${host} (`)) return name
  const native = row.link !== undefined && !String(row.link).startsWith('cdc:')
  const product = row.flavor || row.product
  const short = native ? 'replication' : String(d.plugin || '').replace(/^repl-mariadb-/, '') || pluginOfProduct[product] || 'replication'
  const engine = engineNames[String(row.engine || '').toLowerCase()] || row.engine || engineOfProduct[product] || ''
  return `${host} (${short === 'mariadb-cdc' && engine ? `${short}/${engine}` : short})`
}
