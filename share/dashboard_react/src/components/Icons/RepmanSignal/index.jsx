import React from 'react'
import { Box } from '@chakra-ui/react'
import { useTheme } from '../../../ThemeProvider'
import styles from './styles.module.scss'

// RepmanSignal: the signal waves of the replication-manager logo the GUI ships (the right part
// of /images/logo-no-text*.png, the database left out), after an engine logo: a link of a
// replication plugin, or a server of another cluster this master replicates towards.
// stopped: the link stopped (isLinkStopped, from the back end's states): red and blinking,
// title the state's text
function RepmanSignal({ height = 14, stopped = false, title = 'replication' }) {
  const { theme } = useTheme()
  const src = theme === 'light' ? '/images/logo-no-text.png' : '/images/logo-no-text-dark.png'
  const width = Math.round((height * 55) / 50) // the logo is 55x50
  return (
    <Box as='span' display='inline-block' position='relative' overflow='hidden' height={`${height}px`} width={`${Math.round(width * 0.36)}px`} verticalAlign='middle' title={title} className={stopped ? styles.stopped : undefined}>
      <img src={src} alt='' style={{ position: 'absolute', right: 0, top: 0, height: `${height}px`, width: `${width}px`, maxWidth: 'none' }} />
    </Box>
  )
}

export default RepmanSignal
