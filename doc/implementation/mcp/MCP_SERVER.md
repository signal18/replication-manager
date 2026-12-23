# MCP server

Branch `feat/mcp-server` (Guillaume), authorization added for issue #1838 on top of the
user-issued API tokens of #1835.

## What it is

An MCP (Model Context Protocol) server embedded in the repman binary so an AI assistant
(Claude Code, Claude Desktop, any MCP client) can inspect and, when allowed, act on the
monitored clusters. Library `github.com/mark3labs/mcp-go`. Package `mcp/`
(`repmanmcp`).

- Started with `mcp-server=true`. Transport `mcp-transport`: `api` (default) mounts the SSE
  endpoints on the API listeners themselves, `/api/mcp/sse` and `/api/mcp/message` on both the
  HTTP (10001, behind haproxy) and HTTPS (10005) servers (`handlerMuxMCP`, `MCPServer.Handler`
  built with `WithStaticBasePath("/api/mcp")` and a relative message endpoint), so TLS, the
  public URL and the bearer handling are the API's own; `sse` keeps a standalone plain-HTTP
  listener on `mcp-bind-address:mcp-port` (default localhost:10007, advertised as
  `mcp-advertise-address`); `stdio`; `both` (sse + stdio).
- All `mcp-*` settings are server scope and applied live from the global settings GUI card
  "AI Assistant (MCP)" or the global settings API: a change stops and rebuilds the MCP server
  (`restartMCPServer`), auth and transport being fixed at creation.
