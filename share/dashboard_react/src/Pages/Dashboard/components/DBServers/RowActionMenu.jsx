import React, { useState } from 'react'
import { useDispatch } from 'react-redux'
import { Box, Code } from '@chakra-ui/react'
import MenuOptions from '../../../../components/MenuOptions'
import ConfirmModal from '../../../../components/Modals/ConfirmModal'
import CommonModal from '../../../../components/Modals/CommonModal'
import { startSlave, stopSlave } from '../../../../redux/clusterSlice'
import { switchSetting } from '../../../../redux/settingsSlice'
import { clusterService } from '../../../../services/clusterService'
import { listOf } from './utils'
import { EditIndexModal } from '../../../Settings/AnalyticChildIndexes'

// The menu of a row that is not a server or an app (MONITOR_PLUGIN.md, the row of a monitored
// object): its entries are the row's `actions`, as the back end lists them, each one existing
// endpoint with its ACL rule; never one that removes a link (T27), each asked for confirmation:
//   - child-stop, child-start: a child cluster's master, its links from this cluster stopped or
//     started (its cluster's stop-slave / start-slave: every link of it from its parent, named);
//   - link-stop, link-start, link-skip-event, link-reset-positions: ONE link of the server it runs
//     into (replication-link-actions), by its name;
//   - index-reload: ONE index reloaded from its source (its table emptied and filled again);
//   - Edit Index (an index's row): its definition in the settings' form (EditIndexModal);
//   - cdc-start, cdc-stop, cdc-reset-stream, open-instance: a CDC link to another instance, on its
//     replication-manager, as the user's own Cloud18 identity (api_cdc_link.go);
//   - publish-switch: this cluster's S3 publish no one reads yet;
//   - status: the row as the back end describes it.
function RowActionMenu({ row, clusterName, user, publishEnabled = false, from = 'gridView', colorScheme }) {
  const dispatch = useDispatch()
  const [confirm, setConfirm] = useState(null)
  const [status, setStatus] = useState(null)
  const [editing, setEditing] = useState(false)
  const g = user?.grants || {}
  const e = row.external || {}
  const link = row.link || ''
  // the link as its confirmations name it: its index or channel (the row's name is its source's)
  const linkLabel = link.replace(/^cdc:(index-|feed-|publish-)?/, '') || 'default'
  const index = link.startsWith('cdc:index-') ? link.slice('cdc:index-'.length) : ''
  const siblings = listOf(row.siblings)
  const others = siblings.length > 1 ? ` This acts on every link of ${e.server || row.name} from its parent (${siblings.join(', ')}).` : ''

  const call = (run) => async () => {
    try {
      const { data } = await run()
      setStatus(typeof data === 'string' ? data : JSON.stringify(data, null, 2))
    } catch (err) {
      setStatus(String(err?.response?.data?.error || err?.response?.data || err?.message || err))
    }
  }
  const linkAction = (action) => call(() => clusterService.replicationLinkAction(clusterName, row.objectId, link, action))
  const cdcAction = (action) => call(() => clusterService.cdcLinkAction(clusterName, row.objectId, action))

  const entries = {
    'child-stop': { name: 'Stop Replication', grant: 'db-replication', title: `Stop the replication of ${e.server} (${e.cluster}) from this cluster? The link is kept, stopped.${others}`, run: () => dispatch(stopSlave({ clusterName: e.cluster, serverId: e.serverId })) },
    'child-start': { name: 'Start Replication', grant: 'db-replication', title: `Start the replication of ${e.server} (${e.cluster}) from this cluster?${others}`, run: () => dispatch(startSlave({ clusterName: e.cluster, serverId: e.serverId })) },
    'link-stop': { name: 'Stop Link', grant: 'db-replication', title: `Stop the link ${linkLabel} only? The link is kept, stopped; a state says so until it runs again.`, run: linkAction('stop') },
    'link-start': { name: 'Start Link', grant: 'db-replication', title: `Start the link ${linkLabel}?`, run: linkAction('start') },
    'link-skip-event': { name: 'Skip Event', grant: 'db-replication', title: `Skip the next event of the link ${linkLabel}? It is stopped, the event skipped, then started.`, run: linkAction('skip-event') },
    'link-reset-positions': { name: 'Reset Positions', grant: 'db-replication', title: `Reset the positions of the link ${linkLabel} (RESET SLAVE without ALL)? The link is kept and left stopped; a state says so until it runs again.`, run: linkAction('reset-positions') },
    'index-reload': { name: 'Reload Index', grant: 'cluster-replication', title: `Reload the index ${index} from its source? Its table is emptied and filled again; the link is kept, and a state says it is reloading.`, run: call(() => clusterService.reloadReplicationPluginIndex(clusterName, index)) },
    'cdc-start': { name: 'Start Remote Reader', grant: 'db-replication', title: `Start the reader of ${e.destination || e.server} on its replication-manager, as your Cloud18 identity?`, run: cdcAction('start') },
    'cdc-stop': { name: 'Stop Remote Reader', grant: 'db-replication', title: `Stop the reader of ${e.destination || e.server} on its replication-manager, as your Cloud18 identity? Its position is kept.`, run: cdcAction('stop') },
    'cdc-reset-stream': { name: 'Restart Stream From Zero', grant: 'db-replication', title: `Restart the stream of ${e.destination || e.server} from zero, asked on its replication-manager as your Cloud18 identity? A new initial load follows.`, run: cdcAction('reset-stream') },
    'publish-switch': { name: publishEnabled ? 'Stop Publish' : 'Start Publish', grant: 'cluster-settings', title: publishEnabled ? 'Stop the S3 publish? Its position and the bucket are kept.' : 'Start the S3 publish?', run: () => dispatch(switchSetting({ clusterName, setting: 'replication-plugin-publish-enabled' })) }
  }

  const options = listOf(row.actions)
    .map((a) => {
      if (a === 'open-instance' && e.link) return { name: `Open on ${e.link.replace(/^https?:\/\//, '')}`, onClick: () => window.open(e.link, '_blank', 'noopener') }
      if (a === 'status') return { name: 'Show Status', onClick: () => setStatus(JSON.stringify(row, null, 2)) }
      const x = entries[a]
      if (!x) return null
      return { name: x.name, isDisabled: g[x.grant] == false, disabledReason: `needs the ${x.grant} grant`, onClick: () => setConfirm(x) }
    })
    .filter(Boolean)
  // an index's row: its definition edited from here, the form of the settings (same grant)
  if (index) {
    options.push({ name: 'Edit Index', isDisabled: g['cluster-settings'] == false, disabledReason: 'needs the cluster-settings grant', onClick: () => setEditing(true) })
  }
  if (options.length === 0) return null

  return (
    <>
      <MenuOptions placement={from === 'tableView' ? 'right-end' : 'left-end'} options={options} {...(colorScheme ? { colorScheme } : {})} />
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
      {editing && <EditIndexModal clusterName={clusterName} indexName={index} closeModal={() => setEditing(false)} />}
      {status && (
        <CommonModal
          isOpen={!!status}
          closeModal={() => setStatus(null)}
          title={row.title || row.name}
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

export default RowActionMenu
