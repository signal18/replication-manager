// The chat's conversation, the parts that need no React (plain Node tests run them).

// formInProgress: the last answer asks a question of a creation window (it offers Cancel): a new
// conversation then asks for a confirmation, a form being half filled.
export function formInProgress(conversation) {
  const last = Array.isArray(conversation) && conversation.length > 0 ? conversation[conversation.length - 1] : null
  return !!last?.answer?.actions?.some((a) => a.kind === 'reply' && a.target === 'cancel')
}
