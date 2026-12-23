import { Flex, Link, Text, VStack } from '@chakra-ui/react'
import { useHref } from 'react-router-dom'
import { setupTabPath } from '../../ClustersGlobalSettings'
import React, { useState, useEffect } from 'react'

import Dropdown from '../../../components/Dropdown'
import TextForm from '../../../components/TextForm'
import TableType2 from '../../../components/TableType2'
import parentStyles from '../styles.module.scss'
import { useDispatch, useSelector } from 'react-redux'
import { setSetting, switchSetting } from '../../../redux/settingsSlice'
import { getKubeStorageClasses } from '../../../redux/clusterSlice'
import { convertObjectToArrayForDropdown } from '../../../utility/common'
import RMSwitch from '../../../components/RMSwitch'
import RMButton from '../../../components/RMButton'
import SetCredentialsModal from '../../../components/Modals/SetCredentialsModal'
import SSHPrivateKeyModal from '../../../components/Modals/SSHPrivateKeyModal'
import { isOrchestrator, orchestratorChoices, orchestratorHasHost, orchestratorHostBySsh, orchestratorLabel, orchestratorName, settingJsonKey } from '../../../utility/orchestrator'

// the configurator's Databases / Proxies tabs (#2268): scope 'proxy' keeps the proxy rows, 'db' the
// others (the database rows and those both share); no scope keeps every row. A row is placed by
// its setting, never by its label, which changes with the orchestrator.
const PROXY_SETTINGS = [
  'prov-proxy-start-timeout',
  'prov-proxy-service-type',
  'prov-kube-proxy-storage-class',
  'onpremise-ssh-start-proxy-script',
  'onpremise-ssh-stop-proxy-script',
  'prov-proxy-host-template'
]
const scopedRows = (rows, scope) =>
  !scope ? rows : rows.filter((row) => (scope === 'proxy') === PROXY_SETTINGS.includes(row.clusterSetting))

