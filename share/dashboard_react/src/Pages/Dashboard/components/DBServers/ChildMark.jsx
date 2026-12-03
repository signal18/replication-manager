import { TbCornerDownRight } from 'react-icons/tb'
import { statusColor } from '../../../../components/ServerStatus'

// The mark of a row hanging from another (its parentId: a link into a server or an app, a child's
// master or a CDC link under this cluster's master): a corner-down-right arrow, in the Db column's
// signal slot after the logo, at the signal's size, and in the cards. Its colour is its state's
// (statusColor): blue while it runs, red when it is stopped, in error or failing.
function ChildMark({ row, size = 14 }) {
  if (!row?.parentId) return null
  // a link its operator stopped: a stopped replica (SLAVE), its arrow red with the reason
  const stopped = !!row.signalStopped
  const color = stopped ? statusColor('SlaveErr') : statusColor(row.state)
  const running = !stopped && color.includes('blue')
  return (
    <span style={{ display: 'inline-flex', verticalAlign: 'middle' }} title={stopped ? row.signalStopped : `under ${row.parentId}: ${running ? 'running' : 'stopped or in error'}`}>
      <TbCornerDownRight size={size} color={color} strokeWidth={3} />
    </span>
  )
}

export default ChildMark
