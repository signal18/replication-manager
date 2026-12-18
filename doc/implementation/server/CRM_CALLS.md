# replication-manager and the CRM

**Rule:** replication-manager never calls the CRM. What it needs from the CRM reaches it another way:
the person's Cloud18 account in the claims of the Cloud18 sign-in token (the CRM writes it to the realm,
a mapper puts it in the token), the instance's plan, licence and state in the `-pull` repository (the
back office writes them from GitLab), its requests in its own config repository (the back office reads
them). This note lists what was removed and every CRM call still in the code, with the flow that keeps it
until it moves.

## Removed (#2671)

| Call | Was | Now |
|---|---|---|
| `GET {crm}/api/credits/personal` | `GET /api/billing/personal` proxied it with the session's GitLab token, bootstrapping the CRM session on a 428 | `handlerBillingPersonal` answers the session's Cloud18 account: `assistantSessionAccount`, the reader Vigie uses (#2666). The realm's current token when the session has a Cloud18 login (2 s at most), else the claims the session was issued with |
| `GET {crm}/api/credits/personal` then `POST {crm}/api/session/bootstrap` | `ensureCRMSessionBootstrappedAsync` at an SSO sign-in (the GitLab password fallback of `/api/login`), bounded by `crmBootstrapSem` | removed. The website bootstraps the CRM account at every Cloud18 sign-in; the Billing page's other CRM proxies still bootstrap on a 428 (below) |
| `POST {crm}/api/register`, `POST {crm}/api/register/confirm` | the registration through the CRM before #2159: `startCloud18Registration` and its poller `pollConfirmLoop` (no caller since #2159), `POST /api/register/confirm` (`handlerRegisterConfirm`, `confirmCloud18Registration`, `crmCallConfirm`, `applyCloudConnect`; no caller in the GUI, the CLI or MCP: "there is no confirm step any more") | removed with the route and the GUI's unused `confirmRegisterInstance`. Registration is `POST /api/register` → `cloud18Register`, with the admin's existing Cloud18 account, no CRM call |
| `HEAD {crm}/api/health` | the Cloud18 connectivity probe, every 60 monitoring ticks, state GWARN005 | removed with its state; GWARN005 is retired and never reused. The GitLab (GWARN004) and Meet (GWARN012) probes stay |

`GET /api/billing/personal` answers `200` with the `cloud18Account` JSON (`cloud18_plan`,
`cloud18_credit` in credits, 1 credit = 1 EUR, `cloud18_credit_at` RFC 3339, `cloud18_debit_allowed`,
`cloud18_debit_limit` in EUR); absent claims are left out, so a session without a Cloud18 sign-in gets
`{}`. It no longer needs a GitLab token in the session (no more 412). The GUI Billing page shows it in the
"Cloud18 Credit" card: the balance in credits (red below zero), its date, the plan, whether debit is
allowed and its limit, and when a new balance is read (at the renewal of the Cloud18 sign-in, or at the
next sign-in).

No configuration key was used only by the removed calls: `cloud18-crm-api-url` is still read by the
calls below.

## Still calling the CRM (each one carries a flow that needs it today)

All go through `crmBase()` (`cloud18-crm-api-url`, default the production CRM API).

| Call | Code | Flow it serves |
|---|---|---|
| `POST /api/signup`, `GET /api/signup/promo`, `GET /api/signup/status` | `handlerSignup*` (public routes) | the GUI `/signup` page (still routed, though no link reaches it: the login page sends a sign-up to the realm's registration) and the sign-up modal of the Cloud18 settings (never opened any more) |
| `GET /api/subscriptions/plans/instance` | `crmGetPlans` | the instance plan catalogue (`/api/register/subscription/plans`, MCP) |
| `GET /api/subscription?uri=` | `crmGetSubscription`, `syncSubscriptionPlanFromCRM` | the legacy plan sync of an instance still holding a GitLab password (#2159), at start, at Cloud18 connect and after a registration: the only path by which a plan changed on the CRM reaches such an instance |
| `GET/PUT /api/users/dbaas/subscription`, `GET /api/subscriptions/plans/dbaas`, `GET /api/users/transactions`, `GET/PUT /api/profile`, and `POST /api/session/bootstrap` on a 428 | `handlerBillingSubscription*`, `handlerBillingTransactions`, `handlerBillingProfile`, `fetchWithSessionBootstrap` | the GUI Billing page: DBaaS subscription and its change, credit history, billing profile |
| `POST /api/instances/regtest-results` | `regtest_report.go` | reporting a regtest run (#2165) |
| `GET /api/instances/tested-setups` | `server_cloud18_tested.go` | the self-service list of tested setups (#2165) |
| `GET {arbitrator-uri-check-url}` | `arbitrator/arbitrator.go` | the arbitrator's optional client URI check (`arbitrator-uri-check`, off by default, #1554) |

`fetchWithSessionBootstrap` and `crmBootstrapSession` go with the Billing page proxies: removing them
alone would leave a person the CRM does not know yet (never signed in on the website) with a 428 on those
cards.
