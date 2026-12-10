import { Box, Flex, Text } from '@chakra-ui/react'
import TextForm from '../../../../components/TextForm';
import styles from './styles.module.scss';
import { useDispatch } from 'react-redux';
import TableType2 from '../../../../components/TableType2';
import { previewAppTemplateContent, previewResetAppTemplateImpact, resetAppFromTemplate, saveAppAsTemplate, setAppSetting } from '../../../../redux/settingsSlice';
import Checkboxes from '../../../../components/Checkboxes/Checkboxes';
import React, { useCallback, useEffect, useMemo, useState } from 'react';
import Dropdown from '../../../../components/Dropdown';
import RMIconButton from '../../../../components/RMIconButton';
import { AiOutlineSave } from 'react-icons/ai';
import { HiEye, HiRefresh } from 'react-icons/hi';
import VariableInputArea from '../../../../components/VariableTree/VariableInputArea';
import PropTypes from 'prop-types';
import CopyTextModal from '../../../../components/Modals/CopyTextModal';
import ConfirmModal from '../../../../components/Modals/ConfirmModal';
import RMSwitch from '../../../../components/RMSwitch';
import { setGlobalSetting } from '../../../../redux/globalClustersSlice';
import { adminMode } from '../../../../services/adminMode';
import AppResources from '../../../../components/AppResources';

