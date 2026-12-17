import React, { useCallback, useEffect, useRef, useState } from 'react'
import { Box, Button, Flex, HStack, Link, Progress, Spinner, Text, Textarea, VStack } from '@chakra-ui/react'
import { useSelector } from 'react-redux'
import { HiExternalLink } from 'react-icons/hi'
import AccordionComponent from '../../../../components/AccordionComponent'
import TagPill from '../../../../components/TagPill'
import ConfirmModal from '../../../../components/Modals/ConfirmModal'
import { localApi } from '../../../../services/apiHelper'

// Vigie, the assistant (server/api_assistant.go, ASSISTANT_PLUGIN.md): asks a question about this
// cluster and shows the answer the plugin wrote from the release's documentation and the cluster's
// own state. The panel shows only when the instance has Vigie's plugin and the switch is on; when it
// cannot answer, it says why, in the words of the state the instance holds (GWARN034). Everything is
// rendered as text, never HTML. An action an answer proposes is a button calling the existing
// endpoint with the user's own session, after a confirmation: Vigie never runs anything itself.

const POLL_MS = 1000
const STATUS_MS = 15000
const MAX_HISTORY = 4

const phaseText = (q) => {
  switch (q?.phase) {
    case 'queued':
      return q.position > 1 ? `waiting, ${q.position - 1} question(s) before yours` : 'waiting for its turn'
    case 'starting':
      return q.detail ? `starting: ${q.detail}` : 'starting'
    case 'retrieval':
      return 'choosing the context in the documentation'
    case 'prefill':
      return 'reading the context'
    case 'decode':
      return q.tokens ? `writing (${q.tokens} tokens)` : 'writing'
    default:
      return ''
  }
}

const mb = (b) => `${Math.round((b || 0) / 1048576)} MB`
const isURL = (s) => typeof s === 'string' && s.startsWith('https://')

function SourceList({ sources }) {
  if (!Array.isArray(sources) || sources.length === 0) return null
  return (
    <Flex wrap='wrap' gap='6px' align='center' mt='8px'>
      <Text as='span' fontSize='sm' fontWeight='600'>
        Sources:
      </Text>
      {sources.map((s) =>
        isURL(s.ref) ? (
          <Link key={s.ref} href={s.ref} isExternal rel='noreferrer noopener' fontSize='sm' title={s.title}>
            {s.title || s.ref} <HiExternalLink style={{ display: 'inline' }} />
          </Link>
        ) : (
          <TagPill key={s.ref} size='sm' colorScheme='purple' text={s.ref} />
        )
      )}
    </Flex>
  )
}

function StateNotes({ states }) {
  if (!Array.isArray(states) || states.length === 0) return null
  return (
    <VStack align='stretch' spacing='6px' mb='8px'>
      {states.map((s) => (
        <Box key={s.code} p='8px' borderRadius='6px' borderWidth='1px' borderColor={s.severity === 'ERROR' ? 'red.300' : 'orange.300'}>
          <HStack spacing='6px' mb='2px'>
            <TagPill size='sm' colorScheme={s.severity === 'ERROR' ? 'red' : s.severity === 'WARNING' ? 'orange' : 'blue'} text={s.code} />
            <Text as='span' fontSize='xs'>
              {s.severity}
              {s.open ? ', open on this cluster' : ''}
            </Text>
          </HStack>
          <Text fontSize='sm' whiteSpace='pre-wrap'>
            {s.message}
          </Text>
          {s.cause && (
            <Text fontSize='xs' opacity={0.8} mt='2px'>
              Raised by the code: {s.cause}
            </Text>
          )}
        </Box>
      ))}
    </VStack>
  )
}

function Answer({ q, onAction }) {
  const a = q.answer
  if (q.error && !a?.text) {
    return (
      <Text fontSize='sm' color='red.500'>
        {q.error}
      </Text>
    )
  }
  if (!a) return null
  return (
    <Box>
      <StateNotes states={a.states} />
      <Text fontSize='sm' whiteSpace='pre-wrap' fontStyle={a.gated ? 'italic' : 'normal'}>
        {a.text}
      </Text>
      {a.action && (
        <Button size='sm' mt='8px' colorScheme='blue' onClick={() => onAction(a.action)}>
          {a.action.label}
        </Button>
      )}
      <SourceList sources={a.sources} />
      <Text fontSize='xs' opacity={0.7} mt='6px'>
        {a.gated
          ? 'Answered by the program: the documentation does not cover this question.'
          : `Written by ${a.writer === 'local' || !a.writer ? 'the local model' : a.writer}`}
        {a.stats?.totalMillis ? `, ${(a.stats.totalMillis / 1000).toFixed(1)} s` : ''}
        {a.stats?.promptTokens ? `, ${a.stats.promptTokens} prompt tokens` : ''}
      </Text>
      {a.fallback && (
        <Text fontSize='xs' color='orange.500'>
          {a.fallback}
        </Text>
      )}
    </Box>
  )
}

