# Cloud18 git tokens re-issued without a person (design, not implemented)

*Status: **REJECTED by the maintainer (2026-11-29). Not to be coded.** A replication-manager
never talks to the Signal18 back-office tools, in either direction: the path through them is
excluded by rule. Kept so the idea does not come back without this reason.*

## Why

An instance registered through Cloud18 holds one GitLab project token per config repository
(`git-acces-token` for `<domain>/<sub>-<zone>`, `git-pull-access-token` for `...-pull`). It renews them
itself and, since the self-healing, recovers any copy it still holds that GitLab accepts. When no copy
works it raises `GWARN022` and a person must register again with the Cloud18 password. Registration is
the base of the whole Cloud18 model: losing the tokens must not need a person.

What the instance still has when the tokens are gone: its Cloud18 login (a realm refresh token of the
login client, audience `replication-manager-api`, refreshed daily, kept encrypted with the instance key),
its encryption key, and its config. GitLab does not take a realm token on its API, and the instance has no
GitLab session. Only the back office holds a GitLab credential able to create a project token on someone
else's project (its admin token). So the re-issue goes through the back office, and, since the back office
has no instance-facing HTTP, through the CRM's instance API, with the database in between (the BO and the
CRM relate only through the database; the CRM never holds a GitLab token).

## 1. Who proves what

Three facts must hold before a token is created. Each is proved by a different party, so that no single
stolen item is enough.

| Fact | Proof | Checked by |
|---|---|---|
| The caller is a live Cloud18 account, not banned | realm access token: signature (realm keys), issuer, `azp` = the login client of replication-manager, `aud` contains `replication-manager-api`, not expired, `email_verified` | CRM (gate, audit), at the request |
| That account is the one the instance was registered with, and still has the right | the account recorded by the instance itself in its config repository (`cloud18-gitlab-user` in `default.toml`), read by the back office from **its own clone**, equals the token's email; and GitLab says this account is Maintainer or Owner (direct or inherited) of **both** projects | back office, with its admin token |
| The request comes from **that instance** | an Ed25519 signature by the instance's own key over the request, verified against the public key the instance published in its config repository while its tokens still worked | back office (and the CRM, to refuse early) |

**Why the realm token alone is not enough.** A realm access token with audience `replication-manager-api`
is, by design, accepted by every replication-manager: a person logging in to any instance with Cloud18
sign-in hands that instance such a token, and an instance acting as itself on a peer sends one. Any
instance the account has ever used (a compromised one, or a peer of another domain) could replay it. With
the realm token alone, it could obtain fresh tokens for the URI, revoke the real instance's, read the pull
repository (the secrets the back office delivers) and push a config. So the request must also be signed by
a key that never leaves the instance.

**Does "another holder of the same account" matter?** A person who knows the account's password can
already register again (a reconnect) and get the tokens: the re-issue gives them nothing new. What matters
is a holder of a *token* of the account without its password (a replayed access token, a stolen refresh
token): the instance key stops them.

### The instance key (registration fingerprint)

- At registration, at a reconnect, and at the first start of a registered instance that has none, the
  instance generates an **Ed25519** key pair (`crypto/ed25519`). The private key is a server secret
  `cloud18-instance-key`, kept through the server's credential chain (versioned, Vault when configured,
  encrypted with the instance's key in any file, never in clear in git: F9), instance-local (never given to
  peers: each peer of a pair has its own, as each has its own token name).
- The public key is published in the config repository as one small file per instance,
  `cloud18/<token instance name>.pub` (the token instance name is `InstancePATName`: domain, sub, zone,
  arbitration unique id, so the two peers of a pair never overwrite each other). It is written by
  `SaveCallBack` and added to the staged list (T25), and pushed with the next push.
- The back office reads it from its clone at each harvest and **pins** it per (URI, instance name): first
  seen kept with the commit that brought it; a later change is recorded as a new key (the old one kept as
  replaced) and announced. A key published through git is as trustworthy as the git write access, which is
  exactly what the tokens grant: it does not widen anything.
