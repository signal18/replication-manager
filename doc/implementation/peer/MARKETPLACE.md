# Peer Marketplace & Cross-Repman Health (Cloud18)

How independent replication-manager instances ("peers") see each other: how a
partner running *their own* repman can **manage a cluster you delegate to them**
and see its status **live**, and how clusters **offered for sale** on the
marketplace are advertised **asynchronously** (git-pull cadence, no live polling).

> Scope: the `peer/` package (`PeerManager`, `PeerClient`) and its callers in
> `server/` (`server_peer.go`, `server_git.go`, `api_register.go`). The Back
> Office (BO) that aggregates and ships `peer.json` is a separate, private
> service and is referenced here only by its contract (the shape of `peer.json`
> and the git `.pull` cadence) — no BO internals.
>
> Prerequisite: everything here assumes the repman has already **joined Cloud18**.
> For how a repman registers (domain ownership, the config/`-pull` repos, first
> config-repo bootstrap), see [Cloud18 registration](../cloud18/REGISTRATION.md).

---

## 1. Two relationships, two very different status paths (read this first)

There are **two distinct ways** one repman relates to another peer's cluster, and
they have **opposite** freshness requirements. Conflating them is the root of the
scaling problem in §6.

| Relationship | How it's declared | Who sees it | Status freshness |
|--------------|-------------------|-------------|------------------|
| **Delegated / shared** | You add the partner's **user email** to the cluster's ACL (`api-credentials-acl-allow-external`) | Only that partner (the user in the ACL) | **LIVE** — the partner's repman polls it directly |
| **For sale (marketplace)** | You mark the cluster `cloud18-shared` (and no sponsor claims it yet) | **Every** registered repman that pulled the catalog | **Asynchronous** — refreshed on the BO's git-pull cadence via `peer.json`, staleness is fine |

**Delegation is the live case.** You *delegate management* of one of your own
fleet clusters to a partner by sharing a user email onto that cluster. The
partner, from inside *their* repman, needs to see it as if it were their own:
real-time status, and the ability to enter it and act. That legitimately warrants
a direct, live connection to your repman.

**For-sale is the async case.** A cluster on the marketplace only needs to
advertise "here is a cluster, here is roughly its health, here is the plan" to
prospective buyers. A buyer browsing the catalog does **not** need a live socket
to the seller — the BO already collected that cluster's status once and shipped it
in `peer.json`. Refresh happens when the catalog is next pulled. That is by design
and entirely sufficient.

Keeping these two paths separate is what keeps the system from fanning out into
an O(N²) mesh (§6).

---

## 2. Data model (`peer/peer.go`)

A peer cluster is one entry parsed from `peer.json`:

```go
type PeerCluster struct {
    ApiPublicUrl                 string // reachable API of the hosting repman
    ClusterName                  string
    Cloud18Shared                bool   // offered on the marketplace
    Cloud18SubscriptionPlan      string // "free" | "support" | "support-services" | "partner" | "developer"
    ApiCredentialsAclAllow       string // local ACL grants  "user:pass:cluster:roles,..."
    ApiCredentialsAclAllowExternal string // cross-repman ACL grants (the "shared user email")
    RepmgrVersion                string
    // ... status fields filled by the health poll ...
}
```

`PeerManager` maintains the derived indexes:

| Field | Meaning | Populated by |
|-------|---------|--------------|
| `PeerURL` | de-duplicated set of every peer API URL | `AddOrUpdatePeer` |
| `PeerClusters` | all clusters keyed by hash id | reload |
| `PeerUserClusters[email]` | **clusters a given user email may access** = the *delegated/live* set for that user | `ReloadUsers` |
| `UserClusterAccess[email]` | same membership as a presence set (access check) | `ReloadUsers` |
| `PeerForSale[hash]` | **clusters on the marketplace** = the *async* set | `ReloadUsers` |

### How the split is computed — `ReloadUsers` (`peer.go:288`)

For each cluster, `ReloadUsers` walks its ACL
(`ApiCredentialsAclAllow + "," + ApiCredentialsAclAllowExternal`), and for every
granted user:

```go
pm.UserClusterAccess[uname][hashID] = struct{}{}
pm.PeerUserClusters[uname][hashID]  = pc      // this user can see/manage this cluster
```