const GeneralSection = ({ clusterName, appId, appName, appHost, config, appConfig, dockerTemplates, substitution, user }) => {

  const dispatch = useDispatch();
  const [isTemplatePreviewOpen, setIsTemplatePreviewOpen] = useState(false)
  const [templatePreviewContent, setTemplatePreviewContent] = useState('')
  const [templatePreviewTitle, setTemplatePreviewTitle] = useState('Template Preview')
  const [isResetImpactModalOpen, setIsResetImpactModalOpen] = useState(false)
  const [resetImpactTemplate, setResetImpactTemplate] = useState('')
  const [resetImpactForceRefresh, setResetImpactForceRefresh] = useState(false)
  const [resetImpactChanges, setResetImpactChanges] = useState([])
  const haTopologyOptions = useMemo(() => ([{ value: 'failover', name: 'Failover' }, { value: 'flex', name: 'Flex' }]), []);
  const monitorModeOptions = useMemo(() => ([{ value: 'port', name: 'Port (TCP connect to app-port)' }, { value: 'ping', name: 'Ping (ICMP echo to the host)' }, { value: 'http', name: 'HTTP (GET, expected status)' }, { value: 'https', name: 'HTTPS (GET, expected status)' }, { value: 'https-cert', name: 'HTTPS + certificate (valid, not expiring)' }, { value: 'redis', name: 'Redis / Valkey (product monitor: INFO)' }, { value: 'memcached', name: 'Memcached (product monitor: stats)' }, { value: 'manticore', name: 'Manticore (product monitor: SphinxQL status)' }, { value: 'elasticsearch', name: 'Elasticsearch (product monitor: cluster health, indices)' }, { value: 'kafka', name: 'Kafka (product monitor: brokers, topics, end offsets)' }, { value: 'rabbitmq', name: 'RabbitMQ (product monitor: management API overview, nodes, queues)' }, { value: 'clickhouse', name: 'ClickHouse (product monitor: system tables, memory, merges, parts)' }, { value: 'php', name: 'PHP-FPM (product monitor: the site, the pool status)' }, { value: 'rdbms', name: 'MariaDB / MySQL server (its monitor: the server row, no app check)' }, { value: 'postgres', name: 'PostgreSQL server (its monitor: the server row, no app check)' }]), []);
  const templateOptions = useMemo(() => {
    const templateList = Array.isArray(dockerTemplates) ? dockerTemplates : []
    return [{ name: 'Select Template', value: '' }, ...templateList.map(item => ({ name: item, value: item }))]
  }, [dockerTemplates])
  const {
    provAppDockerImg = '', provAppDockerCmd = '', provAppTemplate = '', provAppStartTimeout = '',
    provAppAgents = '', provAppHaTopology = '',
    appS3Provider = false, appStateful = false, appMonitorMode = '', appMonitorPath = '', appMonitorExpectStatus = '', appMonitorCertExpireDays = 0, appMonitorInterval = 0, appIpv6ForwardPorts = '',
    appDbAutoCreate = false, appDbOwned = false, appDbSchema = '', appDbUser = ''
  } = appConfig;

  const agentList = useMemo(() => {
    const raw = config?.provAppAgents || config?.provDbAgents
    if (Array.isArray(raw)) return raw
    if (typeof raw === 'string' && raw.trim()) return raw.split(',').map((s) => s.trim()).filter(Boolean)
    return []
  }, [config?.provAppAgents, config?.provDbAgents])

  const onSaveDockerImage = useCallback((value) => dispatch(setAppSetting({ clusterName: clusterName, appId: appId, setting: 'prov-app-docker-img', value: value })), [clusterName, appId, dispatch])
  const onSaveDockerCmd = useCallback((value) => dispatch(setAppSetting({ clusterName: clusterName, appId: appId, setting: 'prov-app-docker-cmd', value: value })), [clusterName, appId, dispatch])
  const onSaveStartTimeout = useCallback((value) => dispatch(setAppSetting({ clusterName: clusterName, appId: appId, setting: 'prov-app-start-timeout', value: value })), [clusterName, appId, dispatch])
  const onSaveAppAsTemplate = useCallback(() => dispatch(saveAppAsTemplate({ clusterName: clusterName, appId: appId, template: appName })), [clusterName, appId, appName, dispatch])
  const onResetAppFromTemplate = useCallback((value) => {
    const templateName = typeof value === 'string' ? value : value?.value || value?.name || ''
    if (!templateName) return
    dispatch(previewResetAppTemplateImpact({ clusterName, appId, template: templateName, forceRefresh: false }))
      .unwrap()
      .then(({ data }) => {
        setResetImpactTemplate(templateName)
        setResetImpactForceRefresh(false)
        setResetImpactChanges(Array.isArray(data?.changes) ? data.changes : [])
        setIsResetImpactModalOpen(true)
      })
  }, [clusterName, appId, dispatch])
  const onRefreshAndResetAppFromTemplate = useCallback(() => {
    if (!provAppTemplate) {
      return
    }
    dispatch(previewResetAppTemplateImpact({ clusterName, appId, template: provAppTemplate, forceRefresh: true }))
      .unwrap()
      .then(({ data }) => {
        setResetImpactTemplate(provAppTemplate)
        setResetImpactForceRefresh(true)
        setResetImpactChanges(Array.isArray(data?.changes) ? data.changes : [])
        setIsResetImpactModalOpen(true)
      })
  }, [clusterName, appId, provAppTemplate, dispatch])
  const onConfirmResetFromTemplate = useCallback(() => {
    if (!resetImpactTemplate) return
    dispatch(resetAppFromTemplate({ clusterName, appId, template: resetImpactTemplate, forceRefresh: resetImpactForceRefresh }))
    setIsResetImpactModalOpen(false)
  }, [clusterName, appId, resetImpactTemplate, resetImpactForceRefresh, dispatch])

  const onAgentsChange = useCallback((value) => {
    const newList = Array.isArray(value)
      ? value.filter(Boolean)
      : (typeof value === 'string' ? value.split(',').filter(a => a.trim()) : [])
    // The shape is per instance: an agent change never resizes anything.
    dispatch(setAppSetting({ clusterName, appId, setting: 'prov-app-agents', value: newList.join(',') }))
  }, [clusterName, appId, dispatch])

  const onSaveMonitorPath = useCallback((value) => dispatch(setAppSetting({ clusterName: clusterName, appId: appId, setting: 'app-monitor-path', value: value })), [clusterName, appId, dispatch])
  const onSaveMonitorExpectStatus = useCallback((value) => dispatch(setAppSetting({ clusterName: clusterName, appId: appId, setting: 'app-monitor-expect-status', value: value })), [clusterName, appId, dispatch])
  const onSaveIPv6ForwardPorts = useCallback((value) => dispatch(setAppSetting({ clusterName: clusterName, appId: appId, setting: 'app-ipv6-forward-ports', value: value })), [clusterName, appId, dispatch])
  const onSaveMonitorInterval = useCallback((value) => dispatch(setAppSetting({ clusterName: clusterName, appId: appId, setting: 'app-monitor-interval', value: value })), [clusterName, appId, dispatch])
  const onSaveMonitorCertExpireDays = useCallback((value) => dispatch(setAppSetting({ clusterName: clusterName, appId: appId, setting: 'app-monitor-cert-expire-days', value: value })), [clusterName, appId, dispatch])
  const onMonitorModeChange = useCallback((value) => { dispatch(setAppSetting({ clusterName: clusterName, appId: appId, setting: 'app-monitor-mode', value: value })) }, [clusterName, appId, dispatch])
  const onHATopologyChange = useCallback((value) => { dispatch(setAppSetting({ clusterName: clusterName, appId: appId, setting: 'prov-app-ha-topology', value: value })) }, [clusterName, appId, dispatch])
  const onS3ProviderChange = useCallback(() => { dispatch(setAppSetting({ clusterName: clusterName, appId: appId, setting: 'app-s3-provider', value: appS3Provider ? 'false' : 'true' })) }, [clusterName, appId, appS3Provider, dispatch])
  const onDbAutoCreateChange = useCallback(() => { dispatch(setAppSetting({ clusterName: clusterName, appId: appId, setting: 'app-db-auto-create', value: appDbAutoCreate ? 'false' : 'true' })) }, [clusterName, appId, appDbAutoCreate, dispatch])
  const onDbOwnedChange = useCallback(() => { dispatch(setAppSetting({ clusterName: clusterName, appId: appId, setting: 'app-db-owned', value: appDbOwned ? 'false' : 'true' })) }, [clusterName, appId, appDbOwned, dispatch])
  const onSaveDbSchema = useCallback((value) => dispatch(setAppSetting({ clusterName: clusterName, appId: appId, setting: 'app-db-schema', value: value })), [clusterName, appId, dispatch])
  const onSaveDbUser = useCallback((value) => dispatch(setAppSetting({ clusterName: clusterName, appId: appId, setting: 'app-db-user', value: value })), [clusterName, appId, dispatch])
  const onSaveDbPass = useCallback((value) => dispatch(setAppSetting({ clusterName: clusterName, appId: appId, setting: 'app-db-pass', value: value })), [clusterName, appId, dispatch])
  const onStatefulChange = useCallback(() => { dispatch(setAppSetting({ clusterName: clusterName, appId: appId, setting: 'app-stateful', value: appStateful ? 'false' : 'true' })) }, [clusterName, appId, appStateful, dispatch])
  const onPreviewTemplate = useCallback(() => {
    if (!provAppTemplate) {
      return
    }
    dispatch(previewAppTemplateContent({ clusterName, templateName: provAppTemplate }))
      .unwrap()
      .then(({ data }) => {
        setTemplatePreviewTitle(`Template Preview: ${data?.name || provAppTemplate}`)
        setTemplatePreviewContent(data?.content || '')
        setIsTemplatePreviewOpen(true)
      })
  }, [clusterName, provAppTemplate, dispatch])

  // prov-app-docker-trusted: the apps the instance admin exempts from the sandbox runtime, a
  // global (server) list of app ids. Shown to the instance admin (the local admin, or a person
  // in admin mode), and to everyone while this app is trusted; changed by the admin only (the
  // server refuses anyone else and the GUI asks for the local admin login).
  const [adminActive, setAdminActive] = useState(adminMode.isActive())
  useEffect(() => {
    const refresh = () => setAdminActive(adminMode.isActive())
    window.addEventListener(adminMode.CHANGED, refresh)
    return () => window.removeEventListener(adminMode.CHANGED, refresh)
  }, [])
  const isInstanceAdmin = user?.User === 'admin' || adminActive
  const trustedIds = useMemo(() => (config?.provAppDockerTrusted || '').split(',').map((x) => x.trim()).filter(Boolean), [config?.provAppDockerTrusted])
  const appDockerTrusted = trustedIds.includes(appId)
  const onDockerTrustedChange = useCallback(() => {
    const next = appDockerTrusted ? trustedIds.filter((x) => x !== appId) : [...trustedIds, appId]
    dispatch(setGlobalSetting({ setting: 'prov-app-docker-trusted', value: next.join(',') }))
  }, [appDockerTrusted, trustedIds, appId, dispatch])


  const dataObject = useMemo(() => {
    const rows = [
      {
        key: 'App Name',
        value: (<Text>{appName}</Text>)
      },
      {
        key: 'App Host',
        value: (<Text>{appHost}</Text>)
      },
      {
        key: 'Docker Image',
        value: (
          <TextForm
            value={provAppDockerImg}
            confirmTitle="Docker Image Change"
            confirmBody='Are you sure you want to change "prov-app-docker-img" to: '
            onSave={onSaveDockerImage}
          />
        )
      },
      {
        key: 'Start Timeout',
        value: (
          <TextForm
            value={provAppStartTimeout}
            placeholder='cluster default (prov-app-start-timeout, 2m)'
            confirmTitle="Start Timeout Change"
            confirmBody='Start and image pull timeout of the container in the orchestrator (2m, 15m). Change "prov-app-start-timeout" to: '
            onSave={onSaveStartTimeout}
          />
        )
      },
      {
        key: 'Docker Command',
        value: (
          <VariableInputArea
            name={`docker-cmd`}
            value={provAppDockerCmd}
            useConfirmModal={true}
            confirmTitle={"Docker command changed"}
            variables={substitution}
            placeholder="Docker cmd"
            onSave={onSaveDockerCmd}
            className={styles.variableInputArea}
          />
        )
      },
      {
        key: 'Docker Template',
        value: (
          <Flex alignItems='center' gap='8px'>
            <Text>{provAppTemplate}</Text>
            <RMIconButton
              icon={HiEye}
              aria-label='Preview template content'
              tooltip='Preview template content'
              onClick={onPreviewTemplate}
              isDisabled={!provAppTemplate}
            />
          </Flex>
        )
      },
      {
        key: 'Reset App From Template',
        value: (
          <Flex alignItems='center' gap='8px'>
            <Dropdown
              isMenuPortalTarget={true}
              onChange={onResetAppFromTemplate}
              selectedValue={provAppTemplate}
              options={templateOptions}
            />
            <RMIconButton
              icon={HiRefresh}
              aria-label='Refresh template from source and apply'
              tooltip='Refresh current template from source and apply'
              onClick={onRefreshAndResetAppFromTemplate}
              isDisabled={!provAppTemplate}
              confirm={true}
              confirmTitle='Refresh and Apply Template'
              confirmBody='Are you sure you want to refresh the current template from source and apply it to this app?'
            />
          </Flex>
        )
      },
      {
        key: 'Save As Template',
        value: (
          <RMIconButton
            icon={AiOutlineSave}
            aria-label="Save App As Template"
            tooltip="Save App As Template"
            onClick={onSaveAppAsTemplate}
            isDisabled={user?.grants['app-deployment'] == false}
            confirmTitle="Save App As Template"
          />
        )
      },
      {
        key: 'OpenSVC Agents',
        value: (
          <Checkboxes
            list={agentList}
            values={provAppAgents}
            confirm={true}
            splitConfirm={true}
            confirmTitle={`Confirm agent change (the per-instance shape is unchanged; a flex app runs one instance per agent)`}
            onChange={onAgentsChange}
            parentStyles={styles}
          />
        )
      },
      {
        key: 'OpenSVC HA Topology',
        value: (
          <Dropdown
            confirmTitle="OpenSVC HA Topology Change"
            confirmBody='Are you sure you want to change "prov-app-ha-topology" to: '
            isMenuPortalTarget={true}
            onChange={onHATopologyChange}
            options={haTopologyOptions}
            selectedValue={provAppHaTopology}
          />
        )
      },
      {
        key: 'Monitor mode (no route)',
        value: (
          <Dropdown
            confirmTitle="App monitor mode change"
            confirmBody='Are you sure you want to change "app-monitor-mode" to: '
            isMenuPortalTarget={true}
            onChange={onMonitorModeChange}
            options={monitorModeOptions}
            selectedValue={appMonitorMode || 'port'}
          />
        )
      },
      {
        key: 'Check interval (seconds)',
        value: (
          <TextForm
            value={appMonitorInterval ? String(appMonitorInterval) : ''}
            placeholder='60'
            confirmTitle="Check Interval Change"
            confirmBody='Seconds between two runs of the app check while it passes; also the default of its routes. A failing check runs at every monitoring tick. Change "app-monitor-interval" to: '
            onSave={onSaveMonitorInterval}
          />
        )
      },
      {
        key: 'IPv6 forward ports',
        value: (
          <TextForm
            value={appIpv6ForwardPorts}
            placeholder='none'
            confirmTitle="IPv6 Forward Ports Change"
            confirmBody='Ports (space-separated) of an image that listens on IPv4 only, forwarded from the app IPv6 addresses to 127.0.0.1 by a sidecar; applied at the next reprovision. Change "app-ipv6-forward-ports" to: '
            onSave={onSaveIPv6ForwardPorts}
          />
        )
      },
      ...(['http', 'https', 'https-cert'].includes(appMonitorMode) ? [
        {
          key: 'Monitor path',
          value: (
            <TextForm
              value={appMonitorPath}
              placeholder='/'
              confirmTitle="Monitor Path Change"
              confirmBody='Path of the http/https check, called on the app host and port. Change "app-monitor-path" to: '
              onSave={onSaveMonitorPath}
            />
          )
        },
        {
          key: 'Monitor expected status',
          value: (
            <TextForm
              value={appMonitorExpectStatus}
              placeholder='200'
              confirmTitle="Monitor Expected Status Change"
              confirmBody='Accepted status codes of the http/https check, comma separated (200,204). Change "app-monitor-expect-status" to: '
              onSave={onSaveMonitorExpectStatus}
            />
          )
        },
      ] : []),
      ...(appMonitorMode === 'https-cert' ? [
        {
          key: 'Certificate warning (days)',
          value: (
            <TextForm
              value={appMonitorCertExpireDays ? String(appMonitorCertExpireDays) : ''}
              placeholder='14'
              confirmTitle="Certificate Warning Change"
              confirmBody='The app goes to warning when its certificate expires within this many days. Change "app-monitor-cert-expire-days" to: '
              onSave={onSaveMonitorCertExpireDays}
            />
          )
        },
      ] : []),
      {
        key: 'S3 Provider (storage app)',
        value: (
          <RMSwitch
            confirmTitle={`Confirm switch app-s3-provider to ${appS3Provider ? 'off' : 'on'}? (metering rule: requires the sales-pricing grant)`}
            onChange={onS3ProviderChange}
            isChecked={!!appS3Provider}
            isDisabled={user?.grants['sales-pricing'] == false}
          />
        )
      },
      {
        key: 'Database (auto-create)',
        value: (
          <RMSwitch
            confirmTitle={`Confirm switch app-db-auto-create to ${appDbAutoCreate ? 'off' : 'on'}? On: the app asks the cluster for its own schema, user and password, created at provision; an existing schema or user is never touched (refused, APPERR008).`}
            onChange={onDbAutoCreateChange}
            isChecked={!!appDbAutoCreate}
          />
        )
      },
      ...(appDbAutoCreate ? [
        {
          key: 'Database Schema',
          value: (
            <TextForm
              value={appDbSchema}
              confirmTitle="Database Schema Change"
              confirmBody='Schema created for the app at provision ("{{app.db.schema}}" in templates). Change "app-db-schema" to: '
              onSave={onSaveDbSchema}
            />
          )
        },
        {
          key: 'Database User',
          value: (
            <TextForm
              value={appDbUser}
              confirmTitle="Database User Change"
              confirmBody='User created for the app at provision ("{{app.db.user}}" in templates). Change "app-db-user" to: '
              onSave={onSaveDbUser}
            />
          )
        },
        {
          key: 'Database Password',
          value: (
            <TextForm
              value=''
              placeholder='generated at add; enter a value to rotate'
              confirmTitle="Database Password Change"
              confirmBody='Stored encrypted; on an owned database the user password is rotated at once. Change "app-db-pass" to: '
              onSave={onSaveDbPass}
            />
          )
        },
        {
          key: 'Database Owned',
          value: (
            <RMSwitch
              confirmTitle={`Confirm switch app-db-owned to ${appDbOwned ? 'off' : 'on'}? The ownership mark set by the provision that created the schema and the user; set it by hand only when they belong to this app.`}
              onChange={onDbOwnedChange}
              isChecked={!!appDbOwned}
            />
          )
        },
      ] : []),
      {
        key: 'Stateful (accounted as DBU)',
        value: (
          <RMSwitch
            confirmTitle={`Confirm switch app-stateful to ${appStateful ? 'off' : 'on'}? A stateful app reserves and bills whole DBU (Database ratio) instead of APU. (metering rule: requires the sales-pricing grant)`}
            onChange={onStatefulChange}
            isChecked={!!appStateful}
            isDisabled={user?.grants['sales-pricing'] == false}
          />
        )
      },
      ...((isInstanceAdmin || appDockerTrusted) ? [{
        key: 'Trusted (no sandbox runtime)',
        value: (
          <RMSwitch
            confirmTitle={appDockerTrusted
              ? 'Confirm: run this app in the sandbox runtime again (prov-app-docker-runtime)? Applied at its next definition refresh.'
              : 'Confirm: trust this app and run its containers under the node default runtime, WITHOUT the sandbox? For an app of this instance only (its own code), never a client app. Applied at its next definition refresh; a security warning stays open while it is trusted.'}
            onChange={onDockerTrustedChange}
            isChecked={appDockerTrusted}
            isDisabled={!isInstanceAdmin}
          />
        )
      }] : []),
    ]

    rows.push({
      key: 'Resources',
      value: <AppResources clusterName={clusterName} appId={appId} appConfig={appConfig} config={config} user={user} />
    })

    return rows
  }, [
    appName, appHost, provAppDockerImg, onSaveDockerImage, provAppDockerCmd, onSaveDockerCmd,
    onSaveAppAsTemplate, templateOptions, provAppTemplate, onPreviewTemplate,
    onResetAppFromTemplate, onRefreshAndResetAppFromTemplate,
    agentList, onAgentsChange, provAppAgents, onHATopologyChange, provAppHaTopology, haTopologyOptions, onMonitorModeChange, appMonitorMode, monitorModeOptions,
    appMonitorPath, appMonitorExpectStatus, onSaveMonitorPath, onSaveMonitorExpectStatus, appMonitorCertExpireDays, onSaveMonitorCertExpireDays, appMonitorInterval, onSaveMonitorInterval, appIpv6ForwardPorts, onSaveIPv6ForwardPorts,
    appS3Provider, onS3ProviderChange, appStateful, onStatefulChange,
    isInstanceAdmin, appDockerTrusted, onDockerTrustedChange,
    substitution, user,
    clusterName, appId, dispatch, appConfig, config,
  ])

  return (
    <Flex direction="column" className={`${styles.tableSectionWrapper}`} w={"100%"} gap="8px">
      <TableType2 dataArray={dataObject} className={styles.table} />
      <CopyTextModal
        isOpen={isTemplatePreviewOpen}
        closeModal={() => setIsTemplatePreviewOpen(false)}
        title={templatePreviewTitle}
        text={templatePreviewContent}
        showPrettyJsonCheckbox={false}
      />
      <ConfirmModal
        isOpen={isResetImpactModalOpen}
        closeModal={() => setIsResetImpactModalOpen(false)}
        title={resetImpactForceRefresh ? 'Refresh and Apply Template' : 'Apply Template'}
        body={
          <Box>
            <Text mb={2}>Template: <strong>{resetImpactTemplate}</strong></Text>
            <Text mb={2}>Detected changes: <strong>{resetImpactChanges.length}</strong></Text>
            {resetImpactChanges.length > 0 && (
              <Box as='ul' pl={5} maxH='220px' overflowY='auto'>
                {resetImpactChanges.slice(0, 12).map((change) => (
                  <Box as='li' key={`${change.field}-${change.old}-${change.new}`}>
                    <Text as='span' fontWeight='600'>{change.field}</Text>
                    <Text as='span'>: {change.old || '(empty)'} → {change.new || '(empty)'}</Text>
                  </Box>
                ))}
                {resetImpactChanges.length > 12 && (
                  <Box as='li'>
                    <Text>... and {resetImpactChanges.length - 12} more change(s)</Text>
                  </Box>
                )}
              </Box>
            )}
          </Box>
        }
        onConfirmClick={onConfirmResetFromTemplate}
        confirmButtonText='Apply'
      />
    </Flex>
  )
}

