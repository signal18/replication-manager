import { Box, Flex, Text } from '@chakra-ui/react'
import React, { useState } from 'react'
import styles from './styles.module.scss'
import { useDispatch, useSelector } from 'react-redux'
import TableType2 from '../../components/TableType2'
import { setSetting, switchSetting } from '../../redux/settingsSlice'
import { selectClusterS3Providers } from '../../redux/clusterSlice'
import TextForm from '../../components/TextForm'
import RMSwitch from '../../components/RMSwitch'
import Dropdown from '../../components/Dropdown'
import RMIconButton from '../../components/RMIconButton'
import RMButton from '../../components/RMButton'
import CommonModal from '../../components/Modals/CommonModal'
import ConfirmModal from '../../components/Modals/ConfirmModal'
import { clusterService } from '../../services/clusterService'
import modalStyles from '../../components/Modals/styles.module.scss'
import Markdown from 'react-markdown'
import remarkGfm from 'remark-gfm'
import { HiQuestionMarkCircle } from 'react-icons/hi'

// The S3 CDC stream between replication-manager instances (#2473): the publish of this cluster's
// tables into a bucket (source side, replication-plugin-publish-*) and the S3 feed that applies a
// stream another instance publishes (destination side, replication-plugin-feed-s3-*). An empty
// provider is the off switch of each side.

const NONE = '__none__'

