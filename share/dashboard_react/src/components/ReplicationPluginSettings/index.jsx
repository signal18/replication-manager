import React, { useEffect, useState } from 'react'
import { Badge, HStack, Text, VStack } from '@chakra-ui/react'
import PluginSettingsForm from '../PluginSettingsForm'
import { clusterService } from '../../services/clusterService'

// The settings of every replication plugin of the cluster whose manifest declares some
// (REPLICATION_INTERFACE.md "Settings: per plugin"): one form per plugin, built from its
// manifest, stored by replication-manager without knowing what they mean and handed to the
// plugin. cluster-settings grant; a secret also needs global-settings.
function ReplicationPluginSettings({ clusterName, user }) {
  const [list, setList] = useState(null)
  const [error, setError] = useState('')
  const load = () =>
    clusterService
      .getReplicationPluginSettings(clusterName)
      .then(({ data }) => { setList(data); setError('') })
      .catch((err) => setError(String(err?.response?.data || err?.message || 'Request failed')))
  useEffect(() => { if (clusterName) load() }, [clusterName])

  const canEdit = user?.grants?.['cluster-settings'] !== false && !list?.pinned
  if (error) return <Text fontSize='sm' color='red.400'>{error}</Text>
  if (!list) return null
  return (
    <VStack align='stretch' spacing={4}>
      {list.plugins.length === 0 && <Text fontSize='sm'>No replication plugin of this cluster declares a setting.</Text>}
      {list.plugins.map((p) => (
        <VStack key={p.name} align='stretch' spacing={1}>
          <HStack>
            <Text fontWeight='bold' fontSize='sm'>{p.label || p.name}</Text>
            <Badge>{p.name}</Badge>
          </HStack>
          <PluginSettingsForm name={p.name} settings={p.settings || []} entry={p.entry} canEdit={canEdit}
            save={(body) => clusterService.setReplicationPluginSettings(clusterName, p.name, body).then(load)} />
        </VStack>
      ))}
      {list.pinned && <Text fontSize='xs'>Set by a config file (repl-plugin): change them there.</Text>}
    </VStack>
  )
}

export default ReplicationPluginSettings
