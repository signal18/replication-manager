// The fields of the GUI's creation windows (share/assistant/forms.json): the windows read them (their
// labels, their checks, the lists they offer) and Vigie asks the same questions in the chat before it
// opens a window prefilled: one list (T2). Pure functions taking the spec, so that plain Node tests
// run them; the windows import the JSON and pass it.

export function formFields(spec, form) {
  return spec?.forms?.[form]?.fields || []
}

export function formField(spec, form, name) {
  return formFields(spec, form).find((f) => f.name === name) || null
}

// checkField is the window's check of a field, the one Vigie makes too (server/assistant_forms.go):
// required, a port a whole number from 1 to 65535. '' when the value passes, else the field's message.
export function checkField(field, value) {
  if (!field) return ''
  const v = value === undefined || value === null ? '' : String(value).trim()
  if (v === '') return field.required ? field.requiredMessage || `${field.label} is required` : ''
  if (field.kind === 'port') {
    const n = /^\d+$/.test(v) ? Number(v) : NaN
    if (!(n >= 1 && n <= 65535)) return field.requiredMessage || 'Port is required (1-65535)'
  }
  return ''
}

// prefillValues are the values a window opens with: Vigie's prefill, the window's own fields only.
export function prefillValues(spec, form, prefill) {
  const out = {}
  for (const f of formFields(spec, form)) {
    const v = prefill?.[f.name]
    if (v !== undefined && v !== null && v !== '') out[f.name] = String(v)
  }
  return out
}
