# Cloud18 registration with the Cloud18 account, no GitLab password, no CRM call (#2159)

## Why

GitLab ends its password grant (ROPC): replication-manager can no longer get a GitLab token from the
admin's GitLab password, which the registration used to prove the person to the CRM and to get its git
token and repositories. Cloud18 (the identity realm, Keycloak) replaces it: `register` keeps the logic the
GitLab one had, against Cloud18 — the account exists: email and password, then a token; it does not:
fill the sign-up, wait for the email confirmation, then a token. Registration stays **declarative**:
repman declares the instance in GitLab, the BO does the business side (subscription, billing customer,
chat user, settlement credential) from GitLab. No CRM call, no browser (a CLI user is often on a remote
host), no admin right.

Words: a **Cloud18 account** is anyone (partner infrastructure consumers too); **registration** is the
repman admin registering the instance to Cloud18; **login** (a person entering repman with SSO) is
in `CLOUD18_LOGIN.md` (#2182).

## GitLab trusts Cloud18

GitLab has the realm as identity provider (OmniAuth OpenID Connect, button "Cloud18", realm client
`gitlab`): a person logs in to GitLab with the Cloud18 account, GitLab creates the account at the first
login (an existing GitLab account is linked by its email, verified by the realm). So a Cloud18 account is
enough: no second sign-up on GitLab.

## Flow (`server/server_cloud18_register.go`, `cloud18Register`)

`POST /api/register {uri, plan, email, password, signUp}` (GUI Cloud18 settings, Register;
`replication-manager-cli register --uri --email`, the password asked hidden), status in
`GET /api/register/status`:

1. **GitLab token of the Cloud18 account** (`config.Cloud18GitLabLogin`): the repman server walks over
   HTTPS what a browser would: GitLab's OAuth authorization (public application
   `ConstCloud18GitLabOAuthClientID`, PKCE S256, trusted so no consent page, redirect
   `http://127.0.0.1/cloud18-register` never opened: GitLab answers a non-https redirect with its
   "Redirecting" page carrying the code), "Sign in with Cloud18", the realm's login form with the email
   and password, back to GitLab, the code traded for a GitLab token (scope `api`, 2 h). The password and
   that token are **never stored**, also for a GitLab admin. The password is posted only to a form of
   the realm's own host over https, and no redirect may leave https (the loopback alone in clear); a page
   whose form is missing reports that the GitLab or realm page layout changed.
   - the realm refuses the password: state `credentials`; with `signUp` (first name, last name, company,
     phone) and an unknown email, **`config.Cloud18SignUp`** fills the realm's own sign-up form, as anyone
     can on the site. The realm creates the account **without password** (it ignores one sent) with the
     actions verify email and choose password: the confirmation email's link does both. State `verify`;
     the person registers again with the chosen password. An existing email: state `credentials`.
   - the account waits for its email confirmation: state `verify`.
2. **Domain group** (`githelper.GitLabEnsureDomainGroup`): created private when absent (every GitLab user
   may create groups, the person is its owner), else the person must be a member: not a member, state
   `taken`; a member below Maintainer, state `credentials` "ask the domain owner to make you Maintainer"
   (a project token needs Maintainer).
3. **Projects** `{subdomain}-{zone}` and `-pull` (`githelper.GitLabCreateProjectIn`). GitLab refusing an
   existing path ("has already been taken") **is the URI's uniqueness**. An existing config project is a
   **reconnect** when its `default.toml` holds no encrypted value yet (a registration that did not finish)
   or when this instance's encryption key decrypts its values (`config.OwnsEncryptedValues`: AES-CFB has
   no integrity check, a wrong key gives random bytes, so every value must come back printable). The key is
   never in git: only the instance and its peers have it. Anything else: state `taken`, nothing changed.
