import React, { useEffect, useRef, useState } from 'react'
import { useNavigate, useParams, useLocation } from 'react-router-dom'
import PageContainer from '../PageContainer'
import styles from './styles.module.scss'
import TabItems from '../../components/TabItems'
import ClusterDBTabContent from './components/ClusterDBTabContent'
import { Box } from '@chakra-ui/react'
import CustomIcon from '../../components/Icons/CustomIcon'
import { HiArrowNarrowLeft } from 'react-icons/hi'
import { useDispatch, useSelector } from 'react-redux'
import { getClusterData, getClusterServers, getDatabaseService, setRefreshInterval } from '../../redux/clusterSlice'
import { isOrchestrator, orchestratorType } from '../../utility/orchestrator'

function ClusterDB(props) {
  const params = useParams()
  const dispatch = useDispatch()
  const navigate = useNavigate()
  const location = useLocation()
  const selectedTabRef = useRef(1)
  const digestModeRef = useRef('pfs')
  const variableModeRef = useRef('diff')
  const [selectedTab, setSelectedTab] = useState(1)
  const [user, setUser] = useState(null)
  const [selectedDBServer, setSelectedDBServer] = useState(null)
  const [clusterName, setClusterName] = useState(params.cluster)
  const [dbId, setDbId] = useState(params.dbname)
  const [variablesSearchFilter, setVariablesSearchFilter] = useState('')
  const tabs = useRef([])

  const refreshInterval = useSelector((state) => state.cluster.refreshInterval)
  const clusterServers = useSelector((state) => state.cluster.clusterServers)
  const clusterData = useSelector((state) => state.cluster.clusterData)
  const loggedUser = useSelector((state) => state.auth.user)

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
    }
  }, [refreshInterval])

  useEffect(() => {
    if (clusterServers?.length > 0 && dbId) {
      const server = clusterServers.find((x) => x.id === dbId)
      setSelectedDBServer(server)
    }
  }, [dbId, clusterServers])

  useEffect(() => {
    if (clusterData?.apiUsers && loggedUser) {
      const apiUser = clusterData.apiUsers[loggedUser.User] ? clusterData.apiUsers[loggedUser.User] : clusterData.apiUsers[loggedUser.Email]
      if (apiUser) {
        const authorizedTabs = [
          <>
            <CustomIcon icon={HiArrowNarrowLeft} /> Dashboard
          </>
        ]
        if (apiUser.grants['db-show-process']) {
          authorizedTabs.push('Process List')
        }
        if (apiUser.grants['db-show-logs']) {
          authorizedTabs.push('Slow Queries')
          authorizedTabs.push('Digest Queries')
          authorizedTabs.push('Errors')
          authorizedTabs.push('Server Audit')
        }
        if (apiUser.grants['db-show-schema']) {
          authorizedTabs.push('Tables')
        }
        if (apiUser.grants['db-show-status']) {
          authorizedTabs.push('Status')
        }
        if (apiUser.grants['db-show-variables']) {
          authorizedTabs.push('Variables')
        }
        // Only orchestrators with an actual manifest/config view to show --
        // service/{orchestrator} (buildDatabaseServiceConfigResponse,
        // server/api_database.go) returns an empty body for everything else.
        if (isOrchestrator(clusterData, 'opensvc', 'kube')) {
          authorizedTabs.push('Service Config')
        }
        if (apiUser.grants['db-show-logs']) {
          authorizedTabs.push('Metadata Locks')
          authorizedTabs.push('Response Time')
        }
        if (apiUser.grants['db-show-status']) {
          authorizedTabs.push('PFS Instruments')
        }
        tabs.current = authorizedTabs
        setUser(apiUser)
      }
    }
  }, [dbId, loggedUser, clusterData])

  // Handle automatic tab opening from navigation state (e.g., from config diff icon)
  useEffect(() => {
    if (location.state?.openTab && tabs.current.length > 0) {
      const tabIndex = tabs.current.findIndex(tab => 
        typeof tab === 'string' && tab === location.state.openTab
      )
      if (tabIndex !== -1) {
        selectedTabRef.current = tabIndex
        setSelectedTab(tabIndex)
      }
      // Clear the state to prevent reopening on refresh
      navigate(location.pathname, { replace: true, state: {} })
    }
  }, [location.state, tabs.current, navigate, location.pathname])

  const callServices = () => {
    dispatch(getClusterServers({ clusterName }))
    dispatch(getClusterData({ clusterName }))
    if (tabs.current[selectedTabRef.current] === 'Process List') {
      dispatch(getDatabaseService({ clusterName, serviceName: 'processlist', dbId }))
    }
    if (tabs.current[selectedTabRef.current] === 'Errors') {
      dispatch(getDatabaseService({ clusterName, serviceName: 'errorlog', dbId }))
      dispatch(getDatabaseService({ clusterName, serviceName: 'sqlerrorlog', dbId }))
    }
    if (tabs.current[selectedTabRef.current] === 'Server Audit') {
      dispatch(getDatabaseService({ clusterName, serviceName: 'auditlog', dbId }))
    }
    if (tabs.current[selectedTabRef.current] === 'Slow Queries') {
      dispatch(getDatabaseService({ clusterName, serviceName: 'slow-queries', dbId }))
    }
    if (tabs.current[selectedTabRef.current] === 'Digest Queries') {
      if (digestModeRef.current === 'pfs') {
        dispatch(getDatabaseService({ clusterName, serviceName: 'digest-statements-pfs', dbId }))
      } else {
        dispatch(getDatabaseService({ clusterName, serviceName: 'digest-statements-slow', dbId }))
      }
    }
    if (tabs.current[selectedTabRef.current] === 'Tables') {
      dispatch(getDatabaseService({ clusterName, serviceName: 'tables', dbId }))
    }
    if (tabs.current[selectedTabRef.current] === 'Status') {
      dispatch(getDatabaseService({ clusterName, serviceName: 'status-delta', dbId }))
      dispatch(getDatabaseService({ clusterName, serviceName: 'status-innodb', dbId }))
    }
    if (tabs.current[selectedTabRef.current] === 'Variables') {
      dispatch(getDatabaseService({ clusterName, serviceName: 'variables', dbId, queryParams: { diff: variableModeRef.current === 'diff' } }))
    }
    if (tabs.current[selectedTabRef.current] === 'Service Config' && orchestratorType(clusterData)) {
      dispatch(getDatabaseService({ clusterName, serviceName: `service/${orchestratorType(clusterData)}`, dbId }))
    }
    if (tabs.current[selectedTabRef.current] === 'Metadata Locks') {
      // if (selectedTabRef.current === 9) {
      dispatch(getDatabaseService({ clusterName, serviceName: 'meta-data-locks', dbId }))
    }
    if (tabs.current[selectedTabRef.current] === 'Response Time') {
      //if (selectedTabRef.current === 10) {
      dispatch(getDatabaseService({ clusterName, serviceName: 'query-response-time', dbId }))
    }
    if (tabs.current[selectedTabRef.current] === 'PFS Instruments') {
      // PFS Instruments data is already in selectedDBServer.pfsInstruments, no separate API call needed
      // Just trigger server refresh to ensure data is fresh
      dispatch(getClusterServers({ clusterName }))
    }
  }

  const handleTabChange = (tabIndex) => {
    selectedTabRef.current = tabIndex
    setSelectedTab(tabIndex)
    if (tabIndex === 0) {
      navigate(`/clusters/${clusterName}`)
    }
  }

  const toggleDigestMode = () => {
    digestModeRef.current = digestModeRef.current === 'pfs' ? 'slow' : 'pfs'
  }

  const toggleVariableMode = (value) => {
    variableModeRef.current = value
  }

  const navigateToPFSInstruments = () => {
    // Find the index of PFS Instruments tab
    const pfsTabIndex = tabs.current.findIndex(tab => 
      typeof tab === 'string' && tab === 'PFS Instruments'
    )
    if (pfsTabIndex !== -1) {
      handleTabChange(pfsTabIndex)
    }
  }

  const navigateToVariables = () => {
    // Set search filter to performance_schema_instrument when coming from PFS Instruments
    setVariablesSearchFilter('performance_schema_instrument')
    
    // Find the index of Variables tab
    const variablesTabIndex = tabs.current.findIndex(tab => 
      typeof tab === 'string' && tab === 'Variables'
    )
    if (variablesTabIndex !== -1) {
      handleTabChange(variablesTabIndex)
    }
    
    // Clear the search filter after a short delay to allow it to be consumed
    setTimeout(() => {
      setVariablesSearchFilter('')
    }, 500)
  }

  return (
    <PageContainer>
      <Box className={styles.container}>
        <TabItems
          tabIndex={selectedTab}
          onChange={handleTabChange}
          options={tabs.current}
          className={styles.tabs}
          tabContents={[
            null,
            ...(user?.grants['db-show-process']
              ? [
                  <ClusterDBTabContent
                    tab='processlist'
                    dbId={dbId}
                    clusterName={clusterName}
                    user={user}
                    selectedDBServer={selectedDBServer}
                  />
                ]
              : []),
            ...(user?.grants['db-show-logs']
              ? [
                  <ClusterDBTabContent
                    tab='slowqueries'
                    dbId={dbId}
                    clusterName={clusterName}
                    user={user}
                    selectedDBServer={selectedDBServer}
                  />,
                  <ClusterDBTabContent
                    tab='digestqueries'
                    dbId={dbId}
                    clusterName={clusterName}
                    digestMode={digestModeRef.current}
                    toggleDigestMode={toggleDigestMode}
                    user={user}
                    selectedDBServer={selectedDBServer}
                  />,
                  <ClusterDBTabContent
                    tab='errors'
                    dbId={dbId}
                    clusterName={clusterName}
                    user={user}
                    selectedDBServer={selectedDBServer}
                  />,
                  <ClusterDBTabContent
                    tab='auditlogs'
                    dbId={dbId}
                    clusterName={clusterName}
                    user={user}
                    selectedDBServer={selectedDBServer}
                  />
                ]
              : []),
            ...(user?.grants['db-show-schema']
              ? [
                  <ClusterDBTabContent
                    tab='tables'
                    dbId={dbId}
                    clusterName={clusterName}
                    user={user}
                    selectedDBServer={selectedDBServer}
                  />
                ]
              : []),
            ...(user?.grants['db-show-status']
              ? [
                  <ClusterDBTabContent
                    tab='status'
                    dbId={dbId}
                    clusterName={clusterName}
                    user={user}
                    selectedDBServer={selectedDBServer}
                  />
                ]
              : []),
            ...(user?.grants['db-show-variables']
              ? [
                  <ClusterDBTabContent
                    tab='variables'
                    dbId={dbId}
                    clusterName={clusterName}
                    user={user}
                    selectedDBServer={selectedDBServer}
                    variableMode={variableModeRef.current}
                    toggleVariableMode={toggleVariableMode}
                    onNavigateToPFSInstruments={navigateToPFSInstruments}
                    onNavigateToVariables={navigateToVariables}
                    variablesSearchFilter={variablesSearchFilter}
                  />
                ]
              : []),

            ...(isOrchestrator(clusterData, 'opensvc', 'kube')
              ? [
                  <ClusterDBTabContent
                    tab='serviceconfig'
                    dbId={dbId}
                    clusterName={clusterName}
                    user={user}
                    selectedDBServer={selectedDBServer}
                    orchestrator={orchestratorType(clusterData)}
                  />
                ]
              : []),

            ...(user?.grants['db-show-logs']
              ? [
                  <ClusterDBTabContent
                    tab='metadata'
                    dbId={dbId}
                    clusterName={clusterName}
                    user={user}
                    selectedDBServer={selectedDBServer}
                  />,
                  <ClusterDBTabContent
                    tab='resptime'
                    dbId={dbId}
                    clusterName={clusterName}
                    user={user}
                    selectedDBServer={selectedDBServer}
                  />
                ]
              : []),
            ...(user?.grants['db-show-status']
              ? [
                  <ClusterDBTabContent
                    tab='pfsinstruments'
                    dbId={dbId}
                    clusterName={clusterName}
                    user={user}
                    selectedDBServer={selectedDBServer}
                    onNavigateToVariables={navigateToVariables}
                  />
                ]
              : [])
          ]}
        />
      </Box>
    </PageContainer>
  )
}

export default ClusterDB
