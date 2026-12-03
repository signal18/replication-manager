import React from 'react'
import TagPill from './TagPill'

function getStatus(state) {
  switch (state) {
    case 'SlaveErr':
      return { stateValue: 'SLAVE_ERROR', colorScheme: 'orange' }
    case 'SlaveLate':
      return { stateValue: 'SLAVE_LATE', colorScheme: 'yellow' }
    case 'RelayErr':
      return { stateValue: 'RELAY_ERROR', colorScheme: 'orange' }
    case 'RelayLate':
      return { stateValue: 'RELAY_LATE', colorScheme: 'yellow' }
    case 'StandAlone':
      return { stateValue: 'STANDALONE', colorScheme: 'gray' }
    case 'Master':
      return { stateValue: state.toUpperCase(), colorScheme: 'blue' }
    case 'Slave':
      return { stateValue: state.toUpperCase(), colorScheme: 'gray' }
    case 'Relay':
      return { stateValue: state.toUpperCase(), colorScheme: 'gray' }
    case 'Suspect':
      return { stateValue: state.toUpperCase(), colorScheme: 'orange' }
    case 'Failed':
      return { stateValue: state.toUpperCase(), colorScheme: 'red' }
    case 'AppRunning':
      return { stateValue: state.toUpperCase(), colorScheme: 'blue' }
    case 'AppWarning':
      return { stateValue: state.toUpperCase(), colorScheme: 'orange' }
    default:
      return { stateValue: state.toUpperCase(), colorScheme: 'gray' }
  }
}

// The badge is a base state and a suffix, as MASTER-VMaster: a CDC index link of a child
// (cluster/replication.go replicationLinkState: SlaveIdx, SlaveIdxLate, SlaveIdxErr) reads as the slave
// state it is (SLAVE, SLAVE_LATE, SLAVE_ERROR) with -Idx; the one place that maps those constants.
const stateSuffixes = { SlaveIdx: ['Slave', '-Idx'], SlaveIdxLate: ['SlaveLate', '-Idx'], SlaveIdxErr: ['SlaveErr', '-Idx'] }

// statusColor: the colour of a row's state beside its badge (the └→ of a link row): the badges'
// own colours, from the same state table: running (a slave state, late included: SLAVE, SLAVE_LATE,
// their -Idx) in MASTER's blue, anything else (stopped, in error, failed, suspect) in FAILED's red.
// The badge itself shows SLAVE in gray and SLAVE_ERROR in orange; the mark only says up or down.
export function statusColor(state) {
  const [base] = stateSuffixes[state] || [state, '']
  return base === 'Slave' || base === 'SlaveLate' ? 'var(--chakra-colors-blue-500)' : 'var(--chakra-colors-red-500)'
}

// suffix: a caller's suffix in the same form (-Cdc for a CDC link to an app or another instance)
function ServerStatus({ state, isVirtualMaster, suffix = '', isBlinking = false }) {
  const [base, stateSuffix] = stateSuffixes[state] || [state, '']
  const { stateValue, colorScheme } = base ? getStatus(base) : { stateValue: '', colorScheme: 'gray' }
  const isVirtual = `${isVirtualMaster ? '-VMaster' : ''}${stateSuffix}${suffix}`

  return (
    <TagPill
      colorScheme={colorScheme}
      text={`${stateValue}${isVirtual}`}
      isBlinking={isBlinking && (colorScheme === 'red' || colorScheme === 'orange' || colorScheme === 'yellow')}
    />
  )
}

export default ServerStatus