4. **Project tokens**, one per project (`write_repository`, `self_rotate`, maintainer, a year): the only
   GitLab credentials the instance keeps — `git-acces-token`, `git-pull-access-token`,
   `cloud18-git-project-id`, `cloud18-git-pull-project-id`, `cloud18-git-token-expires`, all instance-local
   (never replicated to peers). Then `cloud18`, the URI, `cloud18-gitlab-user` (the person's email), the
   plan, `InitGitConfig`, save.

The MCP tools do not register: that needs the person's Cloud18 password, which an assistant never
handles; they answer where to register.

## Subscription and unregistration, declarative (`server/server_cloud18_declarative.go`)

No CRM call and no GitLab password after the registration either:
- **instance → back office**, in the config repository's `default.toml`: `cloud18-subscription-plan`, the
  **requested** plan (`POST /api/register/subscription` sets it and pushes at once, 202);
  `cloud18-unregister = true`, the **request** to unregister (`POST /api/register/unregister`: saved and
  pushed, and only once the config repository has that commit (`GitHeadPushed`) `cloud18 = false` where the
  value lives, so a restart keeps it off; not pushed: 503, Cloud18 stays on, the request goes with the next
  push). A new registration sets `cloud18-unregister` back to false and pushes it at once; the back office
  acts on an unregistration only if no newer commit set it back to false. The MCP tools use the same
  requests.
- **back office → instance**, in the pull repository's `cloud18.toml` (read after each pull, the three
  values from one section; runtime only, never saved nor pushed by the instance; gone with the file):
  `cloud18-subscription-plan-active`, `cloud18-subscription-state` (`active`, `pending`, `refused`),
  `cloud18-subscription-message`. `GET /api/register/subscription` shows both sides; no answer yet, or an
  `active` state for another plan than the one requested, is `pending`; a refusal keeps the previous plan
  active.
- the back office (from its GitLab harvest): a new config project is a new registration (subscription,
  billing customer, chat user, settlement credential delivered through the pull repository); a requested
  plan different from the active one is applied or refused; `cloud18-unregister` ends the subscription and
  removes the projects and their tokens.

## Tokens renew themselves (`config/cloud18_git.go`)

`RotateCloud18GitTokens` (`/projects/:id/access_tokens/self/rotate` with the token itself): daily check
(30 days before the end) and when GitLab refuses a push (`RotateGitAccessToken`). No password, no realm,
no CRM. A token GitLab already refuses cannot renew itself: the instance first recovers a held copy (see "One
owner of the git tokens"), then `GWARN022` asks to register again (same URI: a reconnect).

## One owner of the git tokens (`server/server_cloud18_git_tokens.go`)

**The bug (seen on a dev instance, 2026-11).** An instance registered with project tokens ended with an
old personal token in `git-acces-token` (GitLab: 401 "Token is expired"), in `[saved-default]` and in both
cluster configs; every push failed (GERR002, then GWARN022). Cause: the registration and the renewal wrote
the tokens into `conf.Secrets` and the dynamic config directly (`SetCloud18GitTokens`, `shareGitSecrets`),
beside the credential chain. Since the server level of the credential stores (2026-11-11, `695310cc3`,
`354150e88`), `git-acces-token` is a server secret and the server's chain reads its **version store
first**. That store held the personal token of the password path: an older release recorded every secret
in each cluster's `secret_store.json` (cluster copies, never written by the token's owner), and the upgrade
adopted those versions as the server's. The registration's project token was in no version, so the first
rebuild of the secrets (the start of the upgraded release, then any change of a server secret) gave the
old personal token back, and the next save wrote it everywhere. Reproduced by
`TestCloud18ProjectTokensSurviveARefresh` and `TestCloud18ClusterCopiesOfGitTokensNotAdopted`.

**The fix.**
- `keepCloud18GitTokens` is the one writer of `git-acces-token` / `git-pull-access-token` on a
  project-token instance (registration, reconnect, renewal, recovery): through the server's chain
  (`SetAll`, a new version as the newest, the server's file written at once), then the registration given
  to every cluster (`shareCloud18Registration`). An unchanged token makes no version.
- The adoption of the server secrets kept in a cluster's file skips the git tokens (dropped with the copy).
- Guard: `config.PersonalGitTokenRefused` (an instance with `cloud18-git-project-id > 0` never takes a
  personal or OAuth token): `keepGitAccessToken`, the password path of `InitGitConfig`, the personal path
  of `RotateGitAccessToken`, `RotateCloud18PersonalToken`.
- A push GitLab refuses no longer renews from `config/manager`: it asks the server's renewal
  (`ConfigManager.OnCloud18GitTokenRefused`), outside the push.

**Self-healing.** When GitLab refuses a token (401/403 at a renewal or a push), `healCloud18GitTokens`
checks every value the instance holds, without ever logging one: the current value and its previous one,
the server's versions (newest first), the clusters' copies, `default.toml` of the recover dir
(`monitoring-confdir-backup`), and `default.toml` in the last 2000 commits of the local config repository (each distinct version once).
Each is tried on its own project (`GET /projects/:id`, `GitLabProjectTokenWorks`); the first one GitLab
accepts replaces the current one (only a token GitLab accepted ever replaces another) and is renewed at
once. `GWARN026` while it runs, `GINF006` for a day after a recovery, `GWARN022` only when no held token
works. A GitLab out of reach asks nothing (no GWARN022 for an unchecked token).

**Re-issue with the instance's Cloud18 identity: not possible today.** The instance keeps a realm login
(`KeepCloud18Login`, refreshed daily): a refresh token of the realm's clients, audience
`replication-manager-api`. GitLab does not take a realm token on its API, and its OAuth needs a GitLab
session, which only the person's password (`cloud18GitLabWalk`) or a live realm browser session gives:
the kept refresh token gives neither. So the instance cannot create project tokens on its projects by
itself. Smallest design that makes it possible: a back-office endpoint "re-issue the git tokens of this
URI" that takes the instance's realm access token as bearer, verifies it (issuer, audience, verified
email), checks with its own GitLab token that the account is Maintainer of the URI's project, creates one
project token per project under the instance's token name (revoking the previous ones of that name), and
returns them over TLS. The instance calls it after a failed recovery, before GWARN022. Nothing stores the
person's password. Design: `CLOUD18_GIT_TOKEN_REISSUE.md` (instance key, request through the CRM's instance API,
executed by the back office, tokens sealed to a one-time key).

