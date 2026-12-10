import { Alert, AlertIcon, Box, Button, Flex, HStack, Text, VStack, Slider, SliderTrack, SliderFilledTrack, SliderThumb, Tooltip } from '@chakra-ui/react'
import React, { useEffect, useState, useCallback } from 'react'
import RMSwitch from '../../../components/RMSwitch'
import TableType2 from '../../../components/TableType2'
import TextForm from '../../../components/TextForm'
import styles from '../styles.module.scss'
import { useDispatch, useSelector } from 'react-redux'
import { getUnitRatios } from '../../../utility/unitRatios'
import { setSetting, switchSetting, changePlanUnits } from '../../../redux/settingsSlice'
import AccordionComponent from '../../../components/AccordionComponent'
import AddRemovePill from '../../../components/AddRemovePill'
import ConfirmModal from '../../../components/Modals/ConfirmModal'
import TagContentModal from '../../../components/Modals/TagContentModal'
import ConfigFragments from './ConfigFragments'
import ComplianceDiffModal from '../../../components/Modals/ComplianceDiffModal'
import CommonModal from '../../../components/Modals/CommonModal'
import { addDBTag, dropDBTag, generateAllConfig } from '../../../redux/configSlice'
import { selectClusterS3Providers } from '../../../redux/clusterSlice'
import Dropdown from '../../../components/Dropdown'
import { configService } from '../../../services/configService'
import Gauge from '../../../components/Gauge'
import RMIconButton from '../../../components/RMIconButton'
import { HiRefresh } from 'react-icons/hi'
import { HiQuestionMarkCircle } from 'react-icons/hi'
import Markdown from 'react-markdown'
import remarkGfm from 'remark-gfm'
import modalStyles from '../../../components/Modals/styles.module.scss'

import DynamicConfigSettings from '../../Settings/DynamicConfigSettings'
import PreservedVariablesEditor from '../../../components/PreservedVariablesEditor'
import ConfigFilesPanel from '../../../components/ConfigFilesPanel'
import MemoryPctEditor from '../../../components/MemoryPctEditor'
import { convertSize } from '../../../utility/common'

// The slider POSITION is log2 (power-of-two stops 1,2,4,...,512 evenly spaced = the look you
// want), but the VALUE is the real DBU: position -> round(2^pos) reaches every integer DBU
// (so 6 is 6, not snapped to 8), and the value is what is shown and committed.
const DBU_MAX_POW = 9 // 2^9 = 512
const posToDbu = (pos) => Math.max(1, Math.min(512, Math.round(2 ** pos)))
const dbuToPos = (dbu) => Math.max(0, Math.min(DBU_MAX_POW, Math.log2(dbu || 1)))

function DBUSlider({ value, isDisabled, onChange, nbNodes = 1 }) {
  const [draft, setDraft] = useState(null) // draft is a log2 POSITION while dragging
  const [showTooltip, setShowTooltip] = useState(false)
  const pos = draft !== null ? draft : dbuToPos(value)
  const dbu = posToDbu(pos) // PER-NODE DBU (the configurator is per-cluster: all nodes identical)
  const total = dbu * nbNodes // plan total = per-node x node count

  // resource-manager-ratio-dbu, from the server: the slider is rendered outside DBConfigs, so
  // it reads the selected cluster from the store itself.
  const dbuRatio = getUnitRatios(useSelector((state) => state?.cluster?.clusterData)).database
  const formatDBU = useCallback((d) => {
    const mem = d * (dbuRatio.memMBPerUnit || 0)
    const memLabel = mem >= 1024 ? `${mem / 1024}GB` : `${mem}MB`
    return `${d} DBU/node — ${d * (dbuRatio.coresPerUnit || 0)} cores · ${memLabel} · ${d * (dbuRatio.diskGBPerUnit || 0)}GB disk · ${d * (dbuRatio.iopsPerUnit || 0)} IO/s`
  }, [dbuRatio])

  return (
    <Box w='100%'>
      <Flex justify='space-between' mb={1} align='start'>
        <Box>
          <Text fontSize='sm' fontWeight='bold' color='var(--text-color)'>Database Units (DBU) — per node</Text>
          <Text fontSize='11px' color='gray.500'>1 DBU = 1 core · 4 GB · 20 GB · 1000 IO/s</Text>
        </Box>
        <Text fontSize='sm' fontWeight='semibold' color='var(--text-color)'>{dbu} DBU/node · plan {total} DBU ({nbNodes} node{nbNodes > 1 ? 's' : ''})</Text>
      </Flex>
      <Slider
        min={0}
        max={DBU_MAX_POW}
        step={0.02}
        value={pos}
        isDisabled={isDisabled}
        onChange={(v) => setDraft(v)}
        onMouseEnter={() => setShowTooltip(true)}
        onMouseLeave={() => setShowTooltip(false)}
        onChangeEnd={(v) => {
          setDraft(null)
          const nd = posToDbu(v)
          if (nd !== value && onChange) onChange(nd)
        }}
      >
        <SliderTrack h='8px' borderRadius='full' bg='gray.200'>
          <SliderFilledTrack bg='blue.400' />
        </SliderTrack>
        <Tooltip label={formatDBU(dbu)} placement='top' isOpen={showTooltip || draft !== null} hasArrow>
          <SliderThumb boxSize={5} bg='blue.500' />
        </Tooltip>
      </Slider>
      <Flex justify='space-between' mt={1}>
        <Text fontSize='9px' color='gray.500'>1 DBU</Text>
        <Text fontSize='9px' color='gray.500'>512 DBU</Text>
      </Flex>
    </Box>
  )
}

