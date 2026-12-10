import { Box, HStack, Input } from '@chakra-ui/react'
import React, { useState, useEffect } from 'react'
import styles from './styles.module.scss'
import modalStyles from '../../components/Modals/styles.module.scss'
import RMSwitch from '../../components/RMSwitch'
import Dropdown from '../../components/Dropdown'
import RMButton from '../../components/RMButton'
import RMIconButton from '../../components/RMIconButton'
import TableType2 from '../../components/TableType2'
import ConfirmModal from '../../components/Modals/ConfirmModal'
import CommonModal from '../../components/Modals/CommonModal'
import Markdown from 'react-markdown'
import remarkGfm from 'remark-gfm'
import { HiQuestionMarkCircle } from 'react-icons/hi'
import { useDispatch } from 'react-redux'
import { setSetting, switchSetting } from '../../redux/settingsSlice'

// A single value setting: text/number/duration input with a confirmed Save.
function EditableSetting({ clusterName, setting, initial, placeholder, isDisabled }) {
  const dispatch = useDispatch()
  const [val, setVal] = useState(initial ?? '')
  const [confirmOpen, setConfirmOpen] = useState(false)
  useEffect(() => {
    setVal(initial ?? '')
  }, [initial])
  const dirty = String(val) !== String(initial ?? '')
  return (
    <HStack>
      <Input size='sm' width='130px' placeholder={placeholder} value={val} isDisabled={isDisabled} onChange={(e) => setVal(e.target.value)} />
      <RMButton size='sm' isDisabled={isDisabled || !dirty} onClick={() => setConfirmOpen(true)}>Save</RMButton>
      {confirmOpen && (
        <ConfirmModal
          isOpen={confirmOpen}
          closeModal={() => setConfirmOpen(false)}
          title={`Confirm ${setting} = ${val}`}
          onConfirmClick={() => {
            dispatch(setSetting({ clusterName, setting, value: String(val) }))
            setConfirmOpen(false)
          }}
        />
      )}
    </HStack>
  )
}