**Registration state in the clusters.** A cluster's checks of the registration (CINF0001, the Cloud18
S3 provider, the Cloud18 vault offers) read the server's rule (`ServerGlobals.Cloud18Registered` =
`config.Cloud18RegistrationActive` on the running config, the rule of GINF004), never the cluster's own
copy: a registration or unregistration made after the start is seen on the next tick, without restart.
`shareCloud18Registration` also gives the clusters the settings (Cloud18, the account, URI parts, project
ids, token end, plan) at every register, reconnect, renewal, recovery and unregister.

**An affected instance** (old token in force, GWARN022): once it runs this release, the next renewal or
refused push tries the held copies; if the project token is still in one of them (its config history
above all) it heals by itself. If none is left, it must be registered again under the same URI (a
reconnect) until the back-office re-issue exists.

## Older releases and older instances

- **Releases before this one** register and rotate with the GitLab password grant. They keep working as
  long as **our** GitLab accepts that grant (checked 2026-10-25 on GitLab 18.11 after adding Cloud18: the
  token endpoint still has `password`, web and git password login on, every existing account keeps its
  GitLab password). **Rule: our GitLab is not upgraded to a version without the password grant before the
  fleet runs a release with this registration.** An account created through Cloud18 has no GitLab
  password, so it cannot register an older release.
- **An instance registered with the password keeps its personal token and renews it by itself**
  (`RotateCloud18PersonalToken`, `/personal_access_tokens/self/rotate` with the token itself, scope `api`):
  at start and daily, 30 days before its end; no password, no web sign-in, nothing created. At start it
  uses that token directly when it is valid, so its git no longer depends on the password grant; the grant
  is used only when the token no longer works (refused or expired), as before, and `GWARN022` asks to
  register again once GitLab refuses the password too. Validated live 2026-10-25 (renewal 200, a year,
  same name and scopes, the old token refused, the new one renews again). The earlier idea, moving these
  instances to project tokens through GitLab's web sign-in, was dropped: their accounts are Developer on
  their projects (the CRM added them so) and a project token needs Maintainer.

## Setup (realm and GitLab)

- Realm client `gitlab` (confidential, standard flow, PKCE, redirect
  `https://gitlab.signal18.io/users/auth/openid_connect/callback`); GitLab `gitlab.rb` OmniAuth
  `openid_connect` "Cloud18" (`omniauth_block_auto_created_users` false, `omniauth_auto_link_user`).
- GitLab OAuth application `replication-manager`: public, trusted, scope `api`, redirect
  `http://127.0.0.1/cloud18-register`.

## Validated live (2026-10-25, Keycloak 26.8.1, GitLab 18.11)

With a throwaway person: GitLab's "Sign in with Cloud18" created the GitLab account (active, confirmed, not
admin, may create groups, identity `openid_connect`); the repman-side walk above gave a GitLab token
(`api`, 2 h, refreshable) and created a group; the realm sign-up with and without a posted password both
gave an account without password and the actions verify email and choose password. GitLab's token
endpoint has no token exchange (`authorization_code`, `password`, `client_credentials`, `device_code`
only): a realm token is not accepted by GitLab's API or git (401).