export default React.memo(GeneralSection);

GeneralSection.propTypes = {
  clusterName: PropTypes.string.isRequired,
  appId: PropTypes.string.isRequired,
  appName: PropTypes.string,
  appHost: PropTypes.string,
  config: PropTypes.shape({
    provAppAgents: PropTypes.oneOfType([PropTypes.array, PropTypes.string]),
    provDbAgents: PropTypes.oneOfType([PropTypes.array, PropTypes.string]),
    provAppCpuCores: PropTypes.oneOfType([PropTypes.number, PropTypes.string]),
    provAppMemory: PropTypes.oneOfType([PropTypes.number, PropTypes.string]),
    provAppDiskSize: PropTypes.oneOfType([PropTypes.number, PropTypes.string]),
    provAppSizingMode: PropTypes.string,
  }),
  appConfig: PropTypes.shape({
    provAppDockerImg: PropTypes.string,
    provAppDockerCmd: PropTypes.string,
    provAppTemplate: PropTypes.string,
    provAppAgents: PropTypes.oneOfType([PropTypes.array, PropTypes.string]),
    provAppHaTopology: PropTypes.string,
    provAppSizingMode: PropTypes.string,
    provAppCpuCores: PropTypes.oneOfType([PropTypes.number, PropTypes.string]),
    provAppMemory: PropTypes.oneOfType([PropTypes.number, PropTypes.string]),
    provAppDiskSize: PropTypes.oneOfType([PropTypes.number, PropTypes.string]),
    appMonitorMode: PropTypes.string,
    appMonitorPath: PropTypes.string,
    appMonitorExpectStatus: PropTypes.string,
    appMonitorCertExpireDays: PropTypes.number,
    appMonitorInterval: PropTypes.number,
  }).isRequired,
  dockerTemplates: PropTypes.arrayOf(PropTypes.string),
  substitution: PropTypes.array,
  user: PropTypes.shape({
    grants: PropTypes.object
  })
}
