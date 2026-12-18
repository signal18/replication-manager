import React from 'react'
import { Box, Button, Code, Flex, HStack, Link, Text, VStack, Wrap, WrapItem } from '@chakra-ui/react'
import { HiExternalLink, HiOutlineArrowRight } from 'react-icons/hi'
import TagPill from '../TagPill'

// The parts of a Vigie answer (server/api_assistant.go, ASSISTANT_PLUGIN.md), shown by the popup
// (VigiePopup): the phase of a question, the states the program quotes verbatim, the answer as text
// (never HTML), its actions (an API call the user may make, after a confirmation; a setting the
// context cites, opened where the GUI shows it; a GUI flow the program offers, such as the New
// cluster window), what the program adds for this user (its notes), the Sources as links, who wrote
// it and how long it took.

export const phaseText = (q) => {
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

const isURL = (s) => typeof s === 'string' && s.startsWith('https://')

export function SourceList({ sources }) {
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

export function StateNotes({ states, clusterLabel }) {
  if (!Array.isArray(states) || states.length === 0) return null
  return (
    <VStack align='stretch' spacing='6px' mb='8px'>
      {states.map((s) => (
        <Box key={s.code} p='8px' borderRadius='6px' borderWidth='1px' borderColor={s.severity === 'ERROR' ? 'red.300' : 'orange.300'}>
          <HStack spacing='6px' mb='2px'>
            <TagPill size='sm' colorScheme={s.severity === 'ERROR' ? 'red' : s.severity === 'WARNING' ? 'orange' : 'blue'} text={s.code} />
            <Text as='span' fontSize='xs'>
              {s.severity}
              {s.open ? `, open on ${clusterLabel || 'this cluster'}` : ''}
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

// where the GUI shows a setting: its tabs, then the frame that holds it
export const locationText = (l) => {
  if (!l) return ''
  const tabs = l.page === 'global-setup' ? ['Global settings', ...(l.tabs || []).slice(1)] : l.tabs || []
  return [...tabs, ...(l.frame && !tabs.includes(l.frame) ? [l.frame] : [])].join(' › ')
}

// SettingCard is a setting change the program prepared: the setting, its scope, its current and new
// values, its help line. Nothing changes until Apply, made through the settings page's own API call
// as the user; then its result, and Undo, which sets the previous value back the same way.
export function SettingCard({ act, result, onApply, onUndo }) {
  const c = act.setting || {}
  return (
    <Box borderWidth='1px' borderRadius='6px' p='8px'>
      <Text fontSize='sm'>
        <Code fontSize='xs'>{c.key}</Code> {c.scope === 'instance' ? 'on the instance' : `on ${c.cluster}`}
      </Text>
      <Text fontSize='sm'>
        Now <Code fontSize='xs'>{c.current === '' ? '(empty)' : c.current}</Code>, new <Code fontSize='xs'>{c.new === '' ? '(empty)' : c.new}</Code>
      </Text>
      {c.help && (
        <Text fontSize='xs' opacity={0.8}>
          {c.help}
        </Text>
      )}
      <Flex align='center' gap='8px' mt='6px' wrap='wrap'>
        {!result && (
          <Button size='xs' colorScheme='blue' onClick={() => onApply(act)}>
            Apply
          </Button>
        )}
        {result && (
          <Text fontSize='xs' color={result.ok ? 'green.600' : 'red.500'}>
            {result.text}
          </Text>
        )}
        {result?.ok && result.done && !result.undone && (
          <Button size='xs' variant='outline' onClick={() => onUndo(act)}>
            Undo
          </Button>
        )}
      </Flex>
    </Box>
  )
}

// the actions of an answer: a call runs after a confirmation, as the user (the API checks the
// user's rights again), its result shown; a setting opens where the GUI shows it; a choice the program
// offers while it asks a question sends it as the user's answer (the last answer's only: onReply is
// null on the older ones, whose choices stay shown, disabled); a setting change is a card
export function ActionList({ actions, unknown, results, onCall, onOpen, onFlow, onReply, settingResults, onApplySetting, onUndoSetting }) {
  if (!Array.isArray(actions) || actions.length === 0) return null
  const choices = actions.filter((a) => a.kind === 'reply')
  const cards = actions.filter((a) => a.kind === 'setting')
  const others = actions.filter((a) => a.kind !== 'reply' && a.kind !== 'setting')
  if (others.length === 0) {
    return (
      <Box mt='8px'>
        <VStack align='stretch' spacing='6px'>
          {cards.map((act) => (
            <SettingCard key={act.name} act={act} result={settingResults?.[act.name]} onApply={onApplySetting} onUndo={onUndoSetting} />
          ))}
        </VStack>
        {choices.length > 0 && (
          <Wrap spacing='4px' mt='6px'>
            {choices.map((act, i) => (
              <WrapItem key={`${act.target}-${i}`}>
                <Button
                  size='xs'
                  variant={act.target === 'cancel' ? 'ghost' : 'outline'}
                  colorScheme='blue'
                  isDisabled={!onReply}
                  onClick={() => onReply?.(act)}
                >
                  {act.label}
                </Button>
              </WrapItem>
            ))}
          </Wrap>
        )}
      </Box>
    )
  }
  actions = others
  return (
    <Box mt='8px'>
      <Text fontSize='xs' fontWeight='600' textTransform='uppercase' letterSpacing='0.04em' opacity={0.7}>
        {unknown ? 'Settings the documentation names' : 'Action'}
      </Text>
      <VStack align='stretch' spacing='6px' mt='4px'>
        {actions.map((act, i) =>
          act.kind === 'open' ? (
            <Flex key={`${act.target}-${i}`} align='center' gap='8px'>
              <Button size='xs' colorScheme='blue' variant='outline' rightIcon={<HiOutlineArrowRight />} onClick={() => onOpen(act)}>
                Open
              </Button>
              <Box minW='0'>
                <Text fontSize='sm' lineHeight='1.3'>
                  {act.label} <Code fontSize='xs'>{act.target}</Code>
                </Text>
                <Text fontSize='xs' opacity={0.75} noOfLines={2}>
                  {locationText(act.open)}
                </Text>
              </Box>
            </Flex>
          ) : act.kind === 'flow' ? (
            <Flex key={`${act.name}-${i}`} align='center' gap='8px'>
              <Button size='xs' colorScheme='blue' onClick={() => onFlow(act)}>
                {act.label}
              </Button>
            </Flex>
          ) : (
            <Flex key={`${act.path}-${i}`} align='center' gap='8px' wrap='wrap'>
              <Button size='xs' colorScheme='blue' onClick={() => onCall(act)}>
                {act.label}
              </Button>
              {results?.[act.path] && (
                <Text fontSize='xs' color={results[act.path].ok ? 'green.600' : 'red.500'}>
                  {results[act.path].text}
                </Text>
              )}
            </Flex>
          )
        )}
      </VStack>
    </Box>
  )
}

// what the program says to this user whatever the model wrote (no credit left, and where to add it)
export function Notes({ notes }) {
  if (!Array.isArray(notes) || notes.length === 0) return null
  return (
    <VStack align='stretch' spacing='4px' mt='8px'>
      {notes.map((n) => (
        <Text key={n} fontSize='sm' p='6px' borderRadius='4px' borderWidth='1px' borderColor='orange.300'>
          {n}
        </Text>
      ))}
    </VStack>
  )
}

export function Answer({ q, onAction, onOpen, onFlow, results, onReply, settingResults, onApplySetting, onUndoSetting }) {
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
      <StateNotes states={a.states} clusterLabel={q.cluster} />
      <Text fontSize='sm' whiteSpace='pre-wrap' fontStyle={a.gated ? 'italic' : 'normal'}>
        {a.text}
      </Text>
      <Notes notes={a.notes} />
      <ActionList
        actions={a.actions}
        unknown={/^I don't know/.test(a.text || '')}
        results={results}
        onCall={onAction}
        onOpen={(act) => onOpen(q, act)}
        onFlow={onFlow}
        onReply={onReply}
        settingResults={settingResults?.[q.id]}
        onApplySetting={(act) => onApplySetting(q, act, false)}
        onUndoSetting={(act) => onApplySetting(q, act, true)}
      />
      <SourceList sources={a.sources} />
      <Text fontSize='xs' opacity={0.7} mt='6px'>
        {a.gated
          ? 'Answered by the program: the documentation does not cover this question.'
          : a.writer === 'program'
            ? 'Answered by the program'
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