- Every SSE server (`api`, `sse`, `both`) sends an MCP `ping` on the stream every
  `mcp-keep-alive-interval` seconds (default 10, 0 = none; `MCPServer.sseOptions`). A tool sends
  nothing on the stream while it runs, and a reverse proxy closes a stream idle longer than its
  timeout (30 s on our gateways): before, a tool slower than that lost its answer, and the
  client saw a connection error (#2386).
- Tools call repman **in process** through the `RepmanProvider` interface (implemented by
  `*server.ReplicationManager` in `server/server_get.go`), not through the REST API.
- 66 tools: 26 cluster, 22 database, 12 backup, 6 proxy, all registered (added 2026-09-25:
  `cluster-sysbench-run`, `cluster-sysbench-cleanup`, `cluster-sysbench-stop`,
  `get-cluster-last-crash-lost-event`, `database-backup-logical`, `database-logical-backup-splitdump`,
  `database-restore-logical-backup`, `database-restore-physical-backup`). There is no global
  read-only switch (removed 2026-09-25): read-only versus read-write is a property of the
  account or token the assistant authenticates with, decided per tool by the cluster ACL.
- Resources `repman://status`, `repman://version`, `repman://clusters`,
  `repman://clusters/{name}/...`; prompts for common diagnostics.

## Authentication and authorization (#1838)

There is **no MCP-specific permission model**: every tool mirrors a REST endpoint and runs
under the caller's cluster ACL for that endpoint, exactly as the REST call would.

- **Bearer** on `/sse` and `/message`: an interactive login JWT (`POST /api/login`) or a
  user-issued API token (`replication-manager-cli token create`, #1835). Resolved by
  `ReplicationManager.AuthenticateMCP` into a `repmanmcp.Principal` {user, auth method,
  token id/label, remote}; the password claim or the token record rides in `Principal.Auth`
  so the ACL can be re-run. `authMiddleware` (`mcp/auth.go`) refuses anything else with 401
  and logs `mcp_auth_failure`.
- **Principal in the tool context**: the SSE server is built with
  `WithSSEContextFunc(injectPrincipal)`, so every tool and resource handler receives the
  principal of the HTTP request that carried the call.
- **Per-tool ACL** (`mcp/acl.go`): `toolACLPaths` maps every tool name to the REST path it
  mirrors, relative to `/api/clusters/{cluster}`, with `{server}`, `{proxy}`, `{setting}`,
  `{value}`, `{snapshot}`, `{task}`, `{topology}` filled from the arguments. `addTool`
  wraps each handler: it builds the URL and asks `ReplicationManager.AuthorizeMCP`, which
  runs `cluster.IsValidACLQuiet` with the login credentials, or the token principal
  (`tokenPrincipalFor`, scope through `tokenURLInScope`) for a token, so a token narrowed to
  `db-show` on one cluster sees over MCP exactly what it sees over REST. Denials are
  answered as tool errors and logged as `mcp_denied` in the security log.
- The REST topology endpoints (`/topology/servers`, alerts, logs, crashes, proxies) are
  served by the unprotected handler group, readable by any account with access to the
  cluster; the matching tools therefore map to the cluster's own URL (visibility), which
  keeps MCP at parity with REST rather than stricter.
- **Fail closed**: a tool without an entry in `toolACLPaths` is refused when authentication
  is on; `TestEveryToolHasAnACLMapping` keeps the map and the registry in sync.
- `list-clusters` and the `repman://clusters` resource only list clusters the caller may see
  (the cluster's public endpoint, which applies account membership and token scope);
  cluster resource templates are gated the same way.
- **Off-switch**: `mcp-auth-enabled=false` runs every tool unrestricted with a startup
  warning. It is the only way to use the `stdio` transport, which carries no bearer; with
  authentication on, `stdio` refuses to start.

## Review fixes (PR #1839 automated review)

- **Argument injection into the ACL URL**: `cluster.matchACLRules` matches rule patterns as
  substrings of the URL, so a tool argument such as `setting_value =
  "x/actions/rotate-passwords"` used to make the settings write pass with the
  rotate-passwords grant. `aclURL` now path-escapes every substituted argument and the
  cluster name (`aclArg`), so no argument can carry a `/`. Pinned by
  `TestACLURLEscapesArguments` (mcp) and `TestACLSubstringInjectionNeedsEscaping` (server,
  real cluster ACL). The REST side has the same substring design behind the
  `{settingValue:.*}` mux wildcard; anchoring `matchACLRules` is a separate change.
- **Cluster-less tools are declared, not inferred**: `list-clusters` is mapped with the
  `global:` form (any authenticated principal); every other tool is cluster-scoped and an
  empty `cluster_name` is refused before any handler runs (`TestClusterToolNeedsClusterName`).
- **Transport `both`** refuses to start with `mcp-auth-enabled` like `stdio` does (stdio
  carries no bearer); stdio is served through `NewStdioServer(...).Listen(ctx, ...)` so
  `Stop()`'s cancel really ends it.
- **Template/schema drift**: `cluster-bootstrap-replication` no longer references a
  `{topology}` argument the tool does not declare; `TestTemplatePlaceholdersAreToolArguments`
  checks every placeholder against the tool's input schema.
- Demo compose pulls `signal18/replication-manager:nightly` (no `mcp-server` tag is
  published).
- Regtest gate (T13): no `regtest/test_*.go` scenario drives the MCP write tools yet; the
  write paths were exercised by hand on dev3 (switchover refused/allowed by grant, cluster
  creation and provisioning). Tracked in #1837.

## Cloud18 tools (server_cloud18_mcp.go, mcp/tools_cloud18.go)

Repman-global tools mapped with the `global:<grant>` form in `toolACLPaths`: `addTool` asks
`AuthorizeMCPGlobal(principal, grant)` (grant held on at least one cluster, token narrowing
applied, a token needs the `*` scope; "" = any authenticated principal). Reads:
`get-cloud18-status`, `get-cloud18-register-status`, `get-cloud18-subscription`,
`list-cloud18-subscription-plans`, `list-cloud18-archive-offers` (the BO's S3 and archive
catalogue, `MarketplaceCatalogue`, see peer/MARKETPLACE.md §3), `list-cloud18-clusters-for-sale`,
`list-cloud18-infrastructures` (distinct `api-public-url` of the clusters put on the marketplace, `cloud18-shared`, whatever their sale workflow: an infrastructure whose only cluster for sale got a pending request or a sponsor used to vanish from the marketplace, #2386; the names listed are those still for sale). Actions
(`global-admin-show`): `cloud18-register`, `cloud18-register-confirm`, `cloud18-unregister`,
`cloud18-change-subscription`. Prompt `cloud18-onboarding`.

Registration goes through Cloud18 (#2159) and needs the person's Cloud18 password, which an
assistant never handles: `cloud18-register` and `cloud18-register-confirm` only answer where to
register (the GUI's Cloud18 settings or `replication-manager-cli register`). The registration
through the CRM (`startCloud18Registration`, `confirmCloud18Registration`, the confirm step) is
removed (#2671, `doc/implementation/server/CRM_CALLS.md`). The REST registration and
subscription endpoints now authorize with `isCloud18Admin` (`global-admin-show` on the
caller's effective grants, token narrowing applied; the literal `admin` login is still
accepted when no cluster is loaded) instead of the literal user name `admin`, which a narrowed
token of admin used to pass.

## Quote, options and creation of a cluster (server_cloud18_quote.go, server_cloud18_options.go, server_cloud18_infra.go)

Three MCP tools take the same request (`db_image`, `db_count`, `dbu` per database node,
`proxy`, `proxy_count`, `apps`, `apu`, and `topology` for PostgreSQL), normalized once by
`normalizeSpec`:

- `list-cloud18-cluster-options`: the possible values per dimension (flavor, image lines
  with LTS from `share/plugins/data/lts-versions.json`, topology per flavor, proxy, apps =
  the infrastructure's templates, DBU/APU range and free pool). The ranges are the constants
  `cloud18MaxDBCount`/`MaxDBU`/`MaxAPU`/`MaxProxyCount`, shared with the validation. An
  unreadable release table is said in `db_image_source`, never shown as a flavor without lines.
  Each topology carries `testedReleases` (#2165): per release (8.0.41, the running
  server's `version.ToString()`) and proxy, the latest regression test run reported to the
  Cloud18 CRM (`GET /api/instances/tested-setups`, `crmGetTestedSetups`, read with the
  instance's GitLab token; `testedSetupsAsOf` says when). The copy is kept for the
  self-service cache interval (`cloud18-self-service-cache-seconds`; 0 asks the CRM at every
  call), and on disk (`cloud18-tested-setups.json`, `writeConfigFileAtomic`) for restarts and
  CRM outages; the CRM is asked by one caller at a time, never under the cache lock, and at
  most once per interval when it fails; the disk copy is rewritten only when the answer
  changed (else once a day). A copy older than 7 days is not trusted.
  **Advice, not a gate** (Stéphane, 2026-10-25: discourage, never refuse): each topology says
  `tested` (yes / no / unknown) and stays `creatable`; `cloud18-create-cluster` builds any setup
  and adds `testedSetupWarning` to its plan and result when the setup is not covered by a
  passing latest run. The check resolves the requested image in the image list as provisioning
  does (`config.ImageCatalog()` + `Catalog.Resolve`: `mariadb:11.4` is 11.4.5, `latest`/`lts`
  through the list) and looks up flavor + topology + release + proxy (`none` matches the runs
  reported without a proxy only). The release itself counts when it has a run (a Percona
  build 8.0.46-37 is release 8.0.46); else the newest tested release under it (a line the
  list cannot resolve, PostgreSQL `17` covers 17.2.0). An image that resolves to no release
  (a pointer absent from the list) gets a warning. Deliberately not matched: the orchestrator
  (regression tests are functional, they gate on the topology) and the replication-manager
  version (the latest run wins). Upgrade runs (`from_db_version`, the release before the
  upgrade, set by the rolling upgrade tests) test an upgrade path and never count for the
  release they upgrade to.
  The runs are sent by every registered instance from its clusters in test mode (the `test` setting, switchable at runtime), one report per setup
  at the end of `RunAllTests` with the cluster's saved configuration (`<cluster>.toml` as kept
  on disk; nothing when over 256 KiB, a cut file would not parse), retried after 10 s and 60 s on a network error or 5xx, within 5 minutes per run (`regtestReportBatchMax`) (`crmPostRegtestResults`, the shape of the other `crmXxx` calls); the run fields are sent as they are and validated by the CRM. The setup server (`regtest.SetupServer`: the master, else the first server) names the flavor and release. The CRM consolidates the
  results of all users: it accepts the runs of any instance whose owner (GitLab or Keycloak
  token) holds the uri's live subscription, and shows which instance reported each run.
- `get-cloud18-cluster-quote`: one **choice per partner infrastructure** (from the for-sale
  list, `Cloud18Infrastructures`). Each choice carries the partner, its zone and its
  infrastructure description from peer.json (`cloud18InfraDefinitionOf`: platform, CPU, data
  centers, geo, bandwidth, certifications, SLA, dbops/sysops), then the quote from that
  infrastructure's `GET /api/cloud18/self-service`: units (DBU = db_count x dbu, APU, BKU),
  whether they fit the free pool, `canCreate` or the reason, and three monthly prices from its
  own unit prices (#2166), with the billing's formulas (`planUnitCost`):
  - `monthly.minimal`: every database node, proxy, app and the backups back to 1 unit, never
    under; the unused plan units at the under-commit price, unit price x (100 - undercommitPricePct)/100
    (clamped 0..100 like the billing);
  - `monthly.plan` (= `monthlyAtFullCapacity`): the plan fully used the whole month;
  - `monthly.overcommit`: the database borrowing floor(dbu x cap/100) DBU per node the whole
    month at the over-commit unit price, unit price x (100 + overcommitPricePct)/100. The cap is
    the `overcommit_pct` argument (0..100, 0 = no borrowing), else the infrastructure's
    `overcommitCapPct` (its `prov-db-overcommit-pct`), else 50.
  `overcommit` and `undercommit` give the unit prices. The self-service `prices` serve
  `overcommitPricePct`, `undercommitPricePct` and `overcommitCapPct`; a field absent from an
  older infrastructure makes that price `unknown: ...`, never a guess (a served 0 is a setting). The status read keeps a fixed list of fields
  (`selfServiceStatusOfTimeout`); `prices` and `poolBlocked` are on it. Each infrastructure is
  asked in parallel (`accessParallel`) with a 10 s deadline on the status read
  (`accessStatusTimeout`), and the quote waits 5 s at most for all of them
  (`cloud18InfrastructuresAccessWithin`, `accessAnswerTimeout`). An infrastructure whose health
  poll failed in the last 10 minutes (`PeerManager.HealthError`, `peerHealthTrust`) is not asked:
  its entry is that reason, at once. One that refuses the identity
  or does not answer in time stays a described choice with its reason and no price. Before
  (#2386), the login of an infrastructure that was gone waited 30 s (60 s with the password
  fallback) before the status read: one retired instance still listed for sale held every
  quote past the proxy's 30 s, and no quote at all reached the assistant. Sorted creatable
  first, cheapest first.
- `cloud18-create-cluster`: the plan with its quote, and with `confirm=true` the creation. A cluster created on OpenSVC with the ZFS storage template (`prov-db-disk-fs` zfs) gets the split path layout: an inherited `nosplitpath` db tag is dropped at its creation (`Cluster.SplitPathAtCreation`, an INFO event says why), never on an existing cluster.

**APU quoted = APU applied.** `prov-proxy-apu` is per proxy: each app holds 1 APU, the
proxies share the rest equally, rounded down, at least 1 each (`proxyAPUOf`).
`normalizeSpec` refuses an `apu` below apps + proxies and replaces it by what
`applyRequestedPlan` will reserve (`appliedAPU`), so the quote prices exactly that. Apps
whose template sizes above 1 APU are not counted yet.

**Pool verdict.** The infrastructure's `enabled=false` may come from its pool check, taken for
its default cluster; the quote re-takes it for the requested units. The status says so with
`poolBlocked` (machine-readable); an older infrastructure without the flag is read from its
wording (`reason == poolNote`). The per-user limit is checked from `remaining` when present,
and in every case by the partner itself at creation (`selfServiceCheck`).

**Room (#2212).** The quote fits the request against the room the creation check uses,
`InfraUnitPool.RoomDbu()` / `RoomApu()`: the free pool plus what the clusters for sale give
back above their floors (`forSaleDbu`, `forSaleApu` of the status pool, each field read on its own into
`InfraUnitPool`: a missing or non-numeric one is 0). Before, the quote read `freeDbu`/`freeApu` only, and refused an
infrastructure whose creation would succeed; the sales assistant followed it. The answer
carries `free` and `forSale`, and `roomNote` when the free pool alone is short. An older
infrastructure publishes no for-sale figure: 0, the free pool alone. The quote does not know
the borrowing `cloud18-self-service-clusters-can-borrow` allows at creation.

**Creation steps** (`Cloud18CreateCluster`): add the cluster; apply the requested plan through
`change-plan-units` (the partner's ledger and plan-increase script decide); **a refused plan
deletes the cluster** (`DELETE /api/clusters/actions/delete/<name>`) so none is left on a plan
nobody asked for, the answer says `leftover` when the delete fails; then per flavor:
- MariaDB, MySQL, Percona: `prov-db-image`, `addserver dbN/3306`, proxies on 3306,
  phpMyAdmin by default.
- Multi-master, 3, 5 or 7 nodes (3 by default; odd so that a majority exists; a partner with 3 data
  centers spreads them 1+1+1, 2+2+1 or 3+2+2 so that losing one keeps a majority; the placement is
  the partner's):
  `multi-master-wsrep` (Galera, MariaDB only) and `multi-master-grprep` (group replication,
  MySQL and Percona only). `topology-target` is set first (it turns on `MultiMasterWsrep` /
  `MultiMasterGrouprep`), then the db tag `semisync` is dropped and `wsrep` / `grouprep` added:
  the configurator only derives those tags from a running server, and the provisioning renders
  the replication settings from them. The provisioning bootstraps the replication (Galera:
  `--wsrep_new_cluster` on the bootstrap node; group replication: `BootstrapGroupReplication`
  on the first node). Master/replica keeps its 5-node limit; the quote tool takes `topology`
  too, so a 5- or 7-node Galera is priced the same way.
- PostgreSQL, the way pg-stream / pg-logical were built: `topology-target` first
  (`master-slave-pg-stream` default, `master-slave-pg-logical`, `active-passive` for one node),
  db1 from `postgres/postgres` and the others from `postgres/postgres-standby` (stream) or
  `postgres/postgres-peer` (logical) on 5432, as engine apps that register themselves as
  monitored servers (`registerEngineAppAsServer`); HAProxy write 5432 / read 5433; ProxySQL
  refused (MySQL protocol only); Adminer by default; the image is the templates'.
Then the cluster provision (databases, proxies, engine members) and each app's provision, in
the background.

**Identity.** A partner is asked as the caller (`peerIdentityFor`): an OIDC session logs in as
the user, a local admin with the instance's Cloud18 identity, an API token is refused (it holds
no credential for another infrastructure). This instance is called over the loopback with the
caller's own credential.

Tests: `TestQuote*` (the room: `TestQuoteCountsWhatClustersForSaleGiveBack`,
`TestQuoteOlderInfrastructureWithoutForSale`), `TestApplyRequestedPlan` (fake infrastructure:
per-unit difference, refusal), `TestCloud18SpecPostgres`, `TestCloud18SpecMySQLFamily`, `TestInfraDefinitionOfPeer`.

## Self-service clusters on an infrastructure (server_selfservice.go, server_cloud18_infra.go)

Decided 2026-09-25: a Cloud18 user may create a cluster on a partner infrastructure directly,
without the subscription / email-acceptance chain; the partner is only informed. Two sides.

**Partner side** (the infrastructure hosting the cluster), `server/server_selfservice.go`:

- Off by default: `cloud18-self-service-clusters` (server scope, GUI Cloud settings), and only
  when registered with Cloud18 and `prov-orchestrator` is `opensvc` or `kube`
  (`selfServiceCapable`).
- Limit: `cloud18-self-service-max-clusters-per-user` (default 3), counted per SSO identity as
  the clusters where that identity holds the `sponsor` role (`countSponsoredClusters`), so a
  malicious user cannot flood the marketplace listing. Dropping a cluster frees a slot.
- Enabled-script: `cloud18-self-service-clusters-enabled-script` (server scope), run by
  `runSelfServiceEnabledScript` inside `selfServiceCheck` after `selfServiceCapable` and before
  the per-user limit and the pool, and again by `selfServiceStatusFor` so the status endpoint
  tells the truth. argv = identity, orchestrator; env REPMAN_IDENTITY/ORCHESTRATOR/
  SPONSORED_CLUSTERS/NEEDED_DBU/NEEDED_APU/FREE_DBU/FREE_APU/BORROW_DBU/BORROW_APU.
  Non-zero exit or a 30 s timeout = veto, reason = first output line (or the error). Can only
  refuse more than the switch.
- Clusters for sale: `infraUnitPool` adds to `ForSaleDbu`/`ForSaleApu` each provisioned
  `cloud18-shared` cluster's plan above `Cluster.PlanFloorUnits` (1 DBU per database node; 1 APU
  per proxy and per running app instance, none for a stateful app or an engine that is a
  monitored server; an admin-locked plan whole; BKU never released). Only with
  `cloud18-self-service-clusters-can-consume-for-sale` (server scope, default true, #2212): off,
  both are 0, so the creation check, the enabled script's REPMAN_FOR_SALE_* and the quote see
  the free pool alone.
- Can-borrow: `cloud18-self-service-clusters-can-borrow` (server scope). `selfServicePoolCheck`
  returns `(borrowNote, err)`: when the plan pot is short and the flag is on, `CanBorrow` on the
  Database profile for the DBU and the Compute profile for the APU decides; both ok = created on
  borrowed capacity, `SelfServiceStatus.Borrowed = true` and the note carries the figures; either
  short = refused with "cannot borrow either". The cluster still gets the default plan, so the
  ledger shows the plan pot further overdrawn: the honest figure.
- Born dynamic: `selfServiceBornDynamic` runs in `handlerMuxClusterAdd` on the self-service branch
  before the first `cl.Save()`: on OpenSVC `prov-db-docker-run-args-limit` off (PG slice governs,
  no WARN0214), on Kubernetes on (requests/limits pair = the in-place Pod resizer's opt-in), then
  `prov-db-apply-dynamic-config` and `prov-db-dynamic-resource` on. Other orchestrators untouched.
  Tests: `TestSelfServiceCanBorrow`, `TestSelfServiceEnabledScript`, `TestSelfServiceBornDynamic`.
- `POST /api/clusters/actions/add/{name}` (`handlerMuxClusterAdd`) used to accept any
  authenticated user with no grant and never added the creator to the cluster. Now a local
  account needs `cluster-create` or `prov-cluster`; an SSO identity (JWT `AuthType=SSO`,
  i.e. a peer logged in with its Cloud18 GitLab credentials) without them goes through
  `selfServiceCheck`. Denials are logged `cloud18_self_service_denied`.
- No service plan: the cluster starts on the instance defaults `prov-db-dbu`,
  `prov-service-plan-apu`, `prov-service-plan-bku` (the `plan` field of the form is ignored
  for self-service).
- The creator becomes the `sponsor` of the new cluster with `selfServiceSponsorGrants`
  (`cluster-create-monitor cluster-settings cluster-delete cluster-show prov app-deployment
  db show proxy grant-show extrole token-create`): enough to populate, provision, use and drop
  it, nothing on other clusters, no `cluster-create` (so no further clusters through that
  account). The account has an empty password (SSO-only) and is persisted through
  `api-users-acl-allow-external` + `SaveAcls()`.
- Partner informed: security event `cloud18_self_service_cluster`, cluster WARN log, mail to
  `mail-to` when SMTP is configured (`notifySelfServiceCluster`).
- **ResourceManager pool gate** (`selfServicePoolCheck`, `server_infra_pool.go`): a new
  cluster reserves the default plan of a master and a replica (2 × `prov-db-dbu`) plus
  `prov-service-plan-apu`; it is refused when the infrastructure pool cannot hold it. Pool =
  capacity (unique agents summed, `resource-manager-infra-*` overrides winning, binding axis
  through the DBU and APU profiles) × `resource-manager-infra-quota-pct` − Σ every cluster's
  plan (`GetPlanDbu`, `AppPlanByCluster`). The capacity inputs are shared with
  `/api/global/resources` (`infraCapacityInputs`). An unknown pool (no agent observed, no
  override declared) does not gate; the status says so (`poolNote`). Status carries
  `neededDbu`, `neededApu`, `pool{usable,planned,free}`, `poolOk`.
- `GET /api/cloud18/self-service` (both routers) answers `SelfServiceStatus` for the caller:
  enabled/reason, orchestrator, limit, used, cluster names, remaining, default units.

**Consumer side** (the instance of the user, driving the assistant),
`server/server_cloud18_infra.go`, tools in `mcp/tools_cloud18.go`:

- `cloud18-create-cluster` (infrastructure = `api-public-url` from
  `list-cloud18-infrastructures`, cluster_name, db_image default `mariadb:lts`, db_count
  default 2, proxy `haproxy`|`proxysql`|`none`, apps = template names, confirm). ACL
  `global:global-admin-show`.
- `peerLogin` logs into the infrastructure with this instance's Cloud18 GitLab credentials
  (same as the dashboard peer proxy, `PeerLogin`); the infrastructure only accepts URLs known
  to `PeerManager` (`HasPeerURL`). The bearer of that session is the SSO JWT the partner
  evaluates.
- `confirm=false` (default) is a dry run: normalized spec, planned services, and the
  infrastructure's `GET /api/cloud18/self-service` for this identity (refused reason or
  remaining slots). `confirm=true` runs: `POST clusters/actions/add/{name}` (no plan) →
  `settings/actions/set/prov-db-image/<image>` (best effort: a partner may pin the
  image as immutable, the result then carries `dbImageNote`) → `actions/addserver/dbN/3306`,
  `.../<proxy>1/3306/<proxy>`, `POST .../<app>N/80/app/<template>` with **short host names**
  (the infrastructure appends `.<cluster>.svc.<orchestrator cluster>` itself; a dotted name
  gets the suffix twice and never resolves, seen on dev3) → `services/actions/provision`,
  which is synchronous on the infrastructure (waits for the databases, bootstraps
  replication, minutes) and covers databases and proxies only, then
  `POST apps/<app id>/actions/provision` for each app (ids resolved from `topology/apps`, the app routes take the id, not the name) (`ProvisionServices` does not provision
  apps): all of it runs in a goroutine with a 20-minute timeout per call and the outcome
  goes to the log, the tool answers at once with the steps done. On an earlier failing step
  the result carries `failedStep`, so a partial creation is visible and can be dropped by
  the sponsor.
- Found while validating on dev3 and fixed in `handlerMuxClusterAdd`: the handler blanked
  the external ACL strings but kept the inherited external credentials, so the Cloud18 git
  user "existed" and went through `UpdateUser` (which cannot add an entry) and ended up a
  visitor with every grant discarded on the cluster it had just created. The external
  accounts are now reset (credentials, secret and ACL) before admin and the Cloud18 user are
  re-added. Also: a self-service sponsor is a **passwordless** account
  (`cluster.AddSSOOnlyUser`), because `IsLocalOnlyAccount` makes any password-protected
  account unusable by the oidc ACL check; and holding `prov-cluster` only as a sponsor does
  not open the ordinary creation path (`holdsProvClusterOutsideSponsorship`), or the limit
  would end after the first cluster.
- `get-cloud18-cluster` (infrastructure, cluster_name): flags, servers, proxies, apps through
  the same session, to follow the provisioning. ACL: any authenticated principal.
- `cloud18-create-cluster-token` (infrastructure, cluster_name, label, grants, expire_days):
  the answer to "how does the assistant operate the cluster it just created": tokens never
  cross infrastructures, so the sponsor mints one **on the infrastructure** (`POST
  /api/tokens` through the peer session, scope = that cluster, grants = the sponsor's ∩
  requested; the sponsor grants include `token-create` for this reason) and the tool returns
  the token once plus `mcpServerConfig` (the infrastructure's `/api/mcp/sse` with the bearer)
  to add as a second MCP server. ACL `global:global-admin-show`. Nothing is stored here.

Tests: `server/api_token_test.go` `TestSelfServiceRules` (off by default, orchestrator gate,
sponsor account shape, per-identity limit, status); `mcp/acl_test.go` mapping completeness.

## Not done

- The consumer tools are not covered by an end-to-end unit test (they need a live partner);
  validated by hand against dev3.

- The standalone `sse` transport stays plain HTTP: bind it to localhost, or use the default
  `api` transport which rides the HTTPS listener.
- The gRPC API and the web terminal remain login-JWT only, as noted in
  `doc/implementation/security/API_TOKENS.md`.

## Tests

`mcp/acl_test.go` (fake provider: mapping completeness, URL building, tools/call refused
without principal or grant and passed with it, visibility of clusters, middleware 401 and
security event); `server/api_token_test.go` `TestMCPAuthenticateAndAuthorize` (token
authenticates, scope and grants applied, revoked token refused).

## Tool naming rules (2026-10-01)

Set with Stéphane after three renames in a row ("we need rules"): (1) reads are
`<verb>-<domain>-<object>` with `list-` for several entries, `get-` for one object, `check-`
for a verdict; (2) actions are `<domain>-<verb>[-<object>]`; (3) domains are the API's,
`cluster`, `database` (never "server", to contrast with `proxy`), `proxy`, `cloud18`;
(4) product words only (`local` / `archive` backups, never `restic`); (5) parameters
`cluster_name`, `server_name` (host:port), `proxy_name`, `task_id`; (6) one tool = one REST
route in `acl.go` (`TestEveryToolHasAnACLMapping`). No aliases: the tools were not in a
release when renamed. The user doc states the same rules under 3.8.6.

## Alerts and logs per module (2026-10-01)

`get-cluster-alerts` reads the four state machines (`GetStateMachine()` = ha,
`WorkloadStateMachine`, `SecurityStateMachine`, `SchemaStateMachine`), `module` selects one or
`all` groups them; a nil machine answers empty lists. `list-cluster-logs` mirrors
`/topology/logs/{logType}` through `GetWebLogsByType` and filters in `filterLogEntries`:
minimum `level` (default warning; STATE/ALERT rank as warning so they are never hidden),
`module` by tag name (`config.GetTagsForLog`, exposed in each entry instead of the id),
`limit` newest first (the ring buffers hold the newest at index 0, empty slots skipped).
Why: the assistant's context is the scarce resource; a 200-line INFO dump hides the one
WARN that matters, and the module in an alert names the log to open next.
Test `TestFilterLogEntries`.

## Rolling tools and the release table (2026-10-01)

`cluster-rolling-reprov`, `cluster-rolling-jobs-upgrade` and `cluster-rolling-upgrade` join
`cluster-rolling-restart` on the `/actions/rolling/{action}` route; all four are asynchronous
like the API (the restart tool used to block the MCP call for the whole operation).
`cluster-rolling-upgrade` takes a `target`, a method of the configurator's image list:
`patch` (newest release of the current line), `next-minor`, `next-lts`, `next-major`,
`last-lts`, `version` (+ `version`), and `confirm`. Without confirm it answers
`Cluster.PlanRollingUpgrade` (the same plan as `GET /actions/rolling/upgrade/plan`): current
line from the master's running version, target release from the list (never a registry
lookup, `doc/implementation/cluster/DATABASE_IMAGE_PINNING.md`), what `prov-db-image`
declares afterwards, node order, warnings (major = mariadb-upgrade, no rolling way back,
non-LTS line, not in the list, pinned image, on-premise = script path) and the `steps`. With confirm it runs `Cluster.PrepareRollingUpgrade` (declare, pin the definitions on the
target release, push them node by node on OpenSVC; refused on an immutable pin) and starts
`RollingUpgrade`, exactly what `POST /actions/rolling/upgrade?target=` does. A rolling restart never changes the image (#1861). The
declared image is resolved to a release before the push (`ResolveDatabaseImage`, the service
definition never carries a pointer, `doc/implementation/cluster/DATABASE_IMAGE_PINNING.md`);
the plan reports `targetRelease` (what the target tag points at today) and `currentRelease`. The release table `utils/releases/lts-versions.json`
(lts + published lines per flavor) is shared with plugin-score-lts and overridable from
`<share>/plugins/data/lts-versions.json`. Tests `TestResolveTargets`, `TestRollingUpgradePlan`.
The doc tables are regenerated with `doc/implementation/mcp/gen_tool_tables.py`.

## App tools and phpMyAdmin by default (2026-10-02)

Domain `app`, one tool = one route: `list-app-templates` (`GET /templates/apps`: the
repository cache of `prov-app-template-repo` plus the cluster's local templates, names as
template paths such as `phpmyadmin/phpmyadmin`), `list-cluster-apps` (`GET /topology/apps`,
with each app's `url` and, when the app asked the cluster for a database (#1870), its `db` object), `app-add` (`POST /actions/addserver/{name}/{port}/app/{template}`,
a short name resolves against the list, an unknown template is refused, never turned into a
docker image), `app-provision` / `app-unprovision` (`/apps/{app}/actions/...`, OpenSVC,
asynchronous). `App.URL` (`GetPublicURL`): the protocol and CNAME of the primary route once
the app has one (`https://<app>.<cluster>.<subDomain>-<zone>.<domain>.cloud18.io/`), else
the internal `http://host:port/`; refreshed every tick, in the topology JSON for the GUI.
Lifecycle (2026-10-02): `app-start`, `app-stop`, `app-restart` (`POST /apps/{app}/actions/start|stop|restart`, optional node) and `app-resize` (`prov-app-units` through `/apps/{app}/settings/actions/set/prov-app-units/{value}`: the plan in whole units, cores/memory/disk at the ratio; the answer says a reprovision is needed to apply it, since `OpenSVCProvisionAppV3` reuses an existing service definition).

`cloud18-create-cluster` deploys `phpmyadmin` by default (`apps=none` to opt out), resolves
the app names against the infrastructure's `appTemplates` (the self-service status now
carries them with the identity `domain` / `subDomain` / `zone` / `gatewayDomain`), refuses
a template the infrastructure does not have, and answers `apps: [{name, template, url}]`,
the URL the template's primary route gives once provisioned.

## The DuckDB analytic child (2026-11-27)

A DuckDB child is an analytic child (`doc/implementation/cluster/CDC_CORE.md`, "The DuckDB
child") of destination `duckdb`. No tool of its own creates it: `cluster-create-child`
(`/actions/create-child`) with `destination=duckdb` and `tables` is the route, its plan
(`confirm=false`) gives the image `ghcr.io/mariadb/duckdb:<parent release>` and one database.
The three routes of the denormalize mode's indexes get one tool each (rule 6):

| tool | route | grant |
|---|---|---|
| `list-cluster-analytic-indexes` | `GET /replication-plugin-index-list` | cluster-settings |
| `cluster-set-analytic-index` | `POST /replication-plugin-index-actions/put` | cluster-settings |
| `cluster-remove-analytic-index` | `POST /replication-plugin-index-actions/remove/{index}` (`index_name`) | cluster-settings |

They call the cluster methods the REST handlers call (`PutReplicationPluginIndex`,
`DeleteReplicationPluginIndex`, the pinned list refused). The object is `analytic-index`, the
product's word (the GUI's Analytic Child settings), not the implementation's
`replication-plugin`. The instructions carry the flow in a few lines, and the prompt
`deploy-duckdb-child` (parent, tables) walks it: logical backup, plan, yes, create, states.

No read tool for the feed (lag, GTID, last merge): the feed is shown as a replication link by
the replication interface's CDC backend, which reads `Cluster.AnalyticFeedStatus()`; its tool
will be that interface's. Until then the states CINF0017 and CINF0030 (`get-cluster-alerts`)
carry it.

## Annotations, calls in process, the start of a cluster's services (2026-12-18)

- **Annotations.** mcp-go gives every tool the protocol's defaults: `destructiveHint` true,
  `readOnlyHint` false. A client therefore had to treat every tool, a read included, as
  destructive. `addTool` now sets the hints on the tools themselves (`annotate`):
  - a read tool (`get-`, `list-`, `check-`) is `readOnlyHint` true;
  - the acting tools that neither stop, remove, overwrite, rewire nor charge anything are
    `destructiveHint` false (`toolNotDestructive`: a start, a backup, a setting the settings page
    changes, a creation);
  - every other tool stays destructive.

  `TestToolAnnotations` pins them; a name in `toolNotDestructive` that is no tool fails it.
- **Calls in process** (`mcp/call.go`, Vigie's cards, ASSISTANT_PLUGIN.md § Actions through MCP):
  `CallToolAs(ctx, principal, tool, args)` runs a registered tool's own handler after its ACL
  (`checkTool`, the check the wrapper of `addTool` makes).
  - The ACL always runs, even with `mcp-auth-enabled` off: that setting exists for the
    unauthenticated stdio transport, never for the GUI's users. The context carries `forcedACL`,
    which `authorize` honours too, for the checks a handler makes itself (the start's per-service
    rights).
  - The principal is the session's own, through `AuthenticateMCP`, so the MCP's sign-in rules apply
    (a Cloud18-only instance refuses a local password session, as for an MCP client).
  - `Tool(name)` describes a tool to such a caller: its parameters, the required ones, and its
    hints.
  - `ToolURL` is the REST URL a tool mirrors, for the rights an offer checks.
  - What Vigie can do, an MCP client can do, with the same rules.
- **Every acting tool call is logged** (`logCall`, F11): in the cluster's log, the tool, the
  principal and the arguments. A secret setting's value, and any argument named password, secret
  or token, is masked (F10). Read tools are not logged.
- **The call log** masks, whatever its case (F10):
  - an argument whose name holds pass, pwd, secret, token, credential, auth, bearer or key
    (`secretArgument`). Over-masking a log line is the safe side: an argument such as `key_name`
    is masked too;
  - a secret setting's value;
  - everything from `://` to the last `@` of a URL or DSN, its user and password, one that holds an
    `@` or a `/` included. The last `@` of the whole value is used: a URL followed by text that
    holds an `@` (`https://host/x?mail=a@b`) is masked up to that `@`, the safe side for a log.

  Each value is written on one line (a newline is escaped, never a line of its own) and cut at
  200 bytes on a character's boundary (`logValue`).
- **`cluster-start`, `cluster-stop` and `get-cluster-services`** (`/services/actions/start` and
  `stop`): the start of a cluster's failed services, and the stop of its running services with the
  failover held (CLUSTER_SERVICES_START.md). `cluster-start` is not destructive, and `cluster-stop`
  is. `get-cluster-services` reads the outcome of the last start or stop.

