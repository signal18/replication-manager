import React, { useCallback, useEffect, useRef, useState } from 'react'
import { Box, Button, Flex, HStack, IconButton, Spinner, Text, Textarea, Tooltip, VStack } from '@chakra-ui/react'
import { useDispatch, useSelector } from 'react-redux'
import { useLocation, useNavigate } from 'react-router-dom'
import { HiOutlineChatAlt2, HiOutlinePencilAlt, HiMinus, HiX } from 'react-icons/hi'
import TagPill from '../TagPill'
import ConfirmModal from '../Modals/ConfirmModal'
import { localApi } from '../../services/apiHelper'
import { clearSettingFocus, focusSetting, requestCluster, requestNewCluster } from '../../redux/commonSlice'
import { Answer, locationText, phaseText } from './VigieParts'
import { formInProgress } from './conversation'
import { resultText, runBody, servicesLines } from './run'
import { settingsService } from '../../services/settingsService'
import { globalClustersService } from '../../services/globalClustersService'
import styles from './styles.module.scss'

// Vigie, the assistant (server/api_assistant.go, ASSISTANT_PLUGIN.md): a button at the bottom right
// of every page, shown when the instance has Vigie's plugin and the switch is on, opens a chat
// popup that stays open while the user navigates, can be minimised, and keeps the conversation of
// the session. A question is about the cluster selected (its name in the header); with none, it is
// asked about "your clusters": the API answers from the user's context (the clusters the user sees,
// the rights there, the credit), resolving a cluster the question names. Its header drags it (kept
// inside the window), its corner resizes it, both remembered by this browser; a double-click on the
// header docks it back at the bottom right. When Vigie cannot answer, the popup says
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
// where the popup is and its size, once moved or resized (this browser's, kept across sessions)
const GEOMETRY = 'vigie-popup-geometry'
const DOCK_PX = 20
const MIN_W = 320
const MIN_H = 200

// localStorage can be missing or refuse: the popup then docks at each page load
const loadGeometry = () => {
  try {
    const g = JSON.parse(localStorage.getItem(GEOMETRY))
    return g && typeof g === 'object' ? g : {}
  } catch {
    return {}
  }
}
const saveGeometry = (g) => {
  try {
    localStorage.setItem(GEOMETRY, JSON.stringify(g))
  } catch {
    // ignored: kept for this page only
  }
}
// a position that keeps a box of that size inside the window
const inside = (x, y, w, h) => ({
  x: Math.round(Math.min(Math.max(0, x), Math.max(0, window.innerWidth - w))),
  y: Math.round(Math.min(Math.max(0, y), Math.max(0, window.innerHeight - h)))
})
// where a request is read and cancelled: a question asked without a cluster is the user's
const base = (q) => (q.scope === 'user' || !q.cluster ? 'assistant' : `clusters/${q.cluster}/assistant`)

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

// flowQuestion is the confirmation a flow asks before it opens its window: Vigie's flows and the MCP
// tools of an answer's Action part (each opens its window, else the cluster's page, never runs).
const flowQuestion = (f) => {
  const prefilled = f?.prefill && Object.keys(f.prefill).length > 0 ? ', prefilled with your answers' : ''
  switch (f?.name) {
    case 'create-app':
    case 'app-add':
      return `Open the New server window of ${f.target}, type app${prefilled}?`
    case 'add-server':
      return `Open the New server window of ${f.target}${prefilled}?`
    case 'cluster-create-child':
      return `Open the New child cluster window of ${f.target}?`
    case 'cluster-create-staging':
      return `Open the New staging cluster window of ${f.target}?`
    case 'create-cluster':
      return `Open the New cluster window${prefilled}?`
    default:
      return f?.target ? `Open ${f.target}?` : 'Open the New cluster window?'
  }
}

