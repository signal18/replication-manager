import React, { useEffect, useMemo, useRef, useState } from 'react'
import { Box, Flex } from '@chakra-ui/react'

import PageContainer from '../PageContainer'
import TabItems from '../../components/TabItems'
import ClusterList from '../ClusterList'
import { useDispatch, useSelector } from 'react-redux'
import {
  getResticSnapshot,
  getClusterAlerts,
  getClusterCertificates,
  getClusterData,
  getClusterMaster,
  getClusterProxies,
  getClusterServers,
  getClusterRows,
  getJobs,
  getQueryRules,
  getShardSchema,
  getTopProcess,
  setCluster,
  setClusterView,
  setRefreshInterval,
  pauseAutoReload,
  getBackupStats,
  getBackupCandidates,
  clearCluster,
  getClusterApps,
  getOpenSVCStats,
  getClusterLogs,
  getBackups,
  getResticCurrentTask
} from '../../redux/clusterSlice'
import { getClusters, getMonitoredData, getClusterPeers, getClusterForSale, getGlobalAlerts, getGlobalMetrics, getGlobalLogs, getGlobalSecurityLogs, getGlobalAccessLogs, getGlobalJobs } from '../../redux/globalClustersSlice'
import { AppSettings } from '../../AppSettings'
import { isAutoReloadPaused } from '../../utility/autoReloadPause'
import styles from './styles.module.scss'
import { useHref, useParams } from 'react-router-dom'
import { HiArrowNarrowLeft } from 'react-icons/hi'
import CustomIcon from '../../components/Icons/CustomIcon'
import Dashboard from '../Dashboard'
import Settings from '../Settings'
import Configs from '../Configs'
import Graphs from '../Graphs'
import Agents from '../Agents'
import Users from '../Users'
import Maintenance, { MAINTENANCE_TABS } from '../Maintenance'
import Top from '../Top'
import Shards from '../Shards'
import PeerClusterList from '../PeerClusterList'
import ClustersGlobalSettings from '../ClustersGlobalSettings'
import GlobalItems, { GlobalLogsTabs } from '../GlobalItems'
import ResourceManager from '../ResourceManager'
import Inventory from '../Inventory'
import TagPill from '../../components/TagPill'
import Billing from '../Billing'
import NewClusterModal from '../../components/Modals/NewClusterModal'
import { FaPlus } from 'react-icons/fa'
import { setBaseURL } from '../../redux/authSlice'
import { clearClusterRequest, requestNewCluster } from '../../redux/commonSlice'


