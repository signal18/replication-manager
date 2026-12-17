import React from 'react'
import { Badge, HStack, Text, VStack } from '@chakra-ui/react'
import PluginSettingsForm from '../PluginSettingsForm'
import { clusterService } from '../../services/clusterService'

// The settings of an external snapshot plugin (#2456), as its manifest declares them
// (PluginSettingsForm). Setting them needs the global-settings grant: they point a program on the
// replication-manager host at a storage system and hand it a credential.
function SnapshotPluginSettings({ clusterName, plugin, canEdit, onChanged }) {
  if (!plugin) return null
  const save = (body) =>
    clusterService.setVolumeSnapshotPluginSettings(clusterName, plugin.name, body).then(() => onChanged && onChanged())
  return (
    <VStack align='stretch' spacing={2}>
      <HStack wrap='wrap'>
        {plugin.tier === 'enterprise' && <Badge colorScheme='purple'>enterprise</Badge>}
        {!plugin.allowed && <Badge colorScheme='red'>needs an enterprise plan</Badge>}
        {plugin.tested === false && <Badge colorScheme='orange'>untested on a real storage system</Badge>}
      </HStack>
      <PluginSettingsForm name={plugin.name} settings={plugin.settings || []} entry={plugin.entry} canEdit={canEdit} save={save} />
      {!canEdit && <Text fontSize='xs'>Changed by the instance admin (global-settings).</Text>}
    </VStack>
  )
}

export default SnapshotPluginSettings
