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
import CommonModal from '../../components/Modals/CommonModal'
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
  const textRow = (setting, key, value, help, regexPattern) => ({
    clusterSetting: setting, key, help: h(help, key),
    value: (<TextForm value={value} regexPattern={regexPattern} isDisabled={readOnly} confirmTitle={`Confirm ${setting} to `} onSave={(v) => set(setting, v)} />)
  })

  const sso = `With a provider reached with the Cloud18 SSO, the keys live an hour: replication-manager gets them and renews them in the running plugin, never in a file. The stream is in the Cloud18 account's own folder (the token's sub).`
  const hPubEnabled = `**Publish Running**\n\nStarts and stops the capture of this cluster's binlog into the bucket. Stopped, its position and the bucket are kept: started again it resumes.\n\nConfig: \`replication-plugin-publish-enabled\``
  const hPubProvider = `**Publish S3 Provider**\n\nThe S3 provider of this cluster (Settings, S3 Providers) the stream is published to. The destination instance is set with the same storage and bucket. **none**: no stream (the off switch). A provider with its own keys gets its bucket made when missing. ${sso}\n\nConfig: \`replication-plugin-publish-s3-provider\``
  const hPubBucket = `**Publish Bucket**\n\nThe bucket; empty: the provider's own bucket.\n\nConfig: \`replication-plugin-publish-s3-bucket\``
  const hPubPrefix = `**Publish Prefix**\n\nThe stream's prefix in the bucket; empty: \`cdc/<cluster>\`. The destination's feed prefix is this one.\n\nConfig: \`replication-plugin-publish-prefix\``
  const hPubTables = `**Published Tables**\n\nComma separated \`schema.table\` or \`schema.*\` (read from the master's tables). Each table is copied as it is (table mode), first by a SELECT on a consistent snapshot, then its binlog delta; each needs a primary key or a unique key of NOT NULL columns. The denormalize mode does not travel through S3.\n\nConfig: \`replication-plugin-publish-tables\``
  const hPubUser = `**Publish Cloud18 Account**\n\nWith the Cloud18 SSO: the Cloud18 account whose folder the stream is published into. Empty: the account this replication-manager is registered with. Another account is refused with a state (this instance holds no login for it): never another folder.\n\nConfig: \`replication-plugin-publish-cloud18-user\``
  const hFeedEnabled = `**S3 Feed Running**\n\nStarts and stops the apply of the stream into this cluster's master (the replication interface's start and stop of the cdc link set the same switch).\n\nConfig: \`replication-plugin-feed-enabled\``
  const hFeedProvider = `**Feed S3 Provider**\n\nThe S3 provider of this cluster the stream is read from: the same storage as the source's. **none**: no S3 feed (the off switch). ${sso}\n\nConfig: \`replication-plugin-feed-s3-provider\``
  const hFeedBucket = `**Feed Bucket**\n\nThe bucket; empty: the provider's own bucket.\n\nConfig: \`replication-plugin-feed-s3-bucket\``
  const hFeedPrefix = `**Feed Prefix**\n\nThe stream's prefix: the source's publish prefix (default \`cdc/<source cluster>\`).\n\nConfig: \`replication-plugin-feed-prefix\``
  const hFeedUser = `**Feed Cloud18 Account**\n\nWith the Cloud18 SSO: the Cloud18 account the stream was published with. replication-manager signs in with it and its password to read that account's folder.\n\nConfig: \`replication-plugin-feed-cloud18-user\``
  const hFeedPassword = `**Feed Cloud18 Password**\n\nThe password of the feed's Cloud18 account, kept encrypted in this cluster's credential store, sent in the request body, never logged.\n\nConfig: \`replication-plugin-feed-cloud18-password\``

  const dataObject = [
    { clusterSetting: 'replication-plugin-publish-enabled', key: 'Publish Running', help: h(hPubEnabled, 'Publish Running'), value: (<RMSwitch isChecked={conf.replicationPluginPublishEnabled} isDisabled={readOnly} confirmTitle={'Confirm switch settings for replication-plugin-publish-enabled?'} onChange={() => dispatch(switchSetting({ clusterName: name, setting: 'replication-plugin-publish-enabled' }))} />) },
    providerRow('replication-plugin-publish-s3-provider', 'Publish S3 Provider', conf.replicationPluginPublishS3Provider, hPubProvider),
    textRow('replication-plugin-publish-s3-bucket', 'Publish Bucket', conf.replicationPluginPublishS3Bucket, hPubBucket),
    textRow('replication-plugin-publish-prefix', 'Publish Prefix', conf.replicationPluginPublishPrefix, hPubPrefix, '^[A-Za-z0-9._/-]*$'),
    textRow('replication-plugin-publish-tables', 'Published Tables', conf.replicationPluginPublishTables, hPubTables, '^([^.,\\s]+\\.[^.,\\s]+)(\\s*,\\s*[^.,\\s]+\\.[^.,\\s]+)*$'),
    textRow('replication-plugin-publish-cloud18-user', 'Publish Cloud18 Account', conf.replicationPluginPublishCloud18User, hPubUser),
    { clusterSetting: 'replication-plugin-feed-enabled', key: 'S3 Feed Running', help: h(hFeedEnabled, 'S3 Feed Running'), value: (<RMSwitch isChecked={conf.replicationPluginFeedEnabled} isDisabled={readOnly} confirmTitle={'Confirm switch settings for replication-plugin-feed-enabled?'} onChange={() => dispatch(switchSetting({ clusterName: name, setting: 'replication-plugin-feed-enabled' }))} />) },
    providerRow('replication-plugin-feed-s3-provider', 'Feed S3 Provider', conf.replicationPluginFeedS3Provider, hFeedProvider),
    textRow('replication-plugin-feed-s3-bucket', 'Feed Bucket', conf.replicationPluginFeedS3Bucket, hFeedBucket),
    textRow('replication-plugin-feed-prefix', 'Feed Prefix', conf.replicationPluginFeedPrefix, hFeedPrefix, '^[A-Za-z0-9._/-]*$'),
    textRow('replication-plugin-feed-cloud18-user', 'Feed Cloud18 Account', conf.replicationPluginFeedCloud18User, hFeedUser),
    { clusterSetting: 'replication-plugin-feed-cloud18-password', key: 'Feed Cloud18 Password', help: h(hFeedPassword, 'Feed Cloud18 Password'), value: (<TextForm type='password' value='' isDisabled={readOnly} confirmTitle={'Confirm replication-plugin-feed-cloud18-password'} onSave={(v) => set('replication-plugin-feed-cloud18-password', btoa(v), true)} />) }
  ]

  return (
    <>
      <Flex justify='space-between' gap='0'>
        <TableType2 dataArray={dataObject} className={styles.tableWithHelp} helpColumn={true} />
      </Flex>
      <Text fontSize='sm' opacity='0.7' mt='2'>The stream's state is the cdc link of the source (publish) and of this cluster's master (feed): replication-manager states CINF0017, WARN0242, WARN0243, ERR00132.</Text>
      <CommonModal isOpen={isCommonModalOpen} closeModal={() => setIsCommonModalOpen(false)} title={action.title} body={action.body} size='xl' />
    </>
  )
}

export default ReplicationStreamSettings