function ReplicationStreamSettings({ selectedCluster, user }) {
  const dispatch = useDispatch()
  const [action, setAction] = useState({ title: '', body: <></> })
  const [isCommonModalOpen, setIsCommonModalOpen] = useState(false)
  // the restart of a stream of the feed from zero: its name (empty: all), the confirm, the answer
  const [resetStream, setResetStream] = useState('')
  const [resetConfirm, setResetConfirm] = useState(false)
  const [resetResult, setResetResult] = useState('')
  const loadedS3Providers = useSelector(selectClusterS3Providers)
  const s3Providers = selectedCluster?.clusterS3Providers || loadedS3Providers || []
  const conf = selectedCluster?.config || {}
  const name = selectedCluster?.name
  const readOnly = user?.grants['cluster-settings'] == false

  const openInfoModal = (title, content) => {
    setAction({ title, body: <Box className={modalStyles.infoTooltip}><Markdown remarkPlugins={[remarkGfm]}>{content}</Markdown></Box> })
    setIsCommonModalOpen(true)
  }
  const h = (content, title) => <RMIconButton icon={HiQuestionMarkCircle} onClick={() => openInfoModal(title, content)} iconFontsize='1rem' variant='ghost' style={{ opacity: 0.5, minWidth: '1.5rem', height: '1.5rem' }} />
  const set = (setting, value, inBody = false) => dispatch(setSetting({ clusterName: name, setting, value, inBody }))
  const providerRow = (setting, key, value, help) => ({
    clusterSetting: setting, key, help: h(help, key),
    value: (<Dropdown options={[{ name: 'none', value: NONE }, ...s3Providers.map((p) => ({ name: p.name, value: p.name }))]} selectedValue={value || NONE} isDisabled={readOnly} confirmTitle={`Change ${setting}?`} onChange={(v) => set(setting, v === NONE ? '' : v)} />)
  })
  // the account a link runs as: recorded when a Cloud18 user starts it, only cleared here
  const accountRow = (setting, key, value, help) => ({
    clusterSetting: setting, key, help: h(help, key),
    value: (<Flex gap='2' align='center'><Text fontSize='sm'>{value || 'none yet: recorded when a Cloud18 user starts the link'}</Text>{value && <RMButton size='xs' isDisabled={readOnly} onClick={() => set(setting, '')}>Clear</RMButton>}</Flex>)
  })
  const passwordRow = (setting, key, help) => ({
    clusterSetting: setting, key, help: h(help, key),
    value: (<TextForm type='password' value='' isDisabled={readOnly} confirmTitle={`Confirm ${setting}`} onSave={(v) => set(setting, btoa(v), true)} />)
  })
  const registered = (conf.cloud18GitUser || '').toLowerCase()
  const needsPassword = (u) => !!u && u.toLowerCase() !== registered
  const textRow = (setting, key, value, help, regexPattern) => ({
    clusterSetting: setting, key, help: h(help, key),
    value: (<TextForm value={value} regexPattern={regexPattern} isDisabled={readOnly} confirmTitle={`Confirm ${setting} to `} onSave={(v) => set(setting, v)} />)
  })

  const sso = `With a provider reached with the Cloud18 SSO, the keys live an hour: replication-manager gets them and renews them in the running plugin, never in a file. The stream is in the Cloud18 account's own folder (the token's sub).`
  const hPubEnabled = `**Publish Running**\n\nStarts and stops the capture of this cluster's binlog into the bucket. Stopped, its position and the bucket are kept: started again it resumes.\n\nConfig: \`replication-plugin-publish-enabled\``
  const hPubPath = `The stream's path in the bucket is derived, never typed: \`publishers/<plugin>/<instance uri>/<cluster>\` (this instance's URI, domain.subdomain.zone; this cluster; the plugin repl-mariadb-mariadb-cdc), inside the Cloud18 account's folder with the Cloud18 SSO.`
  const hPubProvider = `**Publish S3 Provider**\n\nThe S3 provider of this cluster (Settings, S3 Providers) the stream is published to. The destination instance is set with the same storage and bucket. **none**: no stream (the off switch). ${hPubPath} A provider with its own keys gets its bucket made when missing. ${sso}\n\nConfig: \`replication-plugin-publish-s3-provider\``
  const hPubBucket = `**Publish Bucket**\n\nThe bucket; empty: the provider's own bucket.\n\nConfig: \`replication-plugin-publish-s3-bucket\``
  const hSubTimeout = `**Reader Timeout**\n\nSeconds without news from a reader of the stream (the last-seen time its replication-manager writes in the bucket at every checkpoint interval, even when idle) before it is shown stopped: its external replica is SlaveErr and the signal turns red. 0 never.\n\nConfig: \`replication-plugin-subscriber-timeout\``
const hFeedSchemaMap =
  'The source schemas this cluster writes into other databases, source:destination, comma separated (replication_manager_schema:tpcc). replication_manager_schema holds each cluster\'s own tables: map the source\'s data out of it. A change applies to what comes next: restart the stream from zero to move what is already there.'
const hStall =
  'A feed (an index init, checkpoints waiting) that applies and reads nothing for this many seconds, or whose backlog would take more than six such windows at its pace, opens WARN0372 naming its indexes and pace; it clears when the feed moves again. 0: never.'
  const hPubTables = `**Published Tables**\n\nComma separated \`schema.table\` or \`schema.*\` (read from the master's tables). Each table is copied as it is (table mode), first by a SELECT on a consistent snapshot, then its binlog delta; each needs a primary key or a unique key of NOT NULL columns. The denormalize mode does not travel through S3.\n\nConfig: \`replication-plugin-publish-tables\``
  const hPubUser = `**Publish Runs As**\n\nWith the Cloud18 SSO: the Cloud18 account the stream runs as, its folder in the bucket. Recorded when a Cloud18 user starts the link (sets its provider or switches it on); a local replication-manager user cannot. Another user does not start it in another folder: clear it first. The account this replication-manager is registered with needs no password; another one's password is asked.\n\nConfig: \`replication-plugin-publish-cloud18-user\``
  const hPubPassword = `**Publish Cloud18 Password**\n\nThe password of the account the publish runs as, when it is not the one this replication-manager is registered with. Kept encrypted in this cluster's credential store, sent in the request body, never logged.\n\nConfig: \`replication-plugin-publish-cloud18-password\``
  const hFeedEnabled = `**S3 Feed Running**\n\nStarts and stops the apply of the stream into this cluster's master (the replication interface's start and stop of the cdc link set the same switch).\n\nConfig: \`replication-plugin-feed-enabled\``
  const hFeedProvider = `**Feed S3 Provider**\n\nThe S3 provider of this cluster the stream is read from: the same storage as the source's. **none**: no S3 feed (the off switch). ${sso}\n\nConfig: \`replication-plugin-feed-s3-provider\``
  const hFeedBucket = `**Feed Bucket**\n\nThe bucket; empty: the provider's own bucket.\n\nConfig: \`replication-plugin-feed-s3-bucket\``
  const hFeedUri = `**Source Instance URI**\n\nThe source replication-manager's URI (domain.subdomain.zone): the first part of the stream's path, \`publishers/<plugin>/<uri>/<cluster>\`.\n\nConfig: \`replication-plugin-feed-s3-source-uri\``
  const hFeedCluster = `**Source Cluster**\n\nThe source cluster's name on that instance, in the stream's path.\n\nConfig: \`replication-plugin-feed-s3-source-cluster\``
  const hFeedPlugin = `**Stream Plugin**\n\nThe replication plugin of the stream, in its path; it applies the stream here.\n\nConfig: \`replication-plugin-feed-s3-plugin\``
  const hFeedUser = `**Feed Runs As**\n\nWith the Cloud18 SSO: the Cloud18 account the feed runs as, recorded when it starts: the source's account, to read the same folder. A Cloud18 user starts it as itself; an instance admin (or an agent through the admin API) starts it as the account this replication-manager is registered with, whose credential replication-manager keeps in its versioned secret store and uses itself (state CINF0042: runs as, started by). Another account's password is asked. Clear it to let another account start the feed.\n\nConfig: \`replication-plugin-feed-cloud18-user\``
  const hFeedPassword = `**Feed Cloud18 Password**\n\nThe password of the feed's Cloud18 account, kept encrypted in this cluster's credential store, sent in the request body, never logged.\n\nConfig: \`replication-plugin-feed-cloud18-password\``

  const hS3filesProvider = `**Parquet Files S3 Provider** (enterprise, preview)\n\nThe S3 provider of this cluster (Settings, S3 Providers) the indexes of target engine **s3files** write their Parquet files into: an S3-compatible storage with its own keys (AWS S3, RustFS, MinIO; not the Cloud18 SSO yet). The keys reach the plugin in its environment only. **none**: no s3files index runs (the off switch).\n\nConfig: \`replication-plugin-s3files-s3-provider\``
  const hS3filesBucket = `**Parquet Files Bucket**\n\nThe bucket, made when missing; empty: the provider's own bucket, else repman-cdc.\n\nConfig: \`replication-plugin-s3files-bucket\``
  const hS3filesPrefix = `**Parquet Files Prefix**\n\nThe folder of this cluster's indexes in the bucket: \`<prefix>/<schema>/<table>/\`; empty: the source cluster's name.\n\nConfig: \`replication-plugin-s3files-prefix\``

  const dataObject = [
    { clusterSetting: 'replication-plugin-publish-enabled', key: 'Publish Running', help: h(hPubEnabled, 'Publish Running'), value: (<RMSwitch isChecked={conf.replicationPluginPublishEnabled} isDisabled={readOnly} confirmTitle={'Confirm switch settings for replication-plugin-publish-enabled?'} onChange={() => dispatch(switchSetting({ clusterName: name, setting: 'replication-plugin-publish-enabled' }))} />) },
    providerRow('replication-plugin-publish-s3-provider', 'Publish S3 Provider', conf.replicationPluginPublishS3Provider, hPubProvider),
    textRow('replication-plugin-publish-s3-bucket', 'Publish Bucket', conf.replicationPluginPublishS3Bucket, hPubBucket),
    textRow('replication-plugin-publish-tables', 'Published Tables', conf.replicationPluginPublishTables, hPubTables, '^([^.,\\s]+\\.[^.,\\s]+)(\\s*,\\s*[^.,\\s]+\\.[^.,\\s]+)*$'),
    textRow('replication-plugin-subscriber-timeout', 'Reader Timeout (s)', String(conf.replicationPluginSubscriberTimeout ?? 300), hSubTimeout, '^[0-9]+$'),
    textRow('replication-plugin-stall-timeout', 'Stall Window (s)', String(conf.replicationPluginStallTimeout ?? 600), hStall, '^[0-9]+$'),
    accountRow('replication-plugin-publish-cloud18-user', 'Publish Runs As', conf.replicationPluginPublishCloud18User, hPubUser),
    needsPassword(conf.replicationPluginPublishCloud18User) && passwordRow('replication-plugin-publish-cloud18-password', 'Publish Cloud18 Password', hPubPassword),
    { clusterSetting: 'replication-plugin-feed-enabled', key: 'S3 Feed Running', help: h(hFeedEnabled, 'S3 Feed Running'), value: (<RMSwitch isChecked={conf.replicationPluginFeedEnabled} isDisabled={readOnly} confirmTitle={'Confirm switch settings for replication-plugin-feed-enabled?'} onChange={() => dispatch(switchSetting({ clusterName: name, setting: 'replication-plugin-feed-enabled' }))} />) },
    providerRow('replication-plugin-feed-s3-provider', 'Feed S3 Provider', conf.replicationPluginFeedS3Provider, hFeedProvider),
    textRow('replication-plugin-feed-s3-bucket', 'Feed Bucket', conf.replicationPluginFeedS3Bucket, hFeedBucket),
    textRow('replication-plugin-feed-s3-source-uri', 'Source Instance URI', conf.replicationPluginFeedS3SourceUri, hFeedUri, '^[A-Za-z0-9._-]*$'),
    textRow('replication-plugin-feed-s3-source-cluster', 'Source Cluster', conf.replicationPluginFeedS3SourceCluster, hFeedCluster, '^[A-Za-z0-9._-]*$'),
    textRow('replication-plugin-feed-schema-map', 'Feed Schema Map', conf.replicationPluginFeedSchemaMap, hFeedSchemaMap, '^([A-Za-z0-9_$-]+:[A-Za-z0-9_$-]+)?(\\s*,\\s*[A-Za-z0-9_$-]+:[A-Za-z0-9_$-]+)*$'),
    textRow('replication-plugin-feed-s3-plugin', 'Stream Plugin', conf.replicationPluginFeedS3Plugin || 'repl-mariadb-mariadb-cdc', hFeedPlugin, '^[A-Za-z0-9._-]*$'),
    providerRow('replication-plugin-s3files-s3-provider', 'Parquet Files S3 Provider', conf.replicationPluginS3filesS3Provider, hS3filesProvider),
    textRow('replication-plugin-s3files-bucket', 'Parquet Files Bucket', conf.replicationPluginS3filesBucket, hS3filesBucket, '^[a-z0-9.-]*$'),
    textRow('replication-plugin-s3files-prefix', 'Parquet Files Prefix', conf.replicationPluginS3filesPrefix, hS3filesPrefix, '^[A-Za-z0-9._/-]*$'),
    accountRow('replication-plugin-feed-cloud18-user', 'Feed Runs As', conf.replicationPluginFeedCloud18User, hFeedUser),
    needsPassword(conf.replicationPluginFeedCloud18User) && passwordRow('replication-plugin-feed-cloud18-password', 'Feed Cloud18 Password', hFeedPassword)
  ].filter(Boolean)

  return (
    <>
      <Flex justify='space-between' gap='0'>
        <TableType2 dataArray={dataObject} className={styles.tableWithHelp} helpColumn={true} />
      </Flex>
      {conf.replicationPluginFeedS3Provider && (
        <Flex gap='2' mt='2' align='center' wrap='wrap'>
          <Box as='input' value={resetStream} onChange={(e) => setResetStream(e.target.value)} placeholder='all' style={{ width: '10rem', fontSize: '0.85rem', padding: '0.2rem 0.4rem', borderRadius: '4px', border: '1px solid gray' }} />
          <RMButton isDisabled={user?.grants['cluster-replication'] == false} onClick={() => setResetConfirm(true)}>Restart Stream From Zero</RMButton>
          {resetResult && <Text fontSize='sm'>{resetResult}</Text>}
        </Flex>
      )}
      {resetConfirm && (
        <ConfirmModal
          isOpen={resetConfirm}
          closeModal={() => setResetConfirm(false)}
          title={`Restart the stream ${resetStream || 'all'} from zero? The feed stops and drops its position; the source's replication-manager clears the stream in the bucket and starts a new initial load (the source is only read). The feed starts again once it is done.`}
          onConfirmClick={async () => {
            setResetConfirm(false)
            try {
              const { data, status } = await clusterService.resetReplicationStream(name, resetStream || 'all')
              setResetResult(status === 200 ? `Reset requested (${data?.request}): waiting for the publisher (CINF0041)` : String(data || `HTTP ${status}`))
            } catch (e) {
              setResetResult(String(e?.message || 'Request failed'))
            }
          }}
        />
      )}
      <Text fontSize='sm' opacity='0.7' mt='2'>The stream's state is the cdc link of the source (publish) and of this cluster's master (feed): replication-manager states CINF0017, WARN0242, WARN0243, ERR00132.</Text>
      <CommonModal isOpen={isCommonModalOpen} closeModal={() => setIsCommonModalOpen(false)} title={action.title} body={action.body} size='xl' />
    </>
  )
}

export default ReplicationStreamSettings