The cluster starts as `forSale = pc.Cloud18Shared`, but it is **demoted out of the
for-sale set** the moment a granted user carries a `sponsor` or `pending` role:

```go
if forSale {
    if strings.Contains(roles, "sponsor") { forSale = false; continue }
    if strings.Contains(roles, "pending") { forSale = false; continue }
}
...
if forSale { pm.PeerForSale[hashID] = pc } else { delete(pm.PeerForSale, hashID) }
```

So a shared cluster that a partner has actually **claimed / been delegated**
(sponsor) is no longer "for sale" — it is now *delegated*, and it lives in that
partner's `PeerUserClusters`, not in `PeerForSale`. This is exactly the §1 split,
expressed in code: **delegation ⇒ `PeerUserClusters` (live); pure marketplace ⇒
`PeerForSale` (async).**

### 2.1 Fleet identity and the `admin` ≡ SSO-user rule

Three identity rules define what "my fleet" and "my cluster-peers" mean:

1. **Fleet = same registering user.** Multiple repman instances that register with
   the *same* `Cloud18GitUser` (the cloud18-gitlab / SSO user) are one fleet.
2. **Local `admin` ≡ that instance's registering SSO user.** For marketplace/peer
   identity, the built-in local `admin` API account stands in for the instance's
   `Cloud18GitUser`.
3. **My cluster-peers** (the live-pollable set) = my fleet (rule 1) **+** every
   cluster a partner has delegated to me (my user email in *their*
   `api-credentials-acl-allow-external`). This is `PeerUserClusters[Cloud18GitUser]`
   unioned with the connected users' sets (§6).

**The gap this exposes.** `SaveAcls` (`cluster_acl.go:143`) builds each cluster's
external ACL from `api-credentials` + `api-credentials-external`, so the entry that
ships in `peer.json` for an instance's *own* clusters is the literal local **`admin`**
(default `admin:repman`, `server.go:655`) — never the SSO email. `ReloadUsers`
(`peer.go:288`) then keys `PeerUserClusters["admin"][hash] = pc` verbatim, with no
`admin` → `Cloud18GitUser` resolution. Two consequences:

- **Own fleet is invisible to the SSO-keyed scope.** Your clusters sit under
  `"admin"`, but the live scope looks them up under your `Cloud18GitUser` email →
  no match (rule 1 unrealized).
- **`admin` collides across fleets.** Every instance's local admin is the same
  literal string, so `PeerUserClusters["admin"]` conflates unrelated fleets — an
  over-scope that re-introduces the fan-out.

`PeerCluster` carries `Cloud18Domain` but **not** the hosting instance's
`Cloud18GitUser`, so the resolution cannot be done repman-side today — the
identity has to travel with each peer cluster (BO stamps it into `peer.json`, or
repman substitutes its own admin for its own `Cloud18GitUser`). This is a
prerequisite for the §6 scope to be correct.

---

## 3. Where `peer.json` comes from (the async backbone)

`peer.json` is produced by the **BO**, which aggregates the status of every
`cloud18-shared` cluster across the fleet **once per collection cycle**, and ships
the file to each registered repman through the git config channel (the `.pull`
repo). On the repman side it lands at:

```
<datadir>/.pull/peer.json
```

`server_git.go` reloads it after each git pull and calls
`PeerManager.BatchUpdateClusters(...)`. **This is the marketplace's normal,
sufficient status path**: every for-sale cluster's health reaches every browsing
repman here, at git-pull cadence, with zero cross-repman connections. The buyer
sees "cluster X, healthy, partner plan" without anyone opening a socket to the
seller.

### Design goal: the sale must show *fast*

The whole reason the marketplace is served from `peer.json` is speed of the **sale
process**. When a prospective buyer opens the catalog, every for-sale cluster and
its status is **already local** — the listing renders instantly, with **zero**
live calls to sellers. Freshness is intentionally traded for speed: the status is
as recent as the last BO collection / git pull, and that is fine for a sales
listing (the operator explicitly does not need real-time health to browse what's
for sale).

Live-polling for-sale clusters would *defeat* this goal, not improve it: the
listing would block on N remote `/api/health` calls and stall on any slow or dark
seller (precisely the failure in §6). So **"show the sale quickly"** and **"never
live-poll for-sale clusters"** are the *same* requirement — the async path is what
makes the sale fast, and live polling is what made it hang. Live status is reserved
for clusters you *own or were delegated* (§4–§5), where you actually operate them.

