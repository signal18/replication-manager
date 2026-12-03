import { Box } from '@chakra-ui/react'

// a row that replicates from this cluster's master through a link (a child cluster's master, a
// CDC link, a replication running into this cluster from its parent): shown right under the master
// with └→, in the table's first column (where a server's ⋮ menu is) and in the cards, no extra column.
// The mark takes the link's state, in the badges' colours: blue (MASTER's) while it runs, late
// included; red (FAILED's) when it is stopped, in error or its server failing.
const runningStates = ['Slave', 'SlaveLate', 'SlaveIdx', 'SlaveIdxLate']

function ChildMark({ row }) {
  if (!(row?.isExternal || row?.isLinkRow)) return null
  const running = runningStates.includes(row?.state)
  return (
    <Box
      as='span'
      color={running ? 'blue.500' : 'red.500'}
      title={`replicates from this cluster master (child cluster or CDC link): ${running ? 'running' : 'stopped or in error'}`}>
      └→
    </Box>
  )
}

export default ChildMark
