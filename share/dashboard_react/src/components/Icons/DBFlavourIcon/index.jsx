import React from 'react'
import { Box, Tooltip } from '@chakra-ui/react'
import { GrMysql } from 'react-icons/gr'
import { SiMariadbfoundation, SiPostgresql, SiRedis } from 'react-icons/si'
import RMIconButton from '../../RMIconButton'
import { manticoreMark, memcachedMark, valkeyMark } from '../ProductMarks'
import styles from './styles.module.scss'
import { useTheme } from '../../../ThemeProvider'

// The one map from a product or flavor (a monitored object's, any case) to its official mark and its
// name; the flavor is looked up first (valkey before its redis product). A link row carries the
// product of the server it writes into (where the data lands): an index into a MariaDB table is
// MariaDB's, whatever its engine (InnoDB, ColumnStore, DuckDB, S3 are MariaDB engines here). An
// icon (react-icons) takes the theme's colour like the MariaDB seal; an image (ProductMarks) keeps
// its own colours, at the seal's size.
const productMarks = {
  mariadb: { icon: SiMariadbfoundation, name: 'MariaDB' },
  innodb: { icon: SiMariadbfoundation, name: 'MariaDB' },
  columnstore: { icon: SiMariadbfoundation, name: 'MariaDB' },
  duckdb: { icon: SiMariadbfoundation, name: 'MariaDB' },
  s3: { icon: SiMariadbfoundation, name: 'MariaDB' },
  mysql: { icon: GrMysql, name: 'MySQL' },
  postgresql: { icon: SiPostgresql, name: 'PostgreSQL' },
  redis: { icon: SiRedis, name: 'Redis' },
  valkey: { image: valkeyMark, name: 'Valkey' },
  memcached: { image: memcachedMark, name: 'Memcached' },
  manticore: { image: manticoreMark, name: 'Manticore Search' }
}

export const productMark = (product, flavor) =>
  productMarks[String(flavor || '').toLowerCase()] || productMarks[String(product || '').toLowerCase()] || null

function DBFlavourIcon({ dbFlavor, product, isBlocking, from }) {
  const { theme } = useTheme()
  const mark = productMark(product, dbFlavor)
  if (!mark) return null
  if (mark.image) {
    return (
      <Tooltip label={mark.name}>
        <Box as='span' display='inline-flex' alignItems='center' justifyContent='center' width='32px' height='32px' flexShrink={0}>
          <img src={mark.image} alt={mark.name} style={{ width: 24, height: 24, objectFit: 'contain' }} />
        </Box>
      </Tooltip>
    )
  }
  return (
    <RMIconButton
      icon={mark.icon}
      className={`${styles.dbFlavor} ${isBlocking || from === 'gridView' || theme === 'dark' ? styles.whiteIcon : styles.primaryIcon}`}
      tooltip={mark.name}
    />
  )
}

export default DBFlavourIcon