### The S3 and archive catalogue (`marketplace-s3.json`, `marketplace-archive.json`)

The same channel carries the partners' storage offers. The BO's `inject_peer.sh` builds two
lists from its `partner_archive_offers` table and pushes them, the same for every instance,
next to `partners.json`:

- `.pull/marketplace-s3.json`: the S3 storages, in `S3Provider` fields (`name`,
  `providerSource`, `endpoint`, `region`, `cloud18Sso`) plus `title`, `partner`, `auth`
  (`cloud18-sso`, `cloud18-keys`, `partner-token`), `storageClass`, `dc`, `dcLocation`;
- `.pull/marketplace-archive.json`: the archive offers, with their plugin, the S3 storage of an
  S3 offer (`s3Provider`), access kind, data center and prices (`priceEurMonth` per `sizeUnit`,
  `priceEurBauMonth`, `retrievalCostEurGib`; null when the BO has none, never 0).

Public fields only: they reach every instance and its config repo, so no key, cost, markup or
commission, and no endpoint in the archive list (a PBS endpoint is its tenant's). A cluster's
own access to the offer it chose is per cluster (`inject.toml`), not in the catalogue.

`LoadMarketplaceCatalogue` (`server_git.go`) reads them at start and after each pull, with
the change detection of `partners.json` (`readPullJSON`: modification time, then checksum). A
new version that does not decode keeps the list read before; a file the BO no longer pushes
empties its list. The catalogue is held in an `atomic.Pointer` (the MCP reads it while a pull
replaces it), never copied into the config: the BO stays its single source. A release that
does not read these files ignores them (`.pull` is read by name; the one directory scan,
`normalizePullPluginSymlinks`, skips files).

Exposed by the MCP tool `list-cloud18-archive-offers` (any authenticated principal), which
the website's sales assistant calls to propose the archive offers with their prices.

In the GUI and the API, `GET /api/clusters/{cluster}/archive-offers` (`api_archive_offers.go`,
grant `cluster-show-backups` like `archive-list`) gives each archive offer with its S3 storage,
whether the cluster already has that S3 provider (`added`) and whether it can use the offer now
(`usable`, else `reason`):

- a storage reached with the Cloud18 SSO (`cloud18Sso`) is usable on a replication-manager
  connected to Cloud18 (`Cluster.Cloud18SSOReady`): it needs no key, the storage gives the
  cluster short-lived keys for a folder of its own (`archiveBucketFolder`);
  The catalogue gives the storage's `bucket` (each identity has its own folder in it); a storage
  without one is not usable yet;
- an offer whose keys Cloud18 issues (`auth = cloud18-keys`, the OVH S3 offers) is
  `requestable`: **Request** adds its name to the cluster setting
  `cloud18-archive-offer-requests` (comma-separated). The BO harvests it, creates the cluster's
  own bucket and S3 user with the OVH API, and writes an `[[s3-provider]]` block (name of the
  catalogue's storage, endpoint, region, `bucket`, keys) in the cluster's `inject.toml`. Once
  applied, the provider is there: the offer is `added` and `usable`. Until then it is
  `requested`. The keys reach the instance in clear in its private `-pull` repo (accepted for
  these per-cluster, per-bucket keys); replication-manager saves them encrypted;
- an offer the catalogue marks `requestable` that has no S3 storage (a PBS offer, `archive-pbs`):
  **Request** adds it to the same setting; the BO creates the cluster's own token on the partner's
  datastore and delivers an `[[archive]]` block of the offer's name (base URL, datastore, the cluster's
  namespace, token, fingerprint) in the cluster's `inject.toml`. The archive is added, not attached.
  The offer is then `added` (an archive of its name and plugin) and `usable`; the GUI says the archive
  is in the list, to attach;
- any other offer is "on request": the BO does not deliver it yet.

An S3 provider has an optional `bucket` (`[[s3-provider]]` key `bucket`, `S3Provider.Bucket`):
an archive on it that names no bucket uses it (`archiveBucketFolder`). An edit that does not
send it keeps it.

The archive settings show the offers ("Cloud18 offers"). **Use** adds the storage through the
existing `s3providers/add` (no write path of its own: `cloudSso`, no key, the role computed by
`minioRoleArn`) and opens the archive form preset with the offer's plugin, its name and that
`s3-provider`; the form's `s3-provider` setting is a choice among the cluster's S3 providers.
The archive is added by `archive-actions/add` as any other.

---

## 4. Health-poll modes (`cloud18-peer-health-mode`)

Beyond the async `peer.json`, repman can *actively* poll peer `/api/health`
endpoints. The mode selects **what gets polled live**:

| Mode | What it polls live | Use |
|------|--------------------|-----|
| `pulling` **(default)** | nothing extra — trusts `peer.json`; only fills in peers whose `RepmgrVersion` is still unknown (`GetHealthStatusForUnknownVersions`) | ordinary registered clients browsing the marketplace |
| `smart` | the caller's **own fleet + delegated clusters** (`PeerUserClusters` for the registered user + active users) — **not** the for-sale catalog | partners who host/delegate clusters and need live status |
| `peering` | **every** peer URL (`GetAllHealthStatus`) | legacy full-mesh; heaviest |

### Default and partner auto-promotion

The shipped default is **`pulling`** (`server/server.go`, `cloud18-peer-health-mode`
flag). A plain registered client that merely *reads* the marketplace must not open
live connections to every seller — it just consumes `peer.json`.

`partner`-plan instances *do* run their own fleet and benefit from live
cross-repman status, so the default is **auto-promoted to `smart`** for them (an
explicit non-default mode is always respected):

- at config load — `server/server.go` `InitConfig`, before `NewPeerManager`;
- at registration — `server/api_register.go` `persistInstanceSubscriptionPlan`,
  when the plan is (re)confirmed as `partner`, also flipping the live
  `PeerManager.HealthMode`.

The point of the default: **the more repman clients register and receive the
for-sale catalog, the more of them would otherwise start polling every seller.**
Defaulting to `pulling` and promoting only partners bounds live polling to *within
a partner fleet* instead of across the whole registered population.

---

### 4.1 Live connect: the session, and why a peer is not connected

After a peer's public health answers, the poll connects to it (`connectPeer`): without a
session it logs in (the instance's realm token, its password only when allowed, #2327), then
pulls the peer's `/api/clusters` into the rows (`GetClusterDetails`, `DirectUpdate`).

- **A session the peer no longer knows is dropped.** A peer's restart ends the sessions it gave;
  before, the poll logged in only when it held no session, so it sent the dead one forever (401)
  and the peer stayed disconnected until this instance restarted. `GetClusterDetails` now drops
  the session on a 401 (`ClearSession`), and the next poll logs in again.
- **Why a peer is not connected is a tracked state:** `PeerNodeStatus.ConnectionError` ("login: …"
  or "clusters: …", bounded to 300 characters, empty once connected), next to `Error` (health).
  The poll used to drop both errors (`_ =`), and the peer package has no logger: no log level
  showed them. The peer view shows "Not connected" with the reason (orange: health answers, no
  session), before an old `DirectUpdate`, which is not "connected".

## 5. Entering a delegated cluster (request forwarding)

Live visibility is only half of delegation; the partner also needs to *act* on the
cluster. `server_peer.go` forwards an authenticated request to the hosting repman:

- `PeerLogin` — authenticates to the peer with the shared user's credentials
  (`PeerUser`/`PeerPassword`) and caches the token per peer.
- `PeerRequestForwarder` — proxies the API call to `ApiPublicUrl` and streams the
  response back, so the partner drives the remote cluster from their own GUI.

Both set `req.Close = true` and close response bodies — they are request-scoped and
do **not** hold persistent connections (contrast §6).

> Design note (Stephane): forwarding the hosting repman's URL to the client is
> acceptable, but it should happen **at cluster-entry time**, not eagerly for every
> advertised cluster. Live wiring belongs to *entering* a delegated cluster, not to
> *listing* the marketplace.

---

## 6. The invariant, and the health-check leak that breaks it

### The invariant

The rule is **not** "never ping a for-sale cluster." It is:

**A for-sale cluster is live-checked only by a repman whose connected user has a
relationship to it — never by one merely browsing the catalog.**

The subtlety is the **sale workflow**. A pure catalog listing must never be pinged.
But the moment a user *enters the sale workflow* for a cluster — requests it (gains
a `pending` role) or is granted it (`sponsor`) — that user needs to watch it live
as it becomes theirs, so it *must* be pinged for them. That is not an exception to
the scope; it is the scope working.

The scope is the **union of `PeerUserClusters[u]` over the connected users** — the
registering user (`Cloud18GitUser`) plus every user with an active dashboard
session (`getActiveSessionUsers()`, i.e. a live `GitToken`). Poll what someone
actually logged in has a relationship to; nothing else. This encodes the rule
exactly, because `ReloadUsers` (`peer.go:304-315`) makes `pending`/`sponsor` flip
`forSale = false` — **removing** the cluster from `PeerForSale` **and** keeping it
in that user's `PeerUserClusters`:

- **Catalog for-sale** (no connected user has pending/sponsor) → in `PeerForSale`,
  in *no* connected user's set → **pinged by no one**.
- **In sale workflow** (a connected user is `pending`/`sponsor`) → *out* of
  `PeerForSale`, *in* that user's `PeerUserClusters` → **pinged live for them**.

**Precisely, for a fresh instance:** zero seller connections while browsing. The
moment a user here instantiates a sale workflow, it connects to **exactly that one
seller** (the cluster in the workflow) — never the rest of the catalog. And *who*
instantiated it decides whether it keeps polling while nobody is connected:

- **the registering/SSO user** (`Cloud18GitUser`) → the cluster is in the
  **always-on** set (`GetHealthStatusForActiveUsers` includes `registeredUser`
  unconditionally, `peer.go:391`), so it's polled every cycle even with no dashboard
  session — this is what lets you be **alerted on a master failure** of a cluster
  you own or manage without being logged in;
- **a session sub-user** → polled only while that user is connected.

So the always-on scope is *own registering identity + everything delegated to it*
(fleet + managed clusters), and active-session users' clusters are additive on top.
No `PeerForSale` blocklist is needed — scoping to this set is both the exclusion
(catalog) and the inclusion (sale workflow / delegation). `GetHealthStatusForActiveUsers`
(`peer.go:385`) already builds exactly this set (`relevantURLs`); the bug was that
it was the **only** poller that did.

### Where the scope was (and wasn't) applied — before the fix

Polling was kicked off from **two triggers**, each choosing a poller by mode. Only
one cell of the matrix was correctly scoped:

| Trigger | `pulling` | `smart` | `peering` |
|---|---|---|---|
| **Timer** — `dispatchPeerHealthPoll` (has session users) | `GetHealthStatusForUnknownVersions` — flat `PeerClusters` | `GetHealthStatusForActiveUsers` ✅ **scoped** | `GetAllHealthStatus` — flat `PeerURL` |
| **Reload** — `BatchUpdateClusters` (on `peer.json` change) | `GetHealthStatusForUnknownVersions` — flat | `GetAllHealthStatus` — flat | `GetAllHealthStatus` — flat |

Every other cell walked the flat `PeerURL`/`PeerClusters` maps — for-sale included.
The default (`pulling`) reload path polled **every** unknown-version cluster, so a
brand-new browsing repman broke the invariant the moment any for-sale cluster ran
an older repman.

### Symptom

Observed in production: one repman went unresponsive with ~14,000 goroutines and
~6,900 TCP connections wedged against a single peer's API (port 10001 behind
HAProxy) — `net/http` `readLoop`/`writeLoop` pairs that never returned. Two
independent defects combined: an **unscoped fan-out** (polling clusters nobody here
owned) and a **poller that could not shed a dark peer** (re-hitting it every cycle
with no connection ceiling).

### Fix 1 — scope: never add traffic to peers you have no relationship to

Route **all** live polling through the connected-users scope, from one server-driven
entry point:

1. **Deleted the internal poll from `BatchUpdateClusters`** — it now only updates
   peer data, never polls (it had no session-user context, so it could only poll the
   flat list).
2. **The reload path calls `dispatchPeerHealthPoll()`** after `BatchUpdateClusters`
   (`server_git.go`), mirroring the two "unchanged" branches. Instant-on-pull refresh
   is preserved *and* scoped, because `dispatchPeerHealthPoll` runs server-side with
   the session-user list.
3. **`pulling` and `smart` both route to `GetHealthStatusForActiveUsers`**
   (`relevantURLs`). `GetHealthStatusForUnknownVersions` — the unscoped version
   back-fill — was **removed**. `peering` remains the one deliberate unscoped
   full-mesh (opt-in, never default).

Result: a fresh/browsing repman opens **zero** seller connections; polling arises
only for your fleet + delegated + sale-workflow peers.

### Fix 2 — leak: legitimate fleet polling must not strand connections

Fleet polling *should* generate traffic (your own repmans + any repman sharing a
cluster with you or a connected SSO user). So the leak had to be fixed for exactly
that traffic — a single dark peer in your own fleet must not accumulate connections:

1. **Bounded transport** (`client.go`) — `MaxConnsPerHost: 2` is the hard ceiling
   that makes ~6900 connections to one peer impossible regardless of poll volume;
   plus `DialContext` (5s), `TLSHandshakeTimeout` (5s) and `ResponseHeaderTimeout`
   deadlines so a peer that accepts TCP but never answers is bounded. (`req.Close =
   true` and the 10s client `Timeout` were already present.)
2. **First-in-wins atomic claim** (`peer.go`, `pollPeerHealth`) — both pollers route
   each peer through one helper that, **under the lock**, checks `LastUpdate` and
   advances it in the same critical section before releasing the lock and doing the
   network call. The first dispatch to reach a peer claims the interval; any
   overlapping dispatch sees a fresh timestamp and skips. This gives **exactly one
   call per peer per `Interval`**, and rate-limits a failed attempt identically to a
   success (the claim is advanced up-front, before the call). Previously a failure
   left `LastUpdate` untouched and login wasn't even gated, so a dark peer was re-hit
   every dispatch.
3. **Correct locking** (`peer.go`) — the claim, the `PeerURL`/`Clients` access, and
   `GetHealthStatus`'s `PeerClusters` update all hold `pm.mu` (released before network
   I/O), so a poll goroutine never races `BatchUpdateClusters` (which mutates the same
   maps under the same lock). `pollPeerHealth` also writes `nodestat.Error` under the
   lock (via `setNodeError`) because the status API (`GetPeerNodesJSON`) reads those
   fields — and `GetPeerNodesJSON` now marshals a value-copy **snapshot** taken under
   the lock, never the live pointers. Dedup is per-peer (different peers still poll in
   parallel; only the **same** peer is skipped), so no whole-poll serialization is
   needed for correctness.
