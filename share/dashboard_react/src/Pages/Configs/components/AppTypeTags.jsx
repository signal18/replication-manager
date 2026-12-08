import { Badge, Box, Button, HStack, Text, Tooltip, VStack, Wrap, WrapItem } from '@chakra-ui/react'
import React, { useMemo, useState } from 'react'
import { useDispatch, useSelector } from 'react-redux'
import { configService } from '../../../services/configService'
import { addTypeTag, dropTypeTag } from '../../../redux/configSlice'

// The tags of the app configurator types the cluster has (CONFIGURATOR_TYPES.md): one block per type
// other than db and proxy (their own pages), the catalogue of its moduleset as pills, the tags in force
// highlighted with the consumers that claim them (an analytic index). A click adds or drops the tag
// for the user (settings/actions/add-tag|drop-tag/{type}/{tag}); a tag claimed by an index cannot be
// dropped, a tag excluding one held by an index is refused (WARN0382).
function AppTypeTags({ selectedCluster, user }) {
  const dispatch = useDispatch()
  const modules = selectedCluster?.configurator?.modules || {}
  const types = useMemo(() => Object.keys(modules).filter((t) => t !== 'db' && t !== 'proxy').sort(), [modules])
  const canEdit = !!user?.grants?.['db-config-flag']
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
    <VStack align='stretch' spacing={4} width='100%'>
      {types.map((type) => {
        const m = modules[type] || {}
        const inForce = m.tags || []
        const claims = m.claims || {}
        const names = Array.from(new Set([...(m.catalogue || []).map((t) => t.name), ...inForce])).sort()
        return (
          <Box key={type} borderWidth='1px' borderRadius='md' p={3}>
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
            {names.length === 0 ? (
              <Text fontSize='sm'>No tag in this moduleset.</Text>
            ) : (
              <Wrap>
                {names.map((name) => {
                  const on = inForce.includes(name)
                  const by = (claims[name] || []).filter((c) => c !== 'user')
                  return (
                    <WrapItem key={name}>
                      <Tooltip label={by.length > 0 ? `claimed by ${by.join(', ')}` : on ? 'in force (user)' : 'not in force'}>
                        <Button
                          size='xs'
                          colorScheme={on ? 'blue' : 'gray'}
                          variant={on ? 'solid' : 'outline'}
                          isDisabled={!canEdit || (on && by.length > 0)}
                          onClick={() =>
                            dispatch(
                              on
                                ? dropTypeTag({ clusterName: selectedCluster?.name, type, tag: name })
                                : addTypeTag({ clusterName: selectedCluster?.name, type, tag: name })
                            )
                          }>
                          {name}
                          {by.length > 0 ? ' *' : ''}
                        </Button>
                      </Tooltip>
                    </WrapItem>
                  )
                })}
              </Wrap>
            )}
          </Box>
        )
      })}
    </VStack>
  )
}

export default AppTypeTags
