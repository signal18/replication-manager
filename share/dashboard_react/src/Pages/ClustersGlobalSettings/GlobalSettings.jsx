import { Box, Flex, HStack } from '@chakra-ui/react'
import React, { useEffect, useState } from 'react'
import styles from './styles.module.scss'
import { useDispatch, useSelector } from 'react-redux'
import TableType2 from '../../components/TableType2'
import { setGlobalSetting, switchGlobalSetting } from '../../redux/globalClustersSlice'
import LogSlider from '../../components/Sliders/LogSlider'
import RMSwitch from '../../components/RMSwitch'
import TextForm from '../../components/TextForm'
import { TbApi } from 'react-icons/tb'
import RMIconButton from '../../components/RMIconButton'
import CopyToClipboard from '../../components/CopyToClipboard'
import NumberInput from '../../components/NumberInput'
import Dropdown from '../../components/Dropdown'
import InterventionModal from '../../components/Modals/InterventionModal'
import ConfirmModal from '../../components/Modals/ConfirmModal'
import { getApi } from '../../services/apiHelper'
import CommonModal from '../../components/Modals/CommonModal'
import modalStyles from '../../components/Modals/styles.module.scss'
import Markdown from 'react-markdown'
import remarkGfm from 'remark-gfm'
import { HiQuestionMarkCircle } from 'react-icons/hi'
import SectionFrame from '../../components/SectionFrame'
import SecretKvEntries from '../Settings/SecretKvEntries'
import OrchestratorBlocks from '../Settings/OrchestratorBlocks'