function OrchestratorDbVM({ selectedCluster, user, scope }) {
  const dispatch = useDispatch()
  // Setup → Orchestrators, its own route (#2657): a full load, out of the cluster's view
  const orchestratorsHref = useHref(setupTabPath('Orchestrators'))
  const {
    globalClusters: { monitor }
  } = useSelector((state) => state)
  const kubeStorageClasses = useSelector((state) => state.cluster?.kubeStorageClasses || [])
  const [serviceVMs, setServiceVMs] = useState([])
  const [isSSHCredentialOpen, setIsSSHCredentialOpen] = useState(false)
  const [isSSHKeyOpen, setIsSSHKeyOpen] = useState(false)
  const canEdit = user?.grants?.['cluster-settings'] !== false
  const isKube = isOrchestrator(selectedCluster, 'kube')
  const isProxmox = isOrchestrator(selectedCluster, 'proxmox')
  const isOpenstack = isOrchestrator(selectedCluster, 'openstack')
  // the on-premise SSH settings: every backend whose services run on hosts reached over SSH
  // (onpremise, proxmox, script, openstack: the hostBySsh trait)
  const usesSSH = orchestratorHostBySsh(selectedCluster)
  // the host settings: every backend that drives the machine under a server (the hasHost trait)
  const hasHost = orchestratorHasHost(selectedCluster)
  // what a host template is on this backend: a Proxmox template, a Glance image on OpenStack, what
  // the executable reads on a script backend
  const templateFormat = isProxmox ? 'node/vmid' : isOpenstack ? 'Glance image' : 'image'
  const templateName = isOpenstack ? 'Glance image' : isProxmox ? 'Proxmox template' : 'image the orchestrator script reads'
  // a local script of the replication-manager host, sent over SSH; base64 like every path
  const sshScriptRow = (setting, key, field, body) => ({
    clusterSetting: setting,
    key,
    value: (
      <TextForm
        value={selectedCluster?.config?.[field]}
        placeholder='/etc/replication-manager/scripts/script.sh'
        isDisabled={!canEdit}
        maxLength={1024}
        confirmTitle={`${key} Change`}
        confirmBody={`${body} Empty: the built-in command. Change "${setting}" to: `}
        onSave={(value) => dispatch(setSetting({ clusterName: selectedCluster?.name, setting, value: btoa(value) }))}
      />
    )
  })

  useEffect(() => {
    if (monitor?.serviceVM) {
      setServiceVMs(convertObjectToArrayForDropdown(monitor.serviceVM))
    }
  }, [monitor?.serviceVM])

  useEffect(() => {
    if (selectedCluster?.name && isKube) {
      dispatch(getKubeStorageClasses({ clusterName: selectedCluster.name }))
    }
  }, [selectedCluster?.name, isKube])

  const dataObject = [
    {
      clusterSetting: 'prov-db-start-timeout',
      key: 'Database Start Timeout',
      value: (
        <TextForm
          value={selectedCluster?.config?.provDbStartTimeout}
          placeholder='2m'
          confirmTitle="Database Start Timeout Change"
          confirmBody='Start and image pull timeout of the database containers in the orchestrator (the orchestrator default is 5s, too short for an image pull after a purge). Change "prov-db-start-timeout" to: '
          onSave={(value) => dispatch(setSetting({ clusterName: selectedCluster?.name, setting: 'prov-db-start-timeout', value: value }))}
        />
      )
    },
    {
      clusterSetting: 'prov-proxy-start-timeout',
      key: 'Proxy Start Timeout',
      value: (
        <TextForm
          value={selectedCluster?.config?.provProxyStartTimeout}
          placeholder='2m'
          confirmTitle="Proxy Start Timeout Change"
          confirmBody='Start and image pull timeout of the proxy containers in the orchestrator. Change "prov-proxy-start-timeout" to: '
          onSave={(value) => dispatch(setSetting({ clusterName: selectedCluster?.name, setting: 'prov-proxy-start-timeout', value: value }))}
        />
      )
    },
    {
      clusterSetting: 'prov-db-service-type',
      key: 'Database VM',
      value: (
        <Dropdown
          className={parentStyles.dropdown}
          options={serviceVMs}
          selectedValue={selectedCluster?.config?.provDbServiceType}
          confirmTitle={`Confirm change database VM type to `}
          onChange={(value) => {
            dispatch(
              setSetting({
                clusterName: selectedCluster?.name,
                setting: 'prov-db-service-type',
                value: value
              })
            )
          }}
        />
      )
    },
    {
      clusterSetting: 'prov-proxy-service-type',
      key: 'Proxy VM',
      value: (
        <Dropdown
          className={parentStyles.dropdown}
          options={serviceVMs}
          selectedValue={selectedCluster?.config?.provProxyServiceType}
          confirmTitle={`Confirm change proxy VM type to `}
          onChange={(value) => {
            dispatch(
              setSetting({
                clusterName: selectedCluster?.name,
                setting: 'prov-proxy-service-type',
                value: value
              })
            )
          }}
        />
      )
    },
    {
      clusterSetting: 'prov-net-cni',
      key: 'Provisioning CNI',
      value: (
        <RMSwitch
          isChecked={selectedCluster?.config?.provNetCni}
          isDisabled={user?.grants['cluster-settings'] == false}
          confirmTitle={'Confirm switch settings for prov-net-cni?'}
          onChange={() => dispatch(switchSetting({ clusterName: selectedCluster?.name, setting: 'prov-net-cni' }))}
        />
      )
    },
    isKube && {
      clusterSetting: 'prov-kube-storage-class',
      key: 'Kubernetes Storage Class',
      value: (
        <Dropdown
          className={parentStyles.dropdown}
          options={kubeStorageClasses}
          selectedValue={selectedCluster?.config?.provKubeStorageClass}
          confirmTitle={`Confirm change Kubernetes storage class to `}
          onChange={(value) => {
            dispatch(
              setSetting({
                clusterName: selectedCluster?.name,
                setting: 'prov-kube-storage-class',
                value: value
              })
            )
          }}
        />
      )
    },
    isKube && {
      clusterSetting: 'prov-kube-proxy-storage-class',
      key: 'Kubernetes Proxy Storage Class',
      value: (
        <Dropdown
          className={parentStyles.dropdown}
          options={kubeStorageClasses}
          selectedValue={selectedCluster?.config?.provKubeProxyStorageClass}
          confirmTitle={`Confirm change Kubernetes proxy storage class to `}
          onChange={(value) => {
            dispatch(
              setSetting({
                clusterName: selectedCluster?.name,
                setting: 'prov-kube-proxy-storage-class',
                value: value
              })
            )
          }}
        />
      )
    },
    isKube && {
      // The layout of a database PVC that does not exist yet (#2395); an existing PVC keeps the layout its annotation says.
      clusterSetting: 'prov-kube-pvc-layout',
      key: 'Kubernetes Database PVC Layout (new volumes)',
      value: (
        <Dropdown
          className={parentStyles.dropdown}
          options={[
            { name: 'service-dirs-v1 (data, etc/mysql, init: the OpenSVC service directory)', value: 'service-dirs-v1' },
            { name: 'legacy (datadir at the PVC root, conf.d only)', value: 'legacy' }
          ]}
          selectedValue={selectedCluster?.config?.provKubePvcLayout || 'service-dirs-v1'}
          confirmTitle={`Confirm change Kubernetes database PVC layout for new volumes to `}
          onChange={(value) => {
            dispatch(
              setSetting({
                clusterName: selectedCluster?.name,
                setting: 'prov-kube-pvc-layout',
                value: value
              })
            )
          }}
        />
      )
    },
    isKube && {
      clusterSetting: 'prov-kube-image-force-pull',
      key: 'Kubernetes Force Image Pull',
      value: (
        <RMSwitch
          isChecked={selectedCluster?.config?.provKubeImageForcePull}
          isDisabled={user?.grants['cluster-settings'] == false}
          confirmTitle={'Confirm switch settings for prov-kube-image-force-pull?'}
          onChange={() =>
            dispatch(switchSetting({ clusterName: selectedCluster?.name, setting: 'prov-kube-image-force-pull' }))
          }
        />
      )
    },
    ...(isProxmox
      ? [
          {
            clusterSetting: 'proxmox-api-url',
            key: 'Proxmox API URL',
            value: (
              <TextForm
                value={selectedCluster?.config?.proxmoxApiUrl}
                placeholder='https://pve.example:8006'
                confirmTitle='Proxmox API URL Change'
                confirmBody='The Proxmox VE API endpoint of the hosts of this cluster. Change "proxmox-api-url" to: '
                onSave={(value) => dispatch(setSetting({ clusterName: selectedCluster?.name, setting: 'proxmox-api-url', value: btoa(value) }))}
              />
            )
          },
          {
            clusterSetting: 'proxmox-api-token',
            key: 'Proxmox API Token',
            value: (
              <TextForm
                type='password'
                value={selectedCluster?.config?.proxmoxApiToken || ''}
                placeholder='user@realm!tokenid=secret'
                confirmTitle='Proxmox API Token Change'
                confirmBody='The API token, encrypted in the configuration and never logged. Change "proxmox-api-token"'
                onSave={(value) => dispatch(setSetting({ clusterName: selectedCluster?.name, setting: 'proxmox-api-token', value: btoa(value) }))}
              />
            )
          },
          {
            clusterSetting: 'proxmox-api-insecure',
            key: 'Proxmox API Accept Any Certificate',
            value: (
              <RMSwitch
                isChecked={selectedCluster?.config?.proxmoxApiInsecure}
                isDisabled={user?.grants['cluster-settings'] == false}
                confirmTitle={'Confirm switch settings for proxmox-api-insecure (a lab only)?'}
                onChange={() => dispatch(switchSetting({ clusterName: selectedCluster?.name, setting: 'proxmox-api-insecure' }))}
              />
            )
          },
          {
            clusterSetting: 'prov-db-host-image-url',
            key: 'Template Image URL (a missing template is built from it)',
            value: (
              <TextForm
                value={selectedCluster?.config?.provDbHostImageUrl}
                placeholder='https://cloud.debian.org/images/cloud/bookworm/<date>/debian-12-genericcloud-amd64-<date>.qcow2'
                isDisabled={!canEdit}
                maxLength={1024}
                confirmTitle='Template Image URL Change'
                confirmBody='The cloud image (qcow2) Proxmox VE 8.4+ downloads to build a template that does not exist; set its SHA-512 with it. Change "prov-db-host-image-url" to: '
                onSave={(value) => dispatch(setSetting({ clusterName: selectedCluster?.name, setting: 'prov-db-host-image-url', value: btoa(value) }))}
              />
            )
          },
          {
            clusterSetting: 'prov-db-host-image-checksum',
            key: 'Template Image SHA-512',
            value: (
              <TextForm
                value={selectedCluster?.config?.provDbHostImageChecksum}
                placeholder='128 hexadecimal characters'
                isDisabled={!canEdit}
                maxLength={128}
                confirmTitle='Template Image SHA-512 Change'
                confirmBody='The SHA-512 of the template image, verified by Proxmox at the download: an image whose checksum does not match is never used. Change "prov-db-host-image-checksum" to: '
                onSave={(value) => dispatch(setSetting({ clusterName: selectedCluster?.name, setting: 'prov-db-host-image-checksum', value: btoa(value) }))}
              />
            )
          }
        ]
      : []),
    ...(hasHost
      ? [
          {
            clusterSetting: 'prov-db-host-vmids',
            key: 'Database Host VMs (host=node/vmid)',
            value: (
              <TextForm
                value={selectedCluster?.config?.provDbHostVmids}
                placeholder='db1=pve1/101,db2=pve2/102'
                confirmTitle='Database Host VMs Change'
                confirmBody='The VM under each database server, host=node/vmid pairs comma separated. Change "prov-db-host-vmids" to: '
                onSave={(value) => dispatch(setSetting({ clusterName: selectedCluster?.name, setting: 'prov-db-host-vmids', value: btoa(value) }))}
              />
            )
          },
          {
            clusterSetting: 'prov-db-host-template',
            key: `Create VMs From Template (${templateFormat})`,
            value: (
              <TextForm
                value={selectedCluster?.config?.provDbHostTemplate}
                placeholder={isProxmox ? 'pve1/9000' : ''}
                confirmTitle='Database Host Template Change'
                confirmBody={`The ${templateName} a server without a VM is created from at its provisioning; empty: no VM is created. Change "prov-db-host-template" to: `}
                onSave={(value) => dispatch(setSetting({ clusterName: selectedCluster?.name, setting: 'prov-db-host-template', value: btoa(value) }))}
              />
            )
          },
          {
            clusterSetting: 'prov-proxy-host-template',
            key: `Create Proxy VMs From Template (${templateFormat})`,
            value: (
              <TextForm
                value={selectedCluster?.config?.provProxyHostTemplate}
                placeholder={isProxmox ? 'pve1/9000' : ''}
                isDisabled={!canEdit}
                confirmTitle='Proxy Host Template Change'
                confirmBody={`The ${templateName} a proxy without a VM is created from at its provisioning (it may be the database one); empty: no VM is created, the proxies run on hosts you provide over SSH. Change "prov-proxy-host-template" to: `}
                onSave={(value) => dispatch(setSetting({ clusterName: selectedCluster?.name, setting: 'prov-proxy-host-template', value: btoa(value) }))}
              />
            )
          },
          {
            clusterSetting: 'prov-net-cni-cluster',
            key: 'VM Network',
            value: (
              <TextForm
                value={selectedCluster?.config?.provNetCniCluster}
                placeholder='default'
                isDisabled={!canEdit}
                confirmTitle='VM Network Change'
                confirmBody='The network the VMs of the servers are attached to (a Proxmox bridge, an OpenStack network). Change "prov-net-cni-cluster" to: '
                onSave={(value) => dispatch(setSetting({ clusterName: selectedCluster?.name, setting: 'prov-net-cni-cluster', value }))}
              />
            )
          },
          {
            clusterSetting: 'prov-orchestrator-cluster',
            key: 'DNS Zone Of The Hosts',
            value: (
              <TextForm
                value={selectedCluster?.config?.provOrchestratorCluster}
                placeholder='local'
                isDisabled={!canEdit}
                confirmTitle='DNS Zone Of The Hosts Change'
                confirmBody='The DNS zone or domain the host names of the servers are built with. Change "prov-orchestrator-cluster" to: '
                onSave={(value) => dispatch(setSetting({ clusterName: selectedCluster?.name, setting: 'prov-orchestrator-cluster', value }))}
              />
            )
          },
          {
            clusterSetting: 'prov-db-rolling-upgrade-host',
            key: 'Rolling Upgrade Reboots The Host',
            value: (
              <RMSwitch
                isChecked={selectedCluster?.config?.provDbRollingUpgradeHost}
                isDisabled={user?.grants['cluster-settings'] == false}
                confirmTitle={'Confirm switch settings for prov-db-rolling-upgrade-host?'}
                onChange={() => dispatch(switchSetting({ clusterName: selectedCluster?.name, setting: 'prov-db-rolling-upgrade-host' }))}
              />
            )
          },
          {
            clusterSetting: 'prov-db-host-upgrade-script',
            key: 'Host Upgrade Script (run in the guest before the reboot)',
            value: (
              <TextForm
                value={selectedCluster?.config?.provDbHostUpgradeScript}
                placeholder='/etc/replication-manager/host-upgrade.sh'
                confirmTitle='Host Upgrade Script Change'
                confirmBody='A local script run over ssh in the guest before its reboot in the rolling upgrade; empty: reboot only. Change "prov-db-host-upgrade-script" to: '
                onSave={(value) => dispatch(setSetting({ clusterName: selectedCluster?.name, setting: 'prov-db-host-upgrade-script', value: btoa(value) }))}
              />
            )
          },
          {
            clusterSetting: 'prov-db-host-reboot-timeout',
            key: 'Host Reboot Timeout (s)',
            value: (
              <TextForm
                value={selectedCluster?.config?.provDbHostRebootTimeout}
                placeholder='600'
                confirmTitle='Host Reboot Timeout Change'
                confirmBody='Seconds for a host action and for a rebooted VM to run and answer on ssh. Change "prov-db-host-reboot-timeout" to: '
                onSave={(value) => dispatch(setSetting({ clusterName: selectedCluster?.name, setting: 'prov-db-host-reboot-timeout', value: value }))}
              />
            )
          }
        ]
      : []),
    ...(usesSSH
      ? [
          {
            clusterSetting: 'onpremise-ssh',
            key: 'SSH To The Hosts',
            value: (
              <RMSwitch
                isChecked={selectedCluster?.config?.onpremiseSsh}
                isDisabled={!canEdit}
                confirmTitle={'Confirm switch settings for onpremise-ssh?'}
                onChange={() => dispatch(switchSetting({ clusterName: selectedCluster?.name, setting: 'onpremise-ssh' }))}
              />
            )
          },
          {
            clusterSetting: 'onpremise-ssh-port',
            key: 'SSH Port',
            value: (
              <TextForm
                value={selectedCluster?.config?.onpremiseSshPort}
                placeholder='22'
                isDisabled={!canEdit}
                confirmTitle='SSH Port Change'
                confirmBody='The SSH port of the database and proxy hosts. Change "onpremise-ssh-port" to: '
                onSave={(value) => dispatch(setSetting({ clusterName: selectedCluster?.name, setting: 'onpremise-ssh-port', value }))}
              />
            )
          },
          {
            clusterSetting: 'onpremise-ssh-credential',
            key: 'SSH Credentials',
            value: (
              <Flex align='center' gap='3' wrap='wrap'>
                <Text as='span' color='gray.500'>user:password ****</Text>
                <RMButton isDisabled={!canEdit} onClick={() => setIsSSHCredentialOpen(true)}>Change</RMButton>
              </Flex>
            )
          },
          {
            clusterSetting: 'onpremise-ssh-private-key',
            key: 'SSH Private Key',
            value: (
              <Flex align='center' gap='3' wrap='wrap'>
                <Text as='span' fontFamily='mono' fontSize='sm'>{selectedCluster?.config?.onpremiseSshPrivateKey || '~/.ssh/id_rsa (default)'}</Text>
                <RMButton isDisabled={!canEdit} onClick={() => setIsSSHKeyOpen(true)}>Change</RMButton>
              </Flex>
            )
          },
          sshScriptRow('onpremise-ssh-start-db-script', 'SSH Start Database Script', 'onpremiseSshStartDbScript', 'Starts the database on its host.'),
          sshScriptRow('onpremise-ssh-db-job-script', 'SSH Database Jobs Script', 'onpremiseSshDbJobScript', 'Runs the database jobs on its host.'),
          sshScriptRow('onpremise-ssh-upgrade-db-script', 'SSH Upgrade Database Script', 'onpremiseSshUpgradeDbScript', 'Upgrades the database in the rolling upgrade.'),
          sshScriptRow('onpremise-ssh-start-proxy-script', 'SSH Start Proxy Script', 'onpremiseSshStartProxyScript', 'Starts the proxy on its host.'),
          sshScriptRow('onpremise-ssh-stop-proxy-script', 'SSH Stop Proxy Script', 'onpremiseSshStopProxyScript', 'Stops the proxy on its host.')
        ]
      : []),
    {
      clusterSetting: 'prov-db-docker-engines-bundle',
      key: 'Engines Bundle (S3, DuckDB)',
      value: (
        <RMSwitch
          isChecked={selectedCluster?.config?.provDbDockerEnginesBundle}
          isDisabled={user?.grants['cluster-settings'] == false}
          confirmTitle={'Confirm switch settings for prov-db-docker-engines-bundle?'}
          onChange={() =>
            dispatch(switchSetting({ clusterName: selectedCluster?.name, setting: 'prov-db-docker-engines-bundle' }))
          }
        />
      )
    },
    {
      clusterSetting: 'prov-db-columnstore-threads',
      key: 'ColumnStore Threads From Cores',
      value: (
        <RMSwitch
          isChecked={selectedCluster?.config?.provDbColumnstoreThreads}
          isDisabled={user?.grants['cluster-settings'] == false}
          confirmTitle={'Confirm switch settings for prov-db-columnstore-threads?'}
          onChange={() =>
            dispatch(switchSetting({ clusterName: selectedCluster?.name, setting: 'prov-db-columnstore-threads' }))
          }
        />
      )
    },
    {
      clusterSetting: 'prov-db-columnstore-disk-aggregation',
      key: 'ColumnStore Disk Aggregation',
      value: (
        <RMSwitch
          isChecked={selectedCluster?.config?.provDbColumnstoreDiskAggregation}
          isDisabled={user?.grants['cluster-settings'] == false}
          confirmTitle={'Confirm switch settings for prov-db-columnstore-disk-aggregation?'}
          onChange={() =>
            dispatch(switchSetting({ clusterName: selectedCluster?.name, setting: 'prov-db-columnstore-disk-aggregation' }))
          }
        />
      )
    },
    {
      clusterSetting: 'prov-db-columnstore-disk-join',
      key: 'ColumnStore Disk Join',
      value: (
        <RMSwitch
          isChecked={selectedCluster?.config?.provDbColumnstoreDiskJoin}
          isDisabled={user?.grants['cluster-settings'] == false}
          confirmTitle={'Confirm switch settings for prov-db-columnstore-disk-join?'}
          onChange={() =>
            dispatch(switchSetting({ clusterName: selectedCluster?.name, setting: 'prov-db-columnstore-disk-join' }))
          }
        />
      )
    },
    {
      // ColumnStore's two memories in MB, 0: a third (block cache) and two thirds (join memory) of the
      // columnstore share of prov-db-memory-shared-pct; written at the next config push and restart
      clusterSetting: 'prov-db-columnstore-block-cache-mb',
      key: 'ColumnStore Block Cache MB',
      value: (
        <TextForm
          value={String(selectedCluster?.config?.provDbColumnstoreBlockCacheMb ?? 0)}
          placeholder='0'
          isDisabled={user?.grants['cluster-settings'] == false}
          confirmTitle={'ColumnStore block cache'}
          confirmBody={'Block cache of ColumnStore in MB (DBBC NumBlocksPct). 0: a third of the columnstore share of the shared buffers. Applied at the next restart of each ColumnStore server. Change prov-db-columnstore-block-cache-mb to: '}
          onSave={(v) => dispatch(setSetting({ clusterName: selectedCluster?.name, setting: 'prov-db-columnstore-block-cache-mb', value: v || '0' }))}
        />
      )
    },
    {
      clusterSetting: 'prov-db-columnstore-um-mem-mb',
      key: 'ColumnStore Join Memory MB',
      value: (
        <TextForm
          value={String(selectedCluster?.config?.provDbColumnstoreUmMemMb ?? 0)}
          placeholder='0'
          isDisabled={user?.grants['cluster-settings'] == false}
          confirmTitle={'ColumnStore join memory'}
          confirmBody={'Join and aggregation memory of ColumnStore in MB (HashJoin TotalUmMemory and columnstore_um_mem_limit). 0: two thirds of the columnstore share of the shared buffers. Applied at the next restart of each ColumnStore server. Change prov-db-columnstore-um-mem-mb to: '}
          onSave={(v) => dispatch(setSetting({ clusterName: selectedCluster?.name, setting: 'prov-db-columnstore-um-mem-mb', value: v || '0' }))}
        />
      )
    },
    {
      clusterSetting: 'prov-docker-daemon-private',
      key: 'Provisioning Private Docker Daemon',
      value: (
        <RMSwitch
          isChecked={selectedCluster?.config?.provDockerDaemonPrivate}
          isDisabled={user?.grants['cluster-settings'] == false}
          confirmTitle={'Confirm switch settings for prov-docker-daemon-private?'}
          onChange={() =>
            dispatch(switchSetting({ clusterName: selectedCluster?.name, setting: 'prov-docker-daemon-private' }))
          }
        />
      )
    },
    {
      clusterSetting: 'prov-object-allow-overwrite',
      key: 'Provisioning Allow Overwrite Config/Secret Objects',
      value: (
        <RMSwitch
          isChecked={selectedCluster?.config?.provObjectAllowOverwrite}
          isDisabled={user?.grants['cluster-settings'] == false}
          confirmTitle={'Confirm switch settings for prov-object-allow-overwrite?'}
          onChange={() =>
            dispatch(switchSetting({ clusterName: selectedCluster?.name, setting: 'prov-object-allow-overwrite' }))
          }
        />
      )
    }
  ].filter(Boolean)

  // #2657: the infrastructure is the orchestrator block's, the cluster attaches one. On a block,
  // the settings it provides are a read-only summary (changed in Setup → Orchestrators,
  // by the instance administrator); the cluster keeps its own rows (its VMs, its rolling-upgrade
  // switch, its SSH identity, its services). Without a block (the flat form) every row stays.
  const blockName = orchestratorName(selectedCluster)
  const blockKeys = selectedCluster?.orchestratorBlockSettings || []
  const shown = (v) => (v === true ? 'on' : v === false ? 'off' : v === undefined || v === null || v === '' ? '(empty)' : String(v))
  const chooserRow = {
    clusterSetting: 'prov-orchestrator',
    key: 'Orchestrator',
    value: (
      <Dropdown
        className={parentStyles.dropdown}
        options={orchestratorChoices(monitor?.serviceOrchestrators)}
        selectedValue={blockName || selectedCluster?.config?.provOrchestrator}
        isDisabled={!canEdit && !user?.grants?.['prov-settings']}
        confirmTitle={'Deploy this cluster on the orchestrator '}
        onChange={(value) => dispatch(setSetting({ clusterName: selectedCluster?.name, setting: 'prov-orchestrator', value }))}
      />
    )
  }
  const summaryRow = blockName && {
    key: `Set by orchestrator ${orchestratorLabel(selectedCluster)}`,
    value: (
      <VStack align='start' spacing='0'>
        <Text fontSize='sm' color='gray.500'>
          Changed in <Link href={orchestratorsHref} color='blue.500' textDecoration='underline'>Setup → Orchestrators</Link>, by the instance administrator
        </Text>
        {blockKeys.map((k) => (
          <Text key={k} fontSize='sm'>
            <Text as='span' fontFamily='mono'>{k}</Text>: {shown(selectedCluster?.config?.[settingJsonKey(k)])}
          </Text>
        ))}
      </VStack>
    )
  }
  const rows = [
    chooserRow,
    summaryRow,
    ...(blockName ? dataObject.filter((row) => !blockKeys.includes(row.clusterSetting)) : dataObject)
  ].filter(Boolean)
  return (
    <VStack>
      <TableType2 dataArray={scopedRows(rows, scope)} className={parentStyles.table} />
      {isSSHCredentialOpen && (
        <SetCredentialsModal clusterName={selectedCluster?.name} isOpen={isSSHCredentialOpen}
          type='onpremise-ssh-credential' closeModal={() => setIsSSHCredentialOpen(false)} />
      )}
      {isSSHKeyOpen && (
        <SSHPrivateKeyModal isOpen={isSSHKeyOpen} closeModal={() => setIsSSHKeyOpen(false)}
          currentPath={selectedCluster?.config?.onpremiseSshPrivateKey}
          onSave={(value) => dispatch(setSetting({ clusterName: selectedCluster?.name, setting: 'onpremise-ssh-private-key', value: value ? btoa(value) : '', inBody: true }))} />
      )}
    </VStack>
  )
}

export default OrchestratorDbVM
