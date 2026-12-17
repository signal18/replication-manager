// The partner's identity provider button of the login page, shown or hidden.
// Run with: node src/utility/__tests__/cloud18PartnerLogin.test.js

import assert from 'node:assert/strict'
import { cloud18PartnerLoginLabel, cloud18PartnerLoginStart } from '../cloud18PartnerLogin.js'

// hidden: no status, Sign in with Cloud18 not offered, no label
assert.equal(cloud18PartnerLoginLabel(undefined), null)
assert.equal(cloud18PartnerLoginLabel({}), null)
assert.equal(cloud18PartnerLoginLabel({ enabled: false, idpLabel: 'Sign up with Partner' }), null)
assert.equal(cloud18PartnerLoginLabel({ enabled: true }), null)
assert.equal(cloud18PartnerLoginLabel({ enabled: true, idpLabel: '  ' }), null)
assert.equal(cloud18PartnerLoginLabel({ enabled: true, idpLabel: 42 }), null)
// shown with the instance's text
assert.equal(cloud18PartnerLoginLabel({ enabled: true, idpLabel: 'Sign up with Partner' }), 'Sign up with Partner')
assert.equal(cloud18PartnerLoginLabel({ enabled: true, cloud18Only: true, idpLabel: ' Sign up with Partner ' }), 'Sign up with Partner')
// the button's flow: the server puts the alias, never the page
assert.equal(cloud18PartnerLoginStart, '/api/auth/cloud18/start?idp=1')

console.log('cloud18PartnerLogin: all tests passed')
