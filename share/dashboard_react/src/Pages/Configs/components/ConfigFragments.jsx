import React, { useState } from 'react'
import { Box, HStack, Text, Tooltip } from '@chakra-ui/react'
import { useSelector } from 'react-redux'
import AddRemovePill from '../../../components/AddRemovePill'
import ConfirmModal from '../../../components/Modals/ConfirmModal'
import TagContentModal from '../../../components/Modals/TagContentModal'
import { configService } from '../../../services/configService'
import styles from '../styles.module.scss'

// The config fragments (configurator tags) of one configurator type, the same for the databases, the
// proxies and each app type: two columns, Available on the left, Used on the right, the same category
// boxes in the same order on both sides. A fragment's category is its catalogue's (the middle part of
// its collector filterset: mariadb.engine.s3 is engine), shown as is, never re-labelled; a used
// fragment the catalogue no longer lists is in a box of its own. "+" adds, "−" drops (each confirmed),
// the eye shows the files a fragment writes. A fragment claimed by a consumer (an analytic index, a
// monitor) cannot be dropped and says who claims it.
//
//   type: the configurator type (db, proxy, clickhouse...), for the content of a fragment
//   module: selectedCluster.configurator.modules[type] ({ catalogue: [{name, category}], tags, claims })

// the databases' long-standing order first, any other category after, alphabetically
const CATEGORY_ORDER = ['replication', 'log', 'engine', 'optimizer', 'disk', 'network', 'security', 'charset', 'memory', 'system']
const NOT_IN_CATALOGUE = 'not in the catalogue'
const rank = (c) => (c === NOT_IN_CATALOGUE ? 1000 : CATEGORY_ORDER.includes(c) ? CATEGORY_ORDER.indexOf(c) : 100)

function ConfigFragments({ clusterName, type, module, canEdit, onAdd, onRemove }) {
  const baseURL = useSelector((state) => state?.auth?.baseURL || '')
  const [confirm, setConfirm] = useState(null)
  const [content, setContent] = useState({ open: false, tagName: '', data: null })
  const catalogue = module?.catalogue || []
  const used = module?.tags || []
  const claims = module?.claims || {}

  const categoryOf = {}
  catalogue.forEach((t) => {
    categoryOf[t.name] = t.category || 'other'
  })
  const categories = [...new Set([...catalogue.map((t) => categoryOf[t.name]), ...used.map((n) => categoryOf[n] || NOT_IN_CATALOGUE)])].sort(
    (a, b) => rank(a) - rank(b) || a.localeCompare(b)
  )
  const availableIn = (c) => catalogue.filter((t) => categoryOf[t.name] === c && !used.includes(t.name)).map((t) => t.name)
  const usedIn = (c) => used.filter((n) => (categoryOf[n] || NOT_IN_CATALOGUE) === c).sort()

  const view = async (tagName) => {
    try {
      const { data } = await configService.getTagContent(clusterName, tagName, baseURL, type)
      setContent({ open: true, tagName, data })
    } catch {
      setContent({ open: true, tagName, data: null })
    }
  }

  if (categories.length === 0) {
    return <Text fontSize='sm'>No config fragment in this moduleset.</Text>
  }
  const box = (c, side, names) => (
    <Box key={`${side}-${c}`} className={styles.fragmentCategory}>
      <Box as='h5' className={styles.fragmentCategoryTitle}>
        {c}
        <span className={styles.fragmentSide}> — {side}</span>
      </Box>
      <HStack className={styles.tags}>
        {names.length === 0 ? (
          <Text fontSize='sm'>-</Text>
        ) : side === 'available' ? (
          names.map((name) => (
            <AddRemovePill
              key={name}
              text={name}
              isDisabled={!canEdit}
              onViewContent={view}
              onAdd={(title) => setConfirm({ title, run: () => onAdd(name) })}
            />
          ))
        ) : (
          names.map((name) => {
            const by = (claims[name] || []).filter((x) => x !== 'user')
            const pill = (
              <AddRemovePill
                text={name}
                used={true}
                isDisabled={!canEdit || by.length > 0}
                onViewContent={view}
                onRemove={(title) => setConfirm({ title, run: () => onRemove(name) })}
              />
            )
            return by.length > 0 ? (
              <Tooltip key={name} label={`claimed by ${by.join(', ')}`}>
                <Box>{pill}</Box>
              </Tooltip>
            ) : (
              <Box key={name}>{pill}</Box>
            )
          })
        )}
      </HStack>
    </Box>
  )
  return (
    <Box className={styles.fragmentColumns}>
      <Box as='h4' className={styles.fragmentColumnTitle}>Available</Box>
      <Box as='h4' className={styles.fragmentColumnTitle}>Used</Box>
      {categories.map((c) => (
        <React.Fragment key={c}>
          {box(c, 'available', availableIn(c))}
          {box(c, 'used', usedIn(c))}
        </React.Fragment>
      ))}
      {confirm && (
        <ConfirmModal
          isOpen={true}
          closeModal={() => setConfirm(null)}
          title={confirm.title}
          onConfirmClick={() => {
            confirm.run()
            setConfirm(null)
          }}
        />
      )}
      <TagContentModal
        isOpen={content.open}
        closeModal={() => setContent({ open: false, tagName: '', data: null })}
        tagName={content.tagName}
        data={content.data}
      />
    </Box>
  )
}

export default ConfigFragments
