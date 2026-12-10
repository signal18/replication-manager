import React from 'react'
import { Box, Tooltip } from '@chakra-ui/react'
import { GrMysql } from 'react-icons/gr'
import { SiApachekafka, SiClickhouse, SiElasticsearch, SiMariadbfoundation, SiPostgresql, SiRabbitmq, SiRedis } from 'react-icons/si'
import RMIconButton from '../../RMIconButton'
import { manticoreMark, memcachedMark, rustfsMark, valkeyMark } from '../ProductMarks'
import styles from './styles.module.scss'
import { useTheme } from '../../../ThemeProvider'

// The one map from a product or flavor (a monitored object's, any case) to its mark and its name;
// the flavor is looked up first (valkey before its redis product). A link row carries the product of
// the server it writes into (where the data lands): an index into a MariaDB table is MariaDB's,
// whatever its engine (InnoDB, ColumnStore, DuckDB, S3 are MariaDB engines here).
// Every mark takes one style: a monochrome mark, solid, in productMarkColor (the theme's colour of
// the ⋮ menu buttons, --secondary-color: blue-500 #3182CE in the light theme), white where the seal
// always was white (dark theme, a card's header, a blocking state), in the seal's 32 px box. An image
// mark is drawn at 24 px (Memcached's full-square M at 22 px), centred, so it weighs what the seal's
// glyph weighs (32 x 21 px, with air around it). An icon (react-icons) is filled with it; an image (ProductMarks) is used as
// a mask over it, so its shape only is kept, never its brand colours.
export const productMarkColor = 'var(--secondary-color)'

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
  memcached: { image: memcachedMark, name: 'Memcached', size: 22 },
  manticore: { image: manticoreMark, name: 'Manticore Search' },
  rustfs: { image: rustfsMark, name: 'RustFS' },
  // Simple Icons' marks (react-icons/si), filled at 24 px in the seal's box like the image marks
  elasticsearch: { icon: SiElasticsearch, name: 'Elasticsearch', size: 24 },
  kafka: { icon: SiApachekafka, name: 'Apache Kafka', size: 24 },
  rabbitmq: { icon: SiRabbitmq, name: 'RabbitMQ', size: 24 },
  clickhouse: { icon: SiClickhouse, name: 'ClickHouse', size: 24 }
}

export const productMark = (product, flavor) =>
  productMarks[String(flavor || '').toLowerCase()] || productMarks[String(product || '').toLowerCase()] || null

function DBFlavourIcon({ dbFlavor, product, isBlocking, from }) {
  const { theme } = useTheme()
  const mark = productMark(product, dbFlavor)
  if (!mark) return null
  const white = isBlocking || from === 'gridView' || theme === 'dark'
  if (mark.image) {
    // the mark drawn smaller than its 32 px box (mask-size), the box and the row unchanged
    const size = mark.size || 24
    const mask = { maskImage: `url("${mark.image}")`, WebkitMaskImage: `url("${mark.image}")`, maskSize: `${size}px ${size}px`, WebkitMaskSize: `${size}px ${size}px`, maskRepeat: 'no-repeat', WebkitMaskRepeat: 'no-repeat', maskPosition: 'center', WebkitMaskPosition: 'center' }
    return (
      <Tooltip label={mark.name}>
        <Box as='span' role='img' aria-label={mark.name} display='inline-flex' width='32px' height='32px' flexShrink={0}>
          <Box as='span' display='block' width='32px' height='32px' bg={white ? 'var(--white-color)' : productMarkColor} sx={mask} />
        </Box>
      </Tooltip>
    )
  }
  return (
    <RMIconButton
      icon={mark.icon}
      className={`${styles.dbFlavor} ${white ? styles.whiteIcon : styles.primaryIcon}`}
      style={{ '--product-mark-color': productMarkColor, ...(mark.size ? { '--product-mark-size': `${mark.size}px` } : {}) }}
      tooltip={mark.name}
    />
  )
}

export default DBFlavourIcon