// part (#2268), the Databases tab's sub-tabs: 'resources' = System Resources (the settings);
// 'fragments' = the config fragments, available and used side by side (ConfigFragments);
// 'available' / 'used' = the old split, unused by the Configs page; 'pinning' = Config Pinning (the
// override files, the preserved variables); 'dynamic' = Dynamic Config. No part shows them all.
const FRAGMENT_PARTS = ['fragments', 'available', 'used', 'pinning']
function DBConfigs({ selectedCluster, user, part }) {
  const showResources = !part || part === 'resources'
  const showFragments = !part || FRAGMENT_PARTS.includes(part)
  const [replicationTags, setReplicationTags] = useState([])
  const [logTags, setLogsTags] = useState([])
  const [engineTags, setEngineTags] = useState([])
  const [optimizerTags, setOptimizerTags] = useState([])
  const [diskTags, setDiskTags] = useState([])
  const [networkTags, setNetworkTags] = useState([])
  const [securityTags, setSecurityTags] = useState([])
  const [charsetTags, setCharsetTags] = useState([])
  const [systemTags, setSystemTags] = useState([])
  const [usingDBServerTags, setUsingDBServerTags] = useState([])

  const [configTagData, setConfigTagData] = useState([])

  const [isConfirmModalOpen, setIsConfirmModalOpen] = useState(false)
  const [confirmTitle, setConfirmTitle] = useState('')
  const [s3EngineResult, setS3EngineResult] = useState('')
  const openConfirm = (title, run) => {
    setConfirmTitle(title)
    setIsConfirmModalOpen(true)
    setConfirmHandler(() => run)
  }
  const [confirmHandler, setConfirmHandler] = useState(null)

  // Tag content modal state (includes doc help section from the same API response)
  const [tagContentModal, setTagContentModal] = useState({ open: false, tagName: '', data: null })

  // Compliance diff modal state
  const [complianceDiffModal, setComplianceDiffModal] = useState({ open: false, data: null, loading: false })
  const [acceptLoading, setAcceptLoading] = useState(false)

  // Check if WARN0168 (pending compliance update) is active
  const clusterAlerts = useSelector((state) => state?.cluster?.clusterAlerts)
  const hasPendingCompliance = clusterAlerts?.warnings?.some((w) => w.number === 'WARN0168')

  const handleReviewCompliance = async () => {
    setComplianceDiffModal({ open: true, data: null, loading: true })
    try {
      const { data } = await configService.getComplianceDiff(selectedCluster?.name, baseURL)
      setComplianceDiffModal({ open: true, data, loading: false })
    } catch {
      setComplianceDiffModal({ open: true, data: null, loading: false })
    }
  }

  const handleAcceptCompliance = async () => {
    setAcceptLoading(true)
    try {
      await configService.acceptCompliance(selectedCluster?.name, baseURL)
      setComplianceDiffModal({ open: false, data: null, loading: false })
    } catch (err) {
      // keep modal open on error
    }
    setAcceptLoading(false)
  }

  // Help modal state
  const [helpAction, setHelpAction] = useState({ title: '', body: <></> })
  const [isHelpModalOpen, setIsHelpModalOpen] = useState(false)

  const openInfoModal = (title, content) => {
    setHelpAction({ title, body: <Box className={modalStyles.infoTooltip}><Markdown remarkPlugins={[remarkGfm]}>{content}</Markdown></Box> })
    setIsHelpModalOpen(true)
  }

  const h = (content, title) => (
    <RMIconButton
      icon={HiQuestionMarkCircle}
      onClick={() => openInfoModal(title, content)}
      iconFontsize='1rem'
      variant='ghost'
      style={{ opacity: 0.5, minWidth: '1.5rem', height: '1.5rem' }}
    />
  )

  const baseURL = useSelector((state) => state?.auth?.baseURL || '')

  const dispatch = useDispatch()
  const s3Providers = useSelector(selectClusterS3Providers)

  const handleViewContent = async (tagName) => {
    try {
      const { data } = await configService.getTagContent(selectedCluster?.name, tagName, baseURL)
      setTagContentModal({ open: true, tagName, data })
    } catch {
      setTagContentModal({ open: true, tagName, data: null })
    }
  }

  useEffect(() => {
    if (selectedCluster?.configurator?.modules?.db?.catalogue?.length > 0) {
      const allTags = selectedCluster.configurator.modules.db.catalogue
      setReplicationTags(allTags.filter((tag) => tag.category === 'replication'))
      setLogsTags(allTags.filter((tag) => tag.category === 'log'))
      setEngineTags(allTags.filter((tag) => tag.category === 'engine'))
      setOptimizerTags(allTags.filter((tag) => tag.category === 'optimizer'))
      setDiskTags(allTags.filter((tag) => tag.category === 'disk'))
      setNetworkTags(allTags.filter((tag) => tag.category === 'network'))
      setSecurityTags(allTags.filter((tag) => tag.category === 'security'))
      setCharsetTags(allTags.filter((tag) => tag.category === 'charset'))
      setSystemTags(allTags.filter((tag) => tag.category === 'system'))
    }
  }, [selectedCluster?.configurator?.modules?.db?.catalogue])

  useEffect(() => {
    if (selectedCluster?.configurator?.modules?.db?.tags?.length > 0) {
      const dbServersTagsWithName = selectedCluster.configurator.modules.db.tags.map((tag) => {
        const repTag = replicationTags.length > 0 ? replicationTags.find((x) => x.name === tag) : null
        if (repTag) {
          return repTag
        }
        const logTag = logTags.length > 0 ? logTags.find((x) => x.name === tag) : null
        if (logTag) {
          return logTag
        }

        const engineTag = engineTags.length > 0 ? engineTags.find((x) => x.name === tag) : null
        if (engineTag) {
          return engineTag
        }

        const optTag = optimizerTags.length > 0 ? optimizerTags.find((x) => x.name === tag) : null
        if (optTag) {
          return optTag
        }

        const diskTag = diskTags.length > 0 ? diskTags.find((x) => x.name === tag) : null
        if (diskTag) {
          return diskTag
        }

        const networkTag = networkTags.length > 0 ? networkTags.find((x) => x.name === tag) : null
        if (networkTag) {
          return networkTag
        }

        const secTag = securityTags.length > 0 ? securityTags.find((x) => x.name === tag) : null
        if (secTag) {
          return secTag
        }

        const charTag = charsetTags.length > 0 ? charsetTags.find((x) => x.name === tag) : null
        if (charTag) {
          return charTag
        }

        const systemTag = systemTags.length > 0 ? systemTags.find((x) => x.name === tag) : null
        if (systemTag) {
          return systemTag
        }
      })

      setUsingDBServerTags(dbServersTagsWithName)

      setConfigTagData([
        { key: 'Replication', value: replicationTags },
        { key: 'Logs', value: logTags },
        { key: 'Engines', value: engineTags },
        { key: 'Optimizer', value: optimizerTags },
        { key: 'Disk', value: diskTags },
        { key: 'Network', value: networkTags },
        { key: 'Security', value: securityTags },
        { key: 'Charsets', value: charsetTags },
        { key: 'System', value: systemTags }
      ])
    }
  }, [
    replicationTags,
    logTags,
    engineTags,
    optimizerTags,
    diskTags,
    networkTags,
    securityTags,
    charsetTags,
    systemTags,
    selectedCluster?.configurator?.modules?.db?.tags
  ])

  const hFetchConfig = `**Pull Config On Start**\n\nWhen enabled (default), a database server fetches fresh configuration from replication-manager on startup.\n\nOn Kubernetes, disabling this skips that fetch entirely and starts from whatever configuration was already persisted on the server's own volume from a previous boot — nothing is re-fetched as a fallback. On other orchestrators, disabling it skips the on-start refresh the same way.\n\nThis is checked live on every startup, not baked into the server's spec at provision time — toggling it takes effect on the server's next restart.\n\nConfig: \`prov-db-start-fetch-config\``
  const hDynamicConfig = `**Apply Dynamic Config**\n\nWhen enabled, replication-manager applies configuration changes dynamically using \`SET GLOBAL\` statements without requiring a database restart.\n\nOnly variables that support dynamic changes are applied this way. Variables requiring a restart are written to the config file for the next restart.\n\nConfig: \`prov-db-apply-dynamic-config\``
  const hRefreshConfig = `**Refresh Variables and DB Config**\n\nRegenerates the configuration files for all database servers in this cluster from the compliance module and the current config fragment selection.\n\nThis rebuilds the config tarball at \`{datadir}/config.tar.gz\` with all tag-specific cnf files merged with preserved variables and defaults.`
  const hAutoUpdateCompliance = `**Auto-Update Compliance**\n\nThe compliance module contains replication-manager's best practices for database and proxy configuration. It defines which variables are set for each config fragment.\n\nWhen enabled (default), compliance updates from the back office or new replication-manager releases are **applied automatically**. Your preserved variables are never overwritten — they always take priority over compliance defaults.\n\nWhen disabled, a warning (WARN0168) is raised when new compliance is available. You can review the changes (added, removed, or modified config fragments) and accept when ready. This is recommended for production environments where you want to review best practice changes before they take effect.\n\nConfig: \`prov-auto-update-compliance\``
  const hAutoAgreeCompliance = `**Auto-Agree Compliance**\n\nControls what happens to a config **delta** — a variable whose value on the database differs from the compliance value — that is neither preserved (operator-forced) nor already agreed.\n\nWhen **disabled (default)**, every value delta waits for a manual review and agree in the config editor before it is written to the database. Recommended for production.\n\nWhen **enabled**, a value delta is automatically agreed to the compliance value (written to \`03_agreed.cnf\` and pushed to the database). Scoped to **value changes only** — variables that are dropped, deprecated, or not recognized by the database are **never** auto-agreed and always stay for manual review (they would crash the database on restart).\n\nIndependent of Auto-Update Compliance: that one regenerates the config from a new module (repman side), this one applies value deltas to the running database (DB side).\n\nConfig: \`prov-db-compliance-auto-agree\``

  const hDynamicResource = `**Dynamic Resource Resize**\n\nWhen enabled, a change to the provisioned memory (\`prov-db-memory\`, e.g. from a DBU/plan resize) is applied to the **running** database live instead of a full restart: the buffer pool and other dynamically-settable variables via \`SET GLOBAL\`, and the container cgroup via the orchestrator (OpenSVC \`pg update\`) or a client hook. Restart-only variables still schedule a restart. \`max_connections\` is never touched (client workload).\n\nTwo optional client hooks refine it: \`prov-db-dynamic-resource-can-change-script\` (feasibility — prints yes / no / migration) runs first, and \`prov-db-dynamic-resource-change-script\` (does the infra resize, overrides the native path in every orchestrator case).\n\nOff by default.\n\nConfig: \`prov-db-dynamic-resource\``

  const hEnableConfigurator = `**Enable Configurator**\n\nWhen enabled, replication-manager generates each database's configuration from the cluster's config fragments and deploys it to the servers.\n\nWhen disabled, no configuration is deployed to the databases; the tracking (preserved variables, override files, compliance) stays visible.\n\nConfig: \`prov-db-config\``

  const hS3Provider = `**S3 Engine Provider**\n\nThe S3 provider of the cluster (Settings, S3 providers) that backs the MariaDB S3 storage engine (the \`s3\` engine fragment): replication-manager writes its endpoint, region, bucket and keys in \`engine_s3.cnf\` on each database node.\n\nThe provider needs a bucket. A provider reached with the Cloud18 SSO cannot be used (its keys are short-lived); an app provider gives no keys.\n\nThe S3 variables are read at start only: a change marks the databases as needing a restart, nothing restarts on its own.\n\n**none** (default): no backend, the connection lines stay commented.\n\nConfig: \`prov-db-s3-provider\``
  const hSingleFile = `**Config In One File**\n\nOff (default): each configurator tag is a fragment in \`replication-manager.d\`, linked into \`conf.d\`, which the server reads in name order.\n\nOn: the tags' settings are merged into one \`conf.d/replication-manager.cnf\`, in the same order (a later tag's value replaces an earlier one; plugins to load and replication filters add up), and the options the server's own config check found unknown are left out, said in a comment at the top of the file. The fragments stay in \`replication-manager.d\` (the tags' sources). The preserved, delta and agreed files of \`custom.d\` still override it.\n\nTaken at the next configuration push and restart of each server.\n\nConfig: \`prov-db-config-single-file\` (#1495)`
  const s3EngineProvider = s3Providers.find((p) => p.name === selectedCluster?.config?.provDbS3Provider)

  const dataObject = [
    {
      clusterSetting: 'prov-db-config',
      key: 'Enable Configurator',
      help: h(hEnableConfigurator, 'Enable Configurator'),
      value: (
        <RMSwitch
          isChecked={selectedCluster?.config?.provDbConfig}
          isDisabled={user?.grants['cluster-settings'] == false}
          confirmTitle={'Confirm switch settings for prov-db-config? When disabled, no config is deployed to databases but tracking remains visible.'}
          onChange={() =>
            dispatch(switchSetting({ clusterName: selectedCluster?.name, setting: 'prov-db-config' }))
          }
        />
      )
    },
    {
      clusterSetting: 'prov-db-config-single-file',
      key: 'Config In One File',
      help: h(hSingleFile, 'Config In One File'),
      value: (
        <RMSwitch
          isChecked={selectedCluster?.config?.provDbConfigSingleFile}
          isDisabled={user?.grants['cluster-settings'] == false}
          confirmTitle={'Confirm switch settings for prov-db-config-single-file? The servers take it at their next configuration push and restart.'}
          onChange={() =>
            dispatch(switchSetting({ clusterName: selectedCluster?.name, setting: 'prov-db-config-single-file' }))
          }
        />
      )
    },
    {
      clusterSetting: 'prov-db-start-fetch-config',
      key: 'Pull Config On Start',
      help: h(hFetchConfig, 'Pull Config On Start'),
      value: (
        <RMSwitch
          isChecked={selectedCluster?.config?.provDbStartFetchConfig}
          isDisabled={user?.grants['cluster-settings'] == false}
          confirmTitle={'Confirm switch settings for prov-db-start-fetch-config?'}
          onChange={() =>
            dispatch(switchSetting({ clusterName: selectedCluster?.name, setting: 'prov-db-start-fetch-config' }))
          }
        />
      )
    },
    // Apply Dynamic Config / Dynamic Resource Resize / Auto-Update & Auto-Agree Compliance
    // moved into the retractable "Dynamic Config" section below (DynamicConfigSettings).
    {
      key: 'Refresh Variables and DB Config',
      help: h(hRefreshConfig, 'Refresh Variables and DB Config'),
      value: (
        <RMIconButton isDisabled={user?.grants['proxy-config-flag'] == false} icon={HiRefresh} onClick={() => {
          setConfirmTitle('Confirm refresh variables and db config?')
          setIsConfirmModalOpen(true)
          setConfirmHandler(() => () => dispatch(generateAllConfig({ clusterName: selectedCluster?.name, type: 'db'})))
        }} />
      )
    },
    {
      key: 'Connections',
      value: (
        <Flex className={styles.connections}>
          <Gauge
            isDisabled={user?.grants['proxy-config-flag'] == false}
            minValue={200}
            maxValue={10000}
            value={selectedCluster?.config?.provDbMaxConnections}
            text={'Connections'}
            width={150}
            height={105}
            hideMinMax={false}
            showStep={true}
            step={200}
            handleStepChange={(value) => {
              setConfirmTitle(`Confirm connections change to ${value}`)
              setIsConfirmModalOpen(true)
              setConfirmHandler(
                () => () =>
                  dispatch(
                    setSetting({
                      clusterName: selectedCluster?.name,
                      setting: 'prov-db-max-connections',
                      value: value
                    })
                  )
              )
            }}
          />
          <Gauge
            isDisabled={user?.grants['proxy-config-flag'] == false}
            minValue={0}
            maxValue={90}
            value={selectedCluster?.config?.provDbExpireLogDays}
            text={'Expire Binlog days'}
            width={150}
            height={105}
            hideMinMax={false}
            showStep={true}
            step={1}
            handleStepChange={(value) => {
              setConfirmTitle(`Confirm expire binlog days change to ${value}`)
              setIsConfirmModalOpen(true)
              setConfirmHandler(
                () => () =>
                  dispatch(
                    setSetting({
                      clusterName: selectedCluster?.name,
                      setting: 'prov-db-expire-log-days',
                      value: value
                    })
                  )
              )
            }}
          />
          <Gauge
            isDisabled={user?.grants['proxy-config-flag'] == false}
            minValue={1}
            maxValue={100}
            value={selectedCluster?.config?.provDbBinlogTotalSizePct}
            text={'Binlog % of disk'}
            width={150}
            height={105}
            hideMinMax={false}
            showStep={true}
            step={1}
            handleStepChange={(value) => {
              setConfirmTitle(`Confirm binlog total size change to ${value}% of the disk`)
              setIsConfirmModalOpen(true)
              setConfirmHandler(
                () => () =>
                  dispatch(
                    setSetting({
                      clusterName: selectedCluster?.name,
                      setting: 'prov-db-binlog-total-size-pct',
                      value: value
                    })
                  )
              )
            }}
          />
          <Gauge
            isDisabled={user?.grants['proxy-config-flag'] == false}
            minValue={0}
            maxValue={128}
            value={selectedCluster?.config?.provDbReplicationParallelThreads}
            text={'Replication workers'}
            width={150}
            height={105}
            hideMinMax={false}
            showStep={true}
            step={1}
            handleStepChange={(value) => {
              setConfirmTitle(`Confirm replication parallel threads change to ${value} (slave_parallel_threads, applied at next config apply)`)
              setIsConfirmModalOpen(true)
              setConfirmHandler(
                () => () =>
                  dispatch(
                    setSetting({
                      clusterName: selectedCluster?.name,
                      setting: 'prov-db-replication-parallel-threads',
                      value: value
                    })
                  )
              )
            }}
          />
          <Gauge
            isDisabled={user?.grants['proxy-config-flag'] == false}
            minValue={0}
            maxValue={128}
            value={selectedCluster?.config?.provDbReplicationDomainParallelThreads}
            text={'Workers per domain (0 = no cap)'}
            width={150}
            height={105}
            hideMinMax={false}
            showStep={true}
            step={1}
            handleStepChange={(value) => {
              setConfirmTitle(`Confirm replication domain parallel threads change to ${value} (slave_domain_parallel_threads, 0 = no per-domain cap)`)
              setIsConfirmModalOpen(true)
              setConfirmHandler(
                () => () =>
                  dispatch(
                    setSetting({
                      clusterName: selectedCluster?.name,
                      setting: 'prov-db-replication-domain-parallel-threads',
                      value: value
                    })
                  )
              )
            }}
          />
        </Flex>
      )
    },
    {
      key: 'Resources',
      value: (
        <Flex direction='column' gap={4} w='100%'>
          <DBUSlider
            isDisabled={user?.grants['proxy-config-flag'] == false}
            nbNodes={selectedCluster?.dbServers?.length || 1}
            /* PER-NODE DBU. All DB nodes are identical (any can become master), so the slider
               moves prov-db-dbu directly -- the per-node reservation (mirror of prov-proxy-apu).
               The cluster contract is prov-db-dbu x #nodes (the PlanByCluster rollup). */
            value={parseInt(selectedCluster?.config?.provDbDbu) || 2}
            onChange={(dbu) => {
              /* Move prov-db-dbu (per-node reservation) by the per-node delta. ChangePlanUnits
                 validates (CanPlanChange) and persists to the dynamic layer; the prov-db-*
                 resource follows via the resource-follow, not from here. */
              const cur = parseInt(selectedCluster?.config?.provDbDbu) || 2
              const nodes = selectedCluster?.dbServers?.length || 1
              const delta = dbu - cur
              setConfirmTitle(`Confirm DBU plan to ${dbu}/node (${dbu * nodes} DBU cluster contract)`)
              setIsConfirmModalOpen(true)
              setConfirmHandler(
                () => () => {
                  if (delta !== 0) {
                    dispatch(changePlanUnits({ clusterName: selectedCluster?.name, unit: 'DBU', delta }))
                  }
                }
              )
            }}
          />
          <Flex className={styles.resources} flexWrap='wrap'>
          <Gauge
            isDisabled={user?.grants['proxy-config-flag'] == false}
            minValue={4096}
            maxValue={1048576}
            value={convertSize(selectedCluster?.config?.provDbMemory,"M","M")}
            text={'Memory'}
            width={150}
            height={105}
            hideMinMax={false}
            showStep={true}
            step={256}
            appendTextToValue='MB'
            handleStepChange={(value) => {
              setConfirmTitle(`Confirm memory change to ${value >= 1024 ? (value/1024) + 'GB' : value + 'MB'}`)
              setIsConfirmModalOpen(true)
              setConfirmHandler(
                () => () =>
                  dispatch(
                    setSetting({
                      clusterName: selectedCluster?.name,
                      setting: 'prov-db-memory',
                      value: value
                    })
                  )
              )
            }}
          />
          <Gauge
            isDisabled={user?.grants['proxy-config-flag'] == false}
            minValue={10}
            maxValue={20480}
            value={convertSize(selectedCluster?.config?.provDbDiskSize,"G","G")}
            text={'Disk size'}
            width={150}
            height={105}
            hideMinMax={false}
            showStep={true}
            step={10}
            appendTextToValue='GB'
            handleStepChange={(value) => {
              setConfirmTitle(`Confirm disk size change to ${value}GB`)
              setIsConfirmModalOpen(true)
              setConfirmHandler(
                () => () =>
                  dispatch(
                    setSetting({
                      clusterName: selectedCluster?.name,
                      setting: 'prov-db-disk-size',
                      value: value
                    })
                  )
              )
            }}
          />
          <Gauge
            isDisabled={user?.grants['proxy-config-flag'] == false}
            minValue={1}
            maxValue={100000}
            value={selectedCluster?.config?.provDbDiskIops}
            text={'Disk IO/s'}
            width={150}
            height={105}
            hideMinMax={false}
            showStep={true}
            step={100}
            handleStepChange={(value) => {
              setConfirmTitle(`Confirm disk io/s change to ${value}`)
              setIsConfirmModalOpen(true)
              setConfirmHandler(
                () => () =>
                  dispatch(
                    setSetting({
                      clusterName: selectedCluster?.name,
                      setting: 'prov-db-disk-iops',
                      value: value
                    })
                  )
              )
            }}
          />
          <Gauge
            isDisabled={user?.grants['proxy-config-flag'] == false}
            minValue={1}
            maxValue={512}
            value={selectedCluster?.config?.provDbCpuCores}
            text={'Cores'}
            width={150}
            height={105}
            hideMinMax={false}
            showStep={true}
            step={1}
            handleStepChange={(value) => {
              setConfirmTitle(`Confirm cpu cores change to ${value}`)
              setIsConfirmModalOpen(true)
              setConfirmHandler(
                () => () =>
                  dispatch(
                    setSetting({
                      clusterName: selectedCluster?.name,
                      setting: 'prov-db-cpu-cores',
                      value: value
                    })
                  )
              )
            }}
          />
          </Flex>
        </Flex>
      )
    },
    {
      key: 'Memory Allocation',
      value: (
        <Flex direction='column' gap={4} w='100%'>
          <MemoryPctEditor
            label='Shared Buffers'
            value={selectedCluster?.config?.provDbMemorySharedPct}
            totalMemoryMB={selectedCluster?.config?.provDbMemory}
            isDisabled={user?.grants['proxy-config-flag'] == false}
            onSave={(value, changed) => {
              setConfirmTitle(`Change ${changed || 'shared buffer'} allocation?`)
              setIsConfirmModalOpen(true)
              setConfirmHandler(
                () => () =>
                  dispatch(
                    setSetting({
                      clusterName: selectedCluster?.name,
                      setting: 'prov-db-memory-shared-pct',
                      value: value
                    })
                  )
              )
            }}
          />
          <MemoryPctEditor
            label='Per-Thread Buffers'
            value={selectedCluster?.config?.provDbMemoryThreadedPct}
            totalMemoryMB={selectedCluster?.config?.provDbMemory}
            isDisabled={user?.grants['proxy-config-flag'] == false}
            onSave={(value, changed) => {
              setConfirmTitle(`Change ${changed || 'per-thread buffer'} allocation?`)
              setIsConfirmModalOpen(true)
              setConfirmHandler(
                () => () =>
                  dispatch(
                    setSetting({
                      clusterName: selectedCluster?.name,
                      setting: 'prov-db-memory-threaded-pct',
                      value: value
                    })
                  )
              )
            }}
          />
        </Flex>
      )
    },
    {
      // the declared proxy of an IPv6-only infrastructure: the database containers reach IPv4-only
      // HTTP(S) services (an S3 storage) through it; written at the next service definition push + restart
      clusterSetting: 'prov-db-http-proxy',
      key: 'Database HTTP Proxy',
      help: h(
        '**Database HTTP Proxy**\n\nThe HTTP(S) proxy the database containers use for what they fetch over HTTP(S): the S3 engine, ColumnStore and DuckDB storage. For an infrastructure whose containers have IPv6 addresses only and must reach an IPv4-only storage. One URL (`http://[2001:db8::1]:3128`), or `node=URL` pairs separated by commas (each database uses its node\'s proxy). Replication, CDC and monitoring do not use it. Applied at the next push of the service definition and restart of each database. Empty: no proxy.',
        'Database HTTP Proxy'
      ),
      value: (
        <TextForm
          value={selectedCluster?.config?.provDbHttpProxy}
          confirmTitle={'Confirm prov-db-http-proxy to '}
          onSave={(v) => dispatch(setSetting({ clusterName: selectedCluster?.name, setting: 'prov-db-http-proxy', value: v }))}
        />
      )
    },
    {
      clusterSetting: 'prov-db-no-proxy',
      key: 'Database No Proxy',
      help: h(
        '**Database No Proxy**\n\nWith a database HTTP proxy: more names, domains (`.example.com`) and ranges (`2001:db8::/32`) reached without it, separated by commas. localhost, 127.0.0.1, ::1 and the orchestrator service names (`.svc.<cluster>`) are always excluded.',
        'Database No Proxy'
      ),
      value: (
        <TextForm
          value={selectedCluster?.config?.provDbNoProxy}
          confirmTitle={'Confirm prov-db-no-proxy to '}
          onSave={(v) => dispatch(setSetting({ clusterName: selectedCluster?.name, setting: 'prov-db-no-proxy', value: v }))}
        />
      )
    },
    {
      clusterSetting: 'prov-db-s3-provider',
      key: 'S3 Engine Provider',
      help: h(hS3Provider, 'S3 Engine Provider'),
      value: (
        <Flex direction='column' gap={1}>
          <Dropdown
            options={[{ name: 'none', value: '__none__' }, ...s3Providers.map((p) => ({ name: p.name, value: p.name }))]}
            selectedValue={selectedCluster?.config?.provDbS3Provider || '__none__'}
            isDisabled={user?.grants['cluster-settings'] == false}
            confirmTitle='Change the S3 provider of the database S3 engine? The databases will need a restart.'
            onChange={(value) =>
              dispatch(setSetting({ clusterName: selectedCluster?.name, setting: 'prov-db-s3-provider', value: value === '__none__' ? '' : value }))
            }
          />
          {s3EngineProvider && (
            <Text fontSize='sm' opacity='0.7'>
              {s3EngineProvider.providerSource === 'app' ? `app ${s3EngineProvider.providerApp}` : s3EngineProvider.endpoint}
              {s3EngineProvider.bucket ? ` / ${s3EngineProvider.bucket}` : ' (no bucket)'}
            </Text>
          )}
          {s3Providers.some((p) => p.cloud18Sso) && (
            <Button
              size='xs'
              alignSelf='flex-start'
              isDisabled={user?.grants['cluster-settings'] == false}
              onClick={() =>
                openConfirm('Create a bucket of this cluster in your Cloud18 storage area, and a key limited to it, for the S3 engine? The databases then need a rolling restart.', async () => {
                  try {
                    const { data } = await configService.cloud18S3Engine(selectedCluster?.name)
                    setS3EngineResult(`bucket ${data.bucket}${data.bucketMade ? ' (made)' : ''}, provider ${data.provider}${data.keyMade ? ' (key made)' : ''}: ${data.restart}`)
                  } catch (e) {
                    setS3EngineResult(String(e?.response?.data || e?.message || e))
                  }
                })
              }>
              Use a bucket on the Cloud18 storage
            </Button>
          )}
          {s3EngineResult && (
            <Text fontSize='sm'>{s3EngineResult}</Text>
          )}
        </Flex>
      )
    }
  ]

  const closeConfirmModal = () => {
    setIsConfirmModalOpen(false)
    setConfirmTitle('')
    setConfirmHandler(null)
  }

  if (part === 'dynamic') {
    return <DynamicConfigSettings selectedCluster={selectedCluster} user={user} />
  }

  return (
    <VStack>
      {showResources && (
        <>
        {hasPendingCompliance && (
          <Alert status='warning' borderRadius='md' w='100%'>
            <AlertIcon />
            <Text fontSize='sm' flex='1'>
              A new compliance update is available from the back office. Review the changes before accepting.
            </Text>
            <HStack spacing={2}>
              <Button size='sm' variant='outline' colorScheme='orange' onClick={handleReviewCompliance}>
                Review Changes
              </Button>
              <Button size='sm' colorScheme='blue' isLoading={acceptLoading} onClick={handleAcceptCompliance}>
                Accept
              </Button>
            </HStack>
          </Alert>
        )}
        <TableType2 dataArray={dataObject} className={styles.tableWithHelp} helpColumn={true} />
        {!part && (
          <AccordionComponent
            heading={'Dynamic Config'}
            className={styles.accordion}
            headerClassName={styles.accordionHeader}
            panelClassName={styles.accordionBody}
            body={<DynamicConfigSettings selectedCluster={selectedCluster} user={user} />}
          />
        )}
        </>
      )}
      {showFragments && user?.grants['db-config-flag'] && (
        <Box className={styles.configTagContainer}>
          {part === 'fragments' ? (
              <ConfigFragments
                clusterName={selectedCluster?.name}
                type='db'
                module={selectedCluster?.configurator?.modules?.db}
                canEdit={!!user?.grants?.['db-config-flag']}
                onAdd={(tag) => dispatch(addDBTag({ clusterName: selectedCluster?.name, tag }))}
                onRemove={(tag) => dispatch(dropDBTag({ clusterName: selectedCluster?.name, tag }))}
              />
          ) : part === 'used' ? (
              <HStack key='used' className={`${styles.tags} ${styles.usedFragments}`}>
                  {usingDBServerTags
                    .filter((tag) => tag?.name)
                    .map((tag) => (
                      <AddRemovePill
                        key={tag?.name}
                        text={tag?.name}
                        onViewContent={handleViewContent}
                        onRemove={(title) => {
                          setConfirmTitle(title)
                          setIsConfirmModalOpen(true)
                          setConfirmHandler(
                            () => () => dispatch(dropDBTag({ clusterName: selectedCluster?.name, tag: tag?.name }))
                          )
                        }}
                        used={true}
                        category={tag?.category}
                      />
                    ))}
                </HStack>
          ) : part === 'pinning' ? (
              <VStack key='pinning' className={styles.fragmentCategories}>
                <ConfigFilesPanel selectedCluster={selectedCluster} accordionClassName={styles.accordion} headerClassName={styles.accordionHeader} panelClassName={styles.accordionBody} />
                <AccordionComponent
                  heading={'Cluster Preserved Variables (Table & Editor)'}
                  className={styles.accordion}
                  headerClassName={styles.accordionHeader}
                  panelClassName={styles.accordionBody}
                  body={<PreservedVariablesEditor clusterName={selectedCluster?.name} user={user} />}
                    />
              </VStack>
          ) : part === 'available' ? (
              <VStack key='available' className={styles.fragmentCategories}>
                {configTagData.map((tagData) => (
                  <Box key={tagData.key} className={styles.fragmentCategory}>
                    <Box as='h5' className={styles.fragmentCategoryTitle}>{tagData.key}</Box>
                        <HStack className={styles.tags}>
                          {tagData.value.map((tag) => {
                            const isAdded = usingDBServerTags?.find((x) => x?.name === tag.name)
                            if (isAdded) {
                              return null
                            }
                            return (
                              <AddRemovePill
                                isDisabled={user?.grants['proxy-config-flag'] == false}
                                key={tag.name}
                                text={tag.name}
                                onAdd={(title) => {
                                  setConfirmTitle(title)
                                  setIsConfirmModalOpen(true)
                                  setConfirmHandler(
                                    () => () => dispatch(addDBTag({ clusterName: selectedCluster?.name, tag: tag.name }))
                                  )
                                }}
                                onViewContent={handleViewContent}
                              />
                            )
                          })}
                        </HStack>
                  </Box>
                ))}
              </VStack>
          ) : (
            <>
              <VStack key='available' className={styles.fragmentCategories}>
                {configTagData.map((tagData) => (
                  <Box key={tagData.key} className={styles.fragmentCategory}>
                    <Box as='h5' className={styles.fragmentCategoryTitle}>{tagData.key}</Box>
                        <HStack className={styles.tags}>
                          {tagData.value.map((tag) => {
                            const isAdded = usingDBServerTags?.find((x) => x?.name === tag.name)
                            if (isAdded) {
                              return null
                            }
                            return (
                              <AddRemovePill
                                isDisabled={user?.grants['proxy-config-flag'] == false}
                                key={tag.name}
                                text={tag.name}
                                onAdd={(title) => {
                                  setConfirmTitle(title)
                                  setIsConfirmModalOpen(true)
                                  setConfirmHandler(
                                    () => () => dispatch(addDBTag({ clusterName: selectedCluster?.name, tag: tag.name }))
                                  )
                                }}
                                onViewContent={handleViewContent}
                              />
                            )
                          })}
                        </HStack>
                  </Box>
                ))}
              </VStack>
              <HStack key='used' className={`${styles.tags} ${styles.usedFragments}`}>
                  {usingDBServerTags
                    .filter((tag) => tag?.name)
                    .map((tag) => (
                      <AddRemovePill
                        key={tag?.name}
                        text={tag?.name}
                        onViewContent={handleViewContent}
                        onRemove={(title) => {
                          setConfirmTitle(title)
                          setIsConfirmModalOpen(true)
                          setConfirmHandler(
                            () => () => dispatch(dropDBTag({ clusterName: selectedCluster?.name, tag: tag?.name }))
                          )
                        }}
                        used={true}
                        category={tag?.category}
                      />
                    ))}
                </HStack>
              <VStack key='pinning' className={styles.fragmentCategories}>
                <ConfigFilesPanel selectedCluster={selectedCluster} accordionClassName={styles.accordion} headerClassName={styles.accordionHeader} panelClassName={styles.accordionBody} />
                <AccordionComponent
                  heading={'Cluster Preserved Variables (Table & Editor)'}
                  className={styles.accordion}
                  headerClassName={styles.accordionHeader}
                  panelClassName={styles.accordionBody}
                  body={<PreservedVariablesEditor clusterName={selectedCluster?.name} user={user} />}
                    />
              </VStack>
            </>
          )}
        </Box>
      )}

      {isConfirmModalOpen && (
        <ConfirmModal
          isOpen={isConfirmModalOpen}
          closeModal={closeConfirmModal}
          title={confirmTitle}
          onConfirmClick={() => {
            confirmHandler()
            closeConfirmModal()
          }}
        />
      )}

      <TagContentModal
        isOpen={tagContentModal.open}
        closeModal={() => setTagContentModal({ open: false, tagName: '', data: null })}
        tagName={tagContentModal.tagName}
        data={tagContentModal.data}
      />

      <CommonModal
        isOpen={isHelpModalOpen}
        closeModal={() => setIsHelpModalOpen(false)}
        title={helpAction.title}
        body={helpAction.body}
        size='xl'
      />

      <ComplianceDiffModal
        isOpen={complianceDiffModal.open}
        closeModal={() => setComplianceDiffModal({ open: false, data: null, loading: false })}
        diffData={complianceDiffModal.data}
        loading={complianceDiffModal.loading}
        onAccept={hasPendingCompliance ? handleAcceptCompliance : undefined}
        acceptLoading={acceptLoading}
      />

    </VStack>
  )
}

export default DBConfigs