function Home() {
  const dispatch = useDispatch()
  const selectedTabRef = useRef(0)
  const selectedClusterNameRef = useRef('')
  const isClusterOpenRef = useRef(false)
  const [selectedTab, setSelectedTab] = useState(0)
  const [user, setUser] = useState(null)
  const [selectedCluster, setSelectedCluster] = useState(null)
  const dashboardTabsRef = useRef([])
  const globalTabsRef = useRef([])
  const intervalTickerRef = useRef(0)
  // the cluster runs ProxySQL: Configs > Proxies then has Query Rules, refreshed with the tab (#2268)
  const hasProxysqlRef = useRef(false)
  // the Monitoring tab's sub-tabs (Graphs, Nodes, Tops, Schema, as the grants allow) and the active
  // one, also read by the refresh ticker (#2268)
  const monitoringTabsRef = useRef([])
  const monitoringTabRef = useRef(0)
  const [monitoringTab, setMonitoringTab] = useState(0)
  const handleMonitoringTabChange = (index) => {
    monitoringTabRef.current = index
    setMonitoringTab(index)
  }
  const [isNewClusterModalOpen, setIsNewClusterModalOpen] = useState(false)
  const params = useParams()

  const terminalURL = useHref('/terminal/')

  const loggedUser = useSelector((state) => state.auth.user)
  // a setting to show (Vigie's "Open"): its cluster opened here, its Setup section as the settings
  // links open one; the tab bars then select its tabs (TabItems), the popup highlights its row
  const settingFocus = useSelector((state) => state.common.settingFocus)
  // Vigie's "Create a cluster": the New cluster window, at the instance's level (the API decides
  // what the user may create, as for the window's own button)
  const newClusterRequest = useSelector((state) => state.common.newClusterRequest)
  const clusterRequest = useSelector((state) => state.common.clusterRequest)
  const refreshInterval = useSelector((state) => state.cluster.refreshInterval)
  const clusterData = useSelector((state) => state.cluster.clusterData)
  const monitor = useSelector((state) => state.globalClusters.monitor)

  const isSSOUser = !!loggedUser?.profile

  useEffect(() => {
    if (params?.cluster) {
      setDashboardTab({ name: params.cluster })
    }
  }, [])


  // The instance tabs, computed in the render (not in an effect writing a ref, which shows only
  // at the next re-render). While the monitor's config is not in, only Clusters Local, so the
  // tabs do not shift right under a click when Clusters Peer and For Sale arrive; if it is still
  // missing after a short wait, every tab but those two, never Clusters Local alone.
  const [monitorWaitOver, setMonitorWaitOver] = useState(false)
  useEffect(() => {
    const id = setTimeout(() => setMonitorWaitOver(true), 3000)
    return () => clearTimeout(id)
  }, [])
  const hasMonitorConfig = !!monitor?.config
  const globalTabs = useMemo(() => {
    if (!hasMonitorConfig && !monitorWaitOver) {
      return ['Clusters Local']
    }
    const tabs = ['Clusters Local']
    if (monitor?.config?.cloud18) {
      // Hide the fleet tabs when disabled, so clients who don't use peering / the
      // marketplace aren't bothered by them at all. Peers: hidden when
      // cloud18-disable-peers. For-sale: respects the plan gate — a free plan cannot
      // disable the marketplace, so its tab stays even if the flag is set.
      const plan = monitor?.config?.cloud18SubscriptionPlan
      const forSaleDisabled = monitor?.config?.cloud18DisableForSale && plan && plan !== 'free'
      if (!monitor?.config?.cloud18DisablePeers) {
        tabs.push('Clusters Peer')
      }
      if (!forSaleDisabled) {
        tabs.push('Clusters For Sale')
      }
    }
    tabs.push('Dashboard')
    // every monitored object of the visible clusters, one row each (#1843)
    tabs.push('Inventory')
    tabs.push('Resources')
    // the instance's settings, named Setup like a cluster's and last (#2268)
    if (loggedUser?.User == "admin") {
      tabs.push('Setup')
    }
    return tabs
  }, [hasMonitorConfig, monitorWaitOver, monitor?.config?.cloud18, monitor?.config?.cloud18DisablePeers, monitor?.config?.cloud18DisableForSale, monitor?.config?.cloud18SubscriptionPlan, loggedUser?.User, isSSOUser])
  // the refresh ticker and the tab handlers read the list through the ref
  globalTabsRef.current = globalTabs

  // /setup/<section> (#2657): the Setup tab, once it is in the list (the monitor's config read);
  // ClustersGlobalSettings opens the section's own tab
  const setupOpenedRef = useRef(false)
  useEffect(() => {
    if (params?.section && !setupOpenedRef.current && globalTabs.includes('Setup')) {
      setupOpenedRef.current = true
      openGlobalTab('Setup')
    }
  }, [params?.section, globalTabs])

  // A user with no local cluster stays on Clusters Local: the list says so and, when the
  // user has the Peer or For Sale tab, links to it; no automatic jump to another tab.
  // See doc/implementation/ui-components/CLUSTER_LOGS_TABS.md (Empty local cluster list).

  useEffect(() => {
    if (clusterData) {
      setSelectedCluster(clusterData)
      if (clusterData.apiUsers && loggedUser) {
          const apiUser = clusterData.apiUsers[loggedUser.User] ? clusterData.apiUsers[loggedUser.User] : clusterData.apiUsers[loggedUser.Email]
          if (apiUser) {
            setUser(apiUser)
            // Setup (the former Settings, its sections in sub-tabs, Plugins one of them) comes last (#2268)
            const authorizedTabs = [selectedClusterNameRef.current, 'Configs']
            // Monitoring (#2268): Graphs, Nodes, Tops and Schema as its sub-tabs, each on its own grant
            const monitoringTabs = []
            if (clusterData.config.graphiteMetrics && apiUser.grants['cluster-show-graphs']) {
              monitoringTabs.push('Graphs')
            }
            if (apiUser.grants['cluster-show-agents']) {
              monitoringTabs.push('Nodes') // the orchestrator's nodes (the Agents page)
            }
            if (apiUser.grants['db-show-process']) {
              monitoringTabs.push('Tops')
            }
            if (apiUser.grants['db-show-schema']) {
              monitoringTabs.push('Schema')
            }
            monitoringTabsRef.current = monitoringTabs
            if (monitoringTabs.length > 0) {
              authorizedTabs.push('Monitoring')
            }
            if (apiUser.grants['cluster-show-backups']) {
              authorizedTabs.push('Maintenance')
            }
            if (apiUser.grants['cluster-grant'] || apiUser.grants['token-manage']) {
              authorizedTabs.push('Access') // the cluster's accounts, grants and API tokens
            }
            authorizedTabs.push('Setup')
            dashboardTabsRef.current = authorizedTabs
            hasProxysqlRef.current = !!clusterData.config.proxysql
          }
        }
      }
  }, [clusterData, loggedUser])

  useEffect(() => {
    let intervalId = 0
    let interval = localStorage.getItem('refresh_interval')
      ? parseInt(localStorage.getItem('refresh_interval'))
      : AppSettings.DEFAULT_INTERVAL

    dispatch(setRefreshInterval({ interval }))

    if (refreshInterval > 0) {
      callServices()
      const intervalSeconds = refreshInterval * 1000
      intervalId = setInterval(() => {
        callServices()
      }, intervalSeconds)
    }

    return () => {
      clearInterval(intervalId)
      intervalTickerRef.current = 0
    }
  }, [refreshInterval])

  const renderClusterListTabWithArrow = () => {
    return (
      <>
        <CustomIcon icon={HiArrowNarrowLeft} /> Clusters
      </>
    )
  }

  const refreshMaintenanceData = (clusterName) => {
    dispatch(getResticSnapshot({ clusterName, filter: 'latest-per-session' }))
    dispatch(getBackups({ clusterName }))
    dispatch(getBackupStats({ clusterName }))
    dispatch(getBackupCandidates({ clusterName }))
    dispatch(getResticCurrentTask({ clusterName }))
    dispatch(getJobs({ clusterName }))
  }

  const callServices = () => {
    const isPaused = isAutoReloadPaused()

    if (!isClusterOpenRef.current) {
      if (
        globalTabsRef.current[selectedTabRef.current] === 'Clusters Local' ||
        globalTabsRef.current[selectedTabRef.current] === 'Setup'
      ) {
        if (!isPaused) {
          // monitor = global/near-static options (config, service catalogs, plans) +
          // slow-moving status. It doesn't need the per-tick cadence the live cluster
          // list does — poll it 10x less often (same gate used inside a cluster below).
          if (intervalTickerRef.current % 10 === 0) {
            dispatch(getMonitoredData({}))
          }
          dispatch(getClusters({}))
          dispatch(getGlobalLogs({}))
          dispatch(getGlobalSecurityLogs({}))
          dispatch(getGlobalAccessLogs({}))
          dispatch(getGlobalAlerts({}))
        }
      }
      if (
        globalTabsRef.current[selectedTabRef.current] === 'Clusters Peer' ||
        globalTabsRef.current[selectedTabRef.current] === 'Clusters For Sale'
      ) {
        dispatch(getClusterPeers({}))
        dispatch(getClusterForSale({}))
      }
      if (globalTabsRef.current[selectedTabRef.current] === 'Dashboard') {
        if (!isPaused) {
          // Same "10x less often" monitor poll as the other tabs above/below —
          // without it, anything reading state.globalClusters.monitor (e.g.
          // the global-logs history-enabled gate) never refreshes while the
          // user stays parked on this tab.
          if (intervalTickerRef.current % 10 === 0) {
            dispatch(getMonitoredData({}))
          }
          dispatch(getGlobalAlerts({}))
          dispatch(getGlobalMetrics({}))
          dispatch(getGlobalLogs({}))
          dispatch(getGlobalSecurityLogs({}))
          dispatch(getGlobalAccessLogs({}))
          dispatch(getGlobalJobs({}))
        }
      }
    } else if (selectedClusterNameRef.current) {
      if (!isPaused) {
        dispatch(getClusterData({ clusterName: selectedClusterNameRef.current }))
        dispatch(getClusterLogs({ clusterName: selectedClusterNameRef.current }))
        dispatch(getClusterAlerts({ clusterName: selectedClusterNameRef.current }))
        dispatch(getClusterMaster({ clusterName: selectedClusterNameRef.current }))
        dispatch(getClusterServers({ clusterName: selectedClusterNameRef.current }))
        dispatch(getClusterRows({ clusterName: selectedClusterNameRef.current }))
        dispatch(getClusterProxies({ clusterName: selectedClusterNameRef.current }))
        dispatch(getClusterApps({ clusterName: selectedClusterNameRef.current }))
        if (intervalTickerRef.current % 10 === 0) { // every 10 ticks, call the monitor data to update global level options
          dispatch(getMonitoredData({}))
        }
      }
      if (dashboardTabsRef.current[selectedTabRef.current - 1] === 'Configs') {
        dispatch(getClusterCertificates({ clusterName: selectedClusterNameRef.current }))
        // the query rules live in Configs > Proxies now (#2268): refreshed with the tab
        if (hasProxysqlRef.current) {
          dispatch(getQueryRules({ clusterName: selectedClusterNameRef.current }))
        }
      }
      if (dashboardTabsRef.current[selectedTabRef.current - 1] === 'Maintenance') {
        refreshMaintenanceData(selectedClusterNameRef.current)
      }
      if (dashboardTabsRef.current[selectedTabRef.current - 1] === 'Monitoring') {
        // the active Monitoring sub-tab decides what refreshes
        const monitoringTab = monitoringTabsRef.current[monitoringTabRef.current]
        if (monitoringTab === 'Tops') {
          dispatch(getTopProcess({ clusterName: selectedClusterNameRef.current }))
          dispatch(getOpenSVCStats({ clusterName: selectedClusterNameRef.current }))
        }
        if (monitoringTab === 'Schema') {
          dispatch(getShardSchema({ clusterName: selectedClusterNameRef.current }))
        }
      }
    }

    intervalTickerRef.current += 1
  }
  const handleTabChange = (tabIndex) => {
    // Clear settings filter when user manually clicks a tab
    localStorage.removeItem('settingsFilter')
    selectedTabRef.current = tabIndex
    setSelectedTab(tabIndex)
    if (tabIndex === 0) {
      isClusterOpenRef.current = false
      dispatch(setClusterView(false)) // back to instance level — see GUI_THREE_LEVELS.md
      dispatch(setCluster({ data: null }))
      dispatch(setBaseURL({ baseURL: '' }))
      selectedClusterNameRef.current = ''
    } else if (
      isClusterOpenRef.current &&
      selectedClusterNameRef.current &&
      dashboardTabsRef.current[tabIndex - 1] === 'Maintenance'
    ) {
      refreshMaintenanceData(selectedClusterNameRef.current)
    }
  }

  const setDashboardTab = (cluster) => {
    selectedTabRef.current = 1
    isClusterOpenRef.current = true
    if (selectedClusterNameRef.current !== cluster.name) {
      dispatch(clearCluster({})) // resets slice (incl. isClusterView) — set the view AFTER
    }
    dispatch(setClusterView(true)) // entering cluster level — see GUI_THREE_LEVELS.md
    selectedClusterNameRef.current = cluster.name
    setSelectedTab(1)
  }

  // the scheduler lives in Maintenance (#2268): open that tab on its Scheduler sub-tab
  const openMaintenanceScheduler = () => {
    localStorage.setItem('maintenanceTab', String(MAINTENANCE_TABS.indexOf('Scheduler')))
    const maintenanceIndex = dashboardTabsRef.current.indexOf('Maintenance')
    if (maintenanceIndex >= 0) {
      const tabIndex = maintenanceIndex + 1
      selectedTabRef.current = tabIndex
      setSelectedTab(tabIndex)
      if (selectedClusterNameRef.current) {
        refreshMaintenanceData(selectedClusterNameRef.current)
      }
    }
  }

  const openSettingsSection = (visibleSections) => {
    // Store filter so Settings page only shows the requested sections
    localStorage.setItem('settingsFilter', JSON.stringify(visibleSections))
    // Open the filtered sections, close everything else
    const allSections = [
      'isGeneralOpen', 'isRepFailOverOpen', 'isRepConfigOpen', 'isMonitoringOpen',
      'isLogsOpen', 'isPluginsOpen', 'isRejoinOpen', 'isProxiesOpen',
      'isGraphsOpen', 'isCloud18Open', 'isAppTemplateRepoOpen'
    ]
    allSections.forEach((key) => localStorage.setItem(key, JSON.stringify(visibleSections.includes(key))))
    const settingsIndex = dashboardTabsRef.current.indexOf('Setup')
    if (settingsIndex >= 0) {
      const tabIndex = settingsIndex + 1
      selectedTabRef.current = tabIndex
      setSelectedTab(tabIndex)
    }
  }

  useEffect(() => {
    if (!settingFocus) return
    if (settingFocus.page === 'global-setup') {
      if (isClusterOpenRef.current) handleTabChange(0) // the instance's Setup holds the global settings
      return
    }
    if (!settingFocus.cluster) return
    if (!isClusterOpenRef.current || selectedClusterNameRef.current !== settingFocus.cluster) {
      setDashboardTab({ name: settingFocus.cluster })
    }
    if (settingFocus.page === 'setup' && settingFocus.section) {
      openSettingsSection([settingFocus.section])
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [settingFocus?.id])

  useEffect(() => {
    if (!newClusterRequest) return
    if (isClusterOpenRef.current) handleTabChange(0)
    setIsNewClusterModalOpen(true)
    dispatch(pauseAutoReload({ isPaused: true }))
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [newClusterRequest])

  // Vigie's "Open <cluster>", "Create an app in <cluster>", "Add a server to <cluster>": the
  // cluster's dashboard (its New server window is opened there, ClusterDetail)
  useEffect(() => {
    if (!clusterRequest?.cluster) return
    setDashboardTab({ name: clusterRequest.cluster })
    if (!clusterRequest.dialog) dispatch(clearClusterRequest(clusterRequest.id))
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [clusterRequest?.id])

  const openSchedulerSettings = openMaintenanceScheduler
  const openTopologySettings = () => openSettingsSection(['isGeneralOpen'])
  const openProxiesSettings = () => openSettingsSection(['isProxiesOpen'])
  const openLogsSettings = () => openSettingsSection(['isLogsOpen'])
  const openMonitoringSettings = () => openSettingsSection(['isMonitoringOpen'])
  const openPluginsSettings = () => openSettingsSection(['isPluginsOpen'])
  const openGraphsSettings = () => openSettingsSection(['isGraphsOpen'])
  const openFailoverSettings = () => openSettingsSection(['isRepFailOverOpen'])
  const openAnalyticSettings = () => openSettingsSection(['isAnalyticChildOpen'])
  // the link of an empty Clusters Local list: the first of Peer and For Sale this user has
  const sharedClustersTab = ['Clusters Peer', 'Clusters For Sale'].find((name) => globalTabsRef.current.includes(name))
  const openSharedClusters = () => openGlobalTab(sharedClustersTab)
  // an instance-level tab by its name (the Inventory's peer and for-sale rows open theirs)
  const openGlobalTab = (name) => {
    const tabIndex = globalTabsRef.current.indexOf(name)
    if (tabIndex < 0) return
    selectedTabRef.current = tabIndex
    setSelectedTab(tabIndex)
    if (name === 'Clusters Peer' || name === 'Clusters For Sale') {
      dispatch(name === 'Clusters Peer' ? getClusterPeers({}) : getClusterForSale({}))
    }
  }
  const openNewClusterModal = (e) => {
    e.stopPropagation()
    setIsNewClusterModalOpen(true)
    setSelectedTab(0)
    dispatch(pauseAutoReload({ isPaused: true }))
  }

  const closeNewClusterModal = () => {
    setIsNewClusterModalOpen(false)
    if (newClusterRequest) dispatch(requestNewCluster(null)) // a prefill is for the one opening it asked
    dispatch(pauseAutoReload({ isPaused: false }))
  }

  const openTerminalPage = () => {
    window.open(terminalURL, '_blank')
  }

  return (
    <PageContainer>
      <Box className={styles.container}>
        <TabItems
          tabIndex={selectedTab}
          onChange={handleTabChange}
          focusScope={isClusterOpenRef.current ? `cluster:${selectedClusterNameRef.current}` : 'instance'}
          // On a Standby ("S") node, blink the Settings tab red — changes there won't persist.
          blinkLabels={monitor?.status === 'S' ? ['Setup'] : []}
          options={
            isClusterOpenRef.current
              ? [
                  renderClusterListTabWithArrow(),
                  // the cluster's first tab reads Dashboard, its name in a pill (#2268); the tab names
                  // kept in dashboardTabsRef (the ticker's, the settings links') are unchanged
                  ...dashboardTabsRef.current.map((name, index) =>
                    index === 0 ? (
                      <Flex key='dashboard' align='center' gap={2}>
                        Dashboard <TagPill text={name} colorScheme='blue' />
                      </Flex>
                    ) : name
                  )
                ]
              : globalTabsRef.current
          }
          tabPrefix={[...(selectedClusterNameRef.current == '' && localStorage.getItem('username') == "admin" ? [<div onClick={openNewClusterModal} className={styles.tabSelected}><CustomIcon icon={FaPlus} /></div>] : [])]}
          tabSuffix={[...(selectedClusterNameRef.current == '' && localStorage.getItem('username') == "admin" ? [<div onClick={openTerminalPage} className={styles.tabNormal}>Terminal</div>] : [])]}
          tabContents={[
            <Flex direction='column' gap='8px'>
              <ClusterList
                onClick={setDashboardTab}
                emptyLink={sharedClustersTab ? { text: `Open ${sharedClustersTab}`, onClick: openSharedClusters } : null}
                onCreateCluster={localStorage.getItem('username') == 'admin' ? openNewClusterModal : null}
              />
              {!isClusterOpenRef.current && <GlobalLogsTabs />}
            </Flex>,
            ...(isClusterOpenRef.current
              ? [
                <Dashboard user={user} selectedCluster={selectedCluster} openSettings={{ topology: openTopologySettings, proxies: openProxiesSettings, logs: openLogsSettings, scheduler: openSchedulerSettings, monitoring: openMonitoringSettings, plugins: openPluginsSettings, graphs: openGraphsSettings, failover: openFailoverSettings, analytic: openAnalyticSettings }} />,
                <Configs user={user} selectedCluster={selectedCluster} />,
                ...(monitoringTabsRef.current.length > 0
                  ? [
                      <TabItems
                        key='monitoring'
                        className={styles.fullWidthTabs}
                        options={monitoringTabsRef.current}
                        tabIndex={monitoringTab}
                        onChange={handleMonitoringTabChange}
                        tabContents={monitoringTabsRef.current.map((name) => {
                          switch (name) {
                            case 'Graphs':
                              return <Graphs key='graphs' selectedCluster={selectedCluster} onOpenSettings={openGraphsSettings} />
                            case 'Nodes':
                              return <Agents key='agents' user={user} selectedCluster={selectedCluster} />
                            case 'Tops':
                              return <Top key='tops' selectedCluster={selectedCluster} onOpenMonitoringSettings={openMonitoringSettings} onOpenTopologySettings={openTopologySettings} />
                            default:
                              return <Shards key='schema' selectedCluster={selectedCluster} user={user} onOpenSchedulerSettings={openMaintenanceScheduler} onOpenLogsSettings={openLogsSettings} onOpenMonitoringSettings={openMonitoringSettings} onOpenPluginsSettings={openPluginsSettings} />
                          }
                        })}
                      />
                    ]
                  : []),
                ...(user?.grants['cluster-show-backups']
                  ? [<Maintenance user={user} selectedCluster={selectedCluster} onOpenSchedulerSettings={openSchedulerSettings} onOpenLogsSettings={openLogsSettings} />]
                  : []),
                ...(user?.grants['cluster-grant'] || user?.grants['token-manage'] ? [<Users selectedCluster={selectedCluster} user={user} />] : []),
                <Settings user={user} selectedCluster={selectedCluster} onTabChange={handleTabChange} monitor={monitor} />
              ]
              : [
                  ...(globalTabsRef.current.includes('Clusters Peer')
                    ? [<PeerClusterList onLogin={setDashboardTab} />]
                    : []),
                  ...(globalTabsRef.current.includes('Clusters For Sale')
                    ? [<PeerClusterList mode='shared' />]
                    : []),
                  ...(globalTabsRef.current.includes('Billing')
                    ? [<Billing />]
                    : []),
                  <GlobalItems />,
                  <Inventory
                    onOpenCluster={setDashboardTab}
                    onOpenTab={openGlobalTab}
                    showPeers={globalTabsRef.current.includes('Clusters Peer')}
                    showForSale={globalTabsRef.current.includes('Clusters For Sale')}
                  />,
                  <ResourceManager />,
                  ...(globalTabsRef.current.includes('Setup')
                    ? [<ClustersGlobalSettings user={loggedUser} section={params?.section} />]
                    : [])
                ])
          ]}
        />
        {
          selectedClusterNameRef.current == '' && (
            <>
              {/* the instance's name, asked to a sysops or extsysops while it is not complete */}
              {isNewClusterModalOpen && (
                <NewClusterModal plans={monitor?.servicePlans} orchestrators={monitor?.serviceOrchestrators} defaultOrchestrator={monitor?.defaultOrchestrator || monitor?.config?.provOrchestrator} isOpen={isNewClusterModalOpen} closeModal={closeNewClusterModal} initialValues={newClusterRequest?.prefill || null} />
              )}
            </>
          )
        }
      </Box>
    </PageContainer>
  )
}

export default Home
