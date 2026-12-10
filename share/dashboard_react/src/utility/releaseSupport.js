// The release support of a running version (releases.Support, from the release table and the image
// list the databases' LTS score and rolling upgrades use): one line of text, '' when unknown.
export const supportText = (s) => {
  if (!s) return ''
  const parts = [s.lts ? `${s.line} LTS` : s.hasLts ? `${s.line} not LTS` : `${s.line}, no LTS policy`]
  if (s.endOfSupport) parts.push(`supported until ${s.endOfSupport}`)
  if (s.latestOfLine) parts.push(`newest of the line ${s.latestOfLine}`)
  if (s.nextLts) parts.push(`next LTS ${s.nextLts}`)
  return parts.join(', ')
}

// supportColor: green on an LTS line, orange off it, gray without a policy; red past its end of support
export const supportColor = (s) => {
  if (!s) return 'gray'
  if (s.endOfSupport && s.endOfSupport < new Date().toISOString().slice(0, 10)) return 'red'
  return s.lts ? 'green' : s.hasLts ? 'orange' : 'gray'
}
