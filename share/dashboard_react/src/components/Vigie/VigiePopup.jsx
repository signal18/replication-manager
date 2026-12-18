import React, { useCallback, useEffect, useRef, useState } from 'react'
import { Box, Button, Flex, HStack, IconButton, Spinner, Text, Textarea, Tooltip, VStack } from '@chakra-ui/react'
import { useDispatch, useSelector } from 'react-redux'
import { useLocation, useNavigate } from 'react-router-dom'
import { HiOutlineChatAlt2, HiMinus, HiX } from 'react-icons/hi'
import TagPill from '../TagPill'
import ConfirmModal from '../Modals/ConfirmModal'
import { localApi } from '../../services/apiHelper'
import { clearSettingFocus, focusSetting } from '../../redux/commonSlice'
import { Answer, locationText, phaseText } from './VigieParts'

// Vigie, the assistant (server/api_assistant.go, ASSISTANT_PLUGIN.md): a button at the bottom right
// of every page, shown when the instance has Vigie's plugin and the switch is on, opens a chat
// popup that stays open while the user navigates, can be minimised, and keeps the conversation of
// the session. A question is about the cluster selected (its name in the header); with none, the
// popup asks to pick one (the API answers about a cluster). When Vigie cannot answer, the popup says
// why, in the words of the state the instance holds (GWARN034). An action an answer proposes is a
// button calling the existing endpoint with the user's own session, after a confirmation; a setting
// its context cites has an "Open" that shows it where the GUI does (its cluster, its page, its tabs
// and section, then the row scrolled to and highlighted), the popup staying open.

const POLL_MS = 1000
const STATUS_MS = 30000
const MAX_CONVERSATION = 12
const STORE = 'vigie-conversation'
const STORE_UI = 'vigie-popup'
const PUBLIC_PATHS = ['/login', '/signup', '/reveal', '/dashboard', '/slideshow']
// how long the row of a setting is looked for once its page is asked for, and highlighted
const FIND_MS = 8000
const FLASH_MS = 2600

// the row of a setting shown on the page: its anchor (TableType2), else its label; a row of a tab or
// a panel mounted but hidden is not one
const shown = (e) => e.getClientRects().length > 0
const findSetting = (focus) => {
  const rows = [...document.querySelectorAll('[data-setting]')].filter(shown)
  const el = rows.find((e) => e.getAttribute('data-setting') === focus.setting)
  if (el) return el
  return focus.label ? [...document.querySelectorAll('[data-setting-label]')].filter(shown).find((e) => e.getAttribute('data-setting-label') === focus.label) : null
}

// sessionStorage can be missing or refuse (a private window, blocked site data): the popup works
// without it, the conversation then lasting as long as the page.
const load = (key, fallback) => {
  try {
    const v = JSON.parse(sessionStorage.getItem(key))
    return v ?? fallback
  } catch {
    return fallback
  }
}
const save = (key, value) => {
  try {
    sessionStorage.setItem(key, JSON.stringify(value))
  } catch {
    // ignored: kept in memory only
  }
}