4. **Coarse busy signal, kept for operators** (`server_peer.go`) —
   `dispatchPeerHealthPoll` still self-guards on `peerHealthBusy` and holds it for the
   whole poll, purely so the flag reflects "a poll is running." The timer raises
   `GWARN013@peerhealth` when it finds a poll that hasn't finished within a cycle (a
   slow/stuck poll — the signal that would have surfaced the original incident). This
   is complementary to, not a replacement for, the per-peer claim.

**Timing (why Fix 1 costs no delay):** periodic backstop dispatch every ~2 min
(`counter%60` × `monitoring-ticker` 2s); per-node staleness gate
`cloud18-health-refresh-interval` = 30s. The reload path dispatches immediately on
pull, so the 2-min timer is only a backstop.

**Identity dependency (see §2.1):** the ownership scope is only fully correct once
local `admin` resolves to the instance's registering `Cloud18GitUser`. Until then,
own clusters keyed under the literal `admin` may not appear under
`PeerUserClusters[Cloud18GitUser]`, so own-fleet 24/7 polling (the master-failed
alerting case) is not guaranteed for clusters that carry only the local `admin` ACL
entry. This is a BO/peer.json change, tracked separately.

The default flip in §4 (`pulling`, partner-only promotion) further reduces the blast
radius; Fix 1 removes the fan-out and Fix 2 removes the leak.