function VigiePanel({ selectedCluster }) {
  const baseURL = useSelector((state) => state?.auth?.baseURL)
  const clusterName = selectedCluster?.name
  const [status, setStatus] = useState(null)
  const [question, setQuestion] = useState('')
  const [history, setHistory] = useState([]) // the questions of this page, newest first
  const [error, setError] = useState('')
  const [action, setAction] = useState(null)
  const pollRef = useRef(null)

  const loadStatus = useCallback(() => {
    localApi
      .get('assistant/status')
      .then(({ data, status: code }) => code === 200 && setStatus(data))
      .catch(() => {})
  }, [])

  // the status now and every STATUS_MS (the first verification of a model, a delivery, the memory)
  useEffect(() => {
    if (baseURL) return
    loadStatus()
    const t = setInterval(loadStatus, STATUS_MS)
    return () => clearInterval(t)
  }, [baseURL, loadStatus])

  useEffect(() => () => pollRef.current && clearTimeout(pollRef.current), [])
  useEffect(() => setHistory([]), [clusterName])

  const running = history.find((q) => q.phase !== 'done')

  const poll = useCallback(
    (id) => {
      localApi
        .get(`clusters/${clusterName}/assistant/requests/${id}`)
        .then(({ data, status: code }) => {
          if (code !== 200 || !data) return
          setHistory((h) => h.map((q) => (q.id === id ? data : q)))
          if (data.phase !== 'done') pollRef.current = setTimeout(() => poll(id), POLL_MS)
          else loadStatus()
        })
        .catch(() => {
          pollRef.current = setTimeout(() => poll(id), POLL_MS * 3)
        })
    },
    [clusterName, loadStatus]
  )

  const ask = () => {
    const text = question.trim()
    if (!text || running) return
    setError('')
    localApi
      .post(`clusters/${clusterName}/assistant/actions/ask`, { question: text })
      .then(({ data, status: code }) => {
        if (code === 202 && data?.id) {
          setHistory((h) => [data, ...h].slice(0, MAX_HISTORY))
          setQuestion('')
          poll(data.id)
        } else {
          setError(typeof data === 'string' ? data : code === 429 ? 'Vigie is busy: ask again in a moment' : `Refused (${code})`)
        }
      })
      .catch((e) => setError(String(e?.message || e)))
  }

  const cancel = (id) => {
    localApi.post(`clusters/${clusterName}/assistant/requests/${id}/actions/cancel`).catch(() => {})
  }

  const runAction = () => {
    if (!action) return
    // the existing endpoint, with the user's own session and its ACL
    localApi.post(action.path.replace(/^\/api\//, '')).catch(() => {})
    setAction(null)
  }

  // Vigie is shown on an instance that has its plugin, with the switch on: nothing otherwise
  if (baseURL || !status || !status.installed || !status.enabled || !clusterName) return null

  const verifying = status.verifying && status.verifyingBytes > 0
  const providerName = status.external ? status.writer : 'the local model'
  return (
    <AccordionComponent
      heading={
        <HStack spacing='2'>
          <Text as='span'>Vigie</Text>
          <Text as='span' fontSize='xs' opacity={0.7}>
            the assistant
          </Text>
          {!status.available && <TagPill size='sm' colorScheme='orange' text='cannot answer' />}
        </HStack>
      }
      body={
        <Box p='12px'>
          {status.external && (
            <Text fontSize='xs' mb='8px' p='6px' borderRadius='4px' bg='orange.50' color='orange.800'>
              Your question and the redacted state of this cluster are sent to {status.writer} (
              {status.endpoint || `the public API of ${status.writer}`}
              ). No password or key is ever sent.
            </Text>
          )}
          {!status.available && status.reason && (
            <Box mb='8px' p='8px' borderRadius='4px' borderWidth='1px' borderColor='orange.300'>
              <Text fontSize='sm'>{status.reason}</Text>
              {verifying && (
                <Box mt='6px'>
                  <Text fontSize='xs'>
                    Verifying {status.verifying}: {mb(status.verifiedBytes)} of {mb(status.verifyingBytes)}
                  </Text>
                  <Progress size='xs' value={(100 * status.verifiedBytes) / status.verifyingBytes} />
                </Box>
              )}
            </Box>
          )}
          {status.available !== false || !status.reason ? (
            <Flex gap='8px' align='flex-start' direction={{ base: 'column', md: 'row' }}>
              <Textarea
                value={question}
                onChange={(e) => setQuestion(e.target.value)}
                onKeyDown={(e) => {
                  if (e.key === 'Enter' && (e.ctrlKey || e.metaKey)) ask()
                }}
                placeholder='Ask about this cluster: "What does WARN0084 mean?", "Why is my replica in error 1236?", "How do I set the backup retention?"'
                size='sm'
                rows={2}
                maxLength={2000}
              />
              <Button size='sm' colorScheme='blue' onClick={ask} isDisabled={!question.trim() || !!running}>
                Ask
              </Button>
            </Flex>
          ) : null}
          {error && (
            <Text fontSize='sm' color='red.500' mt='6px'>
              {error}
            </Text>
          )}
          <VStack align='stretch' spacing='12px' mt='12px'>
            {history.map((q) => (
              <Box key={q.id} p='10px' borderRadius='6px' borderWidth='1px'>
                <Text fontSize='sm' fontWeight='600' mb='6px' whiteSpace='pre-wrap'>
                  {q.question}
                </Text>
                {q.phase !== 'done' ? (
                  <HStack spacing='8px'>
                    <Spinner size='xs' />
                    <Text fontSize='sm'>{phaseText(q)}</Text>
                    <Button size='xs' variant='outline' onClick={() => cancel(q.id)}>
                      Cancel
                    </Button>
                  </HStack>
                ) : (
                  <Answer q={q} onAction={setAction} />
                )}
              </Box>
            ))}
          </VStack>
          <Text fontSize='xs' opacity={0.6} mt='10px'>
            Vigie answers from the documentation of this release and the state of this cluster, written by {providerName}
            {status.variant && !status.external ? ` (${status.variant})` : ''}. It can be wrong: check the sources.
          </Text>
          {action && (
            <ConfirmModal
              isOpen={!!action}
              closeModal={() => setAction(null)}
              title={`${action.label}?`}
              onConfirmClick={runAction}
            />
          )}
        </Box>
      }
    />
  )
}

export default VigiePanel
