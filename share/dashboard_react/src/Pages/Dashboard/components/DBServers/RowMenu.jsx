import ServerMenu from './ServerMenu'
import AppMenu from '../Apps/AppMenu'
import RowActionMenu from './RowActionMenu'
import { listOf } from './utils'
import { orchestratorType } from '../../../../utility/orchestrator'

// The ⋮ of a row (MONITOR_PLUGIN.md, the row of a monitored object), from its actions: a server's
// own menu (server), an app's (app), else the row's actions (RowActionMenu). server, app: the
// objects the row shows, found by its objectId.
function RowMenu({ row, server, app, clusterName, clusterMasterId, user, isDesktop, conf, from = 'tableView', openCompareModal, colorScheme }) {
  const actions = listOf(row?.actions)
  if (actions.includes('server') && server) {
    return (
      <ServerMenu
        from={from}
        clusterName={clusterName}
        clusterMasterId={clusterMasterId}
        backupLogicalType={conf?.backupLogicalType}
        backupPhysicalType={conf?.backupPhysicalType}
        backupRestic={conf?.backupRestic}
        row={server}
        user={user}
        isDesktop={isDesktop}
        showTerminal={conf?.terminalSessionEnabled}
        openCompareModal={openCompareModal}
        {...(colorScheme ? { colorScheme } : {})}
      />
    )
  }
  if (actions.includes('app') && app) {
    return (
      <AppMenu
        row={app}
        isDesktop={isDesktop}
        clusterName={clusterName}
        user={user}
        orchestrator={orchestratorType({ config: conf })}
        collectorAPI={conf?.opensvcUseCollectorApi}
        from={from}
        {...(colorScheme ? { colorScheme } : {})}
      />
    )
  }
  // a link's menu keeps the menu's own colour on a coloured card, as it always did
  return <RowActionMenu row={row} clusterName={clusterName} user={user} publishEnabled={!!conf?.replicationPluginPublishEnabled} from={from} />
}

export default RowMenu
