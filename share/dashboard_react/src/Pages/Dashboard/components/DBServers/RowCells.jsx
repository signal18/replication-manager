import { Badge } from '@chakra-ui/react'
import ChildMark from './ChildMark'
import RepmanSignal from '../../../../components/Icons/RepmanSignal'
import DBFlavourIcon from '../../../../components/Icons/DBFlavourIcon'
import ServerStatus, { stateWordOf } from '../../../../components/ServerStatus'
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
    // a product-monitored app shows its role (MASTER: the master of its data) and its state as a
    // database does; its product's health is its app state and its WARN/ERR states, never a word
    <span title={row.ownRole ? `replica of this cluster master; in its own cluster: ${row.ownRole}` : row.title}>
      <ServerStatus state={stateWordOf(row.role, row.state)} suffix={rowSuffix(row)} isBlinking={true} />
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


// rowName: a row's name as the back end gives it (MonitorRow.name): a link row's is
// "<source host>/<link>" (sales_mcs_b4, a channel's name), what carries it being the row's logo and
// its details' Plugin line (monitor_row.go replicationRow); any other row's its object's.
export const rowName = (row) => row?.name || ''