- Because every instance running the release publishes its key while its tokens still work, almost every
  loss happens with a pinned key. Instances whose tokens are already lost (today's real case) have none:
  see decision D1.

### The request body (signed)

Canonical JSON (keys sorted, no spaces), signed with the instance key; the signature goes beside it:

```
{"v":1, "uri":"<domain>.<sub>.<zone>", "instance":"<token instance name>",
 "projects":[<config project id>, <pull project id>], "transport_key":"<base64 X25519 public key>",
 "realm_sub":"<sub of the realm token>", "iat":<unix seconds>, "nonce":"<base64 16 random bytes>"}
```

`realm_sub` binds the signature to the account of the bearer token sent with it; `iat` and `nonce` stop a
replay (refused when `iat` is more than 10 minutes away from the reception, or the nonce already seen).

## 2. The flow, CRM and back office with the database between them

```
instance                          CRM (instance API)              database              back office (pipeline)
   | heal fails                         |                             |                          |
   | POST reissue {body, sig}           |                             |                          |
   |  Bearer: realm access token ------>| verify realm token          |                          |
   |                                    | verify sig if key pinned    |                          |
   |                                    | limits, one open per URI    |                          |
   |                                    |---- request row (pending) ->|                          |
   |<----------- 202 {request id} ------|                             |                          |
   |                                    |                             |<-- claim (running) ------|
   |                                    |                             |    verify sig vs pinned  |
   |                                    |                             |    account of record ==  |
   |                                    |                             |    token email, member   |
   |                                    |                             |    >= Maintainer of both |
   |                                    |                             |    create 2 tokens       |
   |                                    |                             |    revoke older same name|
   |                                    |                             |<-- done + sealed result -|
   | GET reissue/<id> (poll, signed) -->| read row                    |                          |
   |<---- 200 {sealed}  --------------- | erase sealed, keep audit -->|                          |
   | open, check on GitLab, keep        |                             |                          |
```

1. **Instance → CRM.** `POST /api/instances/git-tokens/reissue`, `Authorization: Bearer <realm access
   token>` (from the instance's kept login), body = the signed request. Over TLS to the configured CRM
   address (`cloud18-crm-api-url`).
2. **CRM.** Verifies the realm token (the existing realm-token check, with this route accepting the login
   client of replication-manager as `azp` and requiring the `replication-manager-api` audience), the URI
   shape, that `realm_sub` is the token's `sub`, the time window and nonce, and, when the back office has a
   pinned key for (URI, instance), the signature. Applies the limits (section 4). Writes one request row
   (state `pending`): URI, instance name, project ids, account email and sub, the signed body and its
   signature, the transport key, the source address, the time. Never the bearer token. Answers
   `202 {id, poll_after}`.
3. **Back office.** A pipeline step, first after the admin token check (so a request does not wait for the
   harvest), claims pending rows (`running`), at most a bounded number per run. For each, it trusts nothing
   the CRM wrote except as a pointer: it verifies the signature itself against the key it pinned from its
   own clone; reads the account of record from its own clone's `default.toml` and compares it with the
   row's email; checks with its admin token that both project ids are the URI's projects (path
   `<domain>/<sub>-<zone>` and `-pull`, not archived, not scheduled for deletion), and that the account
   (its GitLab user, found by email) is Maintainer or Owner of each (`members/all`, so a domain group
   Owner counts). Then, per project, it creates a project token **named as the registration names it**
   (`replication-manager <token instance name>`, scopes `write_repository` and `self_rotate`, access
   Maintainer, a year), and only once both exist revokes the active tokens of that same name except the new
   ones (never a token of another name: the peer's survive). It seals the result (section 3) and writes
   `done` with the sealed blob, the new token ids and ends, and the ids it revoked. Any refusal writes
   `refused` with a reason code; a GitLab error writes `failed` with GitLab's code and text, never a value.
   A half result (one project done, the other failed) revokes nothing on the failed one and says so.
4. **Instance → CRM, the result.** `GET /api/instances/git-tokens/reissue/<id>`, again with a fresh realm
   token and a signature of `{id, iat, nonce}` by the instance key (a GET by someone else gets nothing:
   the sealed blob is useless to them anyway, but the row's details are not theirs to read). The CRM
   answers the state; on `done`, the sealed blob, then erases it from the row (fetched once). The audit
   part of the row stays.
5. **Instance.** Opens the blob with its transport private key (in memory only), checks each token on its
   own project (`GitLabProjectTokenWorks`: only a token GitLab accepts ever replaces another), and gives
   both to `keepCloud18GitTokens` (the one writer), clears the lost flag, pushes. The next renewal is the
   usual self-rotation.

This is the pattern the CRM already uses for the work only the back office can do (the OpenSVC
certificate renewals): the CRM queues and audits the request, the back office executes it with its own
credentials and reports back, the CRM shows the result. The table is the request table already designed
for the CRM's GitLab writes (one kind more), not a new mechanism.

## 3. How the tokens travel back

The CRM must never hold them in clear, and the database must never hold them in clear.

- The instance generates a **one-time X25519 key pair** per request (`crypto/ecdh`). The public half is in
  the signed body (so the CRM cannot swap it: the back office checks the signature over it). The private
  half lives in memory only, for the life of the request.
- The back office seals `{"main":..., "pull":..., "expires_at":..., "ids":[...]}` to it:
  - ephemeral X25519 key pair on its side; `shared = X25519(eph_private, transport_key)`;
  - `key = HKDF-SHA256(ikm = shared, salt = eph_public || transport_key,
    info = "cloud18-git-token-reissue/v1|" + request id + "|" + uri, length 32)`;
  - `AES-256-GCM(key, 12 random bytes nonce, plaintext, aad = request id + "|" + uri + "|" + instance)`;
  - stored as `base64(eph_public || nonce || ciphertext)`.
  This is the structure of HPKE base mode (RFC 9180, DHKEM X25519 / HKDF-SHA256 / AES-256-GCM), written
  out with primitives both sides have, so it does not depend on an HPKE library being packaged for the
  back office's Python.
- **Libraries.** Go: standard library only (`crypto/ecdh`, `crypto/hkdf`, `crypto/aes`, `crypto/cipher`,
  `crypto/ed25519`; Go 1.26 also ships `crypto/hpke`, kept for later). Back office: Python
  `cryptography` (X25519, HKDF, AESGCM, Ed25519), packaged by the distribution, one package added to its
  tools; Python's standard library has none of these. CRM: PHP's bundled sodium
  (`sodium_crypto_sign_verify_detached`) for the early signature check, already used for the licence
  signatures; the CRM never decrypts anything.
- **Lifetime.** The sealed blob is erased at the first fetch, or 15 minutes after `done` if never fetched
  (the row then says `unfetched`; the tokens exist in GitLab and the instance asks again, which revokes
  them: bounded by the limits). The plaintext exists only in the back office's process memory during the
  step and in the instance's memory until kept.
- No token, sealed blob, bearer or private key is ever written to a log on any side (F10); logs carry the
  request id, URI, instance name, account, state and reason.

## 4. Limits

- **One open request per (URI, instance name).** A new request while one is open: `409 {id}`, except when
  signed by the same pinned key with a newer `iat` (the instance restarted and lost its transport key): the
  open one is cancelled (if not yet claimed) and replaced.
- **Rates.** Per (URI, instance): 3 requests a day. Per account: 10 a day. Per source address: 20 an hour.
  Per back office run: 10 executed requests, the rest waits for the next run.
- **Expiry.** `pending` not claimed within 30 minutes: `expired` (the back office never executes an expired
  row: the instance may have gone). `done` not fetched within 15 minutes: blob erased (above). Request rows
  are kept 180 days for the audit, then purged (F4 on the CRM and back office side).
- **Logged and alerted.**
  - Every request, refusal, execution and fetch: an audit event in the CRM (the existing audit log) and the
    row itself (who, when, from where, the result).
  - Mattermost: every `done` and every `refused` posted in the registrations channel (the Cloud18 sign-up
    and registration channel), one line: URI, instance, account, result, reason. Posted by the CRM from the
    row (the back office has no chat helper). A `refused` for a signature or account mismatch, a pinned key
    that changed, or a rate limit hit is also posted in the coordination channel: it is either an attack or
    an instance restored without its key, and a person must look (D3).
  - The owner is told: a mail from the CRM to the account's address on every `done` ("new git credentials
    were issued for your replication-manager `<uri>` at `<time>`; if this was not expected, end your
    Cloud18 sessions and tell us"), so a stolen login is visible to the one person who can judge it.
- **A stolen realm refresh token.** It is kept encrypted with the instance key in the instance's identity
  file; alone (leaked from a backup, a log, the realm side) it obtains nothing: the request needs the
  instance signature, and the back office checks it against a key it read from git itself. With the
  instance's disk (refresh token, instance key and encryption key together) the attacker already holds the
  instance and its tokens: the re-issue adds nothing. Containment: banning the account in the realm (or
  ending its sessions) stops every re-issue at once (the CRM's realm check), the owner mail and the channel
  post show each one, the rates bound the damage, and every re-issue revokes the tokens it replaces, so a
  thief's copy dies at the next legitimate re-issue.
- **A compromised CRM** can deny the service (drop requests) but cannot obtain tokens for an instance with
  a pinned key: it cannot sign for the instance, and the back office verifies the signature over the
  transport key from its own clone. It can still see who asks and when.
- **Off switches.** Instance: `cloud18-git-token-reissue` (below). CRM: the route answers 503 when its
  setting is off. Back office: the step does nothing when its setting is off (requests then expire with a
  reason the instance shows).

## 5. replication-manager side

- **When.** In the path that today ends with `GWARN022` for a project-token instance: GitLab refused a
  token (401/403, at a renewal or a push), `healCloud18GitTokens` found no held copy that GitLab accepts
  (and GitLab did answer: an unchecked token asks nothing, as today). Then, and only then,
  `reissueCloud18GitTokens` runs, outside the push and the renewal (its own goroutine, one at a time, every
  HTTP call with a deadline: F2). Order: self-heal, re-issue, then `GWARN022` only if the re-issue cannot
  work.
- **Preconditions** (else `GWARN022` with the reason, no request): Cloud18 on, project ids known, the
  switch on, a CRM address, a Cloud18 login that still gives an access token, an instance key.
- **States** (F7, `config/error.go` style, server level, git domain as `GWARN026`/`GINF006`):
  - `GWARN027` "Cloud18 git tokens lost: new ones requested from Cloud18 (%s)": open while a request is
    pending (the `%s` says what it waits for: "the back office", "retry in 10m: the Cloud18 API did not
    answer"). It replaces `GWARN022` for the life of the request.
  - `GINF007` "Cloud18 git tokens re-issued by Cloud18 at %s: GitLab refused the ones this instance held,
    new ones were created for its account; nothing to do": for a day, like `GINF006`.
  - `GWARN022` (existing) with a precise reason when the re-issue cannot or did not succeed (section 6).
- **Polling and back-off.** Poll every minute while pending, up to the expiry the CRM answered. A CRM
  answering nothing or 5xx: back-off 5 minutes doubling to 6 hours, `GWARN027` says so, `GWARN022` raised
  once the request has been failing for 1 hour (the person may register by hand meanwhile; the re-issue
  keeps trying underneath and clears both on success). A `refused`: no new request for 24 hours, unless the
  config changes (a Register clears everything as today).
- **Keeping the tokens.** Only through `keepCloud18GitTokens` (the one writer: credential chain first, then
  every cluster). The re-issue never writes `conf.Secrets`, a file, or a cluster directly. The new end date
  goes to `cloud18-git-token-expires` the same way.
- **The off switch (T14, T16, T19).** `cloud18-git-token-reissue` (bool, default true, scope server,
  `Cloud18GitTokenReissue` / `cloud18GitTokenReissue`), in the global settings API and GUI next to the
  Cloud18 settings. Off: the path goes from the self-heal straight to `GWARN022`, as today.
- **The instance key** (section 1): server secret `cloud18-instance-key` through the chain, public file in
  the config repository through `SaveCallBack`. Registration and reconnect create it when missing; it is
  never rotated automatically (rotating it is a Register: a person re-proves the account and the back
  office pins the new key with an announcement).
- **GUI and API (T6).** No new endpoint for people: the state pills carry the information, and the
  existing `GET /api/register/status` gains the last re-issue (state, time, reason, request id). The MCP
  tools read the same status.
- **Logs.** `ConstLogModGit`: request sent (id), state changes, result kept; never a token or blob.

## 6. Failure modes

| Case | What the instance sees | `GWARN022` reason |
|---|---|---|
| CRM out of reach or 5xx | `GWARN027` "retry in ...", back-off | after 1 hour: "Cloud18 API out of reach since ..., new git tokens could not be requested; retried every ..." |
| Back office stopped (request not claimed in 30 min) | `GWARN027` "waiting for the back office", then `expired` | "the Cloud18 back office did not execute the request <id> within 30 minutes" (the CRM adds the back office's last run state when it has it) |
| GitLab out of reach (the back office skips its run, or the step gets no answer) | as above; a claimed row whose GitLab calls fail goes back to `pending` once, then `failed` | "GitLab did not answer the back office (request <id>)" |
| The Cloud18 login ended (refresh refused) | no request | "the Cloud18 login of this instance ended: register again" |
| The account is banned / email not verified | CRM 401/403 | "Cloud18 refuses the account <email>" |
| The account is no longer Maintainer of a project | `refused not_maintainer` | "<email> is no longer Maintainer of <project>: ask the domain owner to make it Maintainer (it asks again by itself within a day) or register with another account" |
| The account of record differs | `refused account_mismatch` | "the instance is registered with another account than its Cloud18 login: register again" |
| A project deleted, archived or not this URI's | `refused project_gone` | "the config repository <project> no longer exists on Cloud18: register again" |
| Signature does not match the pinned key | `refused instance_key` (+ coordination) | "this instance's key is not the one Cloud18 knows for it (restored without its key?): register again" |
| No pinned key (instance registered before this release, tokens already lost) | per D1 | per D1 |
| Rate limit | `429` | "too many re-issue requests for this URI today, next try at ..." |
| Tokens received but GitLab refuses them | nothing kept | "the re-issued tokens were refused by GitLab (request <id>)" |

## 7. Tests

- **replication-manager (unit).** Canonical body and signature; sealing open with test vectors produced by
  the back office's code (one vector file kept in both repositories, so the two implementations are tested
  against each other); a fake CRM (`httptest`) for each path: pending then done (tokens kept through
  `keepCloud18GitTokens` only, `GINF007`, the lost flag cleared, survives a rebuild of the secrets as in
  `TestCloud18ProjectTokensSurviveARefresh`), each refusal code to its `GWARN022` reason, CRM down and
  back-off, a restart while pending (the request replaced), tokens GitLab refuses (not kept), the switch
  off (no call), the instance key created once and published through `SaveCallBack` only. No token in
  any log line (a test reads the log buffer).
- **CRM (unit/API tests).** Realm token checks (issuer, `azp`, audience, expiry, unverified email, disabled
  account); signature against a pinned key, missing key, wrong key; `realm_sub`, `iat`, nonce replay; one
  open request and replacement; each rate limit; fetch once (blob erased, second fetch gets the state only);
  expiry sweep; the channel posts and the owner mail on `done`; the switch off.
- **Back office (unit, fake GitLab as in the replication-manager project tests).** Signature verification
  from the pinned key; account of record read from the clone; Maintainer through a group; Developer
  refused; create then revoke same name only (a peer's token of another name survives); one project
  failing revokes nothing there; expired rows not executed; sealing against the shared vectors; the admin
  token refused or GitLab out of reach leaves rows pending, never a half write.
- **Regtest on a dev instance** (whose tokens are lost today: the real case), announced in the coordination
  channel before: deploy the three sides from their branches; on the instance, the pinned-key path first
  (a second dev instance with working tokens publishes its key, then both its tokens are revoked in GitLab
  by hand): heal fails, `GWARN027`, the back office's next run creates them, `GINF007`, a push works, the
  old ones are revoked, the peer's token of another name untouched, the mail and the channel post arrive.
  Then the negatives on the same instance: Maintainer removed (reason shown, nothing created), back office
  step off (expiry reason), CRM switch off, repman switch off, a captured request replayed (refused), a
  realm token of another account (refused). Then the legacy path (D1) on the instance whose tokens are
  already lost. Results written in the PR (T13 spirit: real GitLab, real realm, real instance).

## 8. Decisions for Stéphane

- **D1. An instance with no pinned key (registered before this release, tokens already lost).**
  A: accept the realm token plus the account checks once per (URI, instance) and pin the key the request
  carries, with a coordination post and the owner mail; B: these instances register by hand one last time.
  *Recommendation: A, switched off by the back office once the fleet runs the release (a date in the
  setting), because otherwise the real case of today is not fixed by this work.*
- **D2. Where the instance key lives.** A: the server credential chain (versioned, Vault, survives the
  loss of the working directory); B: the identity file beside the realm login.
  *Recommendation: A: it survives what loses the tokens, and it is where server secrets live.*
- **D3. Which Mattermost channels.** A: every re-issue in the registrations channel, mismatches and key
  changes also in coordination; B: coordination only.
  *Recommendation: A: re-issues are registration events; coordination only for what needs a person.*
- **D4. Owner mail on every re-issue.**
  A: yes, always; B: only when the account's last re-issue is older than 30 days (less noise).
  *Recommendation: A: re-issues are rare by construction and the mail is the only signal the owner gets.*
- **D5. Back office latency.** A: a step at the head of the existing 5-minute pipeline; B: a separate
  one-minute loop in the launcher for this step only.
  *Recommendation: A first (simplest, the instance waits at most one run); B only if runs grow long.*
- **D6. A re-issue while GitLab still lists an active token of that name** (the instance holds an old
  value, GitLab a newer one: the bug the self-healing came from). A: allowed, the active one revoked;
  B: refused, a person looks. *Recommendation: A: it is exactly the case to repair, and the signature
  proves the instance.*

## To validate before code (read-only, on the real realm and GitLab)

- The realm access token of the login client carries `email_verified`, `sub`, `azp`, and `aud`
  `replication-manager-api` as the CRM check expects.
- The admin token can list, create and revoke project tokens of a project it is not a member of, with the
  scopes and name the registration uses, and `members/all` reports inherited group ownership.
- The back office's clone holds `default.toml` with `cloud18-gitlab-user` for every registered URI, and the
  Python `cryptography` package installs there.