// Dynamic resource management: the switch, the alignment mode, the safety margins,
// and the client-settable per-action scale SPEEDS. Grouped here under one retractable tab.
function DynamicConfigSettings({ selectedCluster, user }) {
  const dispatch = useDispatch()
  const cfg = selectedCluster?.config || {}
  const clusterName = selectedCluster?.name
  const disabled = user?.grants?.['cluster-settings'] === false

  const [isInfoOpen, setIsInfoOpen] = useState(false)
  const [info, setInfo] = useState({ title: '', body: <></> })
  const openInfo = (title, content) => {
    setInfo({ title, body: <Box className={modalStyles.infoTooltip}><Markdown remarkPlugins={[remarkGfm]}>{content}</Markdown></Box> })
    setIsInfoOpen(true)
  }
  const h = (content, title) => (
    <RMIconButton icon={HiQuestionMarkCircle} onClick={() => openInfo(title, content)} iconFontsize='1rem' variant='ghost' style={{ opacity: 0.5, minWidth: '1.5rem', height: '1.5rem' }} />
  )

  const num = (setting, initial, ph) => <EditableSetting clusterName={clusterName} setting={setting} initial={initial} placeholder={ph} isDisabled={disabled} />

  const dataObject = [
    {
      clusterSetting: 'prov-db-apply-dynamic-config',
      key: 'Apply Dynamic Config On Change Tags',
      help: h(`**Apply Dynamic Config**\n\nWhen enabled, config changes are applied dynamically via \`SET GLOBAL\` (no restart); restart-only variables are written for the next restart.\n\nConfig: \`prov-db-apply-dynamic-config\``, 'Apply Dynamic Config'),
      value: (<RMSwitch confirmTitle={'Confirm switch settings for prov-db-apply-dynamic-config?'} onChange={() => dispatch(switchSetting({ clusterName, setting: 'prov-db-apply-dynamic-config' }))} isDisabled={disabled} isChecked={cfg.provDBApplyDynamicConfig} />)
    },
    {
      clusterSetting: 'prov-db-dynamic-resource',
      key: 'Apply Dynamic Config On Resource Resize',
      help: h(`**Dynamic Resource Resize**\n\nWhen on, a provisioned-memory change (e.g. a DBU/plan resize) is applied to the RUNNING database live (SET GLOBAL + cgroup via orchestrator/client hook) instead of a restart. Restart-only vars still schedule a restart. Optional hooks: \`prov-db-dynamic-resource-can-change-script\` (feasibility) and \`prov-db-dynamic-resource-change-script\` (does the infra resize).\n\nConfig: \`prov-db-dynamic-resource\``, 'Apply Dynamic Config On Resource Resize'),
      value: (<RMSwitch confirmTitle={'Confirm switch settings for prov-db-dynamic-resource?'} onChange={() => dispatch(switchSetting({ clusterName, setting: 'prov-db-dynamic-resource' }))} isDisabled={disabled} isChecked={cfg.provDbDynamicResource} />)
    },
    {
      clusterSetting: 'prov-app-dynamic-resource',
      key: 'Apply App Resize Live',
      help: h(`**App Live Resize**\n\nWhen on, an app memory/cores/units (APU) change is applied to the RUNNING app live instead of a reprovision: the container cgroup moves on the orchestrator (OpenSVC v3 pg update; the cap lives on the slice when prov-db-docker-run-args-limit is off, otherwise the resize waits for the reprovision), the app configurator re-renders its files from the new size and the app's reload task runs (APP_RELOAD_COMMAND of the template, e.g. php-fpm USR2).\n\nConfig: \`prov-app-dynamic-resource\``, 'App Live Resize'),
      value: (<RMSwitch confirmTitle={'Confirm switch settings for prov-app-dynamic-resource?'} onChange={() => dispatch(switchSetting({ clusterName, setting: 'prov-app-dynamic-resource' }))} isDisabled={disabled} isChecked={cfg.provAppDynamicResource} />)
    },
    {
      clusterSetting: 'prov-app-ipv6-forward',
      key: 'App IPv6 Forward',
      help: h(`**App IPv6 Forward**\n\nWhen on (default), an app that sets \`app-ipv6-forward-ports\` (an image that listens on IPv4 only, such as Manticore) gets a small sidecar in its network namespace that accepts on the app's IPv6 addresses and relays to 127.0.0.1 on the same ports, so it answers on an IPv6-only network. Off: no app of the cluster gets it. Applied at each app's next reprovision.\n\nConfig: \`prov-app-ipv6-forward\``, 'App IPv6 Forward'),
      value: (<RMSwitch confirmTitle={'Confirm switch settings for prov-app-ipv6-forward?'} onChange={() => dispatch(switchSetting({ clusterName, setting: 'prov-app-ipv6-forward' }))} isDisabled={disabled} isChecked={cfg.provAppIpv6Forward} />)
    },
    {
      clusterSetting: 'app-config-in-section',
      key: 'Apps In Cluster Config',
      help: h(`**Apps In Cluster Config**\n\nWhen on (default), each app is an entry of the cluster's config (\`[[saved-<cluster>.apps]]\`), written by the config save, pushed to the config repo and replayed by the peers like any setting. An \`apps/<app>.toml\` file is migrated into it at the start and kept as \`<app>.toml.migrated\`. Off: each app keeps its own \`apps/<app>.toml\` file, as before.\n\nConfig: \`app-config-in-section\``, 'Apps In Cluster Config'),
      value: (<RMSwitch confirmTitle={'Confirm switch settings for app-config-in-section?'} onChange={() => dispatch(switchSetting({ clusterName, setting: 'app-config-in-section' }))} isDisabled={disabled} isChecked={cfg.appConfigInSection} />)
    },
    {
      clusterSetting: 'prov-orchestrator-deployment-upgrade-on-start',
      key: 'Reapply Deployment On Start',
      help: h(`**Reapply Deployment On Start**\n\nOn each node (re)start during a rolling restart/upgrade, re-render and push the full deployment (service config: the plan-driven container memory cap, image, run_args, env) to the orchestrator BEFORE start, so the recreated container comes up on the CURRENT config instead of the one written at the last provision. This is how a plan/cap change actually lands on restart. The IMAGE is never changed by a restart: the service keeps the image it runs, only the rolling upgrade moves it to prov-db-image. The live in-plan resize (pg_mem_limit + MySQL SET GLOBAL) is separate and unaffected; this only raises the outer ceiling. On by default.\n\nConfig: \`prov-orchestrator-deployment-upgrade-on-start\``, 'Reapply Deployment On Start'),
      value: (<RMSwitch confirmTitle={'Confirm switch settings for prov-orchestrator-deployment-upgrade-on-start?'} onChange={() => dispatch(switchSetting({ clusterName, setting: 'prov-orchestrator-deployment-upgrade-on-start' }))} isDisabled={disabled} isChecked={cfg.provOrchestratorDeploymentUpgradeOnStart} />)
    },
    {
      clusterSetting: 'prov-db-upgrade-major-reprov',
      key: 'Reprovision On Major Upgrade',
      help: h(`**Reprovision On Major Upgrade**

Rolling upgrade across a major release: provision each node again from scratch on the new release and reseed it from the master (a rolling reprov, node by node, replicas first then the old master after the switchover) instead of restarting it on its data directory and letting the engine run mariadb-upgrade. Cleaner for a major move, longer (a full reseed per node). A downgrade across a major always reprovisions, whatever this switch says, because a data directory rewritten by a newer major cannot start on the older one. Off by default.

Config: \`prov-db-upgrade-major-reprov\``, 'Reprovision On Major Upgrade'),
      value: (<RMSwitch confirmTitle={'Confirm switch settings for prov-db-upgrade-major-reprov?'} onChange={() => dispatch(switchSetting({ clusterName, setting: 'prov-db-upgrade-major-reprov' }))} isDisabled={disabled} isChecked={cfg.provDbUpgradeMajorReprov} />)
    },
    {
      clusterSetting: 'prov-db-dynamic-resize-policy',
      key: 'Dynamic Resize Policy',
      help: h(`**Dynamic Resize Policy**\n\nWHEN a live memory resize (Apply Dynamic Config On Resource Resize) is applied:\n\n- **scale-speed** (default): as saturation dictates, throttled by the Scale Speeds below.\n- **daily-time**: deferred to a fixed daily clock time (Dynamic Resize Daily Time), so any InnoDB buffer-pool-resize stall is contained to an off-peak hour.\n\nCPU/IO tuning is unaffected (no stall).\n\nConfig: \`prov-db-dynamic-resize-policy\``, 'Dynamic Resize Policy'),
      value: (
        <Dropdown
          options={[{ value: 'scale-speed', label: 'scale-speed (default)' }, { value: 'daily-time', label: 'daily-time' }]}
          selectedValue={cfg.provDBDynamicResizePolicy || 'scale-speed'}
          confirmTitle='Confirm dynamic resize policy: '
          onChange={(value) => dispatch(setSetting({ clusterName, setting: 'prov-db-dynamic-resize-policy', value }))}
        />
      )
    },
    {
      clusterSetting: 'prov-db-dynamic-resize-daily-time',
      key: 'Dynamic Resize Daily Time',
      help: h(`**Dynamic Resize Daily Time**\n\nDaily clock time HH:MM (24h, server-local) at which the live memory resize is applied when Dynamic Resize Policy = **daily-time**. Ignored under scale-speed.\n\nConfig: \`prov-db-dynamic-resize-daily-time\``, 'Dynamic Resize Daily Time'),
      value: num('prov-db-dynamic-resize-daily-time', cfg.provDBDynamicResizeDailyTime, '03:00')
    },
    {
      clusterSetting: 'prov-auto-update-compliance',
      key: 'Auto-Update Compliance',
      help: h(`**Auto-Update Compliance**\n\nWhen enabled, repman regenerates the config from a new compliance module automatically (repman side).\n\nConfig: \`prov-auto-update-compliance\``, 'Auto-Update Compliance'),
      value: (<RMSwitch confirmTitle={'Confirm switch settings for prov-auto-update-compliance?'} onChange={() => dispatch(switchSetting({ clusterName, setting: 'prov-auto-update-compliance' }))} isDisabled={disabled} isChecked={cfg.provAutoUpdateCompliance} />)
    },
    {
      clusterSetting: 'prov-db-compliance-auto-agree',
      key: 'Auto-Agree Compliance',
      help: h(`**Auto-Agree Compliance**\n\nWhen enabled, a config VALUE delta is auto-agreed to the compliance value and pushed to the DB (value changes only; dropped/deprecated/unknown vars always stay for manual review). Disabled = manual review. DB side.\n\nConfig: \`prov-db-compliance-auto-agree\``, 'Auto-Agree Compliance'),
      value: (<RMSwitch confirmTitle={'Confirm switch settings for prov-db-compliance-auto-agree?'} onChange={() => dispatch(switchSetting({ clusterName, setting: 'prov-db-compliance-auto-agree' }))} isDisabled={disabled} isChecked={cfg.provDbComplianceAutoAgree} />)
    },
    {
      clusterSetting: 'prov-db-create-replication-user',
      key: 'Create Replication User',
      help: h(`**Create Replication User**\n\nAt provisioning, creates the replication user (\`replication-credential\`) on every database server, outside the binary log, with the replication grant only, when it is not the database user. Every node gets its own copy, so any of them can be promoted by a failover. Never applied to a database repman did not provision.\n\nConfig: \`prov-db-create-replication-user\``, 'Create Replication User'),
      value: (<RMSwitch confirmTitle={'Confirm switch settings for prov-db-create-replication-user?'} onChange={() => dispatch(switchSetting({ clusterName, setting: 'prov-db-create-replication-user' }))} isDisabled={disabled} isChecked={cfg.provDbCreateReplicationUser} />)
    },
    {
      clusterSetting: 'prov-db-resource-align',
      key: 'Resource Alignment On Start',
      help: h(`**Resource Alignment On Start**\n\nAligns the container memory cap (the outer ceiling, applied when the container is (re)started) to the DBU tier.\n\n- **plan** (default): tier = the plan / node count\n- **up**: tier = max-axis config DBU (coherence/debug)\n- **off**: cap = prov-db-memory (legacy)\n\nConfig: \`prov-db-resource-align\``, 'Resource Alignment On Start'),
      value: (
        <Dropdown
          options={[{ value: 'plan', label: 'plan (default)' }, { value: 'up', label: 'up' }, { value: 'off', label: 'off' }]}
          selectedValue={cfg.provDbResourceAlign || 'plan'}
          confirmTitle='Confirm resource alignment: '
          onChange={(value) => dispatch(setSetting({ clusterName, setting: 'prov-db-resource-align', value }))}
        />
      )
    },
    {
      clusterSetting: 'prov-db-cap-safety-pct',
      key: 'Saturation Margin %',
      help: h(`**Saturation safety margin (high-water)**\n\nA server is "over" a reference (config or plan) on an axis when it consumes >= (1 - pct/100) of it. Drives raise-resources & cap-up.\n\nConfig: \`prov-db-cap-safety-pct\` (default 15 -> fires at 85%)`, 'Saturation Margin'),
      value: num('prov-db-cap-safety-pct', cfg.provDbCapSafetyPct, '15')
    },
    {
      clusterSetting: 'prov-db-cap-shrink-pct',
      key: 'Shrink Margin %',
      help: h(`**Shrink margin (low-water)**\n\nA server is "under" a reference when it consumes <= (pct/100) of it. Drives shrink-resources & cap-down. The dead-band between shrink-pct and (100 - safety-pct) is status quo.\n\nConfig: \`prov-db-cap-shrink-pct\` (default 50)`, 'Shrink Margin'),
      value: num('prov-db-cap-shrink-pct', cfg.provDbCapShrinkPct, '50')
    },
    {
      clusterSetting: 'prov-db-overcommit-pct',
      key: 'Overcommit % (scale-up ceiling)',
      help: h(`**Commercial scalability-up barrier**\n\nMax percent the dynamic resource change may auto-grow the plan (plan x (1 + pct/100)) before a manual plan raise is required.\n\nConfig: \`prov-db-overcommit-pct\` (default 50)`, 'Overcommit %'),
      value: num('prov-db-overcommit-pct', cfg.provDbOvercommitPct, '50')
    },
    {
      clusterSetting: 'prov-db-undercommit-pct',
      key: 'Undercommit % (scale-down floor)',
      help: h(`**Commercial scalability-down floor**\n\nThe pendant of the overcommit ceiling: max percent the dynamic resource change may auto-shrink resources UNDER the plan (down to floor(plan x (1 - pct/100)) DBU per node, never under 1 DBU).\n\nConfig: \`prov-db-undercommit-pct\` (default 50)`, 'Undercommit %'),
      value: num('prov-db-undercommit-pct', cfg.provDbUndercommitPct, '50')
    },
    {
      clusterSetting: 'prov-db-scale-up-config-in-plan-speed',
      key: 'Scale-Up Speed (resources, in-plan)',
      help: h(`**Scale-up speed — resources within the plan**\n\nHow long a server's config saturation must persist before repman scales its resources UP (free within the plan). A duration.\n\nConfig: \`prov-db-scale-up-config-in-plan-speed\` (default 1m)`, 'Scale-Up Speed (resources)'),
      value: num('prov-db-scale-up-config-in-plan-speed', cfg.scaleUpConfigInPlanSpeed, '1m')
    },
    {
      clusterSetting: 'prov-db-scale-down-config-in-plan-speed',
      key: 'Scale-Down Speed (resources, in-plan)',
      help: h(`**Scale-down speed — resources within the plan**\n\nHow long under-use must persist before repman scales resources DOWN (slower than up, avoids thrashing). A duration.\n\nConfig: \`prov-db-scale-down-config-in-plan-speed\` (default 5m)`, 'Scale-Down Speed (resources)'),
      value: num('prov-db-scale-down-config-in-plan-speed', cfg.scaleDownConfigInPlanSpeed, '5m')
    },
    {
      clusterSetting: 'prov-db-scale-up-plan-speed',
      key: 'Scale-Up Speed (plan / cap up)',
      help: h(`**Scale-up speed — the plan (cap up)**\n\nHow long consumption must persist against the plan before repman raises the plan. Commercial, so slower than in-plan. A duration.\n\nConfig: \`prov-db-scale-up-plan-speed\` (default 30m)`, 'Scale-Up Speed (plan)'),
      value: num('prov-db-scale-up-plan-speed', cfg.scaleUpPlanSpeed, '30m')
    },
    {
      clusterSetting: 'prov-db-scale-down-plan-speed',
      key: 'Scale-Down Speed (plan / cap down)',
      help: h(`**Scale-down speed — the plan (cap down)**\n\nHow long under-use must persist before repman lowers the plan. Most conservative (don't yo-yo the billed plan). A duration.\n\nConfig: \`prov-db-scale-down-plan-speed\` (default 1h)`, 'Scale-Down Speed (plan)'),
      value: num('prov-db-scale-down-plan-speed', cfg.scaleDownPlanSpeed, '1h')
    }
  ]

  return (
    <>
      <TableType2 dataArray={dataObject} className={styles.tableWithHelp} helpColumn={true} />
      <CommonModal isOpen={isInfoOpen} closeModal={() => setIsInfoOpen(false)} title={info.title} body={info.body} size='xl' />
    </>
  )
}

export default DynamicConfigSettings
