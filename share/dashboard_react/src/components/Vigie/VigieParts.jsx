import React from 'react'
import { Box, Button, Flex, HStack, Link, Text, VStack } from '@chakra-ui/react'
import { HiExternalLink } from 'react-icons/hi'
import TagPill from '../TagPill'

// The parts of a Vigie answer (server/api_assistant.go, ASSISTANT_PLUGIN.md), shown by the popup
// (VigiePopup): the phase of a question, the states the program quotes verbatim, the answer as text
// (never HTML), the Sources as links, who wrote it and how long it took.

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

export function Answer({ q, onAction }) {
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
