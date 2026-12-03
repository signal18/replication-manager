import React from 'react'
import { GrMysql } from 'react-icons/gr'
import { SiAmazons3, SiDuckdb, SiMariadbfoundation, SiPostgresql, SiRedis } from 'react-icons/si'
import RMIconButton from '../../RMIconButton'
import { MemcachedMark, ValkeyMark } from '../ProductMarks'
import styles from './styles.module.scss'
import { useTheme } from '../../../ThemeProvider'

// The one map from a product or flavor (a monitored object's, a link's destination engine; any
// case) to its official mark and its name. The flavor is looked up first (valkey before its redis
// product). ColumnStore, MariaDB's column engine, has no mark of its own: MariaDB's. Manticore has
// no official SVG mark (its project ships a PNG only): none.
const productMarks = {
  mariadb: [SiMariadbfoundation, 'MariaDB'],
  columnstore: [SiMariadbfoundation, 'MariaDB ColumnStore'],
  mysql: [GrMysql, 'MySQL'],
  postgresql: [SiPostgresql, 'PostgreSQL'],
  redis: [SiRedis, 'Redis'],
  valkey: [ValkeyMark, 'Valkey'],
  memcached: [MemcachedMark, 'Memcached'],
  duckdb: [SiDuckdb, 'DuckDB'],
  s3: [SiAmazons3, 'S3']
}

export const productMark = (product, flavor) =>
  productMarks[String(flavor || '').toLowerCase()] || productMarks[String(product || '').toLowerCase()] || null

function DBFlavourIcon({ dbFlavor, product, isBlocking, from }) {
  const { theme } = useTheme()
  const mark = productMark(product, dbFlavor)
  if (!mark) return null
  const [icon, name] = mark
  return (
    <RMIconButton
      icon={icon}
      className={`${styles.dbFlavor} ${isBlocking || from === 'gridView' || theme === 'dark' ? styles.whiteIcon : styles.primaryIcon}`}
      tooltip={name}
    />
  )
}

export default DBFlavourIcon
