import { Badge, Box, Button, HStack, Text, VStack } from '@chakra-ui/react'
import React, { useMemo, useState } from 'react'
import { useDispatch, useSelector } from 'react-redux'
import { configService } from '../../../services/configService'
import { addTypeTag, dropTypeTag } from '../../../redux/configSlice'
import ConfigFragments from './ConfigFragments'
import styles from '../styles.module.scss'

// The tags of the app configurator types the cluster has (CONFIGURATOR_TYPES.md): one block per type
// other than db and proxy (their own pages), its moduleset and its accept, then its fragments as the
// databases' and proxies' are (ConfigFragments: Available and Used side by side, by category). A tag
// excluding one held by an index is refused (WARN0382).
function AppTypeTags({ selectedCluster, user }) {
  const dispatch = useDispatch()
  const modules = selectedCluster?.configurator?.modules || {}
  const types = useMemo(() => Object.keys(modules).filter((t) => t !== 'db' && t !== 'proxy').sort(), [modules])
  const canEdit = !!user?.grants?.['db-config-flag']
  const canAccept = !!user?.grants?.['db-config-accept-compliance']
  const baseURL = useSelector((state) => state?.auth?.baseURL || '')
  const [accepting, setAccepting] = useState('')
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
  if (types.length === 0) {
    return <Text>No app of this cluster declares a configurator type yet (its monitor mode gives it: php, clickhouse, manticore...).</Text>
  }
  return (
    <VStack align='stretch' spacing={4} width='100%'>
      {types.map((type) => {
        const m = modules[type] || {}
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
            <ConfigFragments
              clusterName={clusterName}
              type={type}
              module={m}
              canEdit={canEdit}
              onAdd={(tag) => dispatch(addTypeTag({ clusterName, type, tag }))}
              onRemove={(tag) => dispatch(dropTypeTag({ clusterName, type, tag }))}
            />
          </Box>
        )
      })}
    </VStack>
  )
}

export default AppTypeTags
