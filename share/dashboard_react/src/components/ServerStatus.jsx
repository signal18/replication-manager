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

// A row of the servers table (MONITOR_PLUGIN.md, the row of a monitored object) carries its role
// and its state apart; stateWordOf joins them back into the words the badges show (Master, Slave,
// SlaveLate, SlaveErr, Relay..., Failed, Suspect, Maintenance), the back end's rowRoleState reversed.
const stateEndings = { running: '', late: 'Late', error: 'Err' }
const stateWords = { failed: 'Failed', suspect: 'Suspect', maintenance: 'Maintenance' }
export function stateWordOf(role, state) {
  return stateWords[state] || `${role || ''}${stateEndings[state] ?? ''}`
}

// statusColor: the colour of a row's state (its row state: running, late, error, failed...) beside
// its badge, the └→ of a row hanging from another: MASTER's blue while it runs (late included),
// FAILED's red otherwise (stopped, in error, failed, suspect).
export function statusColor(state) {
  return state === 'running' || state === 'late' ? 'var(--chakra-colors-blue-500)' : 'var(--chakra-colors-red-500)'
}

// badgeWord: the word a badge shows for a state (SLAVE_ERROR for SlaveErr)
export const badgeWord = (state) => (state ? getStatus(state).stateValue : '')

// badgeScheme: the colour scheme a badge takes for a state (SlaveLate's for a link reloading)
export const badgeScheme = (state) => (state ? getStatus(state).colorScheme : 'gray')

// suffix: a row's role suffix (VMaster, Idx, Cdc), in the form of -VMaster
function ServerStatus({ state, isVirtualMaster, suffix = '', isBlinking = false }) {
  const { stateValue, colorScheme } = state ? getStatus(state) : { stateValue: '', colorScheme: 'gray' }
  const isVirtual = `${isVirtualMaster ? '-VMaster' : ''}${suffix ? `-${suffix}` : ''}`

  // the state and its suffix each kept whole, in one piece of text: a long badge breaks only before
  // the suffix (SLAVE_ERROR then -Idx, MASTER then -VMaster), never inside a word, in the badge's own
  // colour and size: class tagpill-text keeps them out of the global span text colour (_global.scss
  // spares [class*='tagpill']), so they inherit the badge's white
  const text = isVirtual ? (
    <span className='tagpill-text'>
      <span className='tagpill-text' style={{ whiteSpace: 'nowrap' }}>{stateValue}</span>
      <wbr />
      <span className='tagpill-text' style={{ whiteSpace: 'nowrap' }}>{isVirtual}</span>
    </span>
  ) : (
    stateValue
  )
  return (
    <TagPill
      colorScheme={colorScheme}
      text={text}
      isBlinking={isBlinking && (colorScheme === 'red' || colorScheme === 'orange' || colorScheme === 'yellow')}
    />
  )
}

export default ServerStatus
