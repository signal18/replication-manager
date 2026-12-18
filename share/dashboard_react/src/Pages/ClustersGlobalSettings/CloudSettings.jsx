import {
  Box, Checkbox, Flex, FormControl, FormErrorMessage, FormLabel,
  HStack, Input, InputGroup, InputRightElement, Link, Radio, RadioGroup,
  Spinner, Text, VStack
} from '@chakra-ui/react'
import React, { useEffect, useMemo, useRef, useState } from 'react'
import styles from './styles.module.scss'
import { useDispatch, useSelector } from 'react-redux'
import TableType2 from '../../components/TableType2'
import SectionFrame from '../../components/SectionFrame'
import { PlanLockButton } from '../../components/SettingLock'
import { setGlobalSetting, switchGlobalSetting, getMonitoredData, registerInstance, confirmRegisterInstance, pollRegisterStatus, fetchSubscriptionPlans, fetchSubscription, updateSubscription, unregisterInstance } from '../../redux/globalClustersSlice'
import TextForm from '../../components/TextForm'
import RMSwitch from '../../components/RMSwitch'
import Dropdown from '../../components/Dropdown'
import RMIconButton from '../../components/RMIconButton'
import { HiQuestionMarkCircle } from 'react-icons/hi'
import { HiEye, HiEyeOff, HiPencilAlt, HiCheck, HiX } from 'react-icons/hi'
import { showWarningToast } from '../../redux/toastSlice'
import ConfirmModal from '../../components/Modals/ConfirmModal'
import TagPill from '../../components/TagPill'
import RMButton from '../../components/RMButton'
import Markdown from 'react-markdown'
import CommonModal from '../../components/Modals/CommonModal'
import modalStyles from '../../components/Modals/styles.module.scss'
import remarkGfm from 'remark-gfm'
import SignupForm from '../../components/Auth/SignupForm'
import { authService } from '../../services/authService'
import Cloud18Identity from './Cloud18Identity'
import { globalClustersService } from '../../services/globalClustersService'

