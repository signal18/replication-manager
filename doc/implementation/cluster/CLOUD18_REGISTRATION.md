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
   and password, back to GitLab, the code traded for a GitLab token (scope `api`, 2 h). That token is
   **never stored**, also for a GitLab admin; the user and password of a successful registration are kept
   encrypted (see "Register again by itself"). The password is posted only to a form of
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
no CRM. A token GitLab already refuses cannot renew itself: the instance registers again by itself through
the Cloud18 realm (see "Register again by itself"); `GWARN022` asks a person only when that cannot work.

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
  project-token instance (registration, reconnect, automatic re-registration, renewal): through the server's chain
  (`SetAll`, a new version as the newest, the server's file written at once), then the registration given
  to every cluster (`shareCloud18Registration`). An unchanged token makes no version.
- The adoption of the server secrets kept in a cluster's file skips the git tokens (dropped with the copy).
- **The personal token too (2026-12-28).** `keepGitAccessToken` (the renewal of a personal token,
  `rotateCloud18PersonalToken`, and the token minted by the password path of `InitGitConfig`) wrote the
  new token into `conf.Secrets` and the dynamic config only, beside the chain. On an instance whose
  version store already held the token (versions adopted before the fix above, or the token set in the
  config file under `/etc`, which the start makes a version), the first rebuild of the secrets (a restart)
  gave back the token GitLab had just revoked: every pull and push refused. Seen on a standby: renewed on
  28/10, restarted on 31/10, every pull refused since. Its daily token check saw the refusal and tried
  to register again, refused by Cloud18: its account is Developer, not Maintainer, of the domain. Now `keepGitAccessToken` writes the token through the chain as well (`writeGitTokensToChain`, the
  write `keepCloud18GitTokens` uses). Reproduced, and kept as the regression, by
  `TestCloud18PersonalTokenRenewalSurvivesARestart`, `TestCloud18PersonalTokenRenewalOverConfigFileToken`
  and `TestCloud18PersonalTokenRenewalWithoutStoreVersion`. An instance already holding a revoked token
  still needs the repair of a refused token (below): the daily token check asks it, on the active and on
  the standby alike.
- **A standby's registration never pushes the config (2026-12-28).** `cloud18Register` pushed the config
  right after registering, on any instance: a standby registering again by itself would have pushed its
  config. Now only the active pushes (`registerPushesConfig`, the rule of the periodic and the final push);
  the standby keeps its new tokens and pulls the active's config with them.
  `TestCloud18StandbyRegistersAgainWithoutPushing`.
- Guard: `config.PersonalGitTokenRefused` (an instance with `cloud18-git-project-id > 0` never takes a
  personal or OAuth token): `keepGitAccessToken`, the password path of `InitGitConfig`, the personal path
  of `RotateGitAccessToken`, `RotateCloud18PersonalToken`.
- A push GitLab refuses no longer renews from `config/manager`: it asks the server's renewal
  (`ConfigManager.OnCloud18GitTokenRefused`), outside the push.

**No self-healing from held copies.** An earlier version of this fix tried, on a refused token, every
value the instance held (previous value, server versions, cluster copies, recover dir, config history) and
kept the first one GitLab accepted (`healCloud18GitTokens`, `GWARN026`, `GINF006`). It was removed: one
path only, a refused token makes the instance register again through the realm (next section).

**Re-issue with the instance's Cloud18 identity: not possible today.** The instance keeps a realm login
(`KeepCloud18Login`, refreshed daily): a refresh token of the realm's clients, audience
`replication-manager-api`. GitLab does not take a realm token on its API, and its OAuth needs a GitLab
session, which only the person's password (`cloud18GitLabWalk`) or a live realm browser session gives:
the kept refresh token gives neither. So the instance cannot create project tokens on its projects by
itself. Smallest design that makes it possible: a back-office endpoint "re-issue the git tokens of this
URI" that takes the instance's realm access token as bearer, verifies it (issuer, audience, verified
email), checks with its own GitLab token that the account is Maintainer of the URI's project, creates one
project token per project under the instance's token name (revoking the previous ones of that name), and
returns them over TLS. Design: `CLOUD18_GIT_TOKEN_REISSUE.md` (rejected: a replication-manager never talks to
the back-office tools); the kept password and the automatic re-registration below replace it.

**Registration state in the clusters.** A cluster's checks of the registration (CINF0001, the Cloud18
S3 provider, the Cloud18 vault offers) read the server's rule (`ServerGlobals.Cloud18Registered` =
`config.Cloud18RegistrationActive` on the running config, the rule of GINF004), never the cluster's own
copy: a registration or unregistration made after the start is seen on the next tick, without restart.
`shareCloud18Registration` also gives the clusters the settings (Cloud18, the account, URI parts, project
ids, token end, plan) at every register, reconnect, automatic re-registration, renewal and unregister.

## Register again by itself (`server/server_cloud18_reregister.go`)

