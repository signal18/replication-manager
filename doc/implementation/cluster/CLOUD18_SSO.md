# Sign in with Cloud18 on registered public repmans (#2185)

## Why

Each repman address is its own site: a person signed in on one repman typed the password again on the
next. Registered repmans with a public https address now let the Cloud18 realm (Keycloak) sign the
person in, in the browser: the first one shows the realm's login page, every other one comes back at
once thanks to the realm's session. **No repman talks to another** for this: only the browser, the repman and the realm.

## Where (`config.Cloud18SSO`)

Any repman registered to Cloud18 with a public address, whatever its plan: `cloud18` on with a
registered user (`cloud18-gitlab-user`), `api-public-url` a public https address (not the loopback
default, not a private address), a realm (`cloud18-identity-url`), and `cloud18-sso-login` on. It is **off by default**: the browser sign-in sends the realm this repman's callback address, and no repman is declared in the realm unless it registers its own address. Turn it on only on a repman whose `<api-public-url>/api/auth/cloud18/callback` the realm client accepts; elsewhere the Sign in form checks Cloud18 server-side and needs no address.
A repman without a public address keeps the Sign in form, which checks the Cloud18 account since #2182.
`GET /api/auth/cloud18` tells the login page (`{"enabled": …}`).

## What the person sees (`share/dashboard_react/src/Pages/Login`)

Three buttons on a repman in scope; any other repman (not registered, or without a public address) shows
only Sign in:
1. **Sign in**: name and password on repman's page, as before (an internal API user first, then the
   Cloud18 password checked by repman, #2182). Signs the person in on this repman only: a password typed
   in a repman form gives the browser no Cloud18 session other sites could reuse.