function CloudSettings({ config, part }) {
  const dispatch = useDispatch()
  const joinClasses = (...classes) => classes.filter(Boolean).join(' ')
  const [action, setAction] = useState({ title: '', body: <></> })
  const { title } = action
  const [isCommonModalOpen, setIsCommonModalOpen] = useState(false)
  const [isRegisterModalOpen, setIsRegisterModalOpen] = useState(false)
  const [registerStep, setRegisterStep] = useState(1)
  const [showPassword, setShowPassword] = useState(false)
  const [registerForm, setRegisterForm] = useState({ email: '', password: '', domain: '', subdomain: '', zone: '', newAccount: false, firstName: '', lastName: '', company: '', phone: '' })
  const [registerErrors, setRegisterErrors] = useState({})
  const [signupSeed, setSignupSeed] = useState(null) // { email } from successful signup
  const [isSignupModalOpen, setIsSignupModalOpen] = useState(false)
  const signupCloseTimerRef = useRef(null)
  const [isSendingCode, setIsSendingCode] = useState(false)
  const [isConfirming, setIsConfirming] = useState(false)
  const [regStatus, setRegStatus] = useState(null)   // {state, message} from server
  const [regElapsed, setRegElapsed] = useState(0)    // seconds since step 2 started
  const pollIntervalRef = useRef(null)
  const tickIntervalRef = useRef(null)
  const REG_TIMEOUT_SEC = 16 * 60 // the Cloud18 login waits 15 min at most
  const [isUnregisterModalOpen, setIsUnregisterModalOpen] = useState(false)
  const [isUnregistering, setIsUnregistering] = useState(false)
  const [isConnecting, setIsConnecting] = useState(false)
  const [isDisconnecting, setIsDisconnecting] = useState(false)
  // Set to true only after a successful Unregister (CRM call that drops GitLab projects
  // and the subscription DB record). That is the only valid gate for URI editing —
  // disconnect alone is not enough because the CRM still holds the old URI record.
  // Reset automatically when a connection is re-established.
  const [uriUnlocked, setUriUnlocked] = useState(false)

  // Single group-edit for the 3-part URI (domain / sub-domain / zone), styled like a
  // credit-card field: read-only pills + one pencil. The pencil "cries" (warns) if the
  // instance is already registered — editing the URI then requires Unregister first.
  const [uriEditing, setUriEditing] = useState(false)
  const [uriDraft, setUriDraft] = useState({ domain: '', subdomain: '', zone: '' })

  const handleUriEditClick = () => {
    if (uriLocked) {
      dispatch(showWarningToast({
        title: 'URI is locked',
        description: 'This instance is registered on Cloud18. Unregister first (Connect row) to change the domain / sub-domain / zone.'
      }))
      return
    }
    setUriDraft({
      domain: config?.cloud18Domain || '',
      subdomain: config?.cloud18SubDomain || '',
      zone: config?.cloud18SubDomainZone || ''
    })
    setUriEditing(true)
  }

  const handleUriSave = () => {
    const d = uriDraft.domain.trim(), s = uriDraft.subdomain.trim(), z = uriDraft.zone.trim()
    if (d !== (config?.cloud18Domain || '')) dispatch(setGlobalSetting({ setting: 'cloud18-domain', value: d }))
    if (s !== (config?.cloud18SubDomain || '')) dispatch(setGlobalSetting({ setting: 'cloud18-sub-domain', value: s }))
    if (z !== (config?.cloud18SubDomainZone || '')) dispatch(setGlobalSetting({ setting: 'cloud18-sub-domain-zone', value: z }))
    setUriEditing(false)
  }

  const handleUnregister = async () => {
    setIsUnregistering(true)
    const result = await dispatch(unregisterInstance())
    setIsUnregistering(false)
    setIsUnregisterModalOpen(false)
    if (result?.payload?.status === 200) {
      setUriUnlocked(true)
      await dispatch(getMonitoredData({}))
    }
  }

  const handleConnect = async () => {
    setIsConnecting(true)
    await dispatch(setGlobalSetting({ setting: 'cloud18', value: 'true', errMsgFunc: errInvalidGrant }))
    // Force an immediate monitor refresh so the UI transitions without waiting
    // for the next polling interval. The connect may have already set cloud18=true
    // on the server; we need to pull that state now.
    await dispatch(getMonitoredData({}))
    setIsConnecting(false)
  }

  // license-pull (#2309): the package path, relative to the datadir or absolute
  const [packagePath, setPackagePath] = useState('')
  const [isLoadingPackage, setIsLoadingPackage] = useState(false)
  const [packageResult, setPackageResult] = useState('')
  const handleLicensePull = () => {
    setIsLoadingPackage(true)
    setPackageResult('')
    globalClustersService.licensePull(packagePath)
      .then(({ data }) => setPackageResult(data?.unchanged
        ? 'Unchanged: this package is already loaded'
        : `Loaded: ${(data?.loaded || []).join(', ') || 'no plugin'}${data?.refused?.length ? ` — refused: ${data.refused.join(', ')}` : ''}`))
      .catch((e) => setPackageResult(`Refused: ${e?.response?.data || e?.message || e}`))
      .finally(() => setIsLoadingPackage(false))
  }

  const handleDisconnect = async () => {
    setIsDisconnecting(true)
    await dispatch(setGlobalSetting({ setting: 'cloud18', value: 'false', errMsgFunc: errInvalidGrant }))
    await dispatch(getMonitoredData({}))
    setIsDisconnecting(false)
  }

  // Subscription modal state
  const [isSubModalOpen, setIsSubModalOpen] = useState(false)
  const [subLoading, setSubLoading] = useState(false)
  const [subChanging, setSubChanging] = useState(false)
  const [subInfo, setSubInfo] = useState(null)   // {email, plan} from CRM
  const [subError, setSubError] = useState(null)
  const [selectedPlan, setSelectedPlan] = useState('')
  const errInvalidGrant = (err) => { if (err?.message?.includes("invalid_grant")) err.message = <>{err.message}. <Link href="https://gitlab.signal18.io/users/sign_up" target='_blank'><u>Click here to Sign Up</u></Link></>; return err }

  const benefits = `Registered Replication Manager to Cloud18 benefit many advantages  
* Get access to our community via https://meet.signal18.io  
* Backup encrypted configs in our cloud repository for possible recover on start  
* Get access to RDBA OPS and SYS OPS support plans via https://meet.signal18.io  
* Expose your API on the net and give local clusters access to other Cloud18 users via ACL  
* Get extra alerting on MariaDB blocker issues that may affect your version  
* Sale or Subscribe to database clusters on the Cloud18 market-place  

Start create an account in https://gitlab.signal18.io
  `

  const openCommonModal = () => {
    setIsCommonModalOpen(true)
  }

  const closeCommonModal = () => {
    setIsCommonModalOpen(false)
  }

  const disableConnect = useMemo(() => (config?.cloud18GitUser === "" || config?.cloud18Domain === "" || config?.cloud18SubDomain === "" || config?.cloud18SubDomainZone === ""),[config?.cloud18GitUser, config?.cloud18Domain, config?.cloud18SubDomain, config?.cloud18SubDomainZone])

  const openRegisterModal = () => {
    setRegisterStep(1)
    setRegisterForm({
      email: config?.cloud18GitUser || '',
      password: '',
      domain: config?.cloud18Domain || '',
      subdomain: config?.cloud18SubDomain || '',
      zone: config?.cloud18SubDomainZone || '',
      newAccount: false, firstName: '', lastName: '', company: '', phone: ''
    })
    setRegisterErrors({})
    setShowPassword(false)
    setIsRegisterModalOpen(true)
  }

  // Stop all polling intervals
  const stopPolling = () => {
    if (pollIntervalRef.current) { clearInterval(pollIntervalRef.current); pollIntervalRef.current = null }
    if (tickIntervalRef.current) { clearInterval(tickIntervalRef.current); tickIntervalRef.current = null }
  }

  const clearSignupSeed = () => {
    setSignupSeed(null)
    setRegisterForm(f => ({ ...f, email: '', password: '' }))
    setRegisterErrors(e => ({ ...e, email: undefined, password: undefined }))
  }

  const handleSignupSuccess = (_, payload) => {
    const seeded = {
      email: payload?.email || ''
    }
    setSignupSeed(seeded)
    setRegisterForm(f => ({ ...f, email: seeded.email }))
    clearTimeout(signupCloseTimerRef.current)
    signupCloseTimerRef.current = setTimeout(() => setIsSignupModalOpen(false), 1500)
  }

  // Start polling when step 2 becomes active
  useEffect(() => {
    if (registerStep !== 2 || !isRegisterModalOpen) { stopPolling(); return }

    setRegStatus(null)
    setRegElapsed(0)

    // Elapsed-time ticker (every second for the countdown display)
    tickIntervalRef.current = setInterval(() => {
      setRegElapsed(s => s + 1)
    }, 1000)

    // Status poller (every 10 s)
    pollIntervalRef.current = setInterval(async () => {
      const result = await dispatch(pollRegisterStatus())
      const payload = result?.payload?.data
      if (!payload) return
      const { state, message, result: res } = payload
      setRegStatus({ state, message, result: res })

      if (state === 'complete') {
        stopPolling()
        setIsRegisterModalOpen(false)
        dispatch(getMonitoredData({}))
      } else if (state === 'timeout' || state === 'error' || state === 'taken' || state === 'credentials' || state === 'verify') {
        stopPolling()
      }
    }, 2000)

    return stopPolling
  }, [registerStep, isRegisterModalOpen])

  const validateRegisterForm = (form) => {
    const errors = {}
    if (!form.email.trim()) errors.email = 'Cloud18 email is required'
    else if (!/^[^\s@]+@[^\s@]+\.[^\s@]+$/.test(form.email.trim())) errors.email = 'Enter a valid email address'
    if (!form.password) errors.password = 'Cloud18 password is required'
    if (!form.domain.trim()) errors.domain = 'Domain is required'
    else if (!/^[a-z0-9-]+$/.test(form.domain.trim())) errors.domain = 'Only lowercase letters, digits and hyphens'
    if (!form.subdomain.trim()) errors.subdomain = 'Subdomain is required'
    else if (!/^[a-z0-9-]+$/.test(form.subdomain.trim())) errors.subdomain = 'Only lowercase letters, digits and hyphens'
    if (!form.zone.trim()) errors.zone = 'Zone is required'
    else if (!/^[a-z0-9-]+$/.test(form.zone.trim())) errors.zone = 'Only lowercase letters, digits and hyphens'
    return errors
  }

  // Registration through Cloud18 (#2159): the URI only; the admin approves the Cloud18 login shown next
  const handleRegister = async () => {
    const errors = validateRegisterForm(registerForm)
    if (Object.keys(errors).length > 0) { setRegisterErrors(errors); return }
    setIsSendingCode(true)
    const uri = `${registerForm.domain.trim()}.${registerForm.subdomain.trim()}.${registerForm.zone.trim()}`
    // no account creation from an instance (removed after the October attack): an existing Cloud18 account only
    const result = await dispatch(registerInstance({ uri, email: registerForm.email.trim(), password: registerForm.password }))
    setIsSendingCode(false)
    if (result?.payload?.status === 202) {
      setRegisterStep(2)
    }
  }

  const registerFormBody = registerStep === 1 ? (
    <VStack spacing={3} align='stretch' pb={2}>
      <Text fontSize='sm' color='gray.500'>
        Registers this replication-manager to Cloud18 with your Cloud18 account.
        A URI already registered by this instance or one of its peers is reconnected.
        No account yet: <Link href='https://cloud18.io/signup' isExternal color='teal.500'><u>create it on cloud18.io</u></Link>, then come back here.
      </Text>
      <FormControl isInvalid={!!registerErrors.email} isRequired>
        <FormLabel fontSize='sm'>Cloud18 email</FormLabel>
        <Input size='sm' type='email' placeholder='admin@mycompany.com' value={registerForm.email}
          onChange={(e) => setRegisterForm(f => ({ ...f, email: e.target.value }))} />
        <FormErrorMessage>{registerErrors.email}</FormErrorMessage>
      </FormControl>
      <FormControl isInvalid={!!registerErrors.password} isRequired>
        <FormLabel fontSize='sm'>Cloud18 password</FormLabel>
        <InputGroup size='sm'>
          <Input type={showPassword ? 'text' : 'password'} value={registerForm.password}
            onChange={(e) => setRegisterForm(f => ({ ...f, password: e.target.value }))} />
          <InputRightElement>
            <Box as={showPassword ? HiEyeOff : HiEye} cursor='pointer' onClick={() => setShowPassword(v => !v)} />
          </InputRightElement>
        </InputGroup>
        <FormErrorMessage>{registerErrors.password}</FormErrorMessage>
      </FormControl>
      <FormControl isInvalid={!!registerErrors.domain} isRequired>
        <FormLabel fontSize='sm'>Domain <Text as='span' fontWeight='normal' color='gray.400'>(company namespace)</Text></FormLabel>
        <Input size='sm' placeholder='mycompany'
          value={registerForm.domain}
          onChange={(e) => setRegisterForm(f => ({ ...f, domain: e.target.value.toLowerCase() }))}
        />
        <FormErrorMessage>{registerErrors.domain}</FormErrorMessage>
      </FormControl>
      <FormControl isInvalid={!!registerErrors.subdomain} isRequired>
        <FormLabel fontSize='sm'>Subdomain <Text as='span' fontWeight='normal' color='gray.400'>(datacenter / environment)</Text></FormLabel>
        <Input size='sm' placeholder='ovh'
          value={registerForm.subdomain}
          onChange={(e) => setRegisterForm(f => ({ ...f, subdomain: e.target.value.toLowerCase() }))}
        />
        <FormErrorMessage>{registerErrors.subdomain}</FormErrorMessage>
      </FormControl>
      <FormControl isInvalid={!!registerErrors.zone} isRequired>
        <FormLabel fontSize='sm'>Zone</FormLabel>
        <Input size='sm' placeholder='fr-1'
          value={registerForm.zone}
          onChange={(e) => setRegisterForm(f => ({ ...f, zone: e.target.value.toLowerCase() }))}
        />
        <FormErrorMessage>{registerErrors.zone}</FormErrorMessage>
      </FormControl>
      <Text fontSize='xs' color='gray.400'>URI: {registerForm.domain || 'domain'}.{registerForm.subdomain || 'subdomain'}.{registerForm.zone || 'zone'}</Text>
      <HStack justify='flex-end' pt={1}>
        <RMButton variant='ghost' onClick={() => setIsRegisterModalOpen(false)}>Cancel</RMButton>
        <RMButton isLoading={isSendingCode} onClick={handleRegister}>Register</RMButton>
      </HStack>
    </VStack>
  ) : (() => {
    const remaining = Math.max(0, REG_TIMEOUT_SEC - regElapsed)
    const mins = Math.floor(remaining / 60)
    const secs = remaining % 60
    const timeStr = `${mins}:${secs.toString().padStart(2, '0')}`
    const state = regStatus?.state
    const res = regStatus?.result
    const isTerminal = state === 'timeout' || state === 'error' || state === 'taken' || state === 'credentials'
    return (
      <VStack spacing={4} align='stretch' pb={2}>
        {state === 'verify' && (
          <Box bg='orange.50' borderRadius='md' p={3}>
            <Text fontSize='sm'>{regStatus.message}</Text>
          </Box>
        )}
        {!isTerminal && state !== 'verify' && (
          <HStack spacing={3} bg='gray.50' borderRadius='md' p={3}>
            <Spinner size='sm' color='blue.500' flexShrink={0} />
            <Text fontSize='xs' color='gray.500'>{regStatus?.message || 'Starting…'} &nbsp;·&nbsp; {timeStr} remaining</Text>
          </HStack>
        )}
        {isTerminal && (
          <Box bg='red.50' borderRadius='md' p={3}>
            <Text fontSize='sm' fontWeight='medium' color='red.700'>
              {state === 'timeout' ? 'Timed out' : state === 'taken' ? 'URI not available' : state === 'credentials' ? 'Cloud18 login refused' : 'Error'}
            </Text>
            <Text fontSize='xs' color='red.600'>{regStatus.message}</Text>
          </Box>
        )}
        <HStack justify='space-between' pt={1}>
          <RMButton variant='ghost' onClick={() => { stopPolling(); setRegisterStep(1) }}>Back</RMButton>
          <HStack>
            <RMButton variant='ghost' onClick={() => { stopPolling(); setIsRegisterModalOpen(false) }}>Close</RMButton>
            {(isTerminal || state === 'verify') && <RMButton onClick={() => { stopPolling(); setRegisterForm(f => ({ ...f, newAccount: false, password: '' })); setRegisterStep(1) }}>Register again</RMButton>}
          </HStack>
        </HStack>
      </VStack>
    )
  })()

  const signupSeedBadgeColor = registerStep === 1 ? 'blue' : 'orange'

  const registerModalTitle = (
    <HStack spacing={2} align='center'>
      <Text>
        {registerStep === 1 ? 'Register with Cloud18 (1/2)' : 'Cloud18 registration (2/2)'}
      </Text>
      {signupSeed && <TagPill colorScheme={signupSeedBadgeColor} text='Using newly created account' />}
    </HStack>
  )

  // Plans fetched from CRM; fallback list shown only if CRM is unreachable
  const PLANS_FALLBACK = [
    { value: 'free',             label: 'Free',                                    desc: 'Community access, config backup to GitLab, basic alerting' },
    { value: 'support',          label: 'Contributing under Support',              desc: 'Support ticket access, SLA, and community priority queue' },
    { value: 'support-services', label: 'Contributing under Support and Services', desc: 'Full support + managed DBA/SysOps services access' },
    { value: 'partner',          label: 'Market Place Partner',                    desc: 'Marketplace listing, revenue sharing, and partner API access' },
    { value: 'developer',        label: 'Developer',                               desc: 'Developer-focused plan for self-managed environments' },
  ]

  const normalizeInstancePlans = (raw) => {
    const source = Array.isArray(raw)
      ? raw
      : Array.isArray(raw?.plans)
        ? raw.plans
        : Array.isArray(raw?.subscriptions)
          ? raw.subscriptions
          : []

    return source
      .map((plan) => {
        if (!plan || typeof plan !== 'object') return null

        const value = String(plan.value || plan.code || plan.slug || plan.plan || '').trim()
        if (!value) return null

        return {
          value,
          label: String(plan.label || plan.name || value),
          desc: String(plan.desc || plan.description || '')
        }
      })
      .filter(Boolean)
  }

  const [plans, setPlans] = useState(PLANS_FALLBACK)

  const openSubModal = async () => {
    setIsSubModalOpen(true)
    setSubInfo(null)
    setSubError(null)
    setSubLoading(true)
    // Fetch plan catalog and current subscription in parallel
    const [plansResult, subResult] = await Promise.all([
      dispatch(fetchSubscriptionPlans()),
      dispatch(fetchSubscription()),
    ])
    setSubLoading(false)
    const plansData = plansResult?.payload?.data
    const normalizedPlans = normalizeInstancePlans(plansData)
    if (normalizedPlans.length > 0) setPlans(normalizedPlans)
    const subData = subResult?.payload?.data
    if (subData?.email) {
      setSubInfo(subData)
      setSelectedPlan(subData.plan || 'free')
    } else {
      setSubError(subData?.error || 'Could not fetch subscription from CRM')
    }
  }

  const handleChangePlan = async () => {
    setSubChanging(true)
    const result = await dispatch(updateSubscription({ plan: selectedPlan }))
    setSubChanging(false)
    const status = result?.payload?.status
    if (status === 200 || status === 201) {
      setIsSubModalOpen(false)
      await dispatch(getMonitoredData({}))
    }
  }

  // Same helper pattern as cluster settings — opens an info modal with markdown
  const h = (content, title) => (
    <RMIconButton
      icon={HiQuestionMarkCircle}
      onClick={() => { setAction({ title,  body: <Box className={modalStyles.infoTooltip}><Markdown remarkPlugins={[remarkGfm]}>{content}</Markdown></Box> }); openCommonModal() }}
      iconFontsize='1rem'
      variant='ghost'
      style={{ opacity: 0.5, minWidth: '1.5rem', height: '1.5rem' }}
    />
  )

  const hStatus = `**Cloud18 Status**\n\nShows whether this instance is actively connected to Signal18 Cloud18.\nWhen ONLINE, configuration is automatically backed up to GitLab on every change, and marketplace features are available.\n\nConfig: \`cloud18\``
  const hGitUser = `**Cloud18 User**\n\nThe email of this instance's Cloud18 account.\nSet at registration: it signs the instance in to Cloud18, backs its configuration up (encrypted), and is its marketplace identity.\n\n**Locked while connected.** To change it, unregister first (which drops this URI's configuration backup), then register again with the new account.\n\nConfig: \`cloud18-gitlab-user\``
  const hGitPass = `**Cloud18 Password**\n\nThe password of this instance's Cloud18 account.\nStored encrypted in the replication-manager configuration.\n\nConfig: \`cloud18-gitlab-password\``
  const hIdentity = `**Identity**\n\nThe Cloud18 login of this instance (\`identity.cloud18.io\`), made with the account it is registered with: replication-manager signs in once, keeps the login and refreshes it. It acts as that account for the S3 SSO archive storages (the archive folder is the account's) and the Cloud18 vault (\`vault-auth = jwt\`).\n\n**Not registered**: no Cloud18 login. **Refused**: Cloud18 refuses the registered account (its password changed, the account was removed): register this instance again.`
  const hDomain = `**Domain**\n\nCompany namespace on Cloud18 (e.g. \`mycompany\`).\nA top-level GitLab group with this name is created at \`gitlab.signal18.io\` to host your cluster configurations.\n\nConfig: \`cloud18-domain\``
  const hSubdomain = `**Subdomain**\n\nDatacenter or environment identifier (e.g. \`ovh\`, \`aws\`).\nCreates a subgroup under your domain group, allowing multiple independent deployment environments.\n\nConfig: \`cloud18-sub-domain\``
  const hZone = `**Subdomain Zone**\n\nGeographic zone or region (e.g. \`fr-1\`, \`us-east\`).\nCompletes the three-part URI: \`domain.subdomain.zone\`. This URI uniquely identifies your instance on Cloud18.\n\nConfig: \`cloud18-sub-domain-zone\``
  const hConnect = `**Connect / Disconnect / Register**\n\nWhen credentials are stored: **Connect** activates Cloud18 using the stored GitLab credentials, or **Disconnect** deactivates it (credentials are preserved). When connected, **Unregister** drops the GitLab projects for this URI and unlocks fields so you can change the URI.\n\nWhen no credentials are stored: **Register** creates a GitLab account and links this instance.\n\nConfig: \`cloud18\``
  const hSubscription = `**Subscription Plan**\n\nYour Signal18 Cloud18 subscription level. Clicking **Change** verifies your registration with the CRM using your GitLab token and lets you switch plan.\n\nIf CRM is unreachable (for example behind a firewall), replication-manager can still queue known plans locally for later git-based processing.\n\n| Plan | Description |\n|------|-------------|\n| Free | Community access, config backup, basic alerting |\n| Contributing under Support | Support tickets, SLA |\n| Contributing under Support and Services | Full support + managed services |\n| Market Place Partner | Marketplace listing, revenue sharing, partner API |\n| Developer | Developer-focused self-managed plan |\n\nConfig: \`cloud18-subscription-plan\``

  // Connected = Cloud18 on AND an instance user stored, the server's own rule for GINF004/GWARN014
  // (server_state.go). cloud18 alone is not a registration: set in the system config (/etc) it is
  // on before any Register, and reading it as connected locked the user/password fields and hid
  // Register on an instance that never registered.
  const isConnected = !!config?.cloud18 && !!config?.cloud18GitUser
  // GWARN022: GitLab refuses this instance's git token (or Cloud18 its account): the fix is to
  // register again with the same URI, which reconnects to its repositories. A connected instance
  // shows Disconnect/Unregister only, so Register is offered next to them while the state is open.
  const globalAlerts = useSelector((state) => state?.globalClusters?.globalAlerts)
  // the other partners of the catalogue (their cloud18-domain) and whether the partner plan,
  // which cloud18-hidden-partners and cloud18-hide-new-partners need, is active
  const catalogPartners = useSelector((state) => state?.globalClusters?.monitor?.catalogPartners) || []
  const partnerPlanActive = useSelector((state) => !!state?.globalClusters?.monitor?.partnerPlanActive)
  const mustRegisterAgain = (globalAlerts?.warnings || []).some((w) => (w?.number || '').split('@')[0] === 'GWARN022')
  const hLicensePull = `**Load licence package**\n\nFor a replication-manager without internet access: copy the package (tar.gz) you received into the datadir and give its path, relative to the datadir or absolute. The package is loaded as a git pull of the -pull repo would load it: its plugins are verified with the Signal18 key and loaded, its settings applied. The same package loaded again changes nothing. A refused package raises the GWARN023 warning.\n\nNot available when this replication-manager pulls its -pull repo (\`git-url-pull\`): the package comes through it.`

  // Reset URI unlock when connection is re-established (new registration completed)
  useEffect(() => {
    if (isConnected) {
      setUriUnlocked(false)
      setSignupSeed(null)
    }
  }, [isConnected])

  useEffect(() => () => clearTimeout(signupCloseTimerRef.current), [])

  // True when a full set of credentials + URI is stored, meaning a direct Connect is
  // possible. After Unregister (uriUnlocked=true) we force this false so the UI shows
  // Register instead of Connect — the CRM subscription row was dropped and must be recreated.
  const hasCredentials = !uriUnlocked && !!(config?.cloud18GitUser && config?.cloud18Domain && config?.cloud18SubDomain && config?.cloud18SubDomainZone)

  // URI fields are locked unless the user has explicitly unregistered (CRM call that drops
  // both the GitLab projects and the subscription DB record for this URI).
  const uriLocked = isConnected || (!uriUnlocked && !!(config?.cloud18Domain && config?.cloud18SubDomain && config?.cloud18SubDomainZone))

  const registeredFieldLock = 'The Cloud18 user and password are set by **Register** (Connect row), which checks them with Cloud18. They are not typed here.'

  const registrationData = [
    { key: 'Status',         help: h(hStatus,    'Cloud18 Status'),    value: <TagPill colorScheme={isConnected ? 'green' : 'gray'} text={isConnected ? 'ONLINE' : 'OFFLINE'} /> },
    { globalSetting: 'cloud18-gitlab-user', key: 'Cloud18 User',   help: h(hGitUser,   'Cloud18 User'),          value: (
        // set by Register only (the Cloud18 account checks it): never typed here
        <HStack spacing={1}>
          <Text fontSize='sm'>{config?.cloud18GitUser || '—'}</Text>
          <PlanLockButton title='Set by Register' text={registeredFieldLock} />
        </HStack>
      ) },
    { globalSetting: 'cloud18-gitlab-password', key: 'Cloud18 Password', help: h(hGitPass, 'Cloud18 Password'),   value: (
        <HStack spacing={1}>
          <Text fontSize='sm'>{config?.cloud18GitUser ? '••••••••' : '—'}</Text>
          <PlanLockButton title='Set by Register' text={registeredFieldLock} />
        </HStack>
      ) },
    { key: 'Identity', help: h(hIdentity, 'Identity'), value: <Cloud18Identity /> },
    { key: 'URI', help: h(`**URI**\n\nThis instance's Cloud18 identity — **domain / sub-domain / zone**. It forms the GitLab repos it syncs config and the peer catalog through.\n\nExamples: \`mycompany.headquarter.us1\`, \`signal18.ovh.fr-2\`.\n\nConfig: \`cloud18-domain\`, \`cloud18-sub-domain\`, \`cloud18-sub-domain-zone\``, 'URI'),
      // Credit-card style: the 3 URI parts as distinct fields on one line, with a SINGLE
      // edit pencil for the group. When locked (registered) the pencil warns instead of
      // opening — the URI can only change after Unregister.
      value: uriEditing
        ? (
          <HStack spacing={1} align='center' wrap='wrap'>
            <Input size='sm' w='9rem' placeholder='domain'     value={uriDraft.domain}    onChange={(e) => setUriDraft(d => ({ ...d, domain: e.target.value.toLowerCase() }))} />
            <Text fontSize='sm' color='gray.400'>.</Text>
            <Input size='sm' w='9rem' placeholder='sub-domain' value={uriDraft.subdomain} onChange={(e) => setUriDraft(d => ({ ...d, subdomain: e.target.value.toLowerCase() }))} />
            <Text fontSize='sm' color='gray.400'>.</Text>
            <Input size='sm' w='7rem' placeholder='zone'       value={uriDraft.zone}      onChange={(e) => setUriDraft(d => ({ ...d, zone: e.target.value.toLowerCase() }))} />
            <RMIconButton icon={HiX}     colorScheme='red'   tooltip='Cancel' onClick={() => setUriEditing(false)} />
            <RMIconButton icon={HiCheck} colorScheme='green' tooltip='Save'   onClick={handleUriSave} />
          </HStack>
        )
        : (
          <HStack spacing={1} align='center' wrap='wrap'>
            <Text fontSize='sm' px={2} py={0.5} borderWidth='1px' borderRadius='md' minW='4rem' textAlign='center'>{config?.cloud18Domain || '—'}</Text>
            <Text fontSize='sm' color='gray.400'>.</Text>
            <Text fontSize='sm' px={2} py={0.5} borderWidth='1px' borderRadius='md' minW='4rem' textAlign='center'>{config?.cloud18SubDomain || '—'}</Text>
            <Text fontSize='sm' color='gray.400'>.</Text>
            <Text fontSize='sm' px={2} py={0.5} borderWidth='1px' borderRadius='md' minW='4rem' textAlign='center'>{config?.cloud18SubDomainZone || '—'}</Text>
            <RMIconButton icon={HiPencilAlt} tooltip={uriLocked ? 'URI locked — Unregister to change' : 'Edit URI'} onClick={handleUriEditClick} />
          </HStack>
        ) },
    {
      key: 'Connect',
      help: h(hConnect, 'Connect / Disconnect'),
      value: (
        <HStack>
          {isConnected ? (
            <>
              <RMButton
                isLoading={isDisconnecting}
                onClick={handleDisconnect}
                title='Deactivate Cloud18 connection (credentials are preserved)'
              >
                Disconnect
              </RMButton>
              <RMButton
                colorScheme='red'
                variant='outline'
                isDisabled={isDisconnecting}
                onClick={() => setIsUnregisterModalOpen(true)}
                title='Drop GitLab projects for this URI and unlock fields to change URI'
              >
                Unregister
              </RMButton>
              {mustRegisterAgain && (
                <RMButton
                  colorScheme='orange'
                  onClick={openRegisterModal}
                  title='GitLab refuses this instance token: register again with the same URI, it reconnects to its repositories'
                >
                  Register again
                </RMButton>
              )}
            </>
          ) : hasCredentials ? (
            <RMButton
              isLoading={isConnecting}
              isDisabled={disableConnect || isConnecting}
              onClick={handleConnect}
              title='Connect using stored credentials'
            >
              Connect
            </RMButton>
          ) : (
            <RMButton
              onClick={openRegisterModal}
              title='Create a new Signal18 account and link this instance'
            >
              Register
            </RMButton>
          )}
          <RMIconButton
            icon={HiQuestionMarkCircle}
            onClick={() => { setAction({ title: 'Cloud18 Benefits',  body: <Box className={joinClasses(modalStyles.infoTooltip, styles.infoTooltip)}><Markdown remarkPlugins={[remarkGfm]}>{benefits}</Markdown></Box> }); openCommonModal() }}
            iconFontsize='1rem'
            variant='ghost'
            style={{ opacity: 0.5, minWidth: '1.5rem', height: '1.5rem' }}
          />
        </HStack>
      )
    },
    ...(!config?.gitUrlPull ? [{
      key: 'Licence package',
      help: h(hLicensePull, 'Load licence package'),
      value: (
        <VStack align='flex-start' spacing={1}>
          <HStack>
            <Input size='sm' w='20rem' placeholder='package.tar.gz (in the datadir)' value={packagePath} onChange={(e) => setPackagePath(e.target.value)} />
            <RMButton isLoading={isLoadingPackage} isDisabled={!packagePath.trim()} onClick={handleLicensePull} title='Load the package as a git pull would'>
              Load
            </RMButton>
          </HStack>
          {packageResult && <Text fontSize='sm'>{packageResult}</Text>}
        </VStack>
      )
    }] : []),
    ...(config?.cloud18 ? [{
      key: 'Subscription',
      help: h(hSubscription, 'Subscription Plan'),
      value: (
        <HStack>
          <Text fontSize='sm'>
            {plans.find(p => p.value === (config?.cloud18SubscriptionPlan || 'free'))?.label || 'Free'}
          </Text>
          <RMButton size='xs' variant='outline' onClick={openSubModal}>Change</RMButton>
        </HStack>
      )
    }] : []),
    ...(config?.cloud18 ? [{
      globalSetting: 'cloud18-sso-login',
      key: 'Sign in with Cloud18',
      help: h(`**Sign in with Cloud18**\n\nThe login page offers **Sign in with Cloud18** and **Sign up**: the browser signs in at the Cloud18 realm and comes back here, and one Cloud18 session signs the person in on every partner instance that offers it (#2185). It also lets peers open their live session on this instance.\n\n- Needs a public https address (API Public URL), and this instance's callback (\`<api-public-url>/api/auth/cloud18/callback\`) listed by the Cloud18 realm.\n- Takes effect at once, no restart. Admin only.\n\nOff: the login page keeps the Sign in form only; it still checks Cloud18 accounts.\n\nConfig: \`cloud18-sso-login\``, 'Sign in with Cloud18'),
      value: (
        <RMSwitch
          confirmTitle='Confirm switch global settings for cloud18-sso-login?'
          onChange={() => dispatch(switchGlobalSetting({ setting: 'cloud18-sso-login' }))}
          isChecked={config?.cloud18SsoLogin}
        />
      )
    }] : []),
    ...(config?.cloud18 ? [{
      globalSetting: 'cloud18-login-idp',
      key: 'Partner Identity Provider',
      help: h(`**Partner Identity Provider**\n\nThe alias of your identity provider in the Cloud18 realm. When set, and Sign in with Cloud18 is on, the login page adds a button (**Partner Sign-In Button**) that sends the browser straight to your identity provider: your customers sign in with the account they already have with you, and Cloud18 creates their Cloud18 account at the first login, with no form.\n\n- The identity provider is declared in the Cloud18 realm by Signal18 with this alias (see the documentation: Cloud18, partner identity provider).\n- Letters, digits, dot, underscore and hyphen only.\n- Sign in with Cloud18 and Sign up stay as they are.\n- Takes effect at once, no restart. Admin only; the back office may set it for your instance.\n\nEmpty: no such button.\n\nConfig: \`cloud18-login-idp\``, 'Partner Identity Provider'),
      value: (
        <TextForm
          value={String(config?.cloud18LoginIdp ?? '')}
          confirmTitle='Confirm partner identity provider alias to '
          onSave={(v) => dispatch(setGlobalSetting({ setting: 'cloud18-login-idp', value: v }))}
        />
      )
    }] : []),
    ...(config?.cloud18 ? [{
      globalSetting: 'cloud18-login-idp-label',
      key: 'Partner Sign-In Button',
      help: h(`**Partner Sign-In Button**\n\nThe text of the login page button that sends the browser to your identity provider (**Partner Identity Provider**), e.g. *Sign up with* and your company name. 64 characters at most.\n\nEmpty: *Sign in with your organization account*.\n\nConfig: \`cloud18-login-idp-label\``, 'Partner Sign-In Button'),
      value: (
        <TextForm
          value={String(config?.cloud18LoginIdpLabel ?? '')}
          confirmTitle='Confirm partner sign-in button text to '
          onSave={(v) => dispatch(setGlobalSetting({ setting: 'cloud18-login-idp-label', value: v }))}
        />
      )
    }] : []),
    ...(config?.cloud18 ? [{
      globalSetting: 'cloud18-auto-reregister',
      key: 'Register Again By Itself',
      help: h(`**Register Again By Itself**\n\nWhen GitLab refuses this instance's git token, it registers again by itself through Cloud18, under the same URI, with the user and password kept by Register (encrypted with this instance's key): the same path as the Register button, new project tokens on the same repositories.\n\n- One attempt at a time; while Cloud18 or GitLab does not answer, tried again at the next refused push, at most every 5 minutes.\n- When Cloud18 refuses the password (changed, account disabled), no new attempt for 24 hours, and the instance asks to register again.\n- Unregister erases the kept user and password.\n\nOff: a person registers again when GitLab refuses the token.\n\nConfig: \`cloud18-auto-reregister\``, 'Register Again By Itself'),
      value: (
        <RMSwitch
          confirmTitle='Confirm switch global settings for cloud18-auto-reregister?'
          onChange={() => dispatch(switchGlobalSetting({ setting: 'cloud18-auto-reregister' }))}
          isChecked={config?.cloud18AutoReregister}
        />
      )
    }] : []),
    ...(config?.cloud18 ? [{
      globalSetting: 'cloud18-login-resume',
      key: 'Keep Sessions Across Restarts',
      help: h(`**Keep Sessions Across Restarts**\n\nA restart of replication-manager no longer signs out the people signed in with their Cloud18 account (#2341).\n\n- The live Cloud18 logins are kept, encrypted with this instance's key, in the data directory (\`cloud18-logins.json\`, never pushed to git).\n- After a restart, a session comes back only when the Cloud18 realm still accepts its login, and it ends when it would have ended.\n- Local (password) logins still end at a restart.\n\nOff: every restart signs everyone out, and the kept logins are removed at once.\n\nConfig: \`cloud18-login-resume\``, 'Keep Sessions Across Restarts'),
      value: (
        <RMSwitch
          confirmTitle='Confirm switch global settings for cloud18-login-resume?'
          onChange={() => dispatch(switchGlobalSetting({ setting: 'cloud18-login-resume' }))}
          isChecked={config?.cloud18LoginResume}
        />
      )
    }] : []),
  ]

  // Peering section (rendered after Registration): this instance's declared public
  // interface + fleet peering. api-public-url lives here — peer aggregation
  // (sharing/combining fleet clusters across instances) has no value unless peers can
  // reach this instance. Marketplace is a SEPARATE section below.
  const hApiPublicUrl = `**API Public URL**\n\nPublic URL this replication-manager advertises so peers can reach it — required for peer aggregation (sharing/combining fleet clusters across instances).\n\nConfig: \`api-public-url\``
  const peeringData = isConnected ? [
    {
      globalSetting: 'api-public-url',
      key: 'API Public URL',
      help: h(hApiPublicUrl, 'API Public URL'),
      value: (
        <TextForm
          value={config?.apiPublicUrl}
          confirmTitle={`Confirm API Public URL to `}
          onSave={(value) => dispatch(setGlobalSetting({ setting: 'api-public-url', value }))}
        />
      )
    },
    {
      globalSetting: 'cloud18-peer-health-mode',
      key: 'Peer Health Mode',
      help: h(`**Peer Health Mode**\n\nHow peer cluster health status is determined:\n\n- **peering**: Direct HTTP polling of all peer instances — gives real-time reachability but scales O(N²)\n- **smart** (default): Always polls your own fleet (same registered GitLab user). Shared/marketplace peers are only polled when a user viewing them is connected\n- **pulling**: Health comes from peer.json via the back office — lowest overhead, scales O(N), but with a few minutes delay\n\nConfig: \`cloud18-peer-health-mode\``, 'Peer Health Mode'),
      value: (
        <Dropdown
          options={[
            { value: 'peering', label: 'Peering (poll all)' },
            { value: 'smart', label: 'Smart (own fleet + active users)' },
            { value: 'pulling', label: 'Pulling (via back office)' }
          ]}
          selectedValue={config?.cloud18PeerHealthMode || 'smart'}
          confirmTitle="Confirm peer health mode: "
          onChange={(opt) => dispatch(setGlobalSetting({ setting: 'cloud18-peer-health-mode', value: opt.value }))}
        />
      )
    },
    {
      globalSetting: 'cloud18-disable-peers',
      key: 'Disable Peers',
      help: h(`**Disable Peers**\n\nWhen enabled, peer clusters are hidden from the dashboard and all peer health polling is skipped.\n\nConfig: \`cloud18-disable-peers\``, 'Disable Peers'),
      value: (
        <RMSwitch
          confirmTitle='Confirm switch settings for cloud18-disable-peers?'
          onChange={() => dispatch(switchGlobalSetting({ setting: 'cloud18-disable-peers' }))}
          isChecked={config?.cloud18DisablePeers}
        />
      )
    },
  ] : []

  // Marketplace section — a SEPARATE concern from peering (buying/selling clusters;
  // works even without a public interface). Free plans cannot disable it.
  // Not Interested in Clusters For Sale: shown to every registered instance, for paying customers
  // only (#2268): a Developer, Support or Support and Services plan, or a licence. The server's rule
  // is the same (Config.Cloud18ForSaleOptOutAllowed): the free and partner plans see the sale.
  const forSaleOptOutAllowed = ['developer', 'support', 'support-services'].includes(config?.cloud18SubscriptionPlan) || !!config?.cloud18LicenseFile
  const splitPartners = (v) => (v || '').split(',').map((d) => d.trim().toLowerCase()).filter(Boolean)
  const hiddenPartners = splitPartners(config?.cloud18HiddenPartners)
  // a hidden identifier no longer in the catalogue stays listed, so it can be unticked
  const partnerChoices = [...new Set([...catalogPartners, ...hiddenPartners])].sort()
  const toggleHiddenPartner = (domain, hide) => {
    const next = hide ? [...hiddenPartners, domain] : hiddenPartners.filter((d) => d !== domain)
    dispatch(setGlobalSetting({ setting: 'cloud18-hidden-partners', value: [...new Set(next)].join(',') }))
  }
  const partnerPlanLock = !partnerPlanActive && (
    <PlanLockButton
      title='Partner plan only'
      text={'Hiding partners is for marketplace partners.\n\nThe **Partner** plan, active (Cloud18 > Registration > Subscription), lets this instance hide the offers of chosen partners. On another plan every partner is shown and the saved choices are kept.'}
    />
  )
  const marketplaceData = isConnected ? [
    {
      globalSetting: 'cloud18-hidden-partners',
      key: 'Hidden Partners',
      help: h(`**Hidden Partners**\n\nThe partners whose offers this instance does not show: their clusters leave the peer view, the clusters for sale, the infrastructures and the quotes, here only. Your offers stay visible on their instances, and theirs on every other instance.\n\nA partner is named by its Cloud18 domain. Partner plan only: on another plan every partner is shown and the list is kept.\n\nConfig: \`cloud18-hidden-partners\``, 'Hidden Partners'),
      value: (
        <HStack spacing={2} align='flex-start'>
          {partnerChoices.length === 0 ? (
            <Text fontSize='sm'>No other partner in the catalogue</Text>
          ) : (
            <Flex wrap='wrap' gap={3}>
              {partnerChoices.map((domain) => (
                <Checkbox
                  key={domain}
                  isChecked={hiddenPartners.includes(domain)}
                  isDisabled={!partnerPlanActive}
                  onChange={(e) => toggleHiddenPartner(domain, e.target.checked)}>
                  {domain}
                </Checkbox>
              ))}
            </Flex>
          )}
          {partnerPlanLock}
        </HStack>
      )
    },
    {
      globalSetting: 'cloud18-hide-new-partners',
      key: 'Hide New Partners',
      help: h(`**Hide New Partners**\n\nWhen on, each partner that joins the catalogue afterwards is added to the hidden partners at once; untick it there to show it. The partners already known when you switch it on stay as they are.\n\nPartner plan only.\n\nConfig: \`cloud18-hide-new-partners\``, 'Hide New Partners'),
      value: (
        <HStack spacing={2}>
          <RMSwitch
            confirmTitle='Confirm switch settings for cloud18-hide-new-partners?'
            onChange={() => dispatch(switchGlobalSetting({ setting: 'cloud18-hide-new-partners' }))}
            isChecked={partnerPlanActive && config?.cloud18HideNewPartners}
            isDisabled={!partnerPlanActive}
          />
          {partnerPlanLock}
        </HStack>
      )
    },
    {
      globalSetting: 'cloud18-disable-for-sale',
      key: 'Not Interested in Clusters For Sale',
      help: h(`**Not Interested in Clusters For Sale**\n\nWhen on, the clusters for sale are hidden from the marketplace view.\n\nThis option is for paying customers (a Developer, Support or Support and Services plan, or a licence). Other plans always see clusters for sale.\n\nConfig: \`cloud18-disable-for-sale\``, 'Not Interested in Clusters For Sale'),
      value: (
        <HStack spacing={2}>
          <RMSwitch
            confirmTitle='Confirm switch settings for cloud18-disable-for-sale?'
            onChange={() => dispatch(switchGlobalSetting({ setting: 'cloud18-disable-for-sale' }))}
            // shown off when the plan does not allow it: the server ignores a value kept from a
            // former plan, the switch must not say it hides anything
            isChecked={forSaleOptOutAllowed && config?.cloud18DisableForSale}
            isDisabled={!forSaleOptOutAllowed}
          />
          {!forSaleOptOutAllowed && (
            <PlanLockButton
              title='Available with a Support plan or a licence'
              text={'Hiding the clusters for sale is for paying customers.\n\nA **Developer**, **Support** or **Support and Services** plan (Cloud18 > Registration > Subscription), or a **licence**, lets this instance hide them.'}
            />
          )}
        </HStack>
      )
    },
  ] : []

  // Self-service clusters — Cloud18 users reaching this instance through peering
  // may create a cluster here directly (no subscription / email chain; the
  // partner is only informed). Only meaningful on OpenSVC / Kubernetes.
  const selfServiceData = isConnected ? [
    {
      globalSetting: 'cloud18-self-service-clusters',
      key: 'Self-Service Clusters',
      help: h(`**Self-Service Clusters**\n\nWhen enabled, a Cloud18 user (SSO identity) can create a cluster on this infrastructure directly from their own replication-manager or assistant, without the subscription and email-acceptance chain. The cluster starts on the default unit plan (DBU / APU / BKU) and the creator becomes its sponsor. You are informed by mail and in the security log.\n\nRequires an OpenSVC or Kubernetes orchestrator.\n\nConfig: \`cloud18-self-service-clusters\``, 'Self-Service Clusters'),
      value: (
        <RMSwitch
          confirmTitle='Confirm switch settings for cloud18-self-service-clusters?'
          onChange={() => dispatch(switchGlobalSetting({ setting: 'cloud18-self-service-clusters' }))}
          isChecked={config?.cloud18SelfServiceClusters}
        />
      )
    },
    {
      globalSetting: 'cloud18-self-service-max-clusters-per-user',
      key: 'Max Clusters Per User',
      help: h(`**Max Clusters Per User**\n\nUpper bound of self-service clusters one Cloud18 identity may sponsor on this infrastructure, so that a single user cannot flood it. Counted as the clusters where the identity holds the sponsor role.\n\nDefault 3.\n\nConfig: \`cloud18-self-service-max-clusters-per-user\``, 'Max Clusters Per User'),
      value: (
        <TextForm
          value={String(config?.cloud18SelfServiceMaxClustersPerUser ?? '')}
          type='number'
          confirmTitle='Confirm max self-service clusters per user to '
          onSave={(v) => dispatch(setGlobalSetting({ setting: 'cloud18-self-service-max-clusters-per-user', value: v }))}
        />
      )
    },
    {
      globalSetting: 'cloud18-self-service-cache-seconds',
      key: 'Self-Service Cache Seconds',
      help: h(`**Self-Service Cache Seconds**\n\nHow long the self-service status (capacity pool, templates, enabled-script verdict per identity) is served from one computation before it is recomputed. A burst of calls on the public status route, or on the MCP infrastructure listing, costs one computation per interval instead of one per call. 0 recomputes at every call.\n\nConfig: \`cloud18-self-service-cache-seconds\``, 'Self-Service Cache Seconds'),
      value: (
        <TextForm
          value={String(config?.cloud18SelfServiceCacheSeconds ?? '')}
          type='number'
          confirmTitle='Confirm self-service cache seconds to '
          onSave={(v) => dispatch(setGlobalSetting({ setting: 'cloud18-self-service-cache-seconds', value: v }))}
        />
      )
    },
    {
      globalSetting: 'cloud18-self-service-clusters-enabled-script',
      key: 'Self-Service Enabled Script',
      help: h(`**Self-Service Enabled Script**\n\nYour own gate on every self-service creation, run after the switch and the orchestrator check, before the per-user limit and the pool. Arguments: the identity and the orchestrator. Environment: \`REPMAN_IDENTITY\`, \`REPMAN_ORCHESTRATOR\`, \`REPMAN_SPONSORED_CLUSTERS\`, \`REPMAN_NEEDED_DBU\`, \`REPMAN_NEEDED_APU\`, \`REPMAN_FREE_DBU\`, \`REPMAN_FREE_APU\`, \`REPMAN_BORROW_DBU\`, \`REPMAN_BORROW_APU\`.\n\nA non-zero exit refuses the creation and the first line printed is the reason shown to the user; a timeout (30 s) refuses too. The script can only refuse more than the switch, never open what it closes. Empty: no script.\n\nConfig: \`cloud18-self-service-clusters-enabled-script\``, 'Self-Service Enabled Script'),
      value: (
        <TextForm
          value={String(config?.cloud18SelfServiceClustersEnabledScript ?? '')}
          confirmTitle='Confirm self-service enabled script to '
          onSave={(v) => dispatch(setGlobalSetting({ setting: 'cloud18-self-service-clusters-enabled-script', value: v }))}
        />
      )
    },
    {
      globalSetting: 'cloud18-self-service-clusters-can-borrow',
      key: 'Self-Service Can Borrow',
      help: h(`**Self-Service Can Borrow**\n\nWhen the plan pot (capacity × quota minus every plan sold) cannot guarantee the default units of a new cluster, let it be created on the over-commit pot instead: capacity minus every plan minus what is already borrowed. The cluster then runs without guarantee and the self-service status says so (borrowed). Off: a pool without room refuses the creation.\n\nConfig: \`cloud18-self-service-clusters-can-borrow\``, 'Self-Service Can Borrow'),
      value: (
        <RMSwitch
          confirmTitle='Confirm switch settings for cloud18-self-service-clusters-can-borrow?'
          onChange={() => dispatch(switchGlobalSetting({ setting: 'cloud18-self-service-clusters-can-borrow' }))}
          isChecked={config?.cloud18SelfServiceClustersCanBorrow}
        />
      )
    },
    {
      globalSetting: 'cloud18-self-service-clusters-can-consume-for-sale',
      key: 'Self-Service Consumes For Sale',
      help: h(`**Self-Service Consumes For Sale**\n\nLet a new self-service cluster take the plans your clusters for sale hold above their floors (1 DBU per database node, 1 APU per proxy and per running app instance, a locked plan whole): the offer stays on sale with a lower plan. The Cloud18 quote counts the same room. Off: only the free pool counts, at creation and in the quote, and this instance publishes 0 for sale (forSaleDbu, forSaleApu) whatever its offers hold. The creation check follows a change at once; the published self-service status within cloud18-self-service-cache-seconds (10 s by default).\n\nConfig: \`cloud18-self-service-clusters-can-consume-for-sale\``, 'Self-Service Consumes For Sale'),
      value: (
        <RMSwitch
          confirmTitle='Confirm switch settings for cloud18-self-service-clusters-can-consume-for-sale?'
          onChange={() => dispatch(switchGlobalSetting({ setting: 'cloud18-self-service-clusters-can-consume-for-sale' }))}
          isChecked={config?.cloud18SelfServiceClustersCanConsumeForSale}
        />
      )
    },
  ] : []

  // the Cloud18 tabs of the global settings (#2268): part 'registration' (the registration rows, then
  // the licence in its own frame), 'marketplace' (peering, clusters for sale and self-service); no
  // part shows them all
  const LICENCE_ROWS = ['Licence package']
  const registrationRows = part ? registrationData.filter((row) => !LICENCE_ROWS.includes(row.key)) : registrationData
  const licenceRows = registrationData.filter((row) => LICENCE_ROWS.includes(row.key))
  const marketplaceEmpty = peeringData.length === 0 && marketplaceData.length === 0 && selfServiceData.length === 0
  const shows = (p) => !part || part === p

  return (
    <>
      {shows('registration') && (
        <SectionFrame title='Registration'>
          <Flex justify='space-between' gap='0'>
            <TableType2 dataArray={registrationRows} className={styles.tableWithHelp} helpColumn />
          </Flex>
        </SectionFrame>
      )}
      {/* the support plugins package and its licence: for an air-gapped instance only; one registered on
          Cloud18 gets them from the web */}
      {part === 'registration' && !isConnected && licenceRows.length > 0 && (
        <SectionFrame title='Support Plugins Package (air-gapped)'>
          <Flex justify='space-between' gap='0'>
            <TableType2 dataArray={licenceRows} className={styles.tableWithHelp} helpColumn />
          </Flex>
        </SectionFrame>
      )}
      {part === 'marketplace' && marketplaceEmpty && (
        <SectionFrame
          title='Marketplace'
          isEmpty
          emptyText='Register this instance to Cloud18 (Registration) to set its peering, its clusters for sale and its self-service clusters.'
        />
      )}
      {shows('marketplace') && peeringData.length > 0 && (
        <SectionFrame title='Peering'>
          <Flex justify='space-between' gap='0'>
            <TableType2 dataArray={peeringData} className={styles.tableWithHelp} helpColumn />
          </Flex>
        </SectionFrame>
      )}
      {shows('marketplace') && marketplaceData.length > 0 && (
        <SectionFrame title='Clusters For Sale'>
          <Flex justify='space-between' gap='0'>
            <TableType2 dataArray={marketplaceData} className={styles.tableWithHelp} helpColumn />
          </Flex>
        </SectionFrame>
      )}
      {shows('marketplace') && selfServiceData.length > 0 && (
        <SectionFrame title='Self-Service Clusters'>
          <Flex justify='space-between' gap='0'>
            <TableType2 dataArray={selfServiceData} className={styles.tableWithHelp} helpColumn />
          </Flex>
        </SectionFrame>
      )}
      <CommonModal
        isOpen={isCommonModalOpen}
        size='xl'
        title={title}
        body={action.body}
        closeModal={closeCommonModal}
      />
      {isUnregisterModalOpen && (
        <ConfirmModal
          isOpen={isUnregisterModalOpen}
          closeModal={() => setIsUnregisterModalOpen(false)}
          title='Unregister from Cloud18?'
          confirmButtonText='Unregister'
          confirmButtonProps={{ colorScheme: 'red', isLoading: isUnregistering }}
          body={
            <VStack align='start' spacing={2}>
              <Text fontSize='sm'>This will <strong>permanently delete</strong> the GitLab projects for:</Text>
              <Text fontSize='sm' fontFamily='mono' bg='gray.100' px={2} py={1} borderRadius='md'>
                {config?.cloud18Domain}.{config?.cloud18SubDomain}.{config?.cloud18SubDomainZone}
              </Text>
              <Text fontSize='sm' color='gray.500'>Once deleted, URI fields will be unlocked so you can register a new URI.</Text>
            </VStack>
          }
          onConfirmClick={handleUnregister}
        />
      )}
      {isRegisterModalOpen && (
        <CommonModal
          isOpen={isRegisterModalOpen}
          size='md'
          title={registerModalTitle}
          body={registerFormBody}
          closeModal={() => { stopPolling(); setIsRegisterModalOpen(false) }}
        />
      )}
      {isSignupModalOpen && (
        <CommonModal
          isOpen={isSignupModalOpen}
          size='md'
          title='Create GitLab SSO account'
          closeModal={() => {
            clearTimeout(signupCloseTimerRef.current)
            setIsSignupModalOpen(false)
          }}
          body={
            <SignupForm
              onSubmit={authService.signup}
              onSuccess={handleSignupSuccess}
              onCancel={() => {
                clearTimeout(signupCloseTimerRef.current)
                setIsSignupModalOpen(false)
              }}
              submitLabel='Create GitLab SSO account'
              loadingText='Creating account'
              successMessage='Account created. You can continue registration now.'
            />
          }
        />
      )}
      {isSubModalOpen && (
        <CommonModal
          isOpen={isSubModalOpen}
          size='md'
          title='Change Subscription Plan'
          closeModal={() => setIsSubModalOpen(false)}
          body={
            <VStack spacing={4} align='stretch' pb={2}>
              {subLoading && (
                <HStack justify='center' py={4}>
                  <Spinner size='sm' />
                  <Text fontSize='sm' color='gray.500'>Verifying registration with CRM…</Text>
                </HStack>
              )}
              {subError && (
                <Box bg='red.50' borderRadius='md' p={3}>
                  <Text fontSize='sm' color='red.700'>{subError}</Text>
                </Box>
              )}
              {!subLoading && subInfo && (
                <>
                  <Box bg='blue.50' borderRadius='md' p={3}>
                    <Text fontSize='xs' color='gray.500'>Registered account</Text>
                    <Text fontSize='sm' fontWeight='medium'>{subInfo.email}</Text>
                    <Text fontSize='xs' color='gray.500' mt={2}>
                      Requested plan: <b>{subInfo.plan || '—'}</b> · active: <b>{subInfo.planActive || '—'}</b> · {subInfo.state || 'pending'}
                    </Text>
                    {subInfo.message && <Text fontSize='xs' color='gray.600'>{subInfo.message}</Text>}
                    {subInfo.state === 'pending' && <Text fontSize='xs' color='gray.500'>The request is in the instance's configuration: Cloud18 applies it, the active plan shows when it does.</Text>}
                  </Box>
                  <Text fontSize='sm' color='gray.600'>Select your new subscription plan:</Text>
                  <RadioGroup value={selectedPlan} onChange={setSelectedPlan}>
                    <VStack align='stretch' spacing={3}>
                      {plans.map(plan => (
                        <Box key={plan.value} borderWidth={1} borderRadius='md' p={3}
                          borderColor={selectedPlan === plan.value ? 'blue.400' : 'gray.200'}
                          bg={selectedPlan === plan.value ? 'blue.50' : 'transparent'}
                          cursor='pointer' onClick={() => setSelectedPlan(plan.value)}
                        >
                          <Radio value={plan.value}>
                            <Text fontWeight='medium' fontSize='sm'>{plan.label}</Text>
                          </Radio>
                          <Text fontSize='xs' color='gray.500' pl={6} mt={1}>{plan.desc}</Text>
                        </Box>
                      ))}
                    </VStack>
                  </RadioGroup>
                  <HStack justify='flex-end' pt={2}>
                    <RMButton variant='ghost' onClick={() => setIsSubModalOpen(false)}>Cancel</RMButton>
                    <RMButton
                      isLoading={subChanging}
                      isDisabled={selectedPlan === subInfo.plan}
                      onClick={handleChangePlan}
                    >
                      Confirm Change
                    </RMButton>
                  </HStack>
                </>
              )}
            </VStack>
          }
        />
      )}
    </>
  )
}

export default CloudSettings
