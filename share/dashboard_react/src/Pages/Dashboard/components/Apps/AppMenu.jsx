import { useDispatch, useSelector } from 'react-redux'
import MenuOptions from '../../../../components/MenuOptions'
import ConfirmModal from '../../../../components/Modals/ConfirmModal'
import RestartAppModal from './RestartAppModal'
import { useState } from 'react'
import {
  abortApp,
  clearApp,
  dropApp,
  provisionApp,
  reloadApp,
  startApp,
  stopApp,
  unprovisionApp,
  updateOpenSVCConfigApp,
  updateRoutesApp
} from '../../../../redux/clusterSlice'
import { orchestratorHasAppServices } from '../../../../utility/orchestrator'
import { useNavigate } from 'react-router-dom'

function AppMenu({ clusterName, row, isDesktop, colorScheme, from = 'tableView', user, orchestrator, collectorAPI }) {
  const dispatch = useDispatch()
  const hasAppServices = useSelector((state) => orchestratorHasAppServices(state.cluster?.clusterData))
  const canRestartApp = !!user?.grants['app-start'] && !!user?.grants['app-stop']
  const [isConfirmModalOpen, setIsConfirmModalOpen] = useState(false)
  const [isRestartModalOpen, setIsRestartModalOpen] = useState(false)
  const [confirmTitle, setConfirmTitle] = useState('')
  const [confirmHandler, setConfirmHandler] = useState(null)
  const appName = row?.id ? `${row.host}:${row.port} (${row.id})` : ''
  const navigate = useNavigate()

  const openConfirmModal = () => {
    setIsConfirmModalOpen(true)
  }
  const closeConfirmModal = () => {
    setIsConfirmModalOpen(false)
    setConfirmHandler(null)
    setConfirmTitle('')
  }

  const serviceMenuItems = [
    ...(user?.grants['app-start']
      ? [
          {
            name: 'Start App',
            onClick: () => {
              openConfirmModal()
              setConfirmTitle(`Confirm start for ${appName}?`)
              setConfirmHandler(() => () => dispatch(startApp({ clusterName, appId: row.id })))
            }
          }
        ]
      : []),
    ...(user?.grants['app-stop']
      ? [
          {
            name: 'Stop App',
            onClick: () => {
              openConfirmModal()
              setConfirmTitle(`Confirm stop for ${appName}?`)
              setConfirmHandler(() => () => dispatch(stopApp({ clusterName, appId: row.id })))
            }
          }
        ]
      : []),
    ...(canRestartApp && hasAppServices
      ? [
          {
            name: 'Restart App',
            onClick: () => setIsRestartModalOpen(true)
          }
        ]
      : []),
    // the app reloads its configuration (its template's APP_RELOAD_COMMAND, the step a live
    // resize ends with), without a restart; offered when its template has one (canReload)
    ...(user?.grants['app-config']
      ? [
          {
            name: 'Reload App',
            isDisabled: !row?.canReload,
            disabledReason: 'its template has no reload command (APP_RELOAD_COMMAND)',
            onClick: () => {
              openConfirmModal()
              setConfirmTitle(`Reload the configuration of ${appName} (its template's reload command, no restart)?`)
              setConfirmHandler(() => () => dispatch(reloadApp({ clusterName, appId: row.id })))
            }
          }
        ]
      : []),
    ...(user?.grants['app-stop'] && orchestrator === 'opensvc'
      ? [
          {
            name: 'Abort Orchestration',
            onClick: () => {
              openConfirmModal()
              setConfirmTitle(`Confirm orchestration abort for ${appName}?`)
              setConfirmHandler(() => () => dispatch(abortApp({ clusterName, appId: row.id })))
            }
          }
        ]
      : []),
    ...(user?.grants['app-start'] && orchestrator === 'opensvc'
      ? [
          {
            name: 'Clear Instance State',
            onClick: () => {
              openConfirmModal()
              setConfirmTitle(`Confirm clear instance state for ${appName}?`)
              setConfirmHandler(() => () => dispatch(clearApp({ clusterName, appId: row.id })))
            }
          }
        ]
      : [])
  ]

  const provisionMenuItems = [
    ...(user?.grants['prov-app-provision']
      ? [
          {
            name: 'Provision App',
            onClick: () => {
              openConfirmModal()
              setConfirmTitle(`Confirm provision ${appName}?`)
              setConfirmHandler(() => () => dispatch(provisionApp({ clusterName, appId: row.id })))
            }
          }
        ]
      : []),
    ...(user?.grants['prov-app-provision'] && hasAppServices
      ? [
          {
            name: 'Update Routes',
            onClick: () => {
              openConfirmModal()
              setConfirmTitle(`Confirm update routes for ${appName}?`)
              setConfirmHandler(() => () => dispatch(updateRoutesApp({ clusterName, appId: row.id })))
            }
          },
          ...(orchestrator === 'opensvc' && collectorAPI === false
            ? [
                {
                  name: 'Push Config/Secret Maps',
                  onClick: () => {
                    openConfirmModal()
                    setConfirmTitle(`Confirm push config/secret maps for ${appName}? The service definition is updated too (no restart).`)
                    setConfirmHandler(() => () => dispatch(updateOpenSVCConfigApp({ clusterName, appId: row.id })))
                  }
                }
              ]
            : [])
        ]
      : []),
    ...(user?.grants['prov-app-unprovision']
      ? [
          {
            name: 'Unprovision App',
            onClick: () => {
              openConfirmModal()
              setConfirmTitle(`Confirm unprovision for ${appName}?`)
              setConfirmHandler(() => () => dispatch(unprovisionApp({ clusterName, appId: row.id })))
            }
          },
          {
            name: 'Remove Monitor',
            onClick: () => {
              openConfirmModal()
              setConfirmTitle(`Confirm removing monitor for ${appName}?`)
              setConfirmHandler(() => () => dispatch(dropApp({ clusterName, host: row.host, port: row.port })))
            }
          }
        ]
      : [])
  ]

  const topLevelOptions = [
    ...(serviceMenuItems.length > 0
      ? [{ name: 'Service', subMenu: serviceMenuItems }]
      : []),
    ...(provisionMenuItems.length > 0
      ? [{ name: 'Provision', subMenu: provisionMenuItems }]
      : []),
    ...(user?.grants['terminal-app']
      ? [
          {
            name: 'Web Terminal',
            subMenu: [
              {
                name: 'Shell Terminal',
                onClick: () => navigate(`/terminal/clusters/${clusterName}/apps/${row.id}`)
              }
            ]
          }
        ]
      : [])
  ]

  if (topLevelOptions.length === 0) {
    return null
  }

  return (
    <>
      <MenuOptions
        colorScheme={colorScheme}
        placement={from === 'tableView' ? 'right-end' : 'left-end'}
        subMenuPlacement={isDesktop ? (from === 'tableView' ? 'right-end' : 'left-end') : 'bottom'}
        options={topLevelOptions}
      />
      {isConfirmModalOpen && (
        <ConfirmModal
          isOpen={isConfirmModalOpen}
          closeModal={closeConfirmModal}
          title={confirmTitle}
          onConfirmClick={() => {
            confirmHandler?.()
            closeConfirmModal()
          }}
        />
      )}
      {isRestartModalOpen && (
        <RestartAppModal
          isOpen={isRestartModalOpen}
          closeModal={() => setIsRestartModalOpen(false)}
          clusterName={clusterName}
          appId={row.id}
          appName={appName}
          // the restart of one container is OpenSVC's
          gitClones={orchestrator === 'opensvc' ? row.config?.deployment?.storages?.gitClones : undefined}
        />
      )}
    </>
  )
}

export default AppMenu