**What is kept.** A successful register or reconnect (GUI or API, both `cloud18Register`) keeps the
account's user (`cloud18-gitlab-user`, as before) and its password (`cloud18-gitlab-password`,
`keepCloud18Account`): the same write as a password set in the global settings (`SetServerSecret`: the
server's credential chain, a version encrypted with the instance key, every cluster), never in cleartext
in the config, a log, an API JSON (`json:"-"`) or the event log. Unregister erases both
(`eraseCloud18Account`: the current value emptied, the older versions dropped). The kept password goes to
the Cloud18 realm only: on a project-token instance (`config.Cloud18PasswordRealmOnly`) the paths that
would send it elsewhere act as if none were kept, as before Register kept it: GitLab's password grant
(`gitlabTokenFromConfig`, `CreateGitlabProjects`), the support chat's GitLab sign-in, the peers' password
fallback, the Cloud18 user added to the clusters and the peer's "cloud18 setup" check.

**The regtest results report** (the one call repman makes to the CRM, dev instances only:
`reportRegtestResults`, `server/regtest_report_auth.go`) takes its GitLab token, on a project-token
instance, from the realm login the registration uses (`Cloud18GitLabLogin` with the kept account), never
from the password grant; the token is kept in memory for 1 h 45 (GitLab gives it for 2 h) and dropped when
the CRM answers 401. An instance registered with its GitLab password keeps `gitlabTokenFromConfig`. A failed
report opens the server state GWARN030 (why: not registered, the realm refused the password, a second
factor is needed, the CRM refused) and logs the reason once, when it changes; the next accepted report
closes it.

**When GitLab refuses the git token** (401/403 at a refused push, `RotateGitAccessToken` asking the server
through `OnCloud18GitTokenRefused`, or at the renewal), `rotateCloud18GitTokens` (project tokens) or
`rotateCloud18PersonalToken` (an instance registered the old way) calls `cloud18Reregister`, which runs
Register's path with the kept account under the instance's own URI, plan unchanged, no sign-up:
`cloud18Register` -> `Cloud18GitLabLogin` (the realm's login form, the GitLab token the realm brokers for
that person) -> `cloud18Declare` (the same domain and projects: a reconnect; new project tokens, the old
ones of this instance revoked; `keepCloud18GitTokens`; `InitGitConfig`; the push tried again) ->
`keepCloud18Account` -> `keepCloud18LoginAtRegistration` (`KeepCloud18Login`, the realm's password grant
of its public client). Never GitLab's own password grant (ROPC): a Cloud18 instance's refused push no
longer reaches it in `RotateGitAccessToken`.

**Bounds.** One attempt at a time (none while a person's registration runs). After the realm refused the
password (changed, account disabled, not activated, second factor), or the reconnect needs a person (the
URI is another instance's, the account is not Maintainer of its domain): `GWARN022` with that reason and
no new attempt before 24 hours, so nothing can lock the account. An attempt without an answer (the realm or
GitLab out of reach, a page that changed): tried again at the next refused push, at most every 5 minutes,
no `GWARN022`. No password kept (registered before Register kept it): `GWARN022` says so, nothing tried;
registering once keeps it. A successful registration, by a person or by itself, ends the request.
Off switch (T14): `cloud18-auto-reregister` (default on, global settings, Cloud18 section): off, a refused
token asks a person (`GWARN022`).

**Instances registered the old way** (user and password in the config, a personal token, no project ids)
go the same way: the reconnect converts them to project tokens on their repositories. It works only when
their password is the realm's password of that email and the account is Maintainer of its domain group;
the accounts an older registration made are often Developer (see below), and then `GWARN022` names the
reason ("not Maintainer") after one realm login.

Tests: `server/server_cloud18_reregister_test.go` (mocked realm and GitLab; every test fails on any use of
GitLab's password grant or password sign-in).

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

## The standby of a pair saves its registration at once (#2528)

The config save gate runs on the active instance only. A registration, a reconnect, an automatic
re-registration, a token renewal (also a failed one) and an unregistration therefore save the global
config synchronously (`saveCloud18Registration`: `ConfigManager.SaveConfig(repman, true)` on the running
config) instead of only marking it for save: on the standby a marked save was never written, so after its
restart it was no longer registered (GWARN014) and never renewed its token. The personal-token path of
`RotateGitAccessToken` (`config/manager`) looks its token up by the instance's own name
(`GetInstancePATName`, with the arbitration unique id), never by the URI alone, which is shared by both
peers: neither may rotate the other's token. On upgrade a personal token made under the old URI-only name
is not found: a new one is created under the instance's name and the old one is left to its expiry date.
The synchronous save is the same call the renewal already made (`SaveConfig(repman, true)` runs
`SaveCallBack`, T25); the save is also marked (`repman.Save()`), so on the active the gate saves again,
a retry of a failed or skipped (stopping) synchronous save. It runs from the registration and unregistration
handlers and the token renewal goroutine, never under a cluster tick lock.
