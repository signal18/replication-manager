import React, { useState } from 'react'
import { Badge, Box, HStack, Input, Text, VStack } from '@chakra-ui/react'
import TextForm from '../TextForm'
import RMSwitch from '../RMSwitch'
import RMButton from '../RMButton'

// The settings a plugin's manifest declares, one form for every kind of plugin (snapshot,
// replication): a text or a switch per setting, a secret as a write-only field (only whether it
// is set is shown, never its value, and it is never put in a confirmation either). A setting the
// entry does not hold shows the manifest's default; its description is shown under it.
// save(body) sends {settings: {...}} or {unset: [...]} and returns a promise.
function PluginSettingsForm({ name, settings = [], entry, canEdit, save }) {
  const [secret, setSecret] = useState({})
  const [message, setMessage] = useState(null)
  const held = entry?.settings || {}
  const secretsSet = entry?.secretsSet || []
  const valueOf = (st) => (held[st.name] !== undefined ? held[st.name] : st.default)
  const isOn = (st) => { const v = valueOf(st); return v === true || v === 'true' }

  const send = (body) =>
    save(body)
      .then(() => setMessage({ ok: true, text: 'Saved' }))
      .catch((err) => setMessage({ ok: false, text: String(err?.response?.data || err?.message || 'Refused') }))

  return (
    <VStack align='stretch' spacing={2}>
      {settings.length === 0 && <Text fontSize='sm'>This plugin declares no setting.</Text>}
      {settings.map((st) => (
        <VStack key={st.name} align='stretch' spacing={1}>
          <HStack align='center' spacing={3}>
            <Text fontSize='sm' minW='160px'>{st.name}</Text>
            {st.type === 'secret' ? (
              <HStack>
                <Badge colorScheme={secretsSet.includes(st.name) ? 'green' : 'gray'}>{secretsSet.includes(st.name) ? 'set' : 'not set'}</Badge>
                <Input size='sm' type='password' autoComplete='new-password' isDisabled={!canEdit} placeholder='new value'
                  value={secret[st.name] || ''} onChange={(e) => setSecret({ ...secret, [st.name]: e.target.value })} />
                <RMButton size='sm' isDisabled={!canEdit || !secret[st.name]}
                  onClick={() => { send({ settings: { [st.name]: secret[st.name] } }); setSecret({ ...secret, [st.name]: '' }) }}>Save</RMButton>
                {secretsSet.includes(st.name) && (
                  <RMButton size='sm' isDisabled={!canEdit} onClick={() => send({ unset: [st.name] })}>Remove</RMButton>
                )}
              </HStack>
            ) : st.type === 'bool' ? (
              <RMSwitch isChecked={isOn(st)} isDisabled={!canEdit}
                confirmTitle={`Confirm ${name} ${st.name} ${isOn(st) ? 'off' : 'on'}?`}
                onChange={() => send({ settings: { [st.name]: String(!isOn(st)) } })} />
            ) : (
              <Box flex='1'>
                <TextForm value={valueOf(st) !== undefined ? String(valueOf(st)) : ''} isDisabled={!canEdit} maxLength={1024}
                  confirmTitle={`Confirm ${name} ${st.name} to `}
                  onSave={(value) => send(value === '' ? { unset: [st.name] } : { settings: { [st.name]: value } })} />
              </Box>
            )}
            {held[st.name] === undefined && st.type !== 'secret' && st.default !== undefined && <Badge>default</Badge>}
          </HStack>
          {st.description && <Text fontSize='xs' opacity={0.8}>{st.description}</Text>}
        </VStack>
      ))}
      {message && <Text fontSize='sm' color={message.ok ? 'green.400' : 'red.400'}>{message.text}</Text>}
    </VStack>
  )
}

export default PluginSettingsForm
