import { Badge, Box, Button, HStack, Text, Tooltip, VStack } from '@chakra-ui/react'
import React, { useMemo, useState } from 'react'
import { useDispatch, useSelector } from 'react-redux'
import { configService } from '../../../services/configService'
import { addTypeTag, dropTypeTag } from '../../../redux/configSlice'
import AddRemovePill from '../../../components/AddRemovePill'
import ConfirmModal from '../../../components/Modals/ConfirmModal'
import TagContentModal from '../../../components/Modals/TagContentModal'
import styles from '../styles.module.scss'

// The tags of the app configurator types the cluster has (CONFIGURATOR_TYPES.md): one block per type
// other than db and proxy (their own pages), shown as the database fragments are (DBConfigs): the tags in
// force as "-" pills, the others as "+" pills grouped by family (the middle part of the filterset:
// manticore.storage.columnar is storage), each confirmed, each with its content (the files it writes).
// A tag claimed by a consumer (an analytic index, a monitor) cannot be dropped and says who claims it; a
// tag excluding one held by an index is refused (WARN0382).
function AppTypeTags({ selectedCluster, user }) {
  const dispatch = useDispatch()
  const modules = selectedCluster?.configurator?.modules || {}
  const types = useMemo(() => Object.keys(modules).filter((t) => t !== 'db' && t !== 'proxy').sort(), [modules])
  const canEdit = !!user?.grants?.['db-config-flag']
  const canAccept = !!user?.grants?.['db-config-accept-compliance']
  const baseURL = useSelector((state) => state?.auth?.baseURL || '')
  const [accepting, setAccepting] = useState('')
  const [isConfirmModalOpen, setIsConfirmModalOpen] = useState(false)
  const [confirmTitle, setConfirmTitle] = useState('')
  const [confirmHandler, setConfirmHandler] = useState(null)
  const [tagContentModal, setTagContentModal] = useState({ open: false, tagName: '', data: null })
  const clusterName = selectedCluster?.name

  const accept = async (type) => {
    setAccepting(type)
    try {
      await configService.acceptCompliance(clusterName, baseURL, type)
    } catch {
      // the alert (WARN0168) stays: the accept is asked again
    }
    setAccepting('')
  }
  const confirm = (title, run) => {
    setConfirmTitle(title)
    setIsConfirmModalOpen(true)
    setConfirmHandler(() => run)
  }
  const closeConfirmModal = () => {
    setIsConfirmModalOpen(false)
    setConfirmTitle('')
    setConfirmHandler(null)
  }
  const viewContent = (type) => async (tagName) => {
    try {
      const { data } = await configService.getTagContent(clusterName, tagName, baseURL, type)
      setTagContentModal({ open: true, tagName: `${type} ${tagName}`, data })
    } catch {
      setTagContentModal({ open: true, tagName: `${type} ${tagName}`, data: null })
    }
  }

  if (types.length === 0) {
    return <Text>No app of this cluster declares a configurator type yet (its monitor mode gives it: php, clickhouse, manticore...).</Text>
  }
  return (
    <VStack align='stretch' spacing={4} width='100%'>
      {types.map((type) => {
        const m = modules[type] || {}
        const inForce = [...(m.tags || [])].sort()
        const claims = m.claims || {}
        const catalogue = m.catalogue || []
        const familyOf = (name) => catalogue.find((t) => t.name === name)?.category || ''
        // the tags not in force, by family (the db categories' layout)
        const families = {}
        catalogue
          .filter((t) => !inForce.includes(t.name))
          .forEach((t) => {
            const f = t.category || 'other'
            families[f] = [...(families[f] || []), t.name]
          })
        const familyNames = Object.keys(families).sort()
        const onView = viewContent(type)
        return (
          <Box key={type} borderWidth='1px' borderRadius='md' p={3} className={styles.configTagContainer}>
            <HStack spacing={3} mb={2} wrap='wrap'>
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
            {catalogue.length === 0 && inForce.length === 0 ? (
              <Text fontSize='sm'>No tag in this moduleset.</Text>
            ) : (
              <VStack className={styles.fragmentCategories}>
                {inForce.length > 0 && (
                  <Box className={styles.fragmentCategory}>
                    <Box as='h5' className={styles.fragmentCategoryTitle}>in force</Box>
                    <HStack className={styles.tags}>
                      {inForce.map((name) => {
                        const by = (claims[name] || []).filter((c) => c !== 'user')
                        return (
                          <Tooltip key={name} label={by.length > 0 ? `claimed by ${by.join(', ')}` : 'in force (user)'}>
                            <Box>
                              <AddRemovePill
                                text={name}
                                used={true}
                                category={familyOf(name)}
                                isDisabled={!canEdit || by.length > 0}
                                onViewContent={onView}
                                onRemove={(title) =>
                                  confirm(title, () => dispatch(dropTypeTag({ clusterName, type, tag: name })))
                                }
                              />
                            </Box>
                          </Tooltip>
                        )
                      })}
                    </HStack>
                  </Box>
                )}
                {familyNames.map((family) => (
                  <Box key={family} className={styles.fragmentCategory}>
                    <Box as='h5' className={styles.fragmentCategoryTitle}>{family}</Box>
                    <HStack className={styles.tags}>
                      {families[family].map((name) => (
                        <AddRemovePill
                          key={name}
                          text={name}
                          isDisabled={!canEdit}
                          onViewContent={onView}
                          onAdd={(title) => confirm(title, () => dispatch(addTypeTag({ clusterName, type, tag: name })))}
                        />
                      ))}
                    </HStack>
                  </Box>
                ))}
              </VStack>
            )}
          </Box>
        )
      })}
      {isConfirmModalOpen && (
        <ConfirmModal
          isOpen={isConfirmModalOpen}
          closeModal={closeConfirmModal}
          title={confirmTitle}
          onConfirmClick={() => {
            confirmHandler()
            closeConfirmModal()
          }}
        />
      )}
      <TagContentModal
        isOpen={tagContentModal.open}
        closeModal={() => setTagContentModal({ open: false, tagName: '', data: null })}
        tagName={tagContentModal.tagName}
        data={tagContentModal.data}
      />
    </VStack>
  )
}

export default AppTypeTags
