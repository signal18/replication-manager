import { useDispatch } from 'react-redux'
import MenuOptions from '../../../../components/MenuOptions'
import ConfirmModal from '../../../../components/Modals/ConfirmModal'
import { useState, useCallback, useMemo } from 'react'
import {
  abortProxy,
  clearProxy,
  dropServerByName,
  provisionProxy,
  stagingProxy,
  startProxy,
  stopProxy,
  restartProxy,
  unprovisionProxy
} from '../../../../redux/clusterSlice'
import { useHref } from 'react-router-dom'
import { isOrchestrator, proxyProvisionSupported } from '../../../../utility/orchestrator'

function ProxyMenu({
  clusterName,
  row,
  isDesktop,
  colorScheme,
  from = 'tableView',
  user,
  showTerminal,
  topoStaging,
  cluster
}) {
  const dispatch = useDispatch()
  // a table row carries proxyId and proxyType, a grid card the proxy itself (id, type)
  const proxyId = row?.proxyId ?? row?.id
  const proxyType = row?.proxyType ?? row?.type
  // Provision / Unprovision only where the orchestrator provisions this proxy (Proxmox and OpenStack
  // included: a ProxySQL proxy gets its VM there); Abort and Clear are OpenSVC's
  const canProvision = proxyProvisionSupported(cluster, { type: proxyType })
  const isOpenSVC = isOrchestrator(cluster, 'opensvc')
  const [isConfirmModalOpen, setIsConfirmModalOpen] = useState(false)
  const [confirmTitle, setConfirmTitle] = useState('')
  const [confirmHandler, setConfirmHandler] = useState(null)
  const proxyName = proxyId ? `${row.server ?? `${row.host}:${row.port}`} (${proxyId})` : ''
  const rawHref = useHref('/')
  const getHref = useMemo(() => rawHref.replace(/\/+$/, ''), [rawHref])

  const openTerminalPage = useCallback((clusterName, prxId, commandType = '') => {
    const terminalURL = getHref.concat(`/terminal/clusters/${clusterName}/proxies/${prxId}/${commandType}`).replace(/\/+$/, '')
    window.open(terminalURL, '_blank')
  }, [getHref])

  const openConfirmModal = () => {
    setIsConfirmModalOpen(true)
  }
  const closeConfirmModal = () => {
    setIsConfirmModalOpen(false)
    setConfirmHandler(null)
    setConfirmTitle('')
  }

  return (
    <>
      <MenuOptions
        colorScheme={colorScheme}
        placement={from === 'tableView' ? 'right-end' : 'left-end'}
        subMenuPlacement={isDesktop ? (from === 'tableView' ? 'right-end' : 'left-end') : 'bottom'}
        options={[
          ...(topoStaging
            ? row.isStaging
              ? [
                  {
                    name: 'Set As Normal Proxy',
                    isDisabled: !user?.grants['cluster-staging'],
                    onClick: () => {
                      openConfirmModal()
                      setConfirmTitle(`Confirm provision proxy ${proxyName}?`)
                      setConfirmHandler(() => () => dispatch(stagingProxy({ clusterName, proxyId, staging: false })))
                    }
                  }
                ]
              : [
                  {
                    name: 'Set As Staging Proxy',
                    isDisabled: !user?.grants['cluster-staging'],
                    onClick: () => {
                      openConfirmModal()
                      setConfirmTitle(`Confirm provision proxy ${proxyName}?`)
                      setConfirmHandler(() => () => dispatch(stagingProxy({ clusterName, proxyId, staging: true })))
                    }
                  }
                ]
            : []),
          ...(canProvision
            ? [
                {
                  name: 'Provision Proxy',
                  isDisabled: !user?.grants['prov-proxy-provision'],
                  onClick: () => {
                    openConfirmModal()
                    setConfirmTitle(`Confirm provision proxy ${proxyName}?`)
                    setConfirmHandler(() => () => dispatch(provisionProxy({ clusterName, proxyId })))
                  }
                },
                {
                  name: 'Unprovision Proxy',
                  isDisabled: !user?.grants['prov-proxy-unprovision'],
                  onClick: () => {
                    openConfirmModal()
                    setConfirmTitle(`Confirm unprovision proxy ${proxyName}?`)
                    setConfirmHandler(() => () => dispatch(unprovisionProxy({ clusterName, proxyId })))
                  }
                }
              ]
            : []),
          {
            name: 'Start Proxy',
            isDisabled: !user?.grants['proxy-start'],
            onClick: () => {
              openConfirmModal()
              setConfirmTitle(`Confirm start proxy ${proxyName}?`)
              setConfirmHandler(() => () => dispatch(startProxy({ clusterName, proxyId })))
            }
          },
          {
            name: 'Stop Proxy',
            isDisabled: !user?.grants['proxy-stop'],
            onClick: () => {
              openConfirmModal()
              setConfirmTitle(`Confirm stop proxy ${proxyName}?`)
              setConfirmHandler(() => () => dispatch(stopProxy({ clusterName, proxyId })))
            }
          },
          {
            name: 'Restart Proxy',
            isDisabled: !user?.grants['proxy-stop'] || !user?.grants['proxy-start'],
            onClick: () => {
              openConfirmModal()
              setConfirmTitle(`Confirm restart proxy ${proxyName}? (stop, definition refresh, start, waited back)`)
              setConfirmHandler(() => () => dispatch(restartProxy({ clusterName, proxyId })))
            }
          },
          ...(isOpenSVC
            ? [
                {
                  name: 'Abort Orchestration',
                  isDisabled: !user?.grants['proxy-stop'],
                  onClick: () => {
                    openConfirmModal()
                    setConfirmTitle(`Confirm orchestration abort for ${proxyName}?`)
                    setConfirmHandler(() => () => dispatch(abortProxy({ clusterName, proxyId })))
                  }
                },
                {
                  name: 'Clear Instance State',
                  isDisabled: !user?.grants['proxy-start'],
                  onClick: () => {
                    openConfirmModal()
                    setConfirmTitle(`Confirm clear instance state for ${proxyName}?`)
                    setConfirmHandler(() => () => dispatch(clearProxy({ clusterName, proxyId })))
                  }
                }
              ]
            : []),
          ...(showTerminal
            ? [
                {
                  name: 'Web Terminal',
                  subMenu: [
                    {
                      name: 'MySQL Terminal',
                      isDisabled: !user?.grants['terminal-proxy'],
                      onClick: () => openTerminalPage(clusterName, proxyId, 'mysql')
                    },
                    {
                      name: 'MyTop Terminal',
                      isDisabled: !user?.grants['terminal-proxy'],
                      onClick: () => openTerminalPage(clusterName, proxyId, 'mytop')
                    },
                    {
                      name: 'Shell Terminal',
                      isDisabled: !user?.grants['terminal-global'],
                      onClick: () => openTerminalPage(clusterName, proxyId)
                    }
                  ]
                }
              ]
            : []),
          {
            name: 'Remove Monitor',
            isDisabled: !user?.grants['cluster-drop-monitor'],
            onClick: () => {
              openConfirmModal()
              setConfirmTitle(`Confirm removing monitor for ${proxyName}?`)
              setConfirmHandler(() => () => dispatch(dropServerByName({ clusterName, serverName: proxyId })))
            }
          }
        ]}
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
    </>
  )
}

export default ProxyMenu