---

## 6.1 Hidden partners (`cloud18-hidden-partners`, `cloud18-hide-new-partners`)

A partner instance can hide the offers of chosen other partners **on its own instance only**:
its own offers stay visible on their instances, and theirs on every other instance. Before,
only all or nothing existed (`cloud18-disable-peers`, `cloud18-disable-for-sale`).

**Identifier.** A partner is its Cloud18 domain: the `cloud18-domain` every catalogue cluster
carries (`PeerCluster.Cloud18Domain`), the key a partner is known by in the catalogue, and
the value the quotes already show as `partner`.
`partners.json` carries no domain (Id, Name, mails only), so the GUI choices come from the
catalogue: the distinct domains of `peer.json` minus the instance's own
(`ReplicationManager.CatalogPartners`, sent as `catalogPartners` in `/api/monitor`). Compared
trimmed and lower case (`peer.NormalizePartnerDomain`).

**One place (T2).** The filter is in the `PeerManager` getters every consumer reads the
catalogue through (`peer/peer_hidden.go`, predicate `isHidden`): `GetUserClusters` (peer view),
`GetSaleClustersJSON` (for-sale REST and MCP), `GetMarketplaceClusters` (infrastructures and
quotes), `GetCluster` (a cluster by name: subscribe, delegated actions), `relevantPeerURLs` (a
hidden cluster is not polled). `IsHiddenURL` refuses an infrastructure that only runs hidden
partners' clusters in `peerLoginAs` (MCP quote and creation by URL). A URL that also runs a visible
partner's clusters stays reachable (the domain is per cluster, not per URL). The catalogue maps are
kept whole: a change of the list or of the plan applies at once, without a reload of
`peer.json`.

