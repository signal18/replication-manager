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
//   - a subscriber on another replication-manager (a CDC link, linkId): open its instance, and start,
//     stop or reset its reader there, sent to that replication-manager as the user's own Cloud18
//     identity: its ACL decides (api_cdc_link.go);
//   - every one: its status.
// siblings: on a link row of a child (a replication into this cluster, parentLinkRows), the names of
// every link of that server from its parent: stop-slave and start-slave act on all of them (no
// endpoint acts on one link alone), and the confirmation says so.
function ExternalReplicaMenu({ e, clusterName, publishEnabled, user, linkId = '', siblings = [], from = 'gridView' }) {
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

  const all = siblings.length > 1 ? ` This stops every link of ${e.server} from its parent (${siblings.join(', ')}): no action stops one link alone.` : ''
  const allStart = siblings.length > 1 ? ` This starts every link of ${e.server} from its parent (${siblings.join(', ')}).` : ''
  const options = [
    ...(localChild
      ? [
          { name: 'Stop Replication', isDisabled: g['db-replication'] == false, onClick: () => setConfirm({ title: `Stop the replication of ${e.server} (${e.cluster}) from this cluster? The link is kept, stopped.${all}`, run: () => dispatch(stopSlave({ clusterName: e.cluster, serverId: e.serverId })) }) },
          { name: 'Start Replication', isDisabled: g['db-replication'] == false, onClick: () => setConfirm({ title: `Start the replication of ${e.server} (${e.cluster}) from this cluster?${allStart}`, run: () => dispatch(startSlave({ clusterName: e.cluster, serverId: e.serverId })) }) }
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
    ...(remote && linkId
      ? [
          ['start', 'Start Remote Reader', `Start the reader of ${e.destination || e.server} on its replication-manager, as your Cloud18 identity?`],
          ['stop', 'Stop Remote Reader', `Stop the reader of ${e.destination || e.server} on its replication-manager, as your Cloud18 identity? Its position is kept.`],
          ['reset-stream', 'Restart Stream From Zero', `Restart the stream of ${e.destination || e.server} from zero, asked on its replication-manager as your Cloud18 identity? A new initial load follows.`]
        ].map(([action, name, title]) => ({
          name,
          isDisabled: g['db-replication'] == false,
          onClick: () =>
            setConfirm({
              title,
              run: async () => {
                try {
                  const { data } = await clusterService.cdcLinkAction(clusterName, linkId, action)
                  setStatus(JSON.stringify(data, null, 2))
                } catch (err) {
                  setStatus(String(err?.response?.data || err?.message || err))
                }
              }
            })
        }))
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