// cards (#2268): which of its cards to show, by title (Monitoring Units, HTTP & API, Alerts, Logs, AI
// Assistant (MCP)); none = all. The Alerts card is shown in Cloud18 > Support.
function GlobalSettings({ config, cards }) {
  const showsCard = (title) => !cards || cards.includes(title)
  const dispatch = useDispatch()
  const monitor = useSelector((state) => state?.globalClusters?.monitor)
  const baseURL = useSelector((state) => state?.auth?.baseURL)
  const [isInterventionModalOpen, setIsInterventionModalOpen] = useState(false)
  const [isEndInterventionModalOpen, setIsEndInterventionModalOpen] = useState(false)
  const [action, setAction] = useState({ title: '', body: <></> })
  const [isCommonModalOpen, setIsCommonModalOpen] = useState(false)
  // Vigie's status (GET /api/assistant/status), for its card only
  const [vigieStatus, setVigieStatus] = useState(null)
  useEffect(() => {
    if (!showsCard('Vigie') || baseURL) return
    let cancelled = false
    getApi()
      .get('assistant/status')
      .then(({ data, status }) => !cancelled && status === 200 && setVigieStatus(data))
      .catch(() => {})
    return () => {
      cancelled = true
    }
  }, [config?.assistantEnabled, config?.assistantLlmProvider, baseURL])

  const openInfoModal = (title, content) => {
    setAction({ title, body: <Box className={modalStyles.infoTooltip}><Markdown remarkPlugins={[remarkGfm]}>{content}</Markdown></Box> })
    setIsCommonModalOpen(true)
  }

  const h = (content, title) => (
    <RMIconButton icon={HiQuestionMarkCircle} onClick={() => openInfoModal(title, content)} iconFontsize='1rem' variant='ghost' style={{ opacity: 0.5, minWidth: '1.5rem', height: '1.5rem' }} />
  )

  const hBackupSlots = `**Concurrent Backup Slots**\n\nMaximum number of backups allowed to run at the same time across all clusters. Additional backup requests queue until a slot frees up.\n\nConfig: \`backup-concurrent-slots\``
  const hIntervention = `**Global Intervention**\n\nMutes alerting on every cluster while a maintenance intervention is in progress. Suppressed alerts are counted on the Mute pill and released when the intervention ends.`
  const hTokenTimeout = `**API Token Timeout**\n\nLifetime in hours of API session tokens (JWT). Users must log in again after expiry.\n\nConfig: \`api-token-timeout\``
  const hApiAccounts = `**Instance Accounts**\n\nThe instance's API accounts: each is on every cluster, a cluster created later included. Comma-separated. No password is ever shown: write \`name\` to keep an account and its password, \`name:\` to add an account without a password (it signs in with Cloud18 only), \`name:password\` to set one (no comma or blank in a password). An account left out is removed. \`admin\` always stays. Its rights come from Instance ACL Allow.\n\nRead-only when set in the configuration file under /etc.\n\nConfig: \`api-credentials\``
  const hApiAclAllow = `**Instance ACL Allow**\n\nThe grants and roles of the instance's accounts, comma-separated entries \`user:grants\` (every cluster, no role), \`user:grants:clusters:roles\` (the listed clusters), or \`user:grants::roles\` (the grants and the roles on every cluster, a cluster created later included). A grant is a prefix (\`db\` = every db-* grant). \`admin\` keeps an entry with the global grant.\n\nExample: \`ops@example.com:cluster db proxy prov show::extsysops\`\n\nRead-only when set in the configuration file under /etc.\n\nConfig: \`api-credentials-acl-allow\``
  const hApiAclDiscard = `**Instance ACL Discard**\n\nGrants removed from the instance's accounts, entries \`user:grants\`.\n\nRead-only when set in the configuration file under /etc.\n\nConfig: \`api-credentials-acl-discard\``
  const hMailFrom = `**Mail From**\n\nSender address used in alert emails.\nExample: \`replication-manager@company.com\`\n\nConfig: \`mail-from\``
  const hMailTo = `**Mail To**\n\nComma-separated list of recipient addresses for alert emails.\n\nConfig: \`mail-to\``
  const hMailSmtp = `**Mail SMTP Address**\n\nSMTP server in \`host:port\` format.\nExample: \`smtp.company.com:587\`\n\nConfig: \`mail-smtp-addr\``
  const hMailUser = `**Mail SMTP User**\n\nSMTP authentication username.\n\nConfig: \`mail-smtp-user\``
  const hMailPass = `**Mail SMTP Password**\n\nSMTP authentication password.\n\nConfig: \`mail-smtp-password\``
  const hMailTls = `**Mail SMTP TLS Skip Verify**\n\nSkips TLS certificate verification for the SMTP connection.\nOnly enable in controlled environments.\n\nConfig: \`mail-smtp-tls-skip-verify\``
  const hMailPool = `**Max Pool Connections**\n\nMaximum simultaneous SMTP connections in the mail pool.\n\nConfig: \`mail-max-pool\``
  const hMailTimeout = `**Mail Timeout**\n\nTimeout in seconds for SMTP operations. 0 disables the timeout.\n\nConfig: \`mail-timeout\``
  const hLogFile = `**Log File Level**\n\nVerbosity of the main log file: higher values include more detail up to debug.\n\nConfig: \`log-level-file\``
  const hLogGit = `**Log GIT**\n\nVerbosity of git config sync logging. Note: raising this level also shortens the git sync cadence.\n\nConfig: \`log-level-git\``
  const hLogSupport = `**Log Support**\n\nEnables the support log channel, shared with Cloud18 support when assistance is requested.\n\nConfig: \`log-support\``
  const hLogSupportLevel = `**Log Support Level**\n\nVerbosity of the support log channel.\n\nConfig: \`log-level-support\``
  const hLogStats = `**Log Stats Level**\n\nVerbosity of internal statistics logging.\n\nConfig: \`log-level-stats\``
  const hLogHeartbeat = `**Log HeartBeat**\n\nEnables logging of arbitration heartbeats exchanged with the arbitrator and peers.\n\nConfig: \`log-heartbeat\``
  const hLogHeartbeatLevel = `**Log HeartBeat Level**\n\nVerbosity of the heartbeat log channel.\n\nConfig: \`log-level-heartbeat\``
  const hApiV3 = `**Enable API v3**\n\nServes the v3 API (gRPC and its JSON gateway under \`/v3/\`) on the API port. The GUI and \`replication-manager-cli\` do not use it: they use the REST API under \`/api/\`. Off by default: a v3 request then gets 404. Applied live.\n\nConfig: \`api-v3-server\``
  const hSecretReveal = `**Mail Passwords as One-time Links**\n\nA password reaches a person by mail as a one-time link (\`<api-public-url>/reveal\`), never in the mail: the new password of a rotated user whose login is an email (who rotated it then does not see it), and the credentials mails (sponsor, DBA, sysadmin). The page shows it once after a click, then the link is gone; the secrets wait encrypted with the instance's key. Off: a rotated password is shown once to who rotated it, and the credentials mails are not sent. The link is built on API Public URL: it must be the address the recipients reach.\n\nConfig: \`api-secret-reveal\``
  const hSecretRevealAdminLogin = `**Send the Admin Login by One-time Link**\n\nThe instance's sysops and extsysops signed in with Cloud18 get a "Send me the admin login" button in their user profile: the local admin login (the admin zone's) is mailed as a one-time link to the email of their own Cloud18 session, and the link opens only in that same person's signed-in session, while the role holds. The link carries no secret: the login is read when it is opened. Nothing is rotated. Needs Mail Passwords as One-time Links. Off: the button and its API are refused.\n\nConfig: \`api-secret-reveal-admin-login\``
  const hSecretRevealAdminLoginExpire = `**Admin Login Link Expiry in Minutes**\n\nMinutes a one-time admin login link works when nobody opens it. Default 15.\n\nConfig: \`api-secret-reveal-admin-login-expire-minutes\``
  const hSecretRevealAdminLoginMax = `**Admin Login Links per Hour**\n\nOne-time admin login links a person can ask for in an hour. Default 5.\n\nConfig: \`api-secret-reveal-admin-login-max-per-hour\``
  const hSecretRevealExpire = `**One-time Link Expiry in Hours**\n\nHours a one-time password link works when nobody opens it. Default 24.\n\nConfig: \`api-secret-reveal-expire-hours\``
  const hSwagger = `**Enable API Swagger**\n\nServes the interactive API explorer at \`/api-docs/\`.\n\nConfig: \`api-swagger-enabled\``
  const hLogApiAccess = `**Log API Access**\n\nKeeps the API calls that change something and the failed calls (method, path, status, duration, user, address) in memory for the Access Logs tab of the instance Dashboard; successful reads, the GUI's polling, are not kept. Never the query string, a header, a token or a secret value from the path. On by default.\n\nConfig: \`log-api-access\``
  const hLogSecurityLength = `**Security Log Length**\n\nNumber of security events (API logins, refusals, lockouts) kept in memory for the Security Logs tab. 0 = the default (200). The full history stays in the security log file.\n\nConfig: \`log-security-length\``
  const hLogApiAccessLength = `**API Access Log Length**\n\nNumber of API calls kept in memory for the Access Logs tab. 0 = the default (500).\n\nConfig: \`log-api-access-length\``
  const hLogApiLogin = `**Log API Login**\n\nRecords every successful API login (user, source address) in the security log. On by default. Failed logins are always recorded. API tokens never log in, so token calls add nothing.\n\nConfig: \`monitoring-log-api-login\``
  const hLogApiSilent = `**Log API Login Silent Users**\n\nComma-separated users whose logins are not recorded (health probes, internal accounts).\n\nConfig: \`monitoring-log-api-login-silent-users\``
  const hAlertWebhookNetworks = `**Alert Webhook Allowed Networks**\n\nNetworks (CIDR or address, comma-separated) the Slack and Mattermost alert webhooks may reach even when they are private or internal. Private networks are allowed by default on-premise and refused on an instance connected to Cloud18; link-local and cloud metadata addresses are always refused. Applied live.\n\nConfig: \`alert-webhook-allowed-networks\``
  const hMcpServer = `**MCP Server**\n\nExpose the clusters to AI assistants through the Model Context Protocol. With the default transport the endpoints live on this API at \`/api/mcp/sse\` and \`/api/mcp/message\`, HTTP and HTTPS alike. Every tool, reads and actions alike, runs under the caller's own ACL (login JWT or API token): read-only or read-write is a property of the account or token, not of the server. Applied live.\n\nConfig: \`mcp-server\``
  const hMcpAuth = `**MCP Authentication**\n\nRequire a bearer (login JWT or API token) on the MCP endpoints and run every tool under that user's cluster ACL. Off = every tool unrestricted, for the stdio transport only. Applied live.\n\nConfig: \`mcp-auth-enabled\``
  const hMcpTransport = `**MCP Transport**\n\n\`api\` (default): mounted on the HTTP and HTTPS API listeners. \`sse\`: own plain-HTTP listener on the MCP port. \`stdio\`, \`both\` (sse + stdio). Applied live.\n\nConfig: \`mcp-transport\``
  const hMcpKeepAlive = `**MCP Keep-alive Interval**\n\nSeconds between two pings on an MCP stream. A tool sends nothing while it runs, and a reverse proxy closes a stream idle longer than its timeout: the ping keeps a slow tool's answer, such as a Cloud18 quote, from being lost. 0 = no ping. Applied live.\n\nConfig: \`mcp-keep-alive-interval\``
  const hMcpPort =`**MCP Port / Bind / Advertise**\n\nOnly for the \`sse\` transport: listen port, bind address, and the public base URL announced to clients when it differs.\n\nConfig: \`mcp-port\`, \`mcp-bind-address\`, \`mcp-advertise-address\``

  useEffect(() => {
    // Re-render when the config prop changes
  }, [config]);

  const handleStartGlobalIntervention = ({ reason }) => {
    getApi(baseURL).post('actions/intervention-start', { reason })
      .then(() => setIsInterventionModalOpen(false))
      .catch((err) => console.error('Failed to start global intervention:', err))
  }

  const handleEndGlobalIntervention = () => {
    getApi(baseURL).post('actions/intervention-end')
      .then(() => setIsEndInterventionModalOpen(false))
      .catch((err) => console.error('Failed to end global intervention:', err))
  }

  // Save Config: an instance setting (scope server), for every cluster of this repman (#2268)
  const hSaveConfig = `**Save Config**\n\nWhen enabled, a setting changed through the API or the GUI is written at once to the configuration files of this replication-manager (each cluster's and the instance's).\nWhen disabled, changes apply at runtime only and are lost on the next restart.\n\nAn instance setting: it applies to every cluster.\n\nConfig: \`monitoring-save-config\``

  const hPluginUpgrade = `**Plugin Upgrade**\n\nWhen a plugin running as a process (a replication plugin: a CDC link, an index) takes a new build of its binary that the delivery installed. A plugin run at each check (monitoring, log) takes it at its next run whatever this setting.\n\n- **auto** (default): it restarts on the new build at once, stopped cleanly at its checkpoint, as for a change of its settings. It waits while a restart would lose work (a restore feeding it, an index's initial load or rebuild), and it never restarts on a build that speaks another wire version than this replication-manager, or that does not say it (state CINF0044 says what it waits for).\n- **restart**: it keeps its build until its next restart (a crash, a change of its settings, a stop and start of the link).\n- **request** (planned): when an operator asks for it.\n\nAn instance setting: it applies to every cluster.\n\nConfig: \`plugin-upgrade\``
  const hNews = `**News**\n\nThe News panel at the top of the cluster list: Signal18 blog posts and announcements.\n\nIts content is the panel shipped in this replication-manager, or a newer one the back office delivers with the plugins (news.json in the pull repository). Nothing is fetched from the Internet: the images are inside the file.\n\nOff: no panel, the API /api/news answers an empty object.\n\nAn instance setting: it applies to every user.\n\nConfig: \`news\``

  const generalData = [
    {
      globalSetting: 'plugin-upgrade',
      key: 'Plugin Upgrade',
      help: h(hPluginUpgrade, 'Plugin Upgrade'),
      value: (
        <Dropdown
          options={[
            { value: 'auto', label: 'auto (restart on a new build at once)' },
            { value: 'restart', label: 'restart (at its next restart)' }
          ]}
          selectedValue={config?.pluginUpgrade || 'auto'}
          confirmTitle='Confirm plugin upgrade mode: '
          onChange={(v) => dispatch(setGlobalSetting({ setting: 'plugin-upgrade', value: v?.value ?? v }))}
        />
      )
    },
    {
      globalSetting: 'backup-concurrent-slots',
      key: 'Concurrent Backup Slots',
      help: h(hBackupSlots, 'Concurrent Backup Slots'),
      value: (
        <NumberInput
          min={0}
          value={config?.backupConcurrentSlots ?? 1}
          showEditButton={true}
          showConfirmModal={true}
          confirmTitle={`Confirm change 'backup-concurrent-slots' to: `}
          onConfirm={(value) => dispatch(setGlobalSetting({ setting: 'backup-concurrent-slots', value: value }))}
        />
      )
    },
    {
      globalSetting: 'news',
      key: 'News',
      help: h(hNews, 'News'),
      value: (
        <RMSwitch
          confirmTitle='Confirm switch global settings for news?'
          onChange={(_v, setRefresh) => dispatch(switchGlobalSetting({ setting: 'news', setRefresh }))}
          isChecked={config?.news}
        />
      )
    },
    {
      globalSetting: 'monitoring-save-config',
      key: 'Save Config',
      help: h(hSaveConfig, 'Save Config'),
      value: (
        <RMSwitch
          confirmTitle='Confirm switch global settings for monitoring-save-config?'
          onChange={(_v, setRefresh) => dispatch(switchGlobalSetting({ setting: 'monitoring-save-config', setRefresh }))}
          isChecked={config?.monitoringSaveConfig}
        />
      )
    },
    {
      key: 'Global Intervention',
      help: h(hIntervention, 'Global Intervention'),
      value: (
        <RMSwitch
          isChecked={monitor?.isGlobalIntervention}
          confirmTitle={monitor?.isGlobalIntervention
            ? `End global intervention? (${monitor?.globalInterventionEntry?.reason || 'active'})`
            : undefined}
          onChange={() => {
            if (monitor?.isGlobalIntervention) {
              setIsEndInterventionModalOpen(true)
            } else {
              setIsInterventionModalOpen(true)
            }
          }}
        />
      )
    },
    {
      globalSetting: 'monitoring-etc-credential-writer',
      key: 'Write Rotated Credentials To /etc',
      help: h(`**Write Rotated Credentials To /etc**\n\nOn (the default): after a rotation (a ban) of a server credential set in a configuration file under /etc (api-credentials, the SMTP or GitLab password...), the new value is written there too, so the file never keeps a banned password. replication-manager drops root after its start: a small child process started before, which stays root, does the write. It only replaces a key already set in the [default] section, keeps the file's encrypted or plain form, comments, owner and mode, and never adds a key. The child is started at the start: switching this on takes effect at the next start. Off: the versioned store still wins at the start, but the file keeps the old value (GWARN025).\n\nConfig: \`monitoring-etc-credential-writer\``, 'Write Rotated Credentials To /etc'),
      value: (
        <RMSwitch
          confirmTitle='Confirm switch global settings for monitoring-etc-credential-writer?'
          onChange={(_v, setRefresh) => dispatch(switchGlobalSetting({ setting: 'monitoring-etc-credential-writer', setRefresh }))}
          isChecked={config?.monitoringEtcCredentialWriter}
        />
      )
    },
    {
      key: 'Server Credential Stores',
      help: h(`**Server Credential Stores**\n\nThe stores that keep every version of this instance's server secrets (the API users' list api-credentials, the SMTP and GitLab passwords...). A store is a vault (path-prefix/system/repman/<instance name>), the OpenSVC secret system/sec/repman or a Kubernetes Secret repman-system (keys <instance name>_<key>), the last two through the connection of a cluster on that orchestrator. They are never copied to a cluster's stores, which a cluster's sponsor may switch on. Only the sysops and extsysops of this instance see and change them (the server credentials grant on every cluster). Nothing is written until the instance is named: its name is Cloud18 Domain / Cloud18 Sub Domain / Cloud18 Sub Domain Zone, registered or not, set by a sysops or extsysops; changing it moves every server secret to the new name. A store behind shows a state here and on every cluster.`, 'Server Credential Stores'),
      value: <SecretKvEntries level='server' />
    },
    {
      globalSetting: 'api-token-timeout',
      key: 'API Token Timeout in Hours',
      help: h(hTokenTimeout, 'API Token Timeout'),
      value: (
        <NumberInput
          min={1}
          value={config?.apiTokenTimeout}
          showEditButton={true}
          showConfirmModal={true}
          confirmTitle={`Confirm change 'api-token-timeout' to: `}
          onConfirm={(value) => dispatch(setGlobalSetting({ setting: 'api-token-timeout', value: value }))}
        />
      )
    },
    {
      globalSetting: 'api-credentials',
      key: 'Instance Accounts',
      help: h(hApiAccounts, 'Instance Accounts'),
      value: (
        <TextForm
          value={(monitor?.apiCredentialsUsers || []).join(',')}
          confirmTitle={`Confirm the instance accounts: `}
          onSave={(value) => {
            dispatch(setGlobalSetting({ setting: 'api-credentials', value: btoa(value) }))
          }}
        />
      )
    },
    {
      globalSetting: 'api-credentials-acl-allow',
      key: 'Instance ACL Allow',
      help: h(hApiAclAllow, 'Instance ACL Allow'),
      value: (
        <TextForm
          value={config?.apiCredentialsACLAllow}
          confirmTitle={`Confirm change 'api-credentials-acl-allow' to `}
          onSave={(value) => {
            dispatch(setGlobalSetting({ setting: 'api-credentials-acl-allow', value: value }))
          }}
        />
      )
    },
    {
      globalSetting: 'api-credentials-acl-discard',
      key: 'Instance ACL Discard',
      help: h(hApiAclDiscard, 'Instance ACL Discard'),
      value: (
        <TextForm
          value={config?.apiCredentialsACLDiscard}
          confirmTitle={`Confirm change 'api-credentials-acl-discard' to `}
          onSave={(value) => {
            dispatch(setGlobalSetting({ setting: 'api-credentials-acl-discard', value: value || '{undefined}' }))
          }}
        />
      )
    },
    {
      globalSetting: 'api-secret-reveal',
      key: 'Mail Passwords as One-time Links',
      help: h(hSecretReveal, 'Mail Passwords as One-time Links'),
      value: (
        <RMSwitch
          confirmTitle={'Confirm switch global settings for one-time password links?'}
          onChange={(_v, setRefresh) => dispatch(switchGlobalSetting({ setting: 'api-secret-reveal', setRefresh }))}
          isChecked={config?.apiSecretReveal}
        />
      )
    },
    {
      globalSetting: 'api-secret-reveal-expire-hours',
      key: 'One-time Link Expiry in Hours',
      help: h(hSecretRevealExpire, 'One-time Link Expiry in Hours'),
      value: (
        <NumberInput
          min={1}
          value={config?.apiSecretRevealExpireHours}
          showEditButton={true}
          showConfirmModal={true}
          confirmTitle={`Confirm change 'api-secret-reveal-expire-hours' to: `}
          onConfirm={(value) => dispatch(setGlobalSetting({ setting: 'api-secret-reveal-expire-hours', value: value }))}
        />
      )
    },
    {
      globalSetting: 'api-secret-reveal-admin-login',
      key: 'Send the Admin Login by One-time Link',
      help: h(hSecretRevealAdminLogin, 'Send the Admin Login by One-time Link'),
      value: (
        <RMSwitch
          confirmTitle={'Confirm switch global settings for the admin login by one-time link?'}
          onChange={(_v, setRefresh) => dispatch(switchGlobalSetting({ setting: 'api-secret-reveal-admin-login', setRefresh }))}
          isChecked={config?.apiSecretRevealAdminLogin}
        />
      )
    },
    {
      globalSetting: 'api-secret-reveal-admin-login-expire-minutes',
      key: 'Admin Login Link Expiry in Minutes',
      help: h(hSecretRevealAdminLoginExpire, 'Admin Login Link Expiry in Minutes'),
      value: (
        <NumberInput
          min={1}
          value={config?.apiSecretRevealAdminLoginExpireMinutes}
          showEditButton={true}
          showConfirmModal={true}
          confirmTitle={`Confirm change 'api-secret-reveal-admin-login-expire-minutes' to: `}
          onConfirm={(value) => dispatch(setGlobalSetting({ setting: 'api-secret-reveal-admin-login-expire-minutes', value: value }))}
        />
      )
    },
    {
      globalSetting: 'api-secret-reveal-admin-login-max-per-hour',
      key: 'Admin Login Links per Hour',
      help: h(hSecretRevealAdminLoginMax, 'Admin Login Links per Hour'),
      value: (
        <NumberInput
          min={1}
          value={config?.apiSecretRevealAdminLoginMaxPerHour}
          showEditButton={true}
          showConfirmModal={true}
          confirmTitle={`Confirm change 'api-secret-reveal-admin-login-max-per-hour' to: `}
          onConfirm={(value) => dispatch(setGlobalSetting({ setting: 'api-secret-reveal-admin-login-max-per-hour', value: value }))}
        />
      )
    },
    {
      globalSetting: 'api-swagger-enabled',
      key: 'Enable API Swagger',
      help: h(hSwagger, 'Enable API Swagger'),
      value: (
        <HStack>
          <RMSwitch
            confirmTitle={'Confirm switch global settings for API Swagger?'}
            onChange={(_v, setRefresh) => dispatch(switchGlobalSetting({ setting: 'api-swagger-enabled', setRefresh }))}
            isChecked={config?.apiSwaggerEnabled}
          />
          { config?.apiSwaggerEnabled && (<RMIconButton icon={TbApi} onClick={() => { window.open("/api-docs/", "_blank") }} />) }
        </HStack>
      )
    },
    {
      globalSetting: 'api-v3-server',
      key: 'Enable API v3',
      help: h(hApiV3, 'Enable API v3'),
      value: (
        <RMSwitch
          confirmTitle={'Confirm switch global settings for API v3?'}
          onChange={(_v, setRefresh) => dispatch(switchGlobalSetting({ setting: 'api-v3-server', setRefresh }))}
          isChecked={config?.apiV3Server}
        />
      )
    },
  ]

  const alertsData = [
    {
      globalSetting: 'mail-from',
      key: 'Mail From',
      help: h(hMailFrom, 'Mail From'),
      value: (
        <TextForm
          value={config?.mailFrom}
          confirmTitle={`Confirm mail-from to `}
          onSave={(value) => {
            dispatch(setGlobalSetting({ setting: 'mail-from', value }))
          }}
        />
      )
    },
    {
      globalSetting: 'mail-to',
      key: 'Mail To',
      help: h(hMailTo, 'Mail To'),
      value: (
        <TextForm
          value={config?.mailTo}
          confirmTitle={`Confirm mail-to to `}
          onSave={(value) => {
            dispatch(setGlobalSetting({ setting: 'mail-to', value }))
          }}
        />
      )
    },
    {
      globalSetting: 'mail-smtp-addr',
      key: 'Mail SMTP Address',
      help: h(hMailSmtp, 'Mail SMTP Address'),
      value: (
        <TextForm
          value={config?.mailSmtpAddr}
          confirmTitle={`Confirm Mail SMTP Address to `}
          onSave={(value) => {
            dispatch(setGlobalSetting({ setting: 'mail-smtp-addr', value }))
          }}
        />
      )
    },
    {
      globalSetting: 'mail-smtp-user',
      key: 'Mail SMTP User',
      help: h(hMailUser, 'Mail SMTP User'),
      value: (
        <TextForm
          value={config?.mailSmtpUser}
          confirmTitle={`Confirm Mail SMTP User to `}
          onSave={(value) => {
            dispatch(setGlobalSetting({ setting: 'mail-smtp-user', value }))
          }}
        />
      )
    },
    {
      globalSetting: 'mail-smtp-password',
      key: 'Mail SMTP Password',
      help: h(hMailPass, 'Mail SMTP Password'),
      value: (
        <TextForm
          value={config?.mailSmtpPassword}
          confirmTitle={`Confirm Mail SMTP Password to `}
          onSave={(value) => {
            dispatch(setGlobalSetting({ setting: 'mail-smtp-password', value: btoa(value) }))
          }}
        />
      )
    },
    {
      globalSetting: 'mail-smtp-tls-skip-verify',
      key: 'Mail SMTP TLS (Skip Verify)',
      help: h(hMailTls, 'Mail SMTP TLS'),
      value: (
        <RMSwitch
          confirmTitle={'Confirm switch global settings for Mail SMTP TLS?'}
          onChange={(_v, setRefresh) => dispatch(switchGlobalSetting({ setting: 'mail-smtp-tls-skip-verify', setRefresh }))}
          isChecked={config?.mailSmtpTlsSkipVerify}
        />
      )
    },
    {
      globalSetting: 'mail-max-pool',
      key: 'Max Pool Connections',
      help: h(hMailPool, 'Max Pool Connections'),
      value: (
        <NumberInput
          min={1}
          value={config?.mailMaxPool}
          showEditButton={true}
          showConfirmModal={true}
          confirmTitle={`Confirm change 'mail-max-pool' to: `}
          onConfirm={(value) => dispatch(setGlobalSetting({ setting: 'mail-max-pool', value: value }))}
        />
      )
    },
    {
      globalSetting: 'mail-timeout',
      key: 'Mail Timeout in Seconds (0 = no timeout)',
      help: h(hMailTimeout, 'Mail Timeout'),
      value: (
        <NumberInput
          min={0}
          value={config?.mailTimeout}
          showEditButton={true}
          showConfirmModal={true}
          confirmTitle={`Confirm change 'mail-timeout' to: `}
          onConfirm={(value) => dispatch(setGlobalSetting({ setting: 'mail-timeout', value: value }))}
        />
      )
    },
  ]

  const logsData = [
    {
      globalSetting: 'log-level-file',
      key: 'Log File Level',
      help: h(hLogFile, 'Log File Level'),
      value: (
        <LogSlider
          value={config?.logFileLevel}
          confirmTitle={`Confirm change 'log-level-file' to: `}
          onChange={(val) =>
            dispatch(
              setGlobalSetting({
                setting: 'log-level-file',
                value: val
              })
            )
          }
        />
      )
    },
    {
      globalSetting: 'log-level-git',
      key: 'Log GIT',
      help: h(hLogGit, 'Log GIT'),
      value: (
        <LogSlider
          value={config?.logGitLevel}
          confirmTitle={`Confirm change 'log-level-git' to: `}
          onChange={(val) =>
            dispatch(
              setGlobalSetting({
                setting: 'log-level-git',
                value: val
              })
            )
          }
        />
      )
    },
    {
      globalSetting: 'log-support',
      key: 'Log Support',
      help: h(hLogSupport, 'Log Support'),
      value: (
        <RMSwitch
          confirmTitle={'Confirm switch global settings for Log Support?'}
          onChange={(_v, setRefresh) => dispatch(switchGlobalSetting({ setting: 'log-support', setRefresh }))}
          isChecked={config?.logSupport}
        />
      )
    },
    {
      globalSetting: 'log-level-support',
      key: 'Log Support Level',
      help: h(hLogSupportLevel, 'Log Support Level'),
      value: (
        <LogSlider
          value={config?.logSupportLevel}
          confirmTitle={`Confirm change 'log-level-support' to: `}
          onChange={(val) =>
            dispatch(
              setGlobalSetting({
                setting: 'log-level-support',
                value: val
              })
            )
          }
        />
      )
    },
    {
      globalSetting: 'log-level-stats',
      key: 'Log Stats Level',
      help: h(hLogStats, 'Log Stats Level'),
      value: (
        <LogSlider
          value={config?.logStatsLevel}
          confirmTitle={`Confirm change 'log-level-stats' to: `}
          onChange={(val) =>
            dispatch(
              setGlobalSetting({
                setting: 'log-level-stats',
                value: val
              })
            )
          }
        />
      )
    },
    {
      globalSetting: 'log-heartbeat',
      key: 'Log HeartBeat',
      help: h(hLogHeartbeat, 'Log HeartBeat'),
      value: (
        <RMSwitch
          confirmTitle={'Confirm switch global settings for Log HeartBeat?'}
          onChange={(_v, setRefresh) => dispatch(switchGlobalSetting({ setting: 'log-heartbeat', setRefresh }))}
          isChecked={config?.logHeartbeat}
        />
      )
    },
    {
      globalSetting: 'log-level-heartbeat',
      key: 'Log HeartBeat Level',
      help: h(hLogHeartbeatLevel, 'Log HeartBeat Level'),
      value: (
        <LogSlider
          value={config?.logHeartbeatLevel}
          confirmTitle={`Confirm change 'log-level-heartbeat' to: `}
          onChange={(val) =>
            dispatch(
              setGlobalSetting({
                setting: 'log-level-heartbeat',
                value: val
              })
            )
          }
        />
      )
    },
    {
      globalSetting: 'monitoring-log-api-login',
      key: 'Log API Login',
      help: h(hLogApiLogin, 'Log API Login'),
      value: (
        <RMSwitch
          confirmTitle={'Confirm switch global settings for Log API Login?'}
          onChange={(_v, setRefresh) => dispatch(switchGlobalSetting({ setting: 'monitoring-log-api-login', setRefresh }))}
          isChecked={config?.monitoringLogApiLogin}
        />
      )
    },
    {
      globalSetting: 'log-api-access',
      key: 'Log API Access',
      help: h(hLogApiAccess, 'Log API Access'),
      value: (
        <RMSwitch
          confirmTitle={'Confirm switch global settings for Log API Access?'}
          onChange={(_v, setRefresh) => dispatch(switchGlobalSetting({ setting: 'log-api-access', setRefresh }))}
          isChecked={config?.logApiAccess}
        />
      )
    },
    {
      globalSetting: 'log-api-access-length',
      key: 'API Access Log Length',
      help: h(hLogApiAccessLength, 'API Access Log Length'),
      value: (
        <NumberInput
          min={0}
          value={config?.logApiAccessLength ?? 500}
          showEditButton={true}
          showConfirmModal={true}
          confirmTitle={`Confirm change 'log-api-access-length' to: `}
          onConfirm={(value) => dispatch(setGlobalSetting({ setting: 'log-api-access-length', value: value }))}
        />
      )
    },
    {
      globalSetting: 'log-security-length',
      key: 'Security Log Length',
      help: h(hLogSecurityLength, 'Security Log Length'),
      value: (
        <NumberInput
          min={0}
          value={config?.logSecurityLength ?? 200}
          showEditButton={true}
          showConfirmModal={true}
          confirmTitle={`Confirm change 'log-security-length' to: `}
          onConfirm={(value) => dispatch(setGlobalSetting({ setting: 'log-security-length', value: value }))}
        />
      )
    },
    {
      globalSetting: 'monitoring-log-api-login-silent-users',
      key: 'Log API Login Silent Users',
      help: h(hLogApiSilent, 'Log API Login Silent Users'),
      value: (
        <TextForm
          value={config?.monitoringLogApiLoginSilentUsers}
          confirmTitle={`Confirm change 'monitoring-log-api-login-silent-users' to `}
          onSave={(value) => {
            dispatch(setGlobalSetting({ setting: 'monitoring-log-api-login-silent-users', value: value || '{undefined}' }))
          }}
        />
      )
    },
    {
      globalSetting: 'alert-webhook-allowed-networks',
      key: 'Alert Webhook Allowed Networks',
      help: h(hAlertWebhookNetworks, 'Alert Webhook Allowed Networks'),
      value: (
        <TextForm
          value={config?.alertWebhookAllowedNetworks}
          confirmTitle={`Confirm change 'alert-webhook-allowed-networks' to `}
          onSave={(value) => {
            dispatch(setGlobalSetting({ setting: 'alert-webhook-allowed-networks', value: value || '{undefined}' }))
          }}
        />
      )
    },
  ]

  // Vigie, the assistant (server/api_assistant.go): the switch, the writer and the key (write-only,
  // never shown), and what the instance found: the plugin, its build, the model the memory allows,
  // or why it cannot answer (the state GWARN034's words)
  const mbOf = (b) => `${Math.round((b || 0) / 1048576)} MB`
  const vigieStatusText = (st) => {
    if (!st) return 'unknown'
    if (!st.installed) return 'Not installed: Vigie is a commercial plugin, delivered with a Cloud18 plan that includes it'
    if (!st.enabled) return 'Installed, turned off'
    if (!st.available) return st.reason || 'Cannot answer'
    const local = st.variant ? `local model ${st.variant}${st.needBytes ? ` (${mbOf(st.needBytes)})` : ''}` : 'no local model'
    return `Ready: build ${st.binary || st.baseline}, ${local}, ${mbOf(st.memory?.availableBytes)} available, ${mbOf(st.reserveBytes)} kept for monitoring`
  }
  const hVigieEnabled = `**Vigie**

The assistant of the GUI: it answers a question about a cluster from the documentation of the running release and from the cluster's own state. On (the default), it runs as soon as its commercial plugin is delivered and verified, the licence of the instance covers it, its data (the model and the index, linked by the -pull repository) is there, and its model fits the memory (a reserve is always kept for monitoring). Off: nothing starts and the cluster pages do not show it.

Config: \`assistant-enabled\``
  const hVigieProvider = `**Writer**

\`local\`: the model delivered with the plugin writes the answers, on this host, nothing leaves it.

\`anthropic\`, \`mistral\`, \`openai-compatible\`: an external provider writes them with the key below; the question and the redacted state of the cluster are then sent to it (never a password or a key). When it fails, the local model answers instead.

Config: \`assistant-llm-provider\``
  const hVigieEndpoint = `**Endpoint**

The external provider's API: required for \`openai-compatible\`; empty, the public API of Anthropic or Mistral.

Config: \`assistant-llm-endpoint\``
  const hVigieModel = `**Model**

The external provider's model, chosen by the administrator (no default).

Config: \`assistant-llm-model\``
  const hVigieKey = `**API Key**

The external provider's key: encrypted in the configuration, never shown, never logged, given to the plugin on its standard input only. Empty clears it.

Config: \`assistant-llm-api-key\``
  const hVigieStatus = `**Status**

What this instance found: the plugin and its build for this processor, the variant of the model the memory allows (the fastest that fits the memory available less a reserve kept for monitoring), or why Vigie cannot answer, as the state GWARN034 says it.`
  const vigieData = [
    {
      globalSetting: 'assistant-enabled',
      key: 'Vigie',
      help: h(hVigieEnabled, 'Vigie'),
      value: (
        <RMSwitch
          confirmTitle={'Confirm switch Vigie, the assistant?'}
          onChange={(_v, setRefresh) => dispatch(switchGlobalSetting({ setting: 'assistant-enabled', setRefresh }))}
          isChecked={config?.assistantEnabled}
        />
      )
    },
    {
      key: 'Status',
      help: h(hVigieStatus, 'Status'),
      value: <Box as='span' fontSize='sm'>{vigieStatusText(vigieStatus)}</Box>
    },
    {
      globalSetting: 'assistant-llm-provider',
      key: 'Writer',
      help: h(hVigieProvider, 'Writer'),
      value: (
        <Dropdown
          options={[
            { value: 'local', label: 'local (the model of the plugin)' },
            { value: 'anthropic', label: 'anthropic' },
            { value: 'mistral', label: 'mistral' },
            { value: 'openai-compatible', label: 'openai-compatible' }
          ]}
          selectedValue={config?.assistantLlmProvider || 'local'}
          confirmTitle='Confirm the writer of Vigie: '
          onChange={(v) => dispatch(setGlobalSetting({ setting: 'assistant-llm-provider', value: v?.value ?? v }))}
        />
      )
    },
    ...(config?.assistantLlmProvider && config?.assistantLlmProvider !== 'local'
      ? [
          {
            globalSetting: 'assistant-llm-endpoint',
            key: 'Endpoint',
            help: h(hVigieEndpoint, 'Endpoint'),
            value: (
              <TextForm
                value={config?.assistantLlmEndpoint}
                confirmTitle={`Confirm the endpoint of Vigie's provider: `}
                onSave={(value) => dispatch(setGlobalSetting({ setting: 'assistant-llm-endpoint', value: value || '{undefined}' }))}
              />
            )
          },
          {
            globalSetting: 'assistant-llm-model',
            key: 'Model',
            help: h(hVigieModel, 'Model'),
            value: (
              <TextForm
                value={config?.assistantLlmModel}
                confirmTitle={`Confirm the model of Vigie's provider: `}
                onSave={(value) => dispatch(setGlobalSetting({ setting: 'assistant-llm-model', value: value || '{undefined}' }))}
              />
            )
          },
          {
            globalSetting: 'assistant-llm-api-key',
            key: 'API Key',
            help: h(hVigieKey, 'API Key'),
            value: (
              <TextForm
                value={vigieStatus?.keySet ? '********' : ''}
                confirmTitle={`Confirm the API key of Vigie's provider`}
                onSave={(value) => dispatch(setGlobalSetting({ setting: 'assistant-llm-api-key', value: value ? btoa(value) : '{undefined}' }))}
              />
            )
          }
        ]
      : [])
  ]

  // the MCP's address through the API: the public address when set, else the page's own
  const mcpBase = (config?.apiPublicUrl || window.location.origin).replace(/\/+$/, '')
  const mcpConnectUrl = `${mcpBase}/api/mcp/sse`
  const hMcpConnectUrl = `**Connect URL**\n\nThe address an AI assistant (an MCP client: Claude, an IDE, a website assistant) uses to join this replication-manager, through its API:\n\n\`${mcpConnectUrl}\`\n\nThe client sends a token as \`Authorization: Bearer <token>\`: with **MCP Authentication** on, an API token of this instance (Access > API tokens), or a Cloud18 login when \`mcp-server-auth\` is \`cloud18\`.\n\nThe address is \`api-public-url\` when it is set, else the address of this page. With the \`sse\` transport, the MCP listens on its own port instead (MCP Port, MCP Advertise Address).`

  const mcpData = [
    // how an AI assistant joins this repman (#2268): the MCP served by the API (transport api)
    ...(config?.mcpTransport === 'sse'
      ? []
      : [
          {
            key: 'Connect URL',
            help: h(hMcpConnectUrl, 'Connect URL'),
            value: config?.mcpServer ? (
              <CopyToClipboard text={mcpConnectUrl} textType='MCP URL' />
            ) : (
              <Box as='span' opacity={0.7} fontStyle='italic'>Turn MCP Server on to get the URL</Box>
            )
          }
        ]),
    {
      globalSetting: 'mcp-server',
      key: 'MCP Server',
      help: h(hMcpServer, 'MCP Server'),
      value: (
        <RMSwitch
          confirmTitle={'Confirm switch global settings for MCP Server?'}
          onChange={(_v, setRefresh) => dispatch(switchGlobalSetting({ setting: 'mcp-server', setRefresh }))}
          isChecked={config?.mcpServer}
        />
      )
    },
    {
      globalSetting: 'mcp-auth-enabled',
      key: 'MCP Authentication',
      help: h(hMcpAuth, 'MCP Authentication'),
      value: (
        <RMSwitch
          confirmTitle={'Confirm switch global settings for MCP Authentication?'}
          onChange={(_v, setRefresh) => dispatch(switchGlobalSetting({ setting: 'mcp-auth-enabled', setRefresh }))}
          isChecked={config?.mcpAuthEnabled}
        />
      )
    },
    {
      globalSetting: 'mcp-transport',
      key: 'MCP Transport',
      help: h(hMcpTransport, 'MCP Transport'),
      value: (
        <TextForm
          value={config?.mcpTransport}
          confirmTitle={`Confirm change 'mcp-transport' to `}
          onSave={(value) => dispatch(setGlobalSetting({ setting: 'mcp-transport', value }))}
        />
      )
    },
    {
      globalSetting: 'mcp-keep-alive-interval',
      key: 'MCP Keep-alive Interval (seconds)',
      help: h(hMcpKeepAlive, 'MCP Keep-alive Interval'),
      value: (
        <TextForm
          value={config?.mcpKeepAliveInterval}
          confirmTitle={`Confirm change 'mcp-keep-alive-interval' to `}
          onSave={(value) => dispatch(setGlobalSetting({ setting: 'mcp-keep-alive-interval', value }))}
        />
      )
    },
    {
      globalSetting: 'mcp-port',
      key: 'MCP Port (sse transport)',
      help: h(hMcpPort, 'MCP Port'),
      value: (
        <TextForm
          value={config?.mcpPort}
          confirmTitle={`Confirm change 'mcp-port' to `}
          onSave={(value) => dispatch(setGlobalSetting({ setting: 'mcp-port', value }))}
        />
      )
    },
    {
      globalSetting: 'mcp-bind-address',
      key: 'MCP Bind Address (sse transport)',
      help: h(hMcpPort, 'MCP Bind Address'),
      value: (
        <TextForm
          value={config?.mcpBindAddress}
          confirmTitle={`Confirm change 'mcp-bind-address' to `}
          onSave={(value) => dispatch(setGlobalSetting({ setting: 'mcp-bind-address', value }))}
        />
      )
    },
    {
      globalSetting: 'mcp-advertise-address',
      key: 'MCP Advertise Address (sse transport)',
      help: h(hMcpPort, 'MCP Advertise Address'),
      value: (
        <TextForm
          value={config?.mcpAdvertiseAddress}
          confirmTitle={`Confirm change 'mcp-advertise-address' to `}
          onSave={(value) => dispatch(setGlobalSetting({ setting: 'mcp-advertise-address', value: value || '{undefined}' }))}
        />
      )
    },
  ]

  // the global Setup tabs (#2268): the monitor's own units of work, then the HTTP server and its API
  const MONITORING_UNITS_ROWS = ['Save Config', 'Concurrent Backup Slots', 'Global Intervention']
  const API_LOG_ROWS = ['Log API Login', 'Log API Login Silent Users', 'Log API Access', 'API Access Log Length', 'Security Log Length']
  const monitoringUnitsData = generalData.filter((row) => MONITORING_UNITS_ROWS.includes(row.key))
  const httpApiData = [
    ...generalData.filter((row) => !MONITORING_UNITS_ROWS.includes(row.key)),
    ...logsData.filter((row) => API_LOG_ROWS.includes(row.key))
  ]

  // Setup → Orchestrators, a tab of its own (#2657): the blocks, the default of new clusters
  const orchestratorsData = [
    {
      key: 'Orchestrators',
      help: h(`**Orchestrators**\n\nSetup → Orchestrators. Named orchestrators, shared by clusters: each is a type (opensvc, kube, onpremise, local, slapos, proxmox, script, openstack) and the settings that type uses, under the names of the cluster settings. An orchestrator holds the infrastructure: its API access, the SSH port and scripts of its hosts, the VM templates and image, the network and DNS zone, the host upgrade script and timeout. A cluster attaches one (prov-orchestrator, chosen at its creation or on its Configs page) and keeps its own SSH identity, sizes and VMs. A setting the orchestrator sets is changed here, not on the cluster. The orchestrator marked default is the one of the clusters created without a choice (the instance's prov-orchestrator); with a single orchestrator and no mark, it is that one. A change of default never moves an existing cluster. An orchestrator set in a configuration file is read-only here; one a cluster uses cannot be removed. Saved in the instance's configuration, its secrets encrypted with the local key, never shown again. Only the local admin account changes them.\n\nConfig: \`[orchestrator.<name>]\``, 'Orchestrators'),
      value: <OrchestratorBlocks />
    }
  ]

  const settingsCard = (heading, data) => (
    <SectionFrame title={heading}>
      <Flex justify='space-between' gap='0'>
        <TableType2 dataArray={data} className={styles.tableWithHelp} helpColumn={true} />
      </Flex>
    </SectionFrame>
  )

  return (
    <>
      {showsCard('Monitoring Units') && settingsCard('Monitoring Units', monitoringUnitsData)}
      {showsCard('HTTP & API') && settingsCard('HTTP & API', httpApiData)}
      {showsCard('Orchestrators') && settingsCard('Orchestrators', orchestratorsData)}
      {showsCard('Alerts') && settingsCard('Alerts', alertsData)}
      {showsCard('Logs') && settingsCard('Logs', logsData.filter((row) => !API_LOG_ROWS.includes(row.key)))}
      {showsCard('Vigie') && settingsCard('Vigie', vigieData)}
      {showsCard('AI Assistant (MCP)') && settingsCard('AI Assistant (MCP)', mcpData)}
      <CommonModal isOpen={isCommonModalOpen} closeModal={() => setIsCommonModalOpen(false)} title={action.title} body={action.body} size='xl' />
      {isInterventionModalOpen && (
        <InterventionModal
          isOpen={isInterventionModalOpen}
          closeModal={() => setIsInterventionModalOpen(false)}
          onStart={handleStartGlobalIntervention}
        />
      )}
      {isEndInterventionModalOpen && (
        <ConfirmModal
          isOpen={isEndInterventionModalOpen}
          closeModal={() => setIsEndInterventionModalOpen(false)}
          title={`End global intervention? All clusters will resume notifications.`}
          onConfirmClick={handleEndGlobalIntervention}
        />
      )}
    </>
  )
}

export default GlobalSettings