function VigiePopup() {
  const dispatch = useDispatch()
  const navigate = useNavigate()
  const settingFocus = useSelector((state) => state.common.settingFocus)
  const sessionStatus = useSelector((state) => state.auth.sessionStatus)
  const baseURL = useSelector((state) => state?.auth?.baseURL)
  const clusterData = useSelector((state) => state.cluster.clusterData)
  const isClusterView = useSelector((state) => state.cluster.isClusterView)
  const { pathname } = useLocation()
  const fromPath = pathname.match(/^\/clusters\/([^/]+)/)
  const clusterName = (isClusterView && clusterData?.name) || (fromPath ? decodeURIComponent(fromPath[1]) : '')

  const [status, setStatus] = useState(null)
  const [ui, setUi] = useState(() => load(STORE_UI, { open: false, minimised: false }))
  const [conversation, setConversation] = useState(() => load(STORE, [])) // oldest first
  const [question, setQuestion] = useState('')
  const [error, setError] = useState('')
  const [action, setAction] = useState(null)
  const [results, setResults] = useState({}) // the result of each call run, by its path
  const [note, setNote] = useState('')
  const polls = useRef({})
  // the view now, read by the search of a setting's row: it waits for the page asked for
  const viewRef = useRef({})
  viewRef.current = { cluster: isClusterView ? clusterData?.name : '', clusterView: !!isClusterView }
  const endRef = useRef(null)

  const active = sessionStatus === 'authenticated' && !baseURL && !PUBLIC_PATHS.some((p) => pathname.startsWith(p))

  const loadStatus = useCallback(() => {
    localApi
      .get('assistant/status')
      .then(({ data, status: code }) => code === 200 && setStatus(data))
      .catch(() => {})
  }, [])

  useEffect(() => {
    if (!active) return
    loadStatus()
    const t = setInterval(loadStatus, STATUS_MS)
    return () => clearInterval(t)
  }, [active, loadStatus])

  useEffect(() => save(STORE_UI, ui), [ui])
  useEffect(() => save(STORE, conversation), [conversation])
  useEffect(() => {
    if (ui.open && !ui.minimised) endRef.current?.scrollIntoView({ block: 'end' })
  }, [conversation, ui])

  const poll = useCallback(
    (cluster, id) => {
      localApi
        .get(`clusters/${cluster}/assistant/requests/${id}`)
        .then(({ data, status: code }) => {
          if (code === 404) {
            // the server keeps an answer 15 minutes: one asked earlier in the session is gone
            setConversation((c) => c.map((q) => (q.id === id && q.phase !== 'done' ? { ...q, phase: 'done', error: 'This answer is no longer kept by the server' } : q)))
            return
          }
          if (code !== 200 || !data) return
          setConversation((c) => c.map((q) => (q.id === id ? { ...data, cluster } : q)))
          if (data.phase !== 'done') polls.current[id] = setTimeout(() => poll(cluster, id), POLL_MS)
          else loadStatus()
        })
        .catch(() => {
          polls.current[id] = setTimeout(() => poll(cluster, id), POLL_MS * 3)
        })
    },
    [loadStatus]
  )

  // a question still running when the page was reloaded is followed again
  useEffect(() => {
    if (!active) return
    conversation.filter((q) => q.phase !== 'done' && !polls.current[q.id]).forEach((q) => poll(q.cluster, q.id))
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [active])
  useEffect(() => () => Object.values(polls.current).forEach(clearTimeout), [])

  const running = conversation.find((q) => q.phase !== 'done')

  const ask = () => {
    const text = question.trim()
    if (!text || running || !clusterName) return
    setError('')
    localApi
      .post(`clusters/${clusterName}/assistant/actions/ask`, { question: text })
      .then(({ data, status: code }) => {
        if (code === 202 && data?.id) {
          setConversation((c) => [...c, { ...data, cluster: clusterName }].slice(-MAX_CONVERSATION))
          setQuestion('')
          poll(clusterName, data.id)
        } else {
          setError(typeof data === 'string' ? data : code === 429 ? 'Vigie is busy: ask again in a moment' : `Refused (${code})`)
        }
      })
      .catch((e) => setError(String(e?.message || e)))
  }

  const cancel = (q) => {
    localApi.post(`clusters/${q.cluster}/assistant/requests/${q.id}/actions/cancel`).catch(() => {})
  }

  const runAction = () => {
    if (!action) return
    const path = action.path
    setResults((r) => ({ ...r, [path]: { ok: true, text: 'running…' } }))
    localApi
      .post(path.replace(/^\/api\//, ''))
      .then(({ data, status: code }) =>
        setResults((r) => ({
          ...r,
          [path]: code >= 200 && code < 300 ? { ok: true, text: 'done' } : { ok: false, text: `refused (${code})${typeof data === 'string' && data ? `: ${data}` : ''}` }
        }))
      )
      .catch((e) => setResults((r) => ({ ...r, [path]: { ok: false, text: String(e?.message || e) } })))
    setAction(null)
  }

  // "Open": the setting's page, from the cluster page (Pages/Home holds the tabs); the tab bars and
  // the pages select its tabs, section and panel; the row is then highlighted here
  const openSetting = (q, act) => {
    const l = act.open
    if (!l) return
    const isGlobal = l.page === 'global-setup'
    const onHome = pathname === '/' || /^\/clusters\/[^/]+\/?$/.test(pathname)
    if (!onHome) navigate(isGlobal ? '/' : `/clusters/${encodeURIComponent(q.cluster)}`)
    setNote('')
    dispatch(
      focusSetting({
        id: `${Date.now()}`,
        scope: isGlobal ? 'instance' : `cluster:${q.cluster}`,
        cluster: isGlobal ? '' : q.cluster,
        page: l.page,
        tabs: l.tabs || [],
        section: l.section || '',
        setting: l.setting,
        label: l.label || ''
      })
    )
  }

  useEffect(() => {
    if (!settingFocus) return
    const started = Date.now()
    const t = setInterval(() => {
      const v = viewRef.current
      const there = settingFocus.cluster ? v.cluster === settingFocus.cluster : !v.clusterView
      const el = there ? findSetting(settingFocus) : null
      if (!el && Date.now() - started < FIND_MS) return
      clearInterval(t)
      if (el) {
        el.scrollIntoView({ behavior: 'smooth', block: 'center' })
        const cells = [el, el.nextElementSibling, el.nextElementSibling?.nextElementSibling].filter(
          (c) => c && (c === el || !c.hasAttribute('data-setting-label'))
        )
        cells.forEach((c) =>
          c.animate?.([{ backgroundColor: 'rgba(250, 204, 21, 0.6)' }, { backgroundColor: 'rgba(250, 204, 21, 0.6)', offset: 0.6 }, { backgroundColor: 'transparent' }], {
            duration: FLASH_MS,
            easing: 'ease-out'
          })
        )
      } else {
        setNote(`${settingFocus.setting} is not shown on ${locationText(settingFocus)} on this instance.`)
      }
      dispatch(clearSettingFocus(settingFocus.id))
    }, 200)
    return () => clearInterval(t)
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [settingFocus?.id])

  // shown on an instance that has Vigie's plugin, with the switch on: nothing otherwise
  if (!active || !status || !status.installed || !status.enabled) return null

  const writer = status.external ? status.writer : 'the local model'
  if (!ui.open) {
    return (
      <Tooltip label='Ask Vigie, the assistant' placement='left'>
        <IconButton
          aria-label='Vigie, the assistant'
          icon={<HiOutlineChatAlt2 size='24px' />}
          isRound
          size='lg'
          colorScheme='blue'
          boxShadow='lg'
          position='fixed'
          right='20px'
          bottom='20px'
          zIndex={1400}
          onClick={() => setUi({ open: true, minimised: false })}
        />
      </Tooltip>
    )
  }

  return (
    <Box
      position='fixed'
      right={{ base: '8px', md: '20px' }}
      bottom={{ base: '8px', md: '20px' }}
      zIndex={1400}
      w={{ base: 'calc(100vw - 16px)', md: '440px' }}
      maxH={ui.minimised ? 'auto' : '72vh'}
      display='flex'
      flexDirection='column'
      bg='white'
      _dark={{ bg: 'gray.800' }}
      borderWidth='1px'
      borderRadius='10px'
      boxShadow='xl'
      overflow='hidden'>
      <Flex align='center' px='12px' py='8px' bg='blue.600' color='white' gap='8px'>
        <HiOutlineChatAlt2 size='18px' />
        <Box flex='1' minW='0'>
          <Text fontWeight='600' fontSize='sm' lineHeight='1.2'>
            Vigie
          </Text>
          <Text fontSize='xs' opacity={0.9} noOfLines={1}>
            {clusterName ? `about the cluster ${clusterName}` : 'no cluster selected'}
          </Text>
        </Box>
        {!status.available && <TagPill size='sm' colorScheme='orange' text='cannot answer' />}
        {running && ui.minimised && <Spinner size='xs' />}
        <IconButton
          aria-label={ui.minimised ? 'Open Vigie' : 'Minimise Vigie'}
          icon={<HiMinus />}
          size='xs'
          variant='ghost'
          color='white'
          _hover={{ bg: 'blue.500' }}
          onClick={() => setUi((u) => ({ ...u, minimised: !u.minimised }))}
        />
        <IconButton
          aria-label='Close Vigie'
          icon={<HiX />}
          size='xs'
          variant='ghost'
          color='white'
          _hover={{ bg: 'blue.500' }}
          onClick={() => setUi({ open: false, minimised: false })}
        />
      </Flex>
      {!ui.minimised && (
        <>
          <Box flex='1' overflowY='auto' p='10px'>
            {status.external && (
              <Text fontSize='xs' mb='8px' p='6px' borderRadius='4px' bg='orange.50' color='orange.800'>
                Your question and the redacted state of the cluster are sent to {status.writer} (
                {status.endpoint || `the public API of ${status.writer}`}
                ). No password or key is ever sent.
              </Text>
            )}
            {!status.available && status.reason && (
              <Box mb='8px' p='8px' borderRadius='4px' borderWidth='1px' borderColor='orange.300'>
                <Text fontSize='sm'>{status.reason}</Text>
              </Box>
            )}
            {conversation.length === 0 && status.available && (
              <Text fontSize='sm' opacity={0.7}>
                Ask about the selected cluster: &quot;What does WARN0084 mean?&quot;, &quot;Why is my replica in error 1236?&quot;, &quot;How do I set
                the backup retention?&quot;
              </Text>
            )}
            <VStack align='stretch' spacing='10px'>
              {conversation.map((q) => (
                <Box key={q.id} p='8px' borderRadius='6px' borderWidth='1px'>
                  <Flex justify='space-between' gap='6px' mb='4px'>
                    <Text fontSize='sm' fontWeight='600' whiteSpace='pre-wrap'>
                      {q.question}
                    </Text>
                    {q.cluster !== clusterName && <TagPill size='sm' colorScheme='gray' text={q.cluster} />}
                  </Flex>
                  {q.phase !== 'done' ? (
                    <HStack spacing='8px'>
                      <Spinner size='xs' />
                      <Text fontSize='sm'>{phaseText(q)}</Text>
                      <Button size='xs' variant='outline' onClick={() => cancel(q)}>
                        Cancel
                      </Button>
                    </HStack>
                  ) : (
                    <Answer q={q} onAction={setAction} onOpen={openSetting} results={results} />
                  )}
                </Box>
              ))}
            </VStack>
            <div ref={endRef} />
          </Box>
          <Box p='10px' borderTopWidth='1px'>
            {clusterName ? (
              <Flex gap='8px' align='flex-end'>
                <Textarea
                  value={question}
                  onChange={(e) => setQuestion(e.target.value)}
                  onKeyDown={(e) => {
                    if (e.key === 'Enter' && (e.ctrlKey || e.metaKey)) ask()
                  }}
                  placeholder={`Ask about ${clusterName} (Ctrl+Enter)`}
                  size='sm'
                  rows={2}
                  maxLength={2000}
                  isDisabled={!status.available}
                />
                <Button size='sm' colorScheme='blue' onClick={ask} isDisabled={!question.trim() || !!running || !status.available}>
                  Ask
                </Button>
              </Flex>
            ) : (
              <Text fontSize='sm'>Pick a cluster: Vigie answers about the cluster you open.</Text>
            )}
            {error && (
              <Text fontSize='sm' color='red.500' mt='6px'>
                {error}
              </Text>
            )}
            {note && (
              <Text fontSize='xs' color='orange.600' mt='6px'>
                {note}
              </Text>
            )}
            <Text fontSize='xs' opacity={0.6} mt='6px'>
              From the documentation of this release and the state of the cluster, written by {writer}
              {status.variant && !status.external ? ` (${status.variant})` : ''}. It can be wrong: check the sources.
            </Text>
          </Box>
        </>
      )}
      {action && (
        <ConfirmModal isOpen={!!action} closeModal={() => setAction(null)} title={`${action.label}?`} onConfirmClick={runAction} />
      )}
    </Box>
  )
}

export default VigiePopup
