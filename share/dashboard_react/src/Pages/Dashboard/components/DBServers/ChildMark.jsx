// a row that replicates from this cluster's master through a link (a child cluster's master, a
// CDC link, a replication running into this cluster from its parent): shown right under the master
// with └→, in the table's Db column in the signal's slot after the logo, fitted to it, and in
// the cards. The mark takes the link's state, in the badges' colours from the theme: the blue of a
// badge (--info-secondary-color, Chakra blue.500) while it runs, late included; FAILED's red
// (--danger-primary-color) when it is stopped, in error or its server failing.
const runningStates = ['Slave', 'SlaveLate', 'SlaveIdx', 'SlaveIdxLate']

function ChildMark({ row, size }) {
  if (!(row?.isExternal || row?.isLinkRow)) return null
  const running = runningStates.includes(row?.state)
  return (
    <span
      style={{
        color: running ? 'var(--info-secondary-color)' : 'var(--danger-primary-color)',
        ...(size ? { fontSize: `${size}px`, lineHeight: '14px', letterSpacing: '-1px', whiteSpace: 'nowrap', verticalAlign: 'middle' } : {})
      }}
      title={`replicates from this cluster master (child cluster or CDC link): ${running ? 'running' : 'stopped or in error'}`}>
      └→
    </span>
  )
}

export default ChildMark
