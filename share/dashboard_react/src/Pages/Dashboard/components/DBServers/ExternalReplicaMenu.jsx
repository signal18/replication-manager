import React, { useState } from 'react'
import { useDispatch } from 'react-redux'
import { Box, Code } from '@chakra-ui/react'
import MenuOptions from '../../../../components/MenuOptions'
import ConfirmModal from '../../../../components/Modals/ConfirmModal'
import CommonModal from '../../../../components/Modals/CommonModal'
import { startSlave, stopSlave } from '../../../../redux/clusterSlice'
import { switchSetting } from '../../../../redux/settingsSlice'
import { clusterService } from '../../../../services/clusterService'

// The minimal replication menu of an external replica (#2473), on the server menu's component,
// with existing routes and their rights only, never removing a link (T27):
//   - a child master of this replication-manager: stop or start its channel from this cluster
//     (its cluster's stop-slave / start-slave, with the rights on that cluster);
//   - this cluster's own S3 publish: stop or start the publish (replication-plugin-publish-enabled);
//   - a subscriber on another replication-manager: open its instance, no remote action;
//   - every one: its status.
function ExternalReplicaMenu({ e, clusterName, publishEnabled, user, from = 'gridView' }) {
  const dispatch = useDispatch()
  const [confirm, setConfirm] = useState(null)
  const [status, setStatus] = useState(null)
  const g = user?.grants || {}
  const localChild = !!e.serverId && !!e.cluster && !e.remote
  const ownPublish = !e.server && !!e.destination
  const remote = !!e.remote

  const showStatus = async () => {
    let body = { ...e }
    if (e.transport === 's3') {
      try {
        const { data } = await clusterService.getReplicationPluginStream(clusterName)
        body = { replica: e, stream: data }
      } catch (err) {
        body = { replica: e, stream: String(err?.message || err) }
      }
    }
    setStatus(JSON.stringify(body, null, 2))
  }

  const options = [
    ...(localChild
      ? [
          { name: 'Stop Replication', isDisabled: g['db-replication'] == false, onClick: () => setConfirm({ title: `Stop the replication of ${e.server} (${e.cluster}) from this cluster? The link is kept, stopped.`, run: () => dispatch(stopSlave({ clusterName: e.cluster, serverId: e.serverId })) }) },
          { name: 'Start Replication', isDisabled: g['db-replication'] == false, onClick: () => setConfirm({ title: `Start the replication of ${e.server} (${e.cluster}) from this cluster?`, run: () => dispatch(startSlave({ clusterName: e.cluster, serverId: e.serverId })) }) }
        ]
      : []),
    ...(ownPublish
      ? [
          {
            name: publishEnabled ? 'Stop Publish' : 'Start Publish',
            isDisabled: g['cluster-settings'] == false,
            onClick: () => setConfirm({ title: publishEnabled ? 'Stop the S3 publish? Its position and the bucket are kept.' : 'Start the S3 publish?', run: () => dispatch(switchSetting({ clusterName, setting: 'replication-plugin-publish-enabled' })) })
          }
        ]
      : []),
    ...(remote && e.link ? [{ name: `Open on ${e.link.replace(/^https?:\/\//, '')}`, onClick: () => window.open(e.link, '_blank', 'noopener') }] : []),
    { name: 'Show Status', onClick: showStatus }
  ]

  return (
    <>
      <MenuOptions placement={from === 'tableView' ? 'right-end' : 'left-end'} options={options} />
      {confirm && (
        <ConfirmModal
          isOpen={!!confirm}
          closeModal={() => setConfirm(null)}
          title={confirm.title}
          onConfirmClick={() => {
            confirm.run()
            setConfirm(null)
          }}
        />
      )}
      {status && (
        <CommonModal
          isOpen={!!status}
          closeModal={() => setStatus(null)}
          title={`Status of ${e.server || e.destination}`}
          body={
            <Box maxH='60vh' overflow='auto'>
              <Code whiteSpace='pre' display='block' fontSize='xs'>{status}</Code>
            </Box>
          }
          size='xl'
        />
      )}
    </>
  )
}

export default ExternalReplicaMenu