2. **Sign in with Cloud18** (below an "or", without the fields above): the browser goes to the realm's
   page and signs in there, the email prefilled when one is typed above (`login_hint`, emails only, never
   a password: the realm's page only takes a password typed on it); the realm session it leaves lets
   every other repman in scope in without a page.
3. **Sign up with Cloud18**: the realm's own sign-up form (`/registrations`).

On opening the login page of a repman in scope, a silent check at the realm (`prompt=none`, once per
tab): a browser already signed in at Cloud18 is straight in with its identity; otherwise the realm answers
`login_required` and the page shows its three buttons. **Logout** ends the session here and, for a
session that came from the realm, the realm session too (every repman forgets the person): the way back
to an internal API user.

The copy on write of `APIUsers` (`setAPIUser`, `deleteAPIUser`, `LoadAPIUsers` under `apiUsersMu`, grant
and role maps copied before a change) keeps the login routes, which read it without a lock, from ever
meeting a map being written, which would stop the process.

## Flow (`server/api_auth_cloud18.go`)

1. **Start** `GET /api/auth/cloud18/start` (`silent=1`, `signup=1`): a random `state`, a PKCE verifier and a nonce kept here
   (5 min); the nonce also goes to the browser in the cookie `repman_cloud18_sso` (HttpOnly, Secure,
   SameSite=Lax, path `/api/auth/cloud18`), which ties the sign-in to this browser (login CSRF: someone
   else's callback URL opened in another browser finds no matching cookie). The browser is redirected to
   the realm's authorization of the client `replication-manager-login`, redirect
   `<api-public-url>/api/auth/cloud18/callback`.
2. The realm shows its login page, or answers at once when the person already has a realm session.
3. **Callback** `GET /api/auth/cloud18/callback`: the `state` must be one this repman started, used
   once, and the browser's cookie must carry its nonce; a silent check the realm answers with
   `login_required` (or another "needs the person") goes back to `/login?cloud18_silent=none`, not a
   failure; any other realm error goes back to the login page with a reason; the code is traded with the verifier; the realm
   token is verified as any realm token (#2182: keys, issuer, expiry, audience `replication-manager-api`,
   verified email); the SSO session of the email is issued (same shape and rights as an SSO login, the
   realm token and its refresh token encrypted in it). **No token in any address**: the browser goes to
   `/login?cloud18=<one-time code>` (60 s, bounded).
4. **Session** `POST /api/auth/cloud18/session {code}`: the dashboard trades the code for the session,
   once; it keeps `login_method = cloud18`.
5. **Logout** (#2292): for a Cloud18 session, the dashboard first calls `POST /api/auth/cloud18/logout`
   with the session's bearer: repman ends the realm session server to server with the refresh token the
   session carries (`cloud18` claim; the newest one kept for that login when the realm rotates them),
   `POST <issuer>/protocol/openid-connect/logout` with `client_id` + `refresh_token`, and drops its kept
   realm token of that login (no other instance gets one any more) once the realm session is gone (ended,
   or the realm no longer knows the refresh token): after a network error or a 5xx the entry stays, with
   its newest refresh token. An expired session is accepted (signature checked, expiry not: a tab left
   open past the session's end still ends its realm session; the session can do nothing else there).
   It answers `{url, ended}`. The
   dashboard then drops its sessions as before and goes to `url`, the realm's logout (`client_id`,
   `post_logout_redirect_uri = <api-public-url>/login`): with no session left there, the realm sends the
   browser straight back to `/login`, every such repman asks again.
   Why server side: repman keeps no id token, and without an `id_token_hint` the realm's logout stops on
   "Do you want to log out?"; a person who left that page kept the realm session, and a Cloud18-only
   `/login` signed them in again at once (Logout seemed to do nothing). The POST never fails the logout:
   without a bearer, with a session that has no refresh token (one made from a realm token alone), or
   when the realm refuses, it answers the same address and the realm asks, as before (a warning names
   the user and the realm's reason). `GET /api/auth/cloud18/logout` stays the dashboard's fallback.
   Not ended by a logout: the repman session token itself (valid until it expires), and the identity
   provider's own session behind the realm (Google, GitLab), so a new sign-in with it asks no password.

Refusals (unknown or reused state, another browser, realm error, refused token, unknown/used/expired
code) go to the security log (`api_auth_failure`, user `cloud18-sso`, with the detail) and back to the
login page with one fixed reason (`expired`, `refused`, `token`, `busy`, `failed`); the login page shows
its own text for each, never text from the address.

Bounds (F4): at most 1024 sign-ins in progress, a new start is then refused (`busy`) rather than dropping
the ones in progress; at most 1024 one-time codes, the oldest goes; ended entries are dropped. Someone
calling `/start` in a loop can keep the store full, refusing Sign in with Cloud18 to everyone for that
time (the Sign in form is not affected); there is no per-address limit in repman to reuse. The refusals
share the security-log bound of the realm-token refusals (30 lines a minute, text cleaned and capped).

The former GitLab OAuth callback (`/api/auth/callback`), unused by the dashboard, is removed with its
access token and its daily refresh of the instance's GitLab token (it ran only after a login through
that callback since the last start). Checked 2026-10-26: one fleet instance had a GitLab OAuth
application set (`api-oauth-client-id`), and GitLab's retained logs show no login through it.

## Realm setup

The client `replication-manager-login` lists, for each such repman, the redirect URI
`https://<public address>/api/auth/cloud18/callback` and the post-logout redirect URI
`https://<public address>/login`. Signal18 adds them when the repman is registered.

## A partner's identity provider (`cloud18-login-idp`, `cloud18-login-idp-label`)

### Why

A partner's customers already have an account with the partner (its own SSO). They should not create a
Cloud18 account by hand: on the partner's repman, one more login page button sends the browser through
the Cloud18 realm straight to the partner's identity provider (Keycloak identity brokering), the customer
signs in there, and the realm creates the Cloud18 account at the first login, with no form. GitLab then
creates the git account at its first login (the realm is its sign-in), and the back office fills the
realm user's `gitlab_id`, as for any Cloud18 account. Nothing else in repman changes: the token that
comes back is a realm token like any other, verified the same way (#2182).

### Settings

Two `scope:"server"` keys (the instance's, global settings, `SaveDynamic`, immutable only when set in
`/etc`):
- `cloud18-login-idp`: the alias of the partner's identity provider in realm `cloud18`. Empty (default):
  no button, the login page as before. Letters, digits, dot, underscore, hyphen, 255 at most
  (`config.ValidCloud18LoginIdp`): the global settings API refuses anything else, and a value that came
  another way (the pull) is checked at each use (`Cloud18LoginIdpAlias`: an invalid one is no alias).
- `cloud18-login-idp-label`: the button's text, 64 characters at most; empty: "Sign in with your
  organization account".

The back office can deliver both per instance in the instance's pull repository `cloud18.toml`: that file
is merged into the configuration after each pull (`CheckCloud18Config` → `Config.ReadCloud18Config`),
any key of it, as `cloud18-subscription-*` are (`TestCloud18LoginIdpFromPullConfig`).

### Flow

- `GET /api/auth/cloud18` answers `idpLabel` (the button text) when Sign in with Cloud18 is offered and
  the alias is valid; nothing otherwise. The login page shows the button only then
  (`utility/cloud18PartnerLogin.js`), above Sign in with Cloud18, on the usual page and on the Cloud18-only
  one. On a Cloud18-only instance with the button, the page no longer goes straight to the realm's
  sign-in: it runs the silent check (an open realm session still comes straight back) and then shows the
  partner button beside Sign in with Cloud18.
- `GET /api/auth/cloud18/start?idp=1`: the same start (state, PKCE, cookie), and the authorization request
  carries `kc_idp_hint=<cloud18-login-idp>`. The alias is the instance's, never one from the address; with
  no valid alias the start is the realm's own sign-in. `silent=1` and `signup=1` never carry it; Sign in
  with Cloud18 and the silent check are unchanged.
- The realm skips its own page and redirects to the partner's provider; back from it, the realm runs the
  identity provider's first login flow (first time) and answers the callback with a code, as for any
  sign-in.

### Realm configuration (Keycloak, by Signal18; not repman code)

What the partner gives:
- OpenID Connect: the issuer (or its discovery document `/.well-known/openid-configuration`), a client id
  and a client secret of a confidential client created for Cloud18, scopes `openid email profile`; its
  tokens must carry `email` and `email_verified`.
- or SAML 2.0: its IdP metadata (URL or XML), NameID in the email format or an email attribute, and the
  first and last name attributes.

What we give the partner (`<realm>` = `https://identity.cloud18.io/realms/cloud18`, `<alias>` the alias
chosen for it):
- OpenID Connect: the redirect URI `<realm>/broker/<alias>/endpoint`.
- SAML: our SP metadata `<realm>/broker/<alias>/endpoint/descriptor` (entity id and ACS
  `<realm>/broker/<alias>/endpoint`).

In realm `cloud18`:
1. Identity provider (OpenID Connect v1.0 or SAML v2.0) with that alias; client authentication "client
   secret sent as post" (OIDC), PKCE on when the partner supports it; **Hide on login page** on (the realm
   is shared by every partner: a partner's provider is reached through its own repman's button only);
   **Trust email** on only when the partner confirms its provider verifies emails (repman refuses a realm
   token without a verified email; with Trust email off the customer gets the realm's verify-email step
   once); sync mode `import`.
2. First login flow: a copy of `first broker login` named `first broker login partner`, bound to that
   provider, with **Review Profile** set to `off` (no form when the provider gives email, first and last
   name) and **no automatic linking by email**: keep "Confirm link existing account" and "Verify existing
   account by re-authentication" (an existing Cloud18 account with the same email is linked only after
   its owner proves it), never the "Automatically set existing user" authenticator. Brokered accounts do
   not go through `registration-cloud18`, so they are active at once (the partner's provider is trusted).
3. Mappers: OIDC: attribute importer `email` → `email`, `given_name` → `firstName`, `family_name` →
   `lastName`, username template `${CLAIM.email}`; SAML: the same from the email / first name / last name
   attributes.
4. Nothing on the client `replication-manager-login`: the partner's repman callback is already listed.

Then set `cloud18-login-idp` (the alias) and `cloud18-login-idp-label` on the partner's repman (global
settings, or the back office's `cloud18.toml`).

### Tests

`server/api_auth_cloud18_idp_test.go`: the start URL with and without an alias (`kc_idp_hint` for
`idp=1` only, never for Sign in, silent, sign-up, never from the address, never an invalid alias); the
alias charset; `idpLabel` of the status (no alias, generic text, label, invalid alias, Sign in with
Cloud18 off); the global settings API (set, refuse, clear); the keys read from the pull `cloud18.toml`.
`share/dashboard_react/src/utility/__tests__/cloud18PartnerLogin.test.js`: the button shown or hidden.

## Support chat of a Sign in with Cloud18 session

The chat (meet) signs people in through GitLab, and a Sign in with Cloud18 session gives repman neither
the password nor a GitLab session, so repman cannot open the chat for it. The session carries
`chat = password` (`chatNeedsPassword`): `/api/meet/info` answers 409 with the chat's web address, and
Support opens the chat's web app in a new tab, where the person signs in with GitLab themselves. Sign in
(name and password) still opens the chat inside repman, as before.

The instance's own account (`cloud18-gitlab-user`, the chat of a local login) is not used for these
sessions: every Sign in with Cloud18 session on a repman would read the same channels and history, so
one client could read another's. Old releases are unchanged: the chat stays on GitLab.

## Tests

`server/api_auth_cloud18_test.go` on the registration's fake realm: the scope rule (switch, registration,
plan, loopback, private address, http, no realm); the round trip (start, the realm's code, callback with
the state used once and a one-time code never a token, the session read as the SSO login of the email,
the code used once, logout to the realm); refusals (unknown state, realm error, expired code, a repman
not in scope).