// flowDialogs: the window of the cluster page each flow opens (none: the cluster's dashboard), and the
// New server window's type
const flowDialogs = {
  'create-app': ['new-server', 'app'],
  'app-add': ['new-server', 'app'],
  'add-server': ['new-server', ''],
  'cluster-create-child': ['new-child', ''],
  'cluster-create-staging': ['new-staging', '']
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
  const [settingResults, setSettingResults] = useState({}) // the setting cards applied: by request id, then key
  const [runResults, setRunResults] = useState({}) // the run cards launched: by request id, then tool
  const follows = useRef({}) // the timers of the run cards that follow their run (a cluster start)
  const [confirmNew, setConfirmNew] = useState(false) // a new conversation while a form is half filled
  const [results, setResults] = useState({}) // the result of each call run, by its path
  const [note, setNote] = useState('')
  const [flow, setFlow] = useState(null) // a flow to open, its confirmation asked
  const [geo, setGeo] = useState(loadGeometry) // { x, y } once moved, { w, h } once resized
  const boxRef = useRef(null)
  const drag = useRef(null)
  const polls = useRef({})
  const openAutoRef = useRef(null) // the latest openAuto, for the poll callback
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
    (req) => {
      const id = req.id
      localApi
        .get(`${base(req)}/requests/${id}`)
        .then(({ data, status: code }) => {
          if (code === 404) {
            // the server keeps an answer 15 minutes: one asked earlier in the session is gone
            setConversation((c) => c.map((q) => (q.id === id && q.phase !== 'done' ? { ...q, phase: 'done', error: 'This answer is no longer kept by the server' } : q)))
            return
          }
          if (code !== 200 || !data) return
          setConversation((c) => c.map((q) => (q.id === id ? { ...data, cluster: data.cluster || q.cluster, scope: q.scope } : q)))
          if (data.phase !== 'done') polls.current[id] = setTimeout(() => poll(req), POLL_MS)
          else {
            loadStatus()
            openAutoRef.current?.(data)
          }
        })
        .catch(() => {
          polls.current[id] = setTimeout(() => poll(req), POLL_MS * 3)
        })
    },
    [loadStatus]
  )

  // a question still running when the page was reloaded is followed again
  useEffect(() => {
    if (!active) return
    conversation.filter((q) => q.phase !== 'done' && !polls.current[q.id]).forEach((q) => poll(q))
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [active])

  // the popup stays inside the window: when it opens (a position remembered on a larger screen) and
  // when the window changes
  useEffect(() => {
    const keepInside = () =>
      setGeo((g) => {
        if (g.x === undefined || !boxRef.current) return g
        const r = boxRef.current.getBoundingClientRect()
        const p = inside(g.x, g.y, r.width, r.height)
        return p.x === g.x && p.y === g.y ? g : { ...g, ...p }
      })
    if (ui.open) keepInside()
    window.addEventListener('resize', keepInside)
    return () => window.removeEventListener('resize', keepInside)
  }, [ui.open, ui.minimised])

  // the size the user gives it with its corner, remembered (the browser writes it in the style)
  useEffect(() => {
    const el = boxRef.current
    if (!el || typeof ResizeObserver === 'undefined' || !ui.open || ui.minimised) return
    let t
    const ro = new ResizeObserver(() => {
      clearTimeout(t)
      t = setTimeout(() => {
        if (!el.style.width && !el.style.height) return // sized by its content, never resized
        const r = el.getBoundingClientRect()
        setGeo((g) => {
          if (Math.abs((g.w || 0) - r.width) < 2 && Math.abs((g.h || 0) - r.height) < 2) return g
          const n = { ...g, w: Math.round(r.width), h: Math.round(r.height) }
          saveGeometry(n)
          return n
        })
      }, 300)
    })
    ro.observe(el)
    return () => {
      clearTimeout(t)
      ro.disconnect()
    }
  }, [ui.open, ui.minimised])

  // its header moves it, inside the window
  const startDrag = (e) => {
    if (e.button !== 0 || e.target.closest('button') || !boxRef.current) return
    const r = boxRef.current.getBoundingClientRect()
    drag.current = { dx: e.clientX - r.left, dy: e.clientY - r.top, w: r.width, h: r.height }
    e.currentTarget.setPointerCapture?.(e.pointerId)
  }
  const moveDrag = (e) => {
    if (!drag.current) return
    const { dx, dy, w, h } = drag.current
    const p = inside(e.clientX - dx, e.clientY - dy, w, h)
    setGeo((g) => ({ ...g, ...p }))
  }
  const endDrag = () => {
    if (!drag.current) return
    drag.current = null
    setGeo((g) => {
      saveGeometry(g)
      return g
    })
  }
  // a double-click on the header docks it back at the bottom right, at its own size
  const dock = (e) => {
    if (e.target.closest('button')) return
    if (boxRef.current) {
      boxRef.current.style.width = ''
      boxRef.current.style.height = ''
    }
    setGeo({})
    saveGeometry({})
  }
  useEffect(
    () => () => {
      Object.values(polls.current).forEach(clearTimeout)
      Object.values(follows.current).forEach(clearTimeout)
    },
    []
  )

  const running = conversation.find((q) => q.phase !== 'done')

  // ask sends the question typed, or the text of a choice the program offered (a reply button)
  const ask = (given) => {
    const typed = given === undefined
    const text = (typed ? question : given).trim()
    if (!text || running) return
    setError('')
    // about the cluster selected, else the user's: the API resolves a cluster the question names
    const scope = clusterName ? 'cluster' : 'user'
    localApi
      .post(clusterName ? `clusters/${clusterName}/assistant/actions/ask` : 'assistant/actions/ask', { question: text })
      .then(({ data, status: code }) => {
        if (code === 202 && data?.id) {
          const req = { ...data, cluster: data.cluster || clusterName, scope }
          setConversation((c) => [...c, req].slice(-MAX_CONVERSATION))
          if (typed) setQuestion('')
          if (data.phase !== 'done') poll(req)
          else openAuto(data)
        } else {
          setError(typeof data === 'string' ? data : code === 429 ? 'Vigie is busy: ask again in a moment' : `Refused (${code})`)
        }
      })
      .catch((e) => setError(String(e?.message || e)))
  }

  const cancel = (q) => {
    localApi.post(`${base(q)}/requests/${q.id}/actions/cancel`).catch(() => {})
  }

  // a flow, after a confirmation: "Create a cluster": the New cluster window of the instance's page;
  // "Create an app in <cluster>", "Add a server to <cluster>": the New server window of the
  // cluster's dashboard (its type set to app for an app); an MCP tool: its window, else the cluster's
  // dashboard. A window opens prefilled with the answers of the chat's questions (prefill)
  const openFlow = (f) => {
    const onHome = pathname === '/' || /^\/clusters\/[^/]+\/?$/.test(pathname)
    if (f.name === 'create-cluster') {
      if (!onHome) navigate('/')
      dispatch(requestNewCluster({ id: `${Date.now()}`, prefill: f.prefill || null }))
    } else if (f.target) {
      if (!onHome) navigate(`/clusters/${encodeURIComponent(f.target)}`)
      const [dialog, type] = flowDialogs[f.name] || ['', '']
      dispatch(requestCluster({ id: `${Date.now()}`, cluster: f.target, dialog, type, prefill: f.prefill || null }))
    }
  }
  const runFlow = () => {
    if (flow) openFlow(flow)
    setFlow(null)
  }

  // a flow the program marks auto opens at once, without a confirmation: the cluster the user asked to
  // open, the window prefilled after its questions (the user reviews and confirms there, nothing is
  // created from the chat); its button opens it again
  const openAuto = (data) => {
    const f = data?.answer?.actions?.find((a) => a.kind === 'flow' && a.auto)
    if (f) openFlow(f)
  }
  openAutoRef.current = openAuto

  // a setting card: Apply (or Undo: the previous value) through the settings page's own API call,
  // as the user; a switch is set to its state, never toggled
  const applySetting = (q, act, undo) => {
    const c = act.setting
    if (!c) return
    const value = undo ? c.current : c.new
    if (c.tool) {
      // a cluster's setting: the MCP tool (cluster-set-setting), as the user, the state of a switch set
      const set = (r) => setSettingResults((all) => ({ ...all, [q.id]: { ...(all[q.id] || {}), [c.key]: r } }))
      set({ ok: true, text: undo ? 'restoring…' : 'applying…', done: false, undone: undo })
      localApi
        .post('assistant/actions/run', {
          tool: c.tool,
          arguments: { cluster_name: c.cluster, setting_name: c.key, setting_value: undo ? c.undoValue : c.applyValue }
        })
        .then(({ status: code, data }) =>
          set(
            code === 200 && data?.ok
              ? { ok: true, done: true, undone: undo, text: undo ? `Back to ${value === '' ? '(empty)' : value}` : `Applied: ${c.key} is ${value === '' ? '(empty)' : value}` }
              : { ok: false, text: `Refused: ${resultText(data?.text) || (typeof data === 'string' ? data : `(${code})`)}` }
          )
        )
        .catch((e) => set({ ok: false, text: `Refused: ${String(e?.response?.data || e?.message || e)}` }))
      return
    }
    const isSwitch = (value === 'true' || value === 'false') && (c.current === 'true' || c.current === 'false')
    const state = value === 'true' ? 'on' : 'off'
    const set = (r) => setSettingResults((all) => ({ ...all, [q.id]: { ...(all[q.id] || {}), [c.key]: r } }))
    set({ ok: true, text: undo ? 'restoring…' : 'applying…', done: false, undone: undo })
    const call =
      c.scope === 'instance'
        ? isSwitch
          ? globalClustersService.switchGlobalSettingState(c.key, state)
          : globalClustersService.setGlobalSetting(c.key, value)
        : isSwitch
          ? settingsService.switchSettingState(c.cluster, c.key, state, baseURL)
          : settingsService.setSetting(c.cluster, c.key, value, baseURL)
    call
      .then(({ status: code, data }) =>
        set(
          code >= 200 && code < 300
            ? { ok: true, done: true, undone: undo, text: undo ? `Back to ${value === '' ? '(empty)' : value}` : `Applied: ${c.key} is ${value === '' ? '(empty)' : value}` }
            : { ok: false, text: `Refused (${code})${typeof data === 'string' && data ? `: ${data}` : ''}` }
        )
      )
      .catch((e) => {
        const data = e?.response?.data
        set({ ok: false, text: `Refused${e?.response?.status ? ` (${e.response.status})` : ''}: ${typeof data === 'string' && data ? data : String(e?.message || e)}` })
      })
  }

  // a run card: its MCP tool launched as the user (POST /api/assistant/actions/run); a cluster start
  // is then followed (its follow tool) until every service has its outcome, two minutes at most
  const runTool = (q, act, typed) => {
    const run = act.run
    if (!run) return
    const set = (r) => setRunResults((all) => ({ ...all, [q.id]: { ...(all[q.id] || {}), [act.name]: r } }))
    set({ ok: true, text: 'running…' })
    localApi
      .post('assistant/actions/run', runBody(run, typed))
      .then(({ status: code, data }) => {
        if (code !== 200 || !data) {
          set({ ok: false, text: `Refused: ${typeof data === 'string' && data ? data : `(${code})`}` })
          return
        }
        const followed = run.follow ? servicesLines(data.text) : null
        set({ ok: !!data.ok, text: data.ok ? (run.follow ? 'started' : resultText(data.text) || 'done') : `Refused: ${resultText(data.text)}`, lines: followed?.lines })
        if (!data.ok || !run.follow) return
        const key = `${q.id}:${act.name}`
        const deadline = Date.now() + 120000
        const follow = () => {
          localApi
            .post('assistant/actions/run', { tool: run.follow, arguments: { cluster_name: run.arguments?.cluster_name } })
            .then(({ data: d }) => {
              const s = servicesLines(d?.text)
              set({ ok: true, text: s.done ? 'done' : 'starting…', lines: s.lines })
              if (!s.done && Date.now() < deadline) follows.current[key] = setTimeout(follow, 3000)
            })
            .catch(() => {})
        }
        follows.current[key] = setTimeout(follow, 2000)
      })
      .catch((e) => set({ ok: false, text: `Refused: ${String(e?.response?.data || e?.message || e)}` }))
  }

  // a new conversation: the history, the forms and cards in progress and the running question are
  // dropped here and on the server; the window keeps its place, its size and its cluster
  const newConversation = (confirmed) => {
    if (!confirmed && formInProgress(conversation)) {
      setConfirmNew(true)
      return
    }
    setConfirmNew(false)
    localApi.post('assistant/actions/new-conversation').catch(() => {})
    Object.values(polls.current).forEach(clearTimeout)
    polls.current = {}
    Object.values(follows.current).forEach(clearTimeout)
    follows.current = {}
    setConversation([])
    setResults({})
    setSettingResults({})
    setRunResults({})
    setFlow(null)
    setAction(null)
    setNote('')
    setError('')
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

  // docked at the bottom right until moved; its size, once resized with its corner
  const placed = {}
  if (geo.x !== undefined && geo.y !== undefined) {
    Object.assign(placed, { left: `${geo.x}px`, top: `${geo.y}px`, right: 'auto', bottom: 'auto' })
  }
  if (!ui.minimised && geo.w && geo.h) {
    Object.assign(placed, { width: `${geo.w}px`, height: `${geo.h}px` })
  }

  return (
    <Box
      ref={boxRef}
      className={styles.popup}
      position='fixed'
      right={{ base: '8px', md: `${DOCK_PX}px` }}
      bottom={{ base: '8px', md: `${DOCK_PX}px` }}
      zIndex={1400}
      w={{ base: 'calc(100vw - 16px)', md: '440px' }}
      minW={`${MIN_W}px`}
      minH={ui.minimised ? 'auto' : `${MIN_H}px`}
      maxW='calc(100vw - 16px)'
      maxH={ui.minimised ? 'auto' : geo.h ? 'calc(100vh - 16px)' : '72vh'}
      resize={ui.minimised ? 'none' : 'both'}
      display='flex'
      flexDirection='column'
      borderRadius='10px'
      boxShadow='xl'
      overflow='hidden'
      style={placed}>
      <Flex
        className={styles.header}
        align='center'
        px='12px'
        py='8px'
        gap='8px'
        title='Drag to move, double-click to dock at the bottom right'
        onPointerDown={startDrag}
        onPointerMove={moveDrag}
        onPointerUp={endDrag}
        onPointerCancel={endDrag}
        onDoubleClick={dock}>
        <HiOutlineChatAlt2 size='18px' />
        <Box flex='1' minW='0'>
          <Text fontWeight='600' fontSize='sm' lineHeight='1.2'>
            Vigie
          </Text>
          <Text fontSize='xs' opacity={0.9} noOfLines={1}>
            {clusterName ? `about the cluster ${clusterName}` : 'your clusters'}
          </Text>
        </Box>
        {!status.available && <TagPill size='sm' colorScheme='orange' text='cannot answer' />}
        {running && ui.minimised && <Spinner size='xs' />}
        <Tooltip label='New conversation' openDelay={400}>
          <IconButton aria-label='New conversation' icon={<HiOutlinePencilAlt />} size='xs' variant='ghost' onClick={() => newConversation(false)} />
        </Tooltip>
        <IconButton
          aria-label={ui.minimised ? 'Open Vigie' : 'Minimise Vigie'}
          icon={<HiMinus />}
          size='xs'
          variant='ghost'
          onClick={() => setUi((u) => ({ ...u, minimised: !u.minimised }))}
        />
        <IconButton aria-label='Close Vigie' icon={<HiX />} size='xs' variant='ghost' onClick={() => setUi({ open: false, minimised: false })} />
      </Flex>
      {!ui.minimised && (
        <>
          <Box flex='1' overflowY='auto' p='10px'>
            {status.external && (
              <Text className={styles.notice} fontSize='xs' mb='8px' p='6px'>
                Your question and the redacted state of {clusterName ? 'the cluster' : 'your clusters'} are sent to {status.writer} (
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
                {clusterName
                  ? 'Ask about the selected cluster: "What does WARN0084 mean?", "Why is my replica in error 1236?", "How do I set the backup retention?"'
                  : 'Ask about your clusters, or anything: "Which of my clusters has errors?", "How do I set the backup retention?", "How do I create a cluster?"'}
              </Text>
            )}
            <VStack align='stretch' spacing='10px'>
              {conversation.map((q, i) => (
                <Box key={q.id} p='8px' borderRadius='6px' borderWidth='1px'>
                  <Flex justify='space-between' gap='6px' mb='4px'>
                    <Text fontSize='sm' fontWeight='600' whiteSpace='pre-wrap'>
                      {q.question}
                    </Text>
                    {q.cluster && q.cluster !== clusterName && <TagPill size='sm' colorScheme='gray' text={q.cluster} />}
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
                    <Answer
                      q={q}
                      onAction={setAction}
                      onOpen={openSetting}
                      onFlow={setFlow}
                      results={results}
                      onReply={i === conversation.length - 1 ? (act) => ask(act.target) : null}
                      settingResults={settingResults}
                      onApplySetting={applySetting}
                      runResults={runResults}
                      onRun={runTool}
                      onFill={(act) => act.run?.fill && ask(act.run.fill)}
                    />
                  )}
                </Box>
              ))}
            </VStack>
            <div ref={endRef} />
          </Box>
          <Box p='10px' borderTopWidth='1px'>
            <Flex gap='8px' align='flex-end'>
              <Textarea
                value={question}
                onChange={(e) => setQuestion(e.target.value)}
                onKeyDown={(e) => {
                  if (e.key === 'Enter' && (e.ctrlKey || e.metaKey)) ask()
                }}
                placeholder={clusterName ? `Ask about ${clusterName} (Ctrl+Enter)` : 'Ask about your clusters (Ctrl+Enter)'}
                size='sm'
                rows={2}
                maxLength={2000}
                isDisabled={!status.available}
              />
              <Button size='sm' colorScheme='blue' onClick={() => ask()} isDisabled={!question.trim() || !!running || !status.available}>
                Ask
              </Button>
            </Flex>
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
              From the documentation of this release and the state of {clusterName ? 'the cluster' : 'your clusters'}, written by {writer}
              {status.variant && !status.external ? ` (${status.variant})` : ''}. It can be wrong: check the sources.
            </Text>
          </Box>
        </>
      )}
      {action && (
        <ConfirmModal isOpen={!!action} closeModal={() => setAction(null)} title={`${action.label}?`} onConfirmClick={runAction} />
      )}
      {flow && (
        <ConfirmModal isOpen={!!flow} closeModal={() => setFlow(null)} title={flowQuestion(flow)} onConfirmClick={runFlow} />
      )}
      {confirmNew && (
        <ConfirmModal
          isOpen={confirmNew}
          closeModal={() => setConfirmNew(false)}
          title='A form is half filled: start a new conversation and drop it?'
          onConfirmClick={() => newConversation(true)}
        />
      )}
    </Box>
  )
}

export default VigiePopup