**Partner plan only.** Both settings work only when the back office delivered the partner plan,
active (`cloud18PartnerPlanActive`: the pull `cloud18.toml` `cloud18-subscription-plan-active =
partner`, state `active`, read by `readCloud18PullState`). On another plan
`applyHiddenPartners` hands the peer manager an empty list (every partner shown), the global
settings API refuses both keys (`errHiddenPartnersNeedPartnerPlan`), the GUI shows them disabled
("Partner plan only"), and the saved values are kept for when the plan comes back. The own
domain is never hidden.

**New partners.** `cloud18-hide-new-partners` adds each partner that joins the catalogue to the
hidden list. `cloud18-known-partners` records the partners the instance has already seen
(`recordCatalogPartners`), so a restart never hides again a partner the admin unticked. The
first record (no partner known yet) is the baseline and hides nothing. Switching the setting on
records the catalogue first, so only the partners that appear afterwards are hidden. Nothing is
recorded off the partner plan. A list set in `/etc` (immutable) is never extended. Each
automatic hide is logged at INFO. The values are saved through `ConfigManager.SaveConfig` (the
config save path, T25); a new partner is a rare event (T17).

**Concurrency.** The three keys are read and written under `hiddenPartnersMu` by the pull
goroutine and the global settings API (`setHiddenPartnersSetting`); the lock is never held
across a save or a peer manager call.

