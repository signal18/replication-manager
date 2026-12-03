import React from 'react'
import { Tag } from '@chakra-ui/react'
import styles from './styles.module.scss'

// compact: a long text (SLAVE_ERROR-Idx) in a smaller font, on two lines when it must (where its
// text allows a break: ServerStatus only before the suffix), never cut
function TagPill({ size = 'sm', text, variant = 'solid', customColorScheme = '', colorScheme, isBlinking, onClick, compact = false }) {
  return (
    <Tag
      size={size}
      {...(compact ? { fontSize: '0.62rem', whiteSpace: 'normal', height: 'auto', py: '1px', lineHeight: '1.15' } : {})}
      variant={variant}
      colorScheme={!customColorScheme && colorScheme}
      {...(customColorScheme ? { bg: customColorScheme } : {})}
      onClick={onClick}
      cursor={onClick ? 'pointer' : undefined}
      className={`tagpill ${styles.tag}   ${isBlinking && styles.blinking}`}>
      {text}
    </Tag>
  )
}

export default TagPill
