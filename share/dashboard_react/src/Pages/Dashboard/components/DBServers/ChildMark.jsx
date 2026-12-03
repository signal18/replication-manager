import { TbCornerDownRight } from 'react-icons/tb'
import { statusColor } from '../../../../components/ServerStatus'

// a row that replicates from this cluster's master through a link (a child cluster's master, a
// CDC link, a replication running into this cluster from its parent): shown right under the master
// with a corner-down-right arrow icon, in the table's Db column in the signal's slot after the logo
// (at the signal's size, 14 px), and in the cards. Its colour is its state's, by statusColor
// (ServerStatus, beside the badges' colours): blue while its link runs, red when it is stopped, in
// error or its server failing.
function ChildMark({ row, size = 14 }) {
  if (!(row?.isExternal || row?.isLinkRow)) return null
  const color = statusColor(row?.state)
  const running = color.includes('blue')
  return (
    <span
      style={{ display: 'inline-flex', verticalAlign: 'middle' }}
      title={`replicates from this cluster master (child cluster or CDC link): ${running ? 'running' : 'stopped or in error'}`}>
      <TbCornerDownRight size={size} color={color} strokeWidth={3} />
    </span>
  )
}

export default ChildMark