**When it runs.** `reconcileHiddenPartners` runs at start (after the pull files and the plan are
read) and at the end of each `PullCloud18Configs` (after `readCloud18PullState`); the API cases
apply the list at once.

---

## 7. Configuration reference

| Flag | Default | Effect |
|------|---------|--------|
| `cloud18-shared` | false | offer this cluster on the marketplace (`Cloud18Shared`) |
| `cloud18-subscription-plan` | `free` | `free`/`support`/`support-services`/`partner`/`developer`; `partner` auto-promotes health mode to `smart` |
| `cloud18-peer-health-mode` | `pulling` | `pulling` (async, BO `peer.json` only) / `smart` (delegated + own fleet, live) / `peering` (full mesh) |
| `cloud18-health-refresh-interval` | `30` (s) | per-node staleness gate: a peer isn't re-polled within a dispatch unless its last check is older than this |
| `monitoring-ticker` | `2` (s) | main loop period; peer-health dispatch is gated `counter%60`, so the periodic backstop fires every ~2 min |
| `cloud18-disable-peers` | false | disables the peer-health dispatch entirely (`server.go:3006`) |
| `cloud18-hidden-partners` | — | partner plan only: the partners (`cloud18-domain`, comma-separated) whose clusters this instance does not show nor quote (§6.1) |
| `cloud18-hide-new-partners` | false | partner plan only: each partner that joins the catalogue is added to `cloud18-hidden-partners` |
| `cloud18-known-partners` | — | kept by repman: the partners already seen, so a restart never hides again one the admin showed |
| `api-credentials-acl-allow-external` | — | **share a user email onto a cluster** = delegate it; the email lands in that user's `PeerUserClusters` |

---

*Related: registration & subscription plans (`server/api_register.go`);
config git channel that ships `peer.json` (`server/server_git.go`); arbitration &
cross-DC authority (`doc/implementation/cluster/HEARTBEAT_AND_ARBITRATION.md`).*
