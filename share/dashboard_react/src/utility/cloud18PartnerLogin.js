// The partner's identity provider button of the login page (cloud18-login-idp): its text when
// the instance offers Sign in with Cloud18 and has a partner identity provider, null otherwise.
// The server decides (GET /api/auth/cloud18 answers idpLabel only then); the page shows the button
// only with that text, and the button's flow is /api/auth/cloud18/start?idp=1.

export const cloud18PartnerLoginStart = '/api/auth/cloud18/start?idp=1'

export function cloud18PartnerLoginLabel(status) {
  if (!status || status.enabled !== true) return null
  const label = typeof status.idpLabel === 'string' ? status.idpLabel.trim() : ''
  return label === '' ? null : label
}
