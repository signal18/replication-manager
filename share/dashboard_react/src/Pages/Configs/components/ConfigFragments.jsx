import React, { useMemo, useState } from 'react'
import { Badge, Box, Button, HStack, Text, Tooltip, VStack } from '@chakra-ui/react'
import { useDispatch, useSelector } from 'react-redux'
import { addTypeTag, dropTypeTag } from '../../../redux/configSlice'
import AddRemovePill from '../../../components/AddRemovePill'
import AccordionComponent from '../../../components/AccordionComponent'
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
//   type: the configurator type (db, proxy, clickhouse...): its module is the one catalogue read
//   (selectedCluster.configurator.modules[type]: { catalogue: [{name, category}], tags, claims }), its
//   add and drop the one route of every type (add-tag / drop-tag/{type}/{tag}, addTypeTag / dropTypeTag)

// the databases' long-standing order first, any other category after, alphabetically
const CATEGORY_ORDER = ['replication', 'log', 'engine', 'optimizer', 'disk', 'network', 'security', 'charset', 'memory', 'system']
const NOT_IN_CATALOGUE = 'not in the catalogue'
const rank = (c) => (c === NOT_IN_CATALOGUE ? 1000 : CATEGORY_ORDER.includes(c) ? CATEGORY_ORDER.indexOf(c) : 100)

// the grant that edits a type's fragments: the proxies' own, the databases' for every other type
const editGrant = (type) => (type === 'proxy' ? 'proxy-config-flag' : 'db-config-flag')

function ConfigFragments({ selectedCluster, user, type }) {
  const dispatch = useDispatch()
  const baseURL = useSelector((state) => state?.auth?.baseURL || '')
  const clusterName = selectedCluster?.name
  const module = selectedCluster?.configurator?.modules?.[type]
  const canEdit = !!user?.grants?.[editGrant(type)]
  const onAdd = (tag) => dispatch(addTypeTag({ clusterName, type, tag }))
  const onRemove = (tag) => dispatch(dropTypeTag({ clusterName, type, tag }))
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
    <Box className={styles.configTagContainer}>
    <Box className={styles.fragmentColumns}>
      {['available', 'used'].map((side) => (
        <AccordionComponent
          key={side}
          className={styles.accordion}
          headerClassName={styles.accordionHeader}
          allowToggle={false}
          heading={side === 'available' ? 'Available' : 'Used'}
          body={
            <VStack className={styles.fragmentCategories}>
              {categories.map((c) => box(c, side, side === 'available' ? availableIn(c) : usedIn(c)))}
            </VStack>
          }
        />
      ))}
    </Box>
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

// AppFragments: the fragments of every app configurator type of the cluster (any type but db and
// proxy, their own tabs; CONFIGURATOR_TYPES.md): per type its moduleset, where it came from and the
// accept of a new one, then its ConfigFragments
export function AppFragments({ selectedCluster, user }) {
  const modules = selectedCluster?.configurator?.modules || {}
  const types = useMemo(() => Object.keys(modules).filter((t) => t !== 'db' && t !== 'proxy').sort(), [modules])
  const canAccept = !!user?.grants?.['db-config-accept-compliance']
  const baseURL = useSelector((state) => state?.auth?.baseURL || '')
  const [accepting, setAccepting] = useState('')
  const accept = async (type) => {
    setAccepting(type)
    try {
      await configService.acceptCompliance(selectedCluster?.name, baseURL, type)
    } catch {
      // the alert (WARN0168) stays: the accept is asked again
    }
    setAccepting('')
  }
  if (types.length === 0) {
    return <Text>No app of this cluster declares a configurator type yet (its monitor mode gives it: php, clickhouse, manticore...).</Text>
  }
  return (
    <VStack align='stretch' spacing={4} width='100%' className={styles.configTagContainer}>
      {types.map((type) => {
        const m = modules[type] || {}
        return (
          <Box key={type} className={styles.fragmentCategory}>
            <HStack className={styles.fragmentCategoryTitle} spacing={3} wrap='wrap'>
              <Text fontWeight='bold'>{type}</Text>
              <Badge>{m.moduleset}</Badge>
              <Badge colorScheme={m.source === 'pull' ? 'green' : 'gray'}>{m.source || 'not loaded'}</Badge>
              {m.pendingCRC ? (
                <>
                  <Badge colorScheme='orange'>new moduleset waiting for its accept</Badge>
                  <Button size='xs' colorScheme='orange' isDisabled={!canAccept} isLoading={accepting === type} onClick={() => accept(type)}>
                    Accept
                  </Button>
                </>
              ) : null}
            </HStack>
            <ConfigFragments selectedCluster={selectedCluster} user={user} type={type} />
          </Box>
        )
      })}
    </VStack>
  )
}

export default ConfigFragments
