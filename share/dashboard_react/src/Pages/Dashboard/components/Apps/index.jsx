import { useState, useCallback } from 'react'
import { useSelector } from 'react-redux'
import AppTable from './AppTable'
import AppGrid from './AppGrid'
import DerivedApps from './DerivedApps'

function Apps({ selectedCluster, user }) {
  const isDesktop = useSelector((state) => state.common.isDesktop)
  const clusterApps = useSelector((state) => state.cluster.clusterApps)
  const [viewType, setViewType] = useState('table')

  const showGridView = useCallback(() => setViewType('grid'), [])
  const showTableView = useCallback(() => setViewType('table'), [])

  return clusterApps ? (
    <>
    {viewType === 'table' ? (
      <AppTable
        apps={clusterApps}
        isDesktop={isDesktop}
        clusterName={selectedCluster?.name}
        orchestrator={selectedCluster?.config?.provOrchestrator}
        collectorAPI={selectedCluster?.config?.opensvcUseCollectorApi}
        user={user}
        showGridView={showGridView}
      />
    ) : (
      <AppGrid
        apps={clusterApps}
        isDesktop={isDesktop}
        clusterName={selectedCluster?.name}
        showTableView={showTableView}
        orchestrator={selectedCluster?.config?.provOrchestrator}
        collectorAPI={selectedCluster?.config?.opensvcUseCollectorApi}
        user={user}
      />
    )}
    <DerivedApps clusterName={selectedCluster?.name} />
    </>
  ) : null
}

export default Apps
