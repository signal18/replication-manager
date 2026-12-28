# ResourceManager — repman-side infra-wide resource authority

**Status:** substrate implemented (this increment); wiring + emission + policy are follow-ups.
**Code:** `cluster/resource_manager.go`, `cluster/srv_dbu.go`. **Epic:** #1776. **Tasks:** #1777/#1778/#1779.

## Why

Only repman sees every service running on a given agent and can net their
consumption, so the infra-wide resource picture belongs to it. The `ResourceManager`
is that authority: a single object, created once by `ReplicationManager` and injected
into every `Cluster` (`SetResourceManager`), living **above** the `ServerMonitor` and
the `Cluster` — both recreated on a config reload, which is exactly what used to blank
the in-memory reading and make the DBU graph flap.

**Principle: physical first, bubbled up.** Capacity is observed on the metal via
monitoring, then aggregated upward (service → cluster → agent → infra). Units (DBU,
APU) are projections on top — never the reverse.

## Units are projections, resources are the substance

DBU and APU are **workload-classified unit projections** over native resources
(cores / mem / disk / iops). Storing DBU is fine — conversion is trivial. What differs
per workload is the **ratio**, not just the price:

| Profile (unit) | cpu | mem | disk | iops |
|---|---|---|---|---|
| **Database** (DBU) | 1 | 4 GB | **20 GB** (40 until 2026-09-22) | **1000** (locked) |
| **Compute/App** (APU) | 1 | **2 GB** (1 GB until 2026-09-29) | **10 GB** | **— (none)** |
| **Storage / Backup** (BKU) | 0 | 0 | **20 GB** (= the DBU disk axis) | 0 |
| **Remote archive** (BAU) | 0 | 0 | **20 GB** (same quantity as the BKU) | 0 |

**One DBU definition (2026-11-29):** `ResourceManager.DBUReservation(now, n)` is what n DBU reserve on each axis (n × the Database ratio, iops included); every path that reserves, checks or records DBU calls it (database plan, stateful app plan and add gate, child cluster gate, plan/borrow gates, ledger pot, plan alignment, container caps, dynamic steps, GWARN016), none multiplies a ratio itself. Test: `TestDBUReservationIsTheOneDefinition`.

The **BKU** (backup unit, 2026-09-22) is storage ONLY: it bills the REAL disk used by backups
(backup catalog sizes, restic repository size), never a flat "+1 DBU when a backup schedule is
on". The BKU has its **own plan** per database, like the DBU plan (client-set); its default is
**3 × the database's DBU disk**. Usage above the BKU plan is over-commit: billed, never blocked.
The BKU is the **local** backup only (the cluster's own storage: the repman backups directory on
the local pool). What is archived **off** the cluster is a unit of its own, the **BAU** (Backup
Archive Unit, decision 2026-09-28, superseding a one-day 2026-09-27 attempt to fold the remote
archive into the BKU): the same 20 GB quantity, **no plan** (tracked and billed on usage,
`ceil(units)`, never warned about), its own price `cloud18-marketplace-bau-price`. The BAU price
applies to **Signal18 or partner storage only**: a cluster whose remote repository is the
client's own storage declares it with `cloud18-marketplace-bau-client-storage` (per cluster,
GUI Settings → Cloud18 → "Remote Archive On Client Storage") and its BAU are tracked, never priced.
Prices: `cloud18-marketplace-bku-price` and `cloud18-marketplace-bau-price` (Eur/unit/month,
server scope, GUI Settings → Marketplace), named like Ahmad's `cloud18-marketplace-dbu-price` /
`-apu-price` (branch marketplace-pricing) so the four merge as one family. **Price ratios, global to the
instance (Stéphane 2026-09-28, asymmetric on purpose):** `cloud18-marketplace-overcommit-price-pct`
= SURCHARGE (default **150**: a unit consumed above the plan costs 2.5× the unit price) and
`cloud18-marketplace-undercommit-price-pct` = REDUCTION (default **80**: a plan unit left unconsumed is
billed at 0.2×). Both server scope, GUI Settings → Marketplace. `planUnitCost(plan, consumed, price, over,
under)` in `cluster_bku.go`: consumed > plan → plan×price + (consumed−plan)×price×(1+over/100); else
consumed×price + (plan−consumed)×price×(1−under/100) (0/0 = flat max(plan, consumed)). Applies to
every unit family with a plan (DBU, APU, BKU); the **BAU is outside the ratios** (pure usage, no plan).
DBU costs are not computed anywhere yet. **APU billing (Stéphane 2026-09-28, `cluster_apu_billing.go`):** the
measured side (compute sensor) stays honest at 0 when nothing pushed; the BILLABLE side floors every running unit:
an app counts at least its **running instances** in APU (`appInstanceCount`: flex = one per agent behind the load
balancer, failover = ONE, "failover consume disk, no memory, no cpu"), a proxy at least 1, a down unit 0; billable =
Σ max(floor, ceil(measured)). The app PLAN is the per-instance shape (floor 1 APU) × the instances
(`RefreshComputePlanAPU`). **App disk is billed apart, cpu/memory free** (`cluster_app_volume.go`,
`appDiskAccounting`, every 30 ticks with the BKU): the DECLARED `prov-app-disk-size` (every unit bills from its
declared setting, like `prov-db-disk-size`, nothing read back from OpenSVC) × the agents holding a copy
(`appCopyCount`), rounded up per app; a compute app's disk joins the **BKU** (`appDiskUnits`, counted in the plan
and the surcharge/reduction), a storage app's (`app-s3-provider`, the profile, settable per app in the GUI) is
**producer BAU** (`producerUnits`, no plan). Series `bku.<c>.app_disk[_bytes]`, `bau.<c>.producer[_bytes]`.

**Stateful apps are DBU (Stéphane 2026-09-29, "minio should account as DBU because it is a stateful service").**
`app-stateful` (config.AppConfig, TOML/JSON, so a TEMPLATE seeds it: cloud18-templates `minio/minio.toml` carries
`app-stateful = true` + `app-s3-provider = true`; an existing app takes it through *reset from template* or the
per-app switch, App → Overview → Stateful, `app_set.go`). When on, `RefreshComputePlanAPU` projects the SAME
declared shape with the Database ratio to count its DBU (`computePlanDBUReading`, floor 1 DBU, × `appInstanceCount`), reserves
what those DBU reserve (`DBUReservation`, 1000 iops per DBU included, like a database) and stores it on the ResourceManager's stateful track (`statefulPlan`/`statefulConsumed`, `DBUReading`-typed,
same `AppKey`/`appAgent` placement) while clearing the APU plan of that key; the compute sensor's push is routed
there too (`IngestAppConsumedAPU` → `ComputeUsedDBU`). The ledger reserves it in the **DBU pool**
(`ReservedUnits.Dbu`, physical axes incl. io), every physical rollup (cluster/agent plan + consumed,
`ClusterResourceView.Stateful/StatefulPlan`) includes it, and billing is its own line: `cluster.StatefulUnits`
(`StatefulBilling`, json `statefulUnits`; plan = Σ stateful planned DBU, NEVER the databases'
`prov-service-plan-dbu`; floor 1 per running instance; price `cloud18-marketplace-dbu-price`; the shared
`computeUnitBilling` arithmetic with the APU track). Series `resourcemanager.<C>.plan_stateful_dbu` /
`billed_stateful_dbu`; `/api/global/resources` rows carry `statefulDbu` / `planStatefulDbu`. Minio on crm:
2 cores / 8 GB / 20 GB failover → 2 DBU (was 4 APU under the 2 GB APU ratio).

**Disk is dynamic too (#1854, 2026-09-30, `applyDiskResize`).** `prov-db-disk-size` used to be a paper
number on the virtual pool dbssd (volumes created with size 0, no refquota: curepipe's 50 GB = 2.5 DBU "over
plan" bounded nothing) and the disk-follow rule only moved the declaration. Now every move of the declared
disk -- the follow rule (`followDiskUsage`), the shrink rule (`driveDynamicShrink`, disk axis), the setter
`SetDBDiskSize` when `prov-db-dynamic-resource` is on (a plan change on the disk axis goes through it) --
asks each up server's volume to follow: `ResourceResizer.ResizeDisk(server, gb)`. OpenSVC v3 (`openSVCResizeDisk`): `env.size` is
rewritten on the service (what `volume#01.size` declares, so a later provision agrees;
`openSVCWriteServiceKeywords`, shared with the pg keywords), then `ResizeVolumeV3` posts the om3 resize
action on the VOLUME object `<ns>/vol/<svcname>` (rc40 `om vol resize SIZE`: the size lands in the vol config,
every node converges, the answer is a queued orchestration). Script / restart / Kubernetes resizers schedule a reprovision (PVC expansion is a later
step). A refusal (no refquota, target under what the datasets hold, v2 daemon, pool full) is a tracked
per-server state `ServerMonitor.DiskResizeRefused` surfaced each tick as **WARN0226**, cleared by the next
grow that goes through; no retry loop. What the tree really gets: the dbssd template now carries
`quota = x1` on the parent dataset (the `$(100% * size)` expression form is refused by rc40, "quota:
invalid size"); rc40's zfs driver moves only the head's refquota on resize, the quota follows in the om3
release OpenSVC announced, existing volumes then get `quota = x1` as a catch-up. Test:
`TestApplyDiskResize_GrowsUpServersAndTracksRefusal`. Validated on dev3 (reprovisioned on the new template).

**IOPS shrinks toward the plan too (2026-10-01).** `driveDynamicShrink` carries a fourth axis after disk:
when every live server has been under its configured IOPS for the scale-down window (the same tracked
state `ResourceConsumedUnderConfigAxes`, "io"), `dynamicShrinkTarget("io")` lands `prov-db-disk-iops` on the
larger of the plan's IOPS (1000 × plan DBU per node) and the peak IO consumption plus the safety headroom,
on the DBU grid. IOPS is a cap, pure configuration on the database, so the move is a setter call
(`SetDBDiskIOPS`) with no runtime impact; the IO grow (+1 DBU on a genuine bottleneck) stays the only way
above the plan. Test `TestDynamicShrinkTargetIO`. Preprod 2026-10-01: belair pinned at 2000 IOPS over a
1 DBU plan = 2 DBU billed per node until this shrink.

**Disk shrinks toward the plan (2026-09-30, "downsizing the disk based on real usage to the plan DBU").**
The shrink rule (`driveDynamicShrink`) now carries a third axis after mem and cpu: when every live server has
been under-used on disk for `prov-db-scale-down-config-in-plan-speed`, `dynamicShrinkTarget("disk")` lands
`prov-db-disk-size` in one move on the larger of the **plan's disk** (20 GB × plan DBU per node) and the peak
datadir occupancy (`DBUConsumed.DbuDisk`) plus the safety headroom, on the DBU grid. The plan is the floor:
data is a guarantee, the undercommit floor of cpu/mem (`prov-db-undercommit-pct`) does not apply, a disk
never goes under what the plan promises. The move goes through the same glue (`SetDBDiskSize` →
`applyDiskResize` → `ResizeDisk`), down as well as up. On om3 rc40 the resize action grows only ("asking for
less is nothing to do"): `openSVCResizeDisk` reads the volume's `DEFAULT.size` back after the wait
(`GetVolumeSizeV3`) and, when the volume stays above the declaration, sets the tracked per-server state
`ServerMonitor.DiskQuotaAbove` surfaced each tick as **WARN0221** ("the declaration moved, the quota did
not"), cleared once a later resize lands the volume at or under the declared disk: the om3 release that lowers
a quota down to the used data (asked of OpenSVC with the quota-follows-size fix). A shrink never sets the
reprovision cookie: it is data, nothing is rebuilt for a smaller number. Tests: `TestDynamicShrinkTargetDisk`,
`TestApplyDiskResize_GrowsUpServersAndTracksRefusal` (both directions).

**No credits (Stéphane 2026-09-29, "those credits should not be here", removed on #1827).** The app credit
model of July 2025 (`prov-app-credit-planned` / `-used` per app, `cloud18-application-credits` cap + price
per cluster, the used/planned totals, the self-rebasing cap, `CheckAppsCredit` / `CheckAvailableCredit`,
states CREDIT01-04, `StartBillingCycle`) was a second contract next to the ResourceManager: it stored the
unit count as a field (planned = units × agents, so an agent change desynchronised it: 3 credits for 2
agents on the two phpmyadmins) and gated on a per-cluster cap the ledger already covers. Rule: **what is
declared lives in the config (the per-instance shape `prov-app-cpu-cores` / `-memory` / `-disk-size`), what
is tracked lives in graphite, the unit count is DERIVED, never stored.** So: the plan of an app is the shape
projected at the ratio × instances (`RefreshComputePlanAPU`), billed from it; the GUI "App Unit" slider is a
sizing HELPER, the `prov-app-units` app setting writes the three prov-app-* values at the ratio of the app's
profile (`applyUnitShape`, Compute or Database when `app-stateful`) and arms a reprovision — it stores no
count; the displayed count comes back from the shape (`deriveUnitFromStoredResources`, App → Overview → Infra
Resources, `AppUnits.jsx`). Per-unit tracking: `apu.<c>.<unit>.plan_apu` (compute units), `plan_dbu` + `dbu`
(stateful apps) next to the consumed `apu.<c>.<unit>.apu*` series (`computeUnitPlanMetrics`). The old keys
are ignored at load (no struct field) and dropped from the app file at its next save; `ClearAppProvisioned`
keeps the cookie bookkeeping of the former `ClearAppProvisionedCredits`. The Cloud18 credit of a
person (the sign-in token's claims, `/api/billing/personal`, `doc/implementation/server/CRM_CALLS.md`) is a
different thing and untouched.

**Memory scale-DOWN is a state (Stéphane 2026-09-29, curepipe stayed at 16 GB after a plan decrease under
dynamic resources):** memory was dropped from every under-use axis (occupancy means nothing, the pool fills what it
is given) so nothing ever shrank it in-plan. Now `ServerMonitor.memoryOverPlanNoPressure` = configured memory DBU
> plan memory DBU AND no buffer-pool pressure (`BufferPoolMemGrowDue` false, no pressure timer) opens **CINF0010**
per server every tick and folds `mem` into `ResourceConsumedUnderConfigAxes`; the existing `driveDynamicShrink`
(all live servers, sustained over `prov-db-scale-down-config-in-plan-speed`) then runs `shrinkAxisInPlan("mem")`:
target = ceil(peak/headroom) floored by `UndercommitFloorDBU` (1 DBU for a plan of 1), applied through
`SetDBMemorySize` (buffer pool first, deferred cgroup). No one-shot at the plan click.

**The physical ledger, two pots and the precedence rule (Stéphane 2026-09-28, `resource_ledger.go`):** DBU, APU and
BKU are strongly correlated (the same metal through three ratios), so a unit's free pot is computed by subtracting
what the OTHER units hold, and there are TWO limits because a plan is a guarantee: **plan pot** = capacity × quota −
Σ plans (every cluster, DBU + APU + BKU, physical) gates a PLAN INCREASE (`ResourceManager.CanPlanIncrease`, called by
`Cluster.CanPlanIncrease` in `ChangePlanUnits`: DBU delta × #nodes, APU delta × #proxies, BKU delta); **over-commit
pot** = capacity − Σ plans − Σ borrowed gates a BORROW above an existing plan (`CanBorrow`: the self-service
creation on borrowed capacity; the dynamic grow above a plan is not ledger-gated since 2026-10-07, it answers to the
commercial ceiling and the node's free pool, `resourceManagerGrowCheck`). Neither pot reads consumption. Inputs: the server feeds
`SetInfraCapacity` from `ProduceContractedCapacityState`; each cluster tick feeds `SetBorrowed(cluster,"db")` = configured
DB resources over the DBU plan × nodes (`srv_dbu.go`); the 30-tick BKU refresh feeds `SetStoragePlan` + `SetBorrowed(…,"bku")`
= backup usage over the BKU plan. **Precedence (documented rule): a plan increase always wins over borrowed resources.**
A sale admitted into the plan pot may drive the over-commit pot negative: `Ledger().Overdrawn`, GWARN017 names the
borrowing clusters, `CanBorrow` refuses any further loan; the automatic shrink-back of the borrowed part is the
follow-up (today the dynamic driver only shrinks on under-use). The archive class (BAU) has no capacity source yet, no
BAU pot. `/api/global/resources` carries `ledger`; the Resource Manager page shows the table and the three unit pots;
`infraUnitPool` (self-service gate) takes its free DBU/APU from the ledger's plan pot instead of per-unit double counts.
**An app add is gated on what it reserves (2026-11-29).** `appPlanIncreaseAllowed` and `RefreshComputePlanAPU`
share one computation, `appPlanReservation` (declared shape, floor 1 unit, × instances): the app's APU shape
(`ResourceManager.CanPlanReserve`), or for a stateful app its DBU through `DBUReservation`, iops included, gated by
`CanPlanIncrease(ProfileDatabase, …)`: on an exhausted io pot a stateful app is refused, like a database. The refusal
names the unit (`WorkloadProfile.Unit()`: DBU, APU, BKU) and the kind: "stateful app, counted in DBU: no room in the
plan pot for 1 more DBU: ..." / "app, counted in APU: ...". Create-staging and create-child run the plan gate too
(`childCapacityCheck`, CHILD_CLUSTERS.md). Tests: `TestStatefulAppReservesDBUIops` (dbu_reservation_test.go).
**A cluster for sale does not block self-service (#2144, Stéphane 2026-10-22: a self-service client is preferred over
an offer):** an offer is provisioned, so it never counts 0: it keeps what its plans hold once given back to their
floors, a simulation of `ChangePlanUnits` that moves nothing (`Cluster.PlanFloorUnits`, #2189): the plan rules of
`planUnitSpec` (1 DBU per node, 2 on ColumnStore; 1 APU per proxy), the billing's floor for the apps (1 APU per running
instance, `appInstanceCount`: a failover phpMyAdmin keeps 1, a flex one on 3 agents 3), and a plan the admin pinned
immutable stays whole (`CanPlanChange`). An offer stays on sale with a lower plan instead of losing an app or a proxy
(its BKU plan stays counted whole by the ledger), and only
its plan above the floor is releasable. `infraUnitPool`
sums that part apart (`forSaleDbu`/`forSaleApu`), `selfServicePoolCheck` admits the creation against free + releasable.
This is no over-commit: over-commit is measured on resources (what the services consume, the over-commit pot), never on
plans; the plan pot only gates what is sold. `freeDbu` stays the ledger's plan pot; the enabled-script gets
`REPMAN_FOR_SALE_DBU`/`APU`. Seen on a client: −2.4 DBU free, every cluster but one shared, self-service refused.

**The clusters for sale in the ledger (2026-12-01).** Until then the #2144 rule lived only in the self-service gate
and the Cloud18 quote (`infraUnitPool`): the ledger counted every offer's plan as fully reserved, so a create-child or
create-staging, a plan increase, an app add or a borrow on an infrastructure full of offers was refused although
that room was held only by unsold offers. The releasable part is now computed in ONE place, the ledger
(`ResourceManager.forSaleReleasable`), and every gate reads it:
- **Input.** `Cluster.ForSaleFloor()` (nil unless provisioned and `cloud18-shared`; else `PlanFloorUnits`) is fed by
  `ResourceManager.SetForSale` from the server tick (`feedLedgerForSale`, run by `ProduceContractedCapacityState` and
  before each `infraUnitPool` read) and at once by `SwitchCloud18Shared`; `ForgetCluster` drops it. The switch
  `cloud18-self-service-clusters-can-consume-for-sale` (server scope, default on) reaches the manager through
  `SetConsumeForSale` (same feeder, and the settings API at once). The ledger derives the releasable room from its
  OWN plans: per offer, DBU of its servers (`m.plan`) and APU of its proxies and apps (`m.appPlan`) above the floor,
  and the same share of those plans' physical axes. A stateful app's DBU and the BKU plan are never releasable.
- **Ledger fields** (`/api/global/resources` → `ledger`): `forSale` (physical), `forSaleUnits`, `forSaleByCluster`
  (shown whatever the switch), `consumeForSale`, `planRoom` / `borrowRoom` = pot + `forSale` when the switch is on
  (else the pot), their `…Units`, `plansOnForSale`. The Resource Manager page adds a "Releasable (for sale)" column to
  the ledger table and a line "Releasable from clusters for sale … → room to sell / room to borrow".
- **Gates.** `CanPlanIncrease`, `CanPlanReserve` and `CanBorrow` take the requester (a cluster name, `""` for a
  cluster not created yet) and admit against the room (`gateRoom`): plan changes (`ChangePlanUnits`), app adds
  (`appPlanIncreaseAllowed`), create-child/staging (`childCapacityCheck`), the self-service borrow fallback. An offer
  never counts the offers' room for itself. A refusal names both parts: "…; 1.00 DBU free + 3.00 DBU releasable from
  clusters for sale". `infraUnitPool.ForSaleDbu/Apu` now reads `ledger.forSaleUnits` (0 when the switch is off): the
  self-service check, the quote and the gates cannot disagree.
- **Precedence: a loan from the offer, not a sale.** When the offer is sold (`cloud18-shared` off) or raises its
  plan, the releasable room shrinks and the real plan wins. A BORROW taken on that room gives way like any borrow:
  `Overdrawn` is measured on the borrow room, so the sale turns it true, GWARN017 names the borrowing clusters,
  `CanBorrow` refuses further loans, and the existing shrink path brings them back toward their plan. A PLAN sold on
  that room cannot shrink: while it rests on the offers (`plansOnForSale`: plan pot negative, plan room not), the
  WARNING state GWARN029 names the offers and what they hold above their floor: they must be sold at their floor;
  GWARN016 stays silent meanwhile. Once an offer is sold before giving back, the room is gone and GWARN016 (contracted
  capacity over the limit) fires. Both are states, never log lines.
- **Switch off**: the ledger still shows the releasable room (dimmed), no gate counts it, `infraUnitPool` reports 0.
- Tests: `TestLedgerForSaleRoom` (floors, switch off, offer as requester, plan and borrow gates, sale reclaim,
  forget), `TestClusterForSaleFloor` (resource_ledger_test.go); `TestSelfServicePoolGate` now feeds the ledger.

**Compute sensor for apps + proxies = the om3 daemon's pg metrics (`cluster_compute_sensor.go`, 2026-09-28,
Stéphane's go; he noted I should have asked sidecar-vs-orchestrator first):** every 10 ticks the cluster GETs
`https://<agent>:<daemon port>/metrics/pg` (Prometheus text, no auth, verified remote 200 on preprod) for the
agents of its apps and proxies (per-agent cache 5 s shared by the clusters), keeps
`opensvc_pg_cgroup_cpu_usage_usec` (cumulative → Δ/Δt = cores) and `opensvc_pg_cgroup_memory_current_bytes`
per `path=<ns>/svc/<name>` (one cgroup slice per SERVICE, so the shared namespace never mixes the apps; the
slice holds every container of the service; volumes are their own path), sums a flex app over its agents, and
feeds `IngestAppConsumedAPU` (the path the sidecar pushed to). No IO counter is exported → disk 0 (billed
apart, declared). **Daemon snapshot refreshed every ~15 s** (measured): a scrape on an unchanged snapshot is
skipped (`samePgSnapshot`), the delta spans two distinct snapshots. Previous sample per agent+path is a
package-level map, no struct field. Off switch: `monitoring-system-resources`. The proxy sidecar sensor
(`container#sensor`, SENSOR_API_KEY) is superseded; it was never delivered on preprod (services provisioned
before it, config never re-pushed). `APUBilling` (`computeUnits` in the
cluster JSON, refreshed each tick after the plan) carries plan, units, runningUnits, floorUnits, measuredApu,
billableUnits, over/underPlanUnits, the price + ratios and monthlyCost; series `resourcemanager.<C>.billed_apu`
next to `plan_apu`. Live on preprod crm (instances 1/3/1/1/3 + 2 proxies): 11 APU billable; api + dolibarr + arbitrator + phpmyadmin 1 BKU each (12 GB declared × copies); minio 103 BAU as producer once flagged S3 provider (2048 declared) or 1 while its app config says 20. `BKUReading` carries
`overCommit = max(0, local − plan)`, `consumedUnits = ceil(local)`, `billedUnits = max(plan, consumed)`,
`overPlanUnits`, `underPlanUnits`, `unitPrice`, `overPricePct`, `underPricePct`, `monthlyCost`; `BAUReading` (`backupArchiveUnits` in the cluster JSON, `cluster_bau.go`)
carries `bytes`, `units`, `billedUnits = ceil(units)`, `priced`, `unitPrice`, `monthlyCost`.

**Shipped (feat/bku-backup-unit):** `prov-db-bku` (default **6**, per cluster) is `PlanUnitBKU` in
`ChangePlanUnits` (floor 1, admin lock on its own flag, no resource follow: nothing is provisioned
from it). `RefreshBackupUnits` (every 30 ticks, `cluster_bku.go`) measures **local** = every path of
`GetBackupDiskPaths` walked on disk (each server's backup directory holding its last backup, plus
the restic archive when its repository is a local path; a backup kept after its push to the
archive counts TWICE, it uses the disk twice; never a catalog sum) and **remote** = the restic
repository raw-data size (`restic stats --mode raw-data`, refreshed by `ResticFetchRepo`) ONLY when
the repository restic runs is S3/SFTP (`resticRepositoryIsRemote` on `resticRepoPathFor`, not on
`backup-restic-repository`, whose default is an S3 URL; a local restic repository is local disk),
or an external plugin's archive at its last size read; **priced** at the BAU price of the offer the
attached archive runs on (`MarketplaceCatalogue.ArchiveOffer`, the `priceEurBauMonth` the archive
offers show), else `cloud18-marketplace-bau-price`, 0 on the client's own storage (fixed 2026-10-29:
what is billed is what was shown),
converts local at the Storage-profile ratio (20 GB/BKU) into `BKUReading` (`backupUnits` in
the cluster JSON) and asserts **WARN0225** when local BKU is over the plan (over-commit, billed
never blocked; in `pstates30`), and remote at the same ratio into `BAUReading`
(`backupArchiveUnits`; no plan, no state). Graphite every tick: `resourcemanager.<CTOKEN>.plan_bku`,
`bku.<cluster>.{local,local_bytes,billed}`, `bau.<cluster>.{units,bytes,billed}` (raw cluster
name segment like `dbu.<cluster>.*`). GUI: Graphs → Resources third chart (local bars, plan line)
and fourth chart (BAU remote bars, no plan line) via `ChartGroupedDBU`'s `axes` prop;
Database Configurator → Resources "Backup BKU" gauge (`changePlanUnits('BKU')`). Open: rounding
over the billing period, a node-side backup directory if one exists outside the streaming
directory, whether the client-storage declaration should be reconciled against the
repository endpoint (today it is self-declared, like the subscription plan).

A database is **not** an app (proxy/phpMyAdmin): little disk, no IOPS lock. **The ratios are SETTINGS,
one source (Stéphane 2026-09-29: "I see constants in your code, I don't get why this is not variables"):**
`resource-manager-ratio-dbu` (default `cores=1,mem=4g,disk=20g,iops=1000`), `resource-manager-ratio-apu`
(`cores=1,mem=2g,disk=10g`), `resource-manager-ratio-bku` (`disk=20g`, BAU shares it), server scope, GUI
Settings → Marketplace, parsed by `ParseUnitRatios` (`resource_ratios.go`), applied to the manager at startup
and on change (`ApplyRatioSettings`, a bad value keeps the previous ratio). Every consumer reads the manager:
the projections, the ledger, the billing, the app unit sizing (`computeRatioInts`, the former `config.AppUnit*`
constants are gone), and the DASHBOARD through `cluster.unitRatios` / `globalResources.unitRatios`
(`utility/unitRatios.js`: charts axes, configurator lines, app base; no fallback numbers in JS). The table
above documents the defaults only; the marketplace "lock" is a commercial policy, nothing is contracted
outside these ratios.
An axis with ratio 0 is excluded (never binds) — that is how Compute drops IOPS.

**Network is a planned 5th axis, but NOT a cgroup axis.** cgroup v1 `net_cls`/`net_prio`
only *classify/prioritise* packets (no counters), and cgroup v2 has **no network
controller** at all (per-cgroup network accounting needs an eBPF `cgroup/skb` program).
So network is read from the container's **network namespace** instead —
`/proc/<pid>/net/dev` (rx/tx bytes & packets), the same source cAdvisor (K8s) and the
OpenSVC collectors use — a distinct but equally cheap system-level read. A network axis
would map to the marketplace `Cloud18InfraPublicBandwidth`. Kept in mind, **not wired**:
the current axes are cpu/mem/io/disk (cgroup + statfs); adding network means a 5th axis
sourced from the netns, not the cgroup.

## Two SEPARATE tracks (a DB is not an app)

| | DB track | App track |
|---|---|---|
| key | `ResourceKey{Cluster, Server}` | `AppKey{Cluster, App}` |
| reading | `DBUReading` (`Dbu*` fields) | `APUReading` (`Apu*` fields) |
| profile | Database | Compute |
| wire series | `…dbu` | `…apu` |

The tracks never mix; they only meet at **agent capacity** (shared physical metal).
Both reuse the same normalisation math (`UnitRatios.project`) — same math, different
ratios, distinct output types.

## What the manager holds & exposes

Per **service** (a "server" is a DB service; a proxy/app is another kind of service):
- `consumed` — real, measured, pushed by the sensor. `nil` when a service is off or
  not configured to send metrics (never fabricated).
- `plan` — the client's **resource RESERVATION contract**, **not a recalculation**. It
  is a **client-set DBU size** (whole DBU units, ratio LOCKED — adjusted by **+1 / −1
  DBU**) and authoritative in its own right: the DBU is **never inferred back** from the
  resources. A **+1 / −1 DBU resizes the resources**: each step adds/removes one whole
  balanced unit (1 core / 4 GB / 20 GB / 1000 IOPS) at the locked ratio. Raising the plan
  **legitimately provisions the resources to the full tier** — the client reserved them
  *because he needs them*, so setting them to the reservation is the expected behaviour,
  **not** an error. But it is a **claim**, and a claim must **not** be applied live at the
  client's sole decision: it is **mediated** — agent-capacity availability, reclaim from
  the overcommit **pool** (burst tenants yielding their best-effort slack), then an
  orchestrated resize — never an instantaneous unilateral client write. A claim **can be
  refused**, for any of a thousand reasons (no free agent capacity, the pool exhausted, a
  quota/policy limit, the orchestrator declining or failing the resize, an immutable axis,
  …): raising the plan is a *request*, not a guaranteed effect. The **first refusal level
  is capacity — "no room"** — decided from the **global multi-cluster consumption view**
  (`ConsumedByAgent` vs `UsableCeilingDBU` → `AgentSlackDBU`), the infra-wide picture only
  repman can net. That global view is therefore not merely a dashboard: it **is** the first
  gate of the claim. The one exception:
  **a resource made immutable (fixed by the admin)**
  is never touched by `+1/−1`; it stays at the admin-imposed value. The **bug** is the
  *reverse* dependency — the GUI *reconstructing* the DBU as `ceil(max(prov-db-*/ratio))`
  (configurator `DBUSlider`), which conflates the measured/provisioned size with the
  reservation contract and breaks the moment one axis is edited or admin-fixed alone; it
  is what the explicit **`AddDBU`/`RemoveDBU`** must replace. ⚠️ No dedicated DBU plan
  field exists yet: **today the reservation contract is carried by the marketplace
  `ServicePlan`** (`prov-service-plan`, sourced from the `prov-service-plan-registry` CSV
  — raw resources + an absolute €), and crucially it is **NOT expressed in DBU/APU**
  (CLOUD18_CREDIT_MODEL.md §3.2 "no credit field today — the plan is `ServicePlan`"). That
  gap — a contract in raw €/resources instead of units — is exactly what the DBU/APU model
  closes. Keeping the contract in the CSV `ServicePlan` **forces over-administration of the
  sale prices** (every plan's € hand-curated in the `prov-service-plan-registry` sheet) and
  is **tightly constrained to the DB perimeter** (it does not generalise to apps/storage).
  Per-unit pricing instead sets a few €/unit and **derives every price across all workload
  profiles** (CLOUD18_CREDIT_MODEL.md §2.1). The `ServicePlan` stays a provisioning
  template, not a unit contract (the self-declared tier `Cloud18SubscriptionPlan` sits
  alongside it). The DB plan is `prov-db-dbu` per database (client-set whole DBU); apps have
  NO plan field at all, their plan is derived (see "No credits" below).

Aggregated views (`DBUAggregate`: per-axis + a global pivot = the binding axis):
- `ConsumedByCluster` / `ConsumedByAgent`
- `PlanByCluster`
- `DeltaByCluster` = **contract − real** (the economic signal, below)
- `AgentSlackDBU` = usable ceiling − real on the agent (the pool)

Per **agent** (physical, capping — an agent is NOT a contract):
- `AgentCapacity` — monitored + modifiable per axis (cores/mem/disk from node stats;
  iops from a multi-core sysbench calibration, #1779). `UsableCeilingDBU` = metal ×
  `cap%` (`resource-manager-infra-quota-pct`), which protects non-repman workloads.

## The discovered capacity in the config (2026-10-28)

The infrastructure capacity is picked per axis by `infraCapacityInputs` (`server/server_infra_pool.go`):
the `resource-manager-infra-*` override when set, else what the agents show (cores × SMT gain,
memory; disk and IOPS have no agent value). The agents' part only lived in memory, so tools reading
the config repository could not see the capacity unless it was typed in by hand. Decided 2026-10-28:
the capacity discovered from the agents goes into the config, not into a separate state file.

- `resource-manager-discovered-cpu-cores` / `resource-manager-discovered-memory-mb` (server scope):
  the agents' sums as `infraCapacityInputs` makes them (each physical agent once), whatever the
  override (`AgentsCores` / `AgentsMemMB`). **Output only**: replication-manager never reads them
  back; the capacity, the ledger and the Resource Manager page are unchanged, the overrides still win.
- `SaveDiscoveredResources` (`server/server_resources_discovered.go`) updates a value only when it is
  > 0 and differs (cores rounded to 0.01, MB to 1, so a stable hardware never rewrites the config),
  then `Save()`: the config-sync gate writes `default.toml` and pushes it. An axis the agents do not
  show keeps its last value (no flap at a restart). It writes only through `Save()`, never a file
  itself (T25: the config-sync gate is the one writer of `default.toml`).
- A key set in a config file (immutable, `IsVariableImmutable`) is the operator's: the loop never
  rewrites it (logged once). Without this, the agents' value would replace it in memory, `SaveDynamic`
  would drop it from `default.toml` (immutable keys are never saved there), and the file value would
  come back at each restart only to be replaced again.
- Its own timer, `discoveredResourcesLoop`, not the monitoring loop: after a start it retries every
  `monitoring-ticker` until the agents have been read, then every `resource-manager-discovered-interval`
  (default 3600 s; read again before each wait, so a change applies without a restart; 0 = off). It
  stops within a second of replication-manager stopping.
- Instance-local (`instanceLocalConfigKeys`): each instance writes what its own agents show; peers
  never replicate the two values.
- Concurrency: like the settings API (`setRepmanSetting`), it writes `Conf` fields from its own
  goroutine while the config-sync goroutine may be saving; `Conf` has no lock of its own.

## A deleted cluster leaves the ledger at once

A cluster records its plans from its own monitor loop (`RefreshDBUPlan`, the BKU and app
plans), and clears them there when it is unprovisioned. A deleted cluster's loop is stopped,
so its plans stayed in the ledger, holding their room in the plan pot, until the next restart:
on every instance, a deleted cluster blocked the next creation. `DeleteCluster` now calls
`ResourceManager.ForgetCluster`: its servers' and apps' plans, readings and placements, its BKU
plan and what it borrowed leave the manager; the month statement keeps what it consumed.
Test: `TestDeleteClusterReleasesItsPlans`.

## Restore on reload (the graph flap)

`SetDBUConsumed` writes both the `ServerMonitor` field and the manager. On a config
reload the `ServerMonitor` is recreated with `DBUConsumed = nil`; `newServerMonitor`
calls `RestoreDBUConsumed` (after `ClusterGroup` is set), which reloads the last
reading from the manager. So repman keeps **emitting** across the reload window and
Graphite gets no hole. NB: Graphite stores the history; the manager only holds the
last value — the flap was an **emission** gap, not a storage loss. This is a
side-effect, not the manager's reason to exist.

## The conversion entry point

The sensor push handler (`server/api_database.go`) stays dumb: it forwards raw maxima
to `ServerMonitor.IngestDBUMaxes`, which calls `ResourceManager.ComputeUsedDBU` (Database
profile ratios) and stores. The ratios live **only** on the manager (one source of
truth). ⚠️ `marketplace-pricing` (Ahmad) is a **pre-refund, bottom-up** DB billing
attempt: its `ComputeUsedDBUPerNode` **derives** DBU from the *provisioned* resources and
hardcodes the ratio — at the merge it must defer to the manager (T20). The model here is
**top-down** (client-set plan ceiling; **real measured** below; gap = **refund**), so the
consumed DBU is a projection of the *measured* consumption, not of the provisioned size.
The refund is only meaningful because the resource is **actually resized** toward the
real (dynamic-resource plugin / `prov-db-dynamic-resource-change-script`), not merely
re-accounted.

## Economic model (the WHY — policy is a follow-up)

- Two things evolve continuously: **real** (consumed, via non-instant dynamic capping)
  and **contract** (plan, client-driven — lower it to cut waste, or commit bigger for a
  cheaper reserved €/unit). Because resize is not instantaneous, a coherent contract
  carries headroom to **absorb bursts** while capping catches up.
- **delta = contract − real.** Positive = over-contracted (partial refund of only a %
  of the unused → lower the contract). Negative = **overage**: compensated from the
  agent **pool** and/or billed at a premium, **hard-capped by agent capacity**
  (`Σ real ≤ ceiling`).
- **Overcommit:** under-consumers' slack funds over-consumers' bursts, bounded by the
  metal.
- **Anti-abuse (1 DBU contract + 80 DBU Saturday batch):** two-tier QoS — reserved
  (`Σ plans`) is **guaranteed + priority**; burst is **best-effort up to K× contract**,
  only from leftover pool, and yields to reserved reclaim, so it can never starve a
  properly-contracted neighbour. `DBUReading.Dbu` is the **peak** over the window, so
  the spike is captured (billable), not averaged away.
- **Graphite is the history store** (repman's embedded carbon): manager emits → Graphite
  stores → policy reads history back (by querying the cluster) to detect temporal abuse
  patterns and shape pricing. In-memory = instant only (no in-memory time-series; T18).
- **GUI vision:** a per-agent × per-minute price-ratio **heatmap** — a "cluster weather
  map" (green = slack/cheap, red = saturated/expensive) — the reference a client/ops
  consults before overcommitting, so bursts move to "good weather" (demand-shaping).

## Resize gates & saturation trigger (SETTLED 2026-09)

The dynamic resource resize is governed by **two ORTHOGONAL gates — never conflate them**:

- **`CanConfigResize` (feasibility / apply)** — the `ResourceResizer` interface method (per
  orchestrator; a client `prov-db-dynamic-resource-change-script` overrides, F7). Plan-agnostic;
  it **never refuses** a resize, it only decides **how** the infra follows: **live** (cgroup à
  chaud / SET GLOBAL) or a **restart** fallback. It is the ONLY gate for an **in-plan** resize —
  the config drives the system, so a change within the plan always lands.
- **`ResourceManager.CanGrowBeyondPlan(target, plan, pct)` (budget / authorise)** — consulted
  **ONLY when the target exceeds the plan**. Permits up to `plan × (1 + prov-db-overcommit-pct/100)`
  (the commercial scalability-up ceiling the client accepted); beyond it the growth is REFUSED
  and the plan must be raised (a claim). In-plan resizes never call it — that is why the name
  says *BeyondPlan*.

  | | authorise | apply (live / restart) |
  |---|---|---|
  | **in-plan** | *(always yes — no budget gate)* | `CanConfigResize` |
  | **beyond-plan** | `CanGrowBeyondPlan` | `CanConfigResize` |

**States are PER SERVER; the plan signals COMPOSE at the cluster.** Consumption is measured per
server, resources within the plan are managed per server, so the atomic states live on the
`ServerMonitor` — never a `Σ/N` cluster average that would hide a hot master. All are **signals
only** — no action, no mutation, no resize (that is composed downstream; nothing consumes them
yet, see Status). The axes are recorded (not a bare bool) because the consequence differs per axis
(mem → OOM, disk → full, cpu → throttle, io → latency).

`ServerMonitor.CheckResourceConsumed()` (checkState) sets, from THIS server's own `DBUConsumed`,
four per-axis states — two references × two directions, with a **dead-band** between the
high-water (`prov-db-cap-safety-pct`, default 15 % → over at 85 %) and the low-water
(`prov-db-cap-shrink-pct`, default 50 % → under at 50 %) so it never flaps:

| server state | consumed vs | condition (per axis) | consequence |
|---|---|---|---|
| `ResourceConsumedOverConfigAxes`  | **config** (`GetConfigDBUPerNode`) | `≥ config × (1 − safety%)` | **raise THIS server's resources** (saturation) |
| `ResourceConsumedUnderConfigAxes` | **config** | `≤ config × shrink%`        | **shrink THIS server's resources** |
| `ResourceConsumedOverPlanAxes`    | **plan / cap** (`GetPlanDBUPerNode`) | `≥ plan × (1 − safety%)` | feeds cap-**up** |
| `ResourceConsumedUnderPlanAxes`   | **plan / cap** | `≤ plan × shrink%`          | feeds cap-**down** |

`Cluster.CheckResourceCapPlan()` (checkState) then COMPOSES the plan signals from the per-server
`*Plan` states — **one server suffices to force OR to break the action**:
- `IsNeedResourceCapUp`   = **ANY** up server over the plan (one hitting the envelope forces ↑);
- `IsNeedResourceCapDown` = **EVERY** up server under the plan (one non-under server BREAKS ↓ —
  safe-shrink: never lower the plan while any server still needs it).

The **cap is already set at the plan**, so `IsNeedResourceCapUp` stays false while consumed <
plan − margin. There is deliberately **no `config ≥ plan` path** (being provisioned AT the plan is
the normal state — would fire permanently). Natural progression: consumption first saturates a
server's config → raise that server's resources within the plan; once every server's consumption
climbs to the plan envelope → cap up; when all fall back under → cap down.

**Measurement source & window (defines what "consumed" means).** Consumption comes from the DBU
sensor `share/configurator/overlay/mariadb/generic/init/dbjobs_new` → `collect_dbu`, which runs **once per dbjobs_new invocation,
~60 s cadence**, inside each DB container. It reads the database cgroup and pushes to
`/api/clusters/<c>/servers/<h>/<p>/dbu`:
- **CPU & IO = the MEAN rate over the ~60 s window** (differential of cgroup `cpu.stat`
  usage_usec / `io.stat` rios+wios between two runs, ÷ dt) — so saturation is a **~60 s
  sustained** condition, not a sub-second spike.
- **Mem & disk = instantaneous** at the sample (`memory.current`, `df` under the datadir).

**Memory occupancy is NOT a scaling signal — the demand axes are cpu/io (+disk).** A healthy
InnoDB buffer pool is *always* ~full (clean + dirty pages, adaptive hash index, change buffer),
so `dbu_mem` (cgroup occupancy) is pinned near the cap regardless of load: it never legitimately
means "grow" (always saturated) and never means "shrink" (memory is sticky — the pool does not
release on idle; only a restart or an explicit `SET GLOBAL` buffer-pool-down frees it). So
`CheckResourceConsumed` **excludes the mem axis** from all four consumed-vs-reference states
(`dropMem`). Growth is driven by **CPU usage and IO saturation** (and disk usage); real memory
NEED surfaces *as IO* — a too-small buffer pool causes misses (`Innodb_buffer_pool_reads` → disk
reads), which the io axis already sees. Memory SHRINK is the deliberate reclaim path, never an
occupancy trigger. **Memory grow now rides pressure** (`checkBufferPoolPressure`): a rising
`Innodb_buffer_pool_wait_free` (InnoDB waited for a free page — threshold-free) sustained over
`prov-db-scale-up-config-in-plan-speed` sets `BufferPoolMemGrowDue`, which `CanScaleConfigInPlan(up)`
folds back into the mem axis (so `CINF0007` fires on mem only under real pressure, and resolves when
it clears). Read from in-memory `server.Status` via `GetStatusDeltaValue` (the BP counters are
whitelist-gated in graphite, so not reliably queryable there). An io-saturation trigger is
disambiguated into grow-memory vs grow-iops **not** by a static hit-ratio heuristic but by the
QPS-driven escalation (see "Dynamic-resize trigger" below): grow memory first, and escalate to IOPS
only when another memory step stops improving QPS.

Repman re-emits the last reading every monitor tick (~2 s) for a continuous graph, but the
underlying value only refreshes per sensor push (~60 s). A down / never-measured node is skipped
(contributes no axis). **Flap caveat:** the value being a 60 s mean checked per tick, a
consumption hovering at the threshold would flap the derived workload state — so wiring it to the
WorkloadStateMachine needs **hysteresis** (open 85 % / close ~75 %) + `pstatesN` preservation.

**Granularity of a size-up = one DBU-equivalent on the SATURATED axis** (mem +4096 MB, cpu
+1 core, io +1000 iops, disk +20 GB) — not a whole DBU (would grow idle axes) and not a free
native step (would drift off the DBU grid). The grow follows `ResourceCapUpAxes`.

**Vocabulary (settled):** the container cgroup `--memory` cap = the DBU tier × mem-ratio, where
the tier is chosen by `prov-db-resource-align`: `plan` (default) = the per-node plan, or `up` =
the per-node config rounded up to the next DBU (`GetProvDbuFromConfigPerNode`). No extra offset.
*Overcommit* = OVER-consumption (`consumed > plan`), *undercommit* = under-consumption
(`plan > consumed`) — both DERIVED in the GUI from graphite (`diffSeries`), nothing emitted.
`prov-db-overcommit-pct` = the commercial scale-up ceiling above the plan.

## Dynamic resize — decision loop, gates, backends (2026-09-16)

Implementation notes for the live resize of a database's provisioned resources
(`prov-db-cpu-cores`, `prov-db-memory`, `prov-db-disk-iops`) driven by the consumption the
DBU sensor observes ([DBU_RESOURCE_SENSOR.md](DBU_RESOURCE_SENSOR.md)). User-facing page:
docs.signal18.io → Provisioning → Dynamic Resources. Code: `cluster/cluster_resize_dynamic.go`
(decision + orchestration), `cluster/srv_dbu.go` (saturation / under-use decisions),
`cluster/resource_manager.go` (envelope + floor), `cluster/cluster_resize_k8s.go` (Kubernetes
backend), `opensvc/v3.go` (om3 calls).

### 1. The three axes, once more

| axis | what | where it lives | who moves it |
|---|---|---|---|
| **paramétré** (configured) | `prov-db-*` per node, projected to DBU by the ratios | `Conf`, `cluster.ConfigDbuPerNode` / `cluster.ConfigDbu` (refreshed each tick) | the setters (`SetDBCores`, `SetDBMemorySize`, `SetDBDiskIOPS`) — by hand, or by the dynamic driver |
| **consommé** (consumed) | what the service cgroup actually uses | `server.DBUConsumed` (sensor), RM consumed ledger | the sensor |
| **autorisé / facturé** (plan) | `prov-db-dbu` × nodes = `prov-service-plan-dbu` | RM plan ledger | the client, never the resize |

The resize moves the first axis only. It never touches the plan (the plan is a commercial
contract; consumption above it is billed as overage, it does not gate the technical path).

### 2. Decision loop (every monitor tick, `SetStatus` → `DriveDynamicResize`)

```
prov-db-dynamic-resource off, or failover in progress ─────────────▶ nothing
sensor reading older than 3 min on a server ───────────────────────▶ its axes cleared (WARN0218)
cooldown: one move per window (up: scale-up speed, down: scale-down speed)
any server with a memory resize in flight ──────────────────────────▶ wait
per server: CanScaleConfigInPlan(true)  = axes saturated vs CONFIG
            consumed ≥ config × (1 − prov-db-cap-safety-pct)   [85 %]
            sustained for prov-db-scale-up-config-in-plan-speed  [1m = instant]
ANY server saturated on an axis ──▶ GROW that axis (priority cpu > mem > io, §3)
NO axis saturated ──▶ clear the refusal state, then driveDynamicShrink:
            CanScaleConfigInPlan(false) = axes under-used vs CONFIG
            consumed ≤ config × prov-db-cap-shrink-pct           [50 %]
            sustained for prov-db-scale-down-config-in-plan-speed [5m]
            EVERY live server under-used on an axis ──▶ SHRINK it (mem first, then cpu, §4)
```

The dead band between 50 % and 85 % of config is status quo (anti-flap). With a speed of
one minute or less the instant sensor state decides; slower speeds ask Graphite for the raw
series over the whole window and reduce it client-side (`windowExtremum`: busiest sample
for a shrink, quietest for a grow), and withhold the decision until present samples cover
at least 80 % of the window (`sustainMinCoverage`) -- the previous `summarize(...,'5m')`
read its partial last bucket and called "sustained for 5m" two seconds after the load
dropped. A manual `prov-db-*` change stamps the same cooldown as a dynamic step, so the
driver never undoes an operator's move inside the window (validated dev3 2026-09-16:
manual 1→2 held, shrink fired at +5m02s).

**Sensor freshness gate (2026-09-17).** The reading the whole loop runs on is pushed by the
dbjobs launcher (`dbjobs_launcher.sh`: run `dbjobs_new.sh`, sleep 60, loop) at the start of
each run, from the same script that then runs the dbjobs. A long backup, reseed or optimize
-- or a stopped jobs container -- therefore leaves the host with its LAST reading and nothing
to age it: the instant axes kept the pre-job value, `GetDatabaseMetrics` repeated it into
`dbu.*` every tick (by design, "no gaps"), and `windowExtremum` saw a flat, fully present
line. Observed consequences: a pre-backup "under-used" reading shrank the cap under the
running backup (the quota is on the whole slice, so the backup was throttled too); a
"saturated" one grew it every minute up to the overcommit ceiling on a load nobody
measured. Memory apply was the only job-gated step (`IsRunningJobs`), CPU/IO were not,
and none of the decisions knew the reading was frozen.

The gate: `DBUReading.ReceivedAt` is stamped on ingest (repman clock, so a skewed sensor
clock cannot make a reading look fresh); `resourceSensorFreshnessWindow` = 3 min (three
missed pushes), shared with the Kubernetes prerequisite check (`k8sResourceSensorFreshnessWindow`,
was 5) -- one shared THRESHOLD, and now one shared CLOCK too:
`k8sResourceSensorRuntimeIssue` (`cluster/prov_k8s_db.go`) goes through
`s.resourceReadingAge()` (`ReceivedAt` preferred, `WindowEnd` fallback) instead of
`time.Since(s.DBUConsumed.WindowEnd)` directly, so it is no longer vulnerable to sensor
clock skew either -- regression-tested in
`TestK8SResourceSensorRuntimeIssue_StaleWindowEndButFreshReceivedAtIsHealthy`
(`cluster/prov_k8s_test.go`): a `WindowEnd` an hour old with a fresh `ReceivedAt` now
verdicts healthy. `ServerMonitor.ResourceReadingStale()` is true when a reading EXISTS and
is older than that; a missing reading is not stale (nil is already "unmeasured"). Three
effects:

- `CheckResourceConsumed` clears the four axes and raises `WARN0218` (age + likely cause,
  "dynamic resize withheld"), re-set every tick while stale so it resolves on the next push.
  Both drivers stand still on their own, since they read those axes -- **except the
  buffer-pool-pressure mem-grow path**: `checkBufferPoolPressure()` runs BEFORE this gate's
  early return and sets `BufferPoolMemGrowDue` from `Innodb_buffer_pool_wait_free` (a live
  DB status counter, independent of the DBU sensor), and `CanScaleConfigInPlan(up)` folds
  "mem" into the due axes whenever that flag is true regardless of
  `ResourceConsumedOverConfigAxes`. So a sustained buffer-pool-wait signal can still drive a
  mem grow via `DriveDynamicResize` even while the DBU reading is stale -- pre-existing
  behavior this gate doesn't touch, not covered by WARN0218/WARN0215 either. WARN0218 is
  deliberately a DIFFERENT code from WARN0215 (Kubernetes's own, unrelated, cluster-scoped
  "can the prerequisites even deliver a reading" check, `CheckK8SResourceSensor` in
  `cluster/prov_k8s_db.go`): the two used to share WARN0215, and on the 29 out of every
  30 heartbeats where `CheckK8SResourceSensor` only throttle-preserves its own state
  (`GetStateMachine().PreserveState("WARN0215")`), that call's prefix match on the raw
  state key (`utils/state/state.go`, `strings.HasPrefix`, not an exact match) also matched
  and resurrected this per-server-scoped entry (`WARN0215@<url>`) on ticks where
  `CheckResourceConsumed` had already found the reading fresh again and correctly stopped
  setting it -- confirmed live on the kind fixture 2026-09-18: the scoped alert stayed open
  ~29s after the reading was already fresh, clearing only on the next throttled recheck
  tick (`k8sResourceSensorCheckEveryNHeartbeats` = 30, one full ~60s cycle at worst).
  **Compatibility:** `Cluster.SetState` checks `monitor-ignore-errors` against the state
  key directly (`cluster/cluster_set.go`), so any config, alert routing, or monitoring
  script that already matches on `WARN0215` for the generic (non-Kubernetes) stale-reading
  condition must be updated to `WARN0218` -- this is a rename of that condition's code, not
  an addition. The freshness gate itself only landed 2026-09-17 (this branch, unreleased),
  so no shipped release ever carried `WARN0215` for this meaning; this note is for anyone
  who configured against it on an interim/dev build before the split.
- `GetDatabaseMetrics` emits NO `dbu.*` series while stale: the gap is the truth, and it is
  what the coverage rule needs -- a decision window that overlaps the silence has < 80 %
  present samples and is withheld even after the sensor is back. Never-measured and down
  servers keep their continuous series (min-1 / 0).
- Kubernetes keeps its own prerequisite check on the same window.

Not done here (follow-ups): push the reading from the launcher loop itself so a long job no
longer starves it, and gate both drivers on `anyServerRunningJobs` so nothing moves during a
job even with fresh readings (the memory apply already does).

### 3. Grow: +1 DBU, in-plan free, over-plan gated

`growAxisInPlan(axis)`:

- **step** = +1 DBU on the axis (1 core, 4096 MB, 1000 IOPS).
- **target** = the per-node config projected through the ratios with the step applied
  (`projectConfigDBUPerNode`), pivot = max axis.
- **target ≤ plan per node** → always allowed.
- **target > plan** → `overPlanGrowAllowed(target)` runs the ResourceManager gate on
  **every live server** (`resourceManagerAllowsGrowTo`): symmetric or nothing.
  1. commercial envelope: `CanGrowBeyondPlan` — target ≤ `OvercommitCeilingDBU(plan, pct)`
     = **ceil**(plan × (1 + `prov-db-overcommit-pct`/100)). Rounded up to a whole DBU so a
     +1 step can use it on a 1 DBU plan (1.5 → 2). Decision 2026-09-15.
  2. node free pool: consumed on the agent + (target − plan) ≤ usable ceiling
     (`UsableCeilingDBU`, capacity × quota), when the agent capacity is known.
  3. client hook `prov-db-resource-raised-over-plan-script` (non-zero exit vetoes).
- **allowed** → `recordDynamicGrow` (cooldown, hill-climb memory, QPS sample) then the setter.
- **refused** → `refuseDynamicGrow`: tracked state `cluster.ResourceGrowRefused`
  (`GrowRefusal{axis, from, to, targetDbu, reason, since}`), surfaced as **ERR00112** in the
  workload state machine by `checkResourceScaleWorkloadStates`, one resize-log entry per
  live server, one WARN line **on transition only**; the cooldown is stamped so the refused
  step is re-evaluated once per window, never per tick (dev3: 53 identical lines in 2 min
  before that fix). Cleared by a later applied step, or when nothing is saturated.

Memory keeps its own ordering inside `ResizeDynamicResources` (grow = cgroup up then
buffer pool up; the over-plan gate runs there for memory). CPU and IO re-tune the DB
(`thread_pool_size`, `innodb_read_io_threads` / io capacity) and CPU also moves the cgroup.

### 4. Shrink: aligned to the DBU, bounded by the undercommit floor

`driveDynamicShrink` → `shrinkAxisInPlan(axis)` → `dynamicShrinkTarget(axis)`:

- **trigger**: every live server under-used on the axis for the scale-down window (§2).
- **target**: in **one move**, the smallest whole DBU that keeps the **peak** consumption of
  every live server under the high-water mark: `ceil(peak / (1 − safety-pct))`. Aligning to
  the DBU instead of stepping −1 avoids the slow descent (4 → 3 → 2 → 1 over four windows
  for a 0.2-core load) and the flap a blind step causes (2 → 1 with a 1.0-core peak lands
  at 100 % and grows straight back: the target stays 2). Decision 2026-09-16.
- **floor**: `UndercommitFloorDBU(plan, prov-db-undercommit-pct)` = **floor**(plan × (1 −
  pct/100)), never under 1 DBU — the pendant of the overcommit ceiling. Default 50.
- servers without a consumed reading are ignored; none with a reading → no move.
- memory first (the larger cost), then cpu; io is not shrunk (no cost to save).
- the move goes through the same setters: `SetDBMemorySize` reuses the anti-OOM shrink
  (buffer pool down first, deferred cgroup down via `completePendingCgroupShrink`, never
  below live memory); `SetDBCores` re-tunes and moves the cgroup, and derives grow/shrink
  from the delta.

### 4b. Disk: the configuration follows the datadir (2026-09-23, #1825)

There is no live disk resize: `prov-db-disk-size` only sized the volume at provisioning and
the datadir is NOT bounded by it (dev3: 2 GB declared, 19 GB used; the om3 zfs driver applies
`size` as a `refquota` on the parent dataset of the volume, which holds the socket and config
directories, while the `data` dataset underneath is unquota'd). So the disk axis of
`DriveDynamicResize` is `followDiskUsage`: when a node's measured datadir (`DiskMaxBytes`) is
over the configured disk (CINF0007 on "disk"), `prov-db-disk-size` becomes the largest node's
usage in whole GB, ceiling, NO rounding to the DBU grid (cpu/mem/io are not rounded either),
within the plan for free, past the plan through `overPlanGrowAllowed` (borrow, or ERR00112 on
axis disk). Applied first and independently of the cpu/mem/io hill-climb. Persisted through the
dynamic config manager, no reprovision cookie: bookkeeping until the rc40 volume resize action
follows the value. Disk never shrinks.

### 5. What the operator sees

| signal | meaning |
|---|---|
| graph "Consumed DBU": bars | consumed per axis, sensor |
| graph: dashed **plan** line | `prov-service-plan-dbu` (the contract) |
| graph: dotted **configured** line | `cluster.configDbu` = configured pivot × nodes; drawn when ≠ plan, "(over plan)" when above |
| CINF0007 / CINF0008 | a server saturates / under-uses its config (the raw decisions) |
| WARN0213 | consumption at the **plan** cap for `prov-db-scale-up-plan-speed`: user-facing info to raise the plan by hand; the resize never does it |
| ERR00112 | a dynamic over-plan step was **refused** (envelope / pool / hook), with the reason |
| WARN0214 | dynamic resource on but the container is still capped at the docker scope (`prov-db-docker-run-args-limit` on): the live cgroup move cannot bind |
| WARN0234 | config state: a database reprovision is pending for a resource change (memory, cores, disk size, or an old cookie without a reason) while `prov-db-dynamic-resource` is off. Its remediation, the Enable button in the Config modal, switches dynamic resource on: see "Reprovision reasons" below |
| WARN0218 | the sensor reading itself is stale (> 3 min, a long dbjob or a stopped jobs container), per server: decisions withheld, the DBU graph shows a gap |
| WARN0215 | Kubernetes only: the sensor's DELIVERY prerequisites are missing/unconfirmed (Deployment `shareProcessNamespace`→WARN0212 instead, Pod not Running, dbjobs sidecar not Ready, or its own WindowEnd-based staleness check) -- see the Kubernetes section below |
| resize log (`ResourceResizeLog`) | one record per server per attempt: dimension, direction, applied, feasibility, statements |
| Resource Manager page: "Overcommit DBU" / "Undercommit DBU" | `diffSeries(sumSeries(dbu.<cluster>.*.dbu), resourcemanager.<C>.plan_dbu)` at query time. A DISPLAY, never a ledger: the embedded `diffSeries` treats an absent plan point as 0, so a plan gap shows the whole consumption as overcommit. Since 2026-09-17 the plan series is emitted by EVERY server with its consumed batch (not the master only), so a bucket with a consumed point always has the plan point (preprod: 100 % of 17 366 "overcommit" points over 7 days were plan gaps, real over-plan = 0). Over-plan accounting for billing comes from `ResourceConsumedOverPlanAxes` / WARN0213 / ERR00112, never from this graph. |

### 5b. Reprovision reasons (#1969)

A reprovision recreates the volume, so the data comes back only through the backup restore. It is never the answer to a resource change.
- **Reasons in the cookie:** `@cookie_reprov` records why, one reason per line (`SetReprovCookieFor`, `cluster/srv_reprov.go`):
  - `memory`, `cores`, `disk-size`: resources
  - `image`, `xtrabackup-image`, `identity`
  - `disk-type`, `disk-fs`, `disk-pool`, `disk-device`, `service-type`, `storage-class`: the volume or the service itself
- **Dynamic resource off:**
  - `SetDBMemorySize` and `SetDBCores` set the **restart** cookie when the value changes, and nothing when it doesn't. The rolling restart pushes the new container cap.
  - `SetDBDiskSize` still asks for the reprovision (`disk-size`), because a restart doesn't resize a volume. WARN0234 then offers the live path.
- **Cookie writes:** every read-modify-write of the cookie runs under one mutex (`reprovCookieMu`), and a rewrite replaces the file in one rename, so a check never sees it missing. Adding a reason to a cookie without reasons (written before #1969) first spells out its legacy meaning, memory and cores.
- **Switching `prov-db-dynamic-resource` on** (`SetProvDBDynamicResource(true)`, from the switch or from the WARN0234 remediation, which is an idempotent set to `true`, never a toggle) runs `ReconcileReprovWithDynamicResource` in the background:
  - One run at a time per cluster (`reprovReconcileMu.TryLock`); a panic is recovered and logged.
  - The resource reasons are cancelled and applied by the live engine. Cores run only when `dynamicCPUResizeDue` sees the live `innodb_read_io_threads` differ from the target, in the direction of the difference. Memory runs only when `dynamicMemoryResizeDue` sees the live buffer pool differ from the target. Disk is a grow to the declared size through the orchestrator; an unreadable `prov-db-disk-size` keeps the `disk-size` reason.
  - A reason is cancelled only on a server the engine reaches. A server down at the start keeps its cookie untouched; a server lost during the run gets its reasons back. While dynamic resource is on, the config-state check starts the reconcile again as soon as such a server is reachable.
  - The engine itself falls back to a restart cookie wherever the release cannot apply a change live (error 1238, a restart-only redo log, PostgreSQL, OpenSVC v2), and re-records `disk-size` where the orchestrator has no live disk resize. Both survive the reconcile.
  - The other reasons keep the reprovision.
  - A cookie without a reason, written before #1969, is treated as memory and cores.
- **Cancelling a reprovision by hand:** `POST /api/clusters/{name}/actions/cancel-rolling-reprov` (`CancelRollingReprov`) still cancels it outright.

### 6. Backends (`ResourceResizer`, `resourceResizer()`)

A client change script (`prov-db-dynamic-resource-change-script`) overrides every backend.

#### OpenSVC v3 — the om3 process group

The service file's `[DEFAULT]` `pg_*` keywords declare the service cgroup slice
(`opensvc-ns.<ns>-svc.<name>.slice`); the daemon derives `cpu.max` / `memory.max` from them.
There is no imperative "set this cgroup" call: a resize is **declare, then re-apply**.

`openSVCApplyPGKeywords(server, kv)`, for one service (`openSVCResizeCPU` sets
`pg_cpu_quota = "<cores×100>%@all"`, `openSVCResize` sets `pg_mem_limit = <bytes>`):

1. `GET /api/object/path/{ns}/svc/{name}/config/file` — read the file.
2. `PUT /api/object/path/{ns}/svc/{name}/config/file` — the whole file re-serialized with
   the keyword set. Lands on the `opensvc-host` node; peers fetch it (~230 ms).
3. `WaitObjectConfigSettledV3(node)` — loop: md5 of a fresh GET of the file vs
   `GET /api/instance?path=…&node=<node>` → `data.config.csum`, 30 s max.
4. `POST /api/node/name/<node>/instance/path/{ns}/svc/{name}/action/pg/update` — no
   arguments; the node re-applies the pg keywords of its **loaded** config to the live slice.

`pg_cpu_quota` unit on om3 (rc20…rc36): `quota = pct × period × cpus / maxCpus`, so a bare
`300%` is 3/maxCpus of one core; `300%@all` = 3 cores on any node. Only meaningful when the
docker scope is uncapped (`prov-db-docker-run-args-limit` off), else the tighter docker
`--cpus/--memory` binds (WARN0214).

**Defect #1795 (fixed e9ffa7369, validated dev3 2026-09-16):** step 3 used to take its md5 from
the proxied `GET /object/.../config/file`, served by an instance node that still held the OLD
file for ~250 ms after the PUT, so md5(old) == csum(old), the wait returned at once and step 4
applied the previous quota on every node other than `opensvc-host`. The reference is now the
API node's own copy, `GET /node/name/_/instance/path/.../config/file` (the route peers use to
fetch a fresh foreign config), with the proxied read as fallback once that copy is dropped.
After the fix the om3 journal shows `install config` before `pg update` on the remote nodes
on every push. Still worth asking OpenSVC for an atomic set-and-apply action.

#### Kubernetes — in-place Pod resize (`k8sResizer`, `cluster_resize_k8s.go`)

The Deployment's DB container carries `resources.requests == limits` for memory (the limit
OpenSVC renders as `--memory` on `container#db`, `GetDBContainerMemoryCapMB`, through
`k8sDatabaseMemoryMiB`; the dbjobs container carries no resources, as OpenSVC's jobs container)
**and cpu** (`k8sDatabaseCPUTargetMilli`, still `prov-db-cpu-cores`), gated by the same
`prov-db-docker-run-args-limit` opt-in. OpenSVC's infrastructure step for a memory move is not the
docker `--memory` (fixed at container creation) but a `pg_mem_limit` write on the service cgroup applied
by a `pg update`; Kubernetes has no counterpart of that service-level step yet. So when the container
already carries the target (an in-plan move: `prov-db-memory` stays under the cap) `ConfigResize` makes no
Pod change and never reports an applied resize (`k8sUnchangedLimitResult`): a grow takes the shared
outcome of a backend with no live infra step -- not applied, a restart scheduled, the database memory not
raised on that tick (a conservative fallback that lacks OpenSVC's live service-level memory parity: the
restart is not claimed equivalent to the `pg update`) -- and a shrink is not applied with nothing scheduled
(the database memory was already lowered by the shared flow). Only a cap that moved is patched in place. A resize is a strategic-merge
PATCH of the running Pod on the **`resize` subresource** (Kubernetes 1.33+ by default,
1.27–1.32 behind `InPlacePodVerticalScaling`), both axes in one patch, tracked as
`K8sMemoryResizeState{TargetMB, TargetCPUMilli, MemChanged, Grow, StartedAt, Observed}`
on the server (mirrored on the cluster to survive monitor recreation), confirmed
asynchronously on the tick by `completePendingK8sMemoryResize` when the Pod spec carries
the target, `status.resize` is clear and, when the kubelet reports it, the applied container
limit matches (`k8sResizeConfirmed`); `Infeasible`/`Deferred`/
timeout → restart cookie. A cpu-only confirmation does not re-run the memory grow SQL.
Memory **decrease** is refused by the kubelet with the default `NotRequired` resize policy
(`status.resize = Infeasible`): lowering `memory.max` under a running container would make
the kernel reclaim and OOM-kill, so only `RestartContainer` lets a decrease through, as a
container restart. On that refusal the resizer falls back to the restart cookie (the Pod spec
already carries the lower value, the buffer pool is already down by SQL); requests == limits,
so the node keeps the old amount booked until the restart. OpenSVC lowers the PG limit live
(after the buffer-pool release). User doc: provisioning/dynamic-resources "Memory shrink".
`k8sResizer` is selected only when the Pod carries the pair; otherwise script/restart.

#### On-premise, localhost, SlapOS

No native primitive: the client change script, or a restart cookie (`scriptResizer`).

### 7. Settings (all `prov-db-*` unless noted, per cluster, GUI Settings → Dynamic Config)

| key | default | role |
|---|---|---|
| `prov-db-dynamic-resource` | off | master switch of the live resize |
| `prov-db-docker-run-args-limit` | on | cap at the docker scope (`--cpus/--memory`); **off** moves the cap to the slice so it can be resized live (OpenSVC); on Kubernetes it is the requests==limits pair itself |
| `prov-db-cap-safety-pct` | 15 | high-water: over at 85 % of the reference |
| `prov-db-cap-shrink-pct` | 50 | low-water: under at 50 % of the reference |
| `prov-db-overcommit-pct` | 50 | grow ceiling: ceil(plan × 1.5) DBU/node |
| `prov-db-undercommit-pct` | 50 | shrink floor: floor(plan × 0.5) DBU/node, ≥ 1 |
| `prov-db-scale-up-config-in-plan-speed` | 1m | sustain before a grow |
| `prov-db-scale-down-config-in-plan-speed` | 5m | sustain before a shrink |
| `prov-db-scale-up-plan-speed` / `-down-plan-speed` | 30m / 1h | WARN0213 / CINF0009 (plan info only) |
| `prov-db-dynamic-resize-policy` / `-daily-time` | scale-speed / 03:00 | when the live **memory** apply happens |
| `prov-db-dynamic-resource-can-change-script` / `-change-script` | — | client feasibility / client resize hooks |
| `prov-db-resource-raised-over-plan-script` | — | client veto on an over-plan grow |
| `monitoring-system-resources` (global) | on | the sensor the whole thing reads |

### 8. Tests

Unit: `TestCanGrowBeyondPlanEnvelopeRoundsUp`, `TestOverPlanGrowAllowedCPUStep`,
`TestDynamicGrowRefusalIsTrackedState`, `TestDynamicShrinkTargetAlignsToTheDBU`,
`TestUndercommitFloorDBU`, `TestOpenSVCCPUQuotaKeyword`, `TestResourceReadingStale`,
`TestCheckResourceConsumedWithholdsOnStaleReading`, `TestGetDatabaseMetricsSkipsDBUSeriesWhenStale`, the `TestK8sResize_*` /
`TestCompletePendingK8sMemoryResize_*` family. Live validation (dev3, 2026-09-15): grow
1 → 2 fired 2 s after a saturating load, refusal 2 → 3 tracked + ERR00112, cleared after
one window; #1795 observed on the two non-API nodes.

### 9. Open

- Resource axes declared in the /etc cluster file are immutable: a dynamic move lands in
  `immutable.toml` and is lost at restart. They must be dynamic for any resize to persist.
- Flipping `prov-db-docker-run-args-limit` off on a running cluster removes the docker cap
  at the next recreate without installing the slice cap: write the pg keywords on the flip,
  and track "uncapped" as a state.
- **#1803** — `innodb_buffer_pool_size_max` on MariaDB 10.11.12+/11.4.6+/11.8.2+: the live memory
  grow no-ops until the configurator sets it and the grow verifies the applied value.
- The ResourceManager has no **allocated** ledger: configured-over-plan is visible only as
  the graph line, not as an over-commit the pool accounts for.

## Two memory limits: live working memory vs the container ceiling

A DB container has **two** distinct memory limits, changed by two different mechanisms:

1. **Working memory — live, no restart.** The in-plan resize
   (`cluster_resize_dynamic.go`, gated by `prov-db-dynamic-resource`) moves the *running*
   memory and reconfigures MariaDB in lockstep, orchestrator-agnostically:
   - `ResourceResizer.ConfigResize` changes the cgroup live — OpenSVC via the om3 **PG update**
     (`pg_mem_limit`, `PGUpdateInstanceV3`); Kubernetes via the **in-place Pod `resize`
     subresource** (`k8sResizer`, `cluster_resize_k8s.go`; 1.33+ by default, 1.27-1.32 behind
     `InPlacePodVerticalScaling`), selected when `prov-db-docker-run-args-limit` puts the
     Requests == Limits pair on the DB container -- memory AND cpu in one patch, confirmed
     against the Pod on the monitor tick. No container recreate.
   - the shared orchestration then runs `resizeMemorySQL` (`SET GLOBAL innodb_buffer_pool_size`
     + key_buffer / tmp_table / join_buffer / max_session_mem_used …).
   - **the redo log follows the memory model live** (#1820): `applyRedoLogResize` runs, on its
     own right AFTER the memory statements (on grow and on shrink), `SET GLOBAL innodb_log_file_size` on
     MariaDB ≥ 10.9 (online redo resize, MDEV-27812) or `SET GLOBAL innodb_redo_log_capacity`
     on MySQL/Percona ≥ 8.0.30, valued from `GetConfigInnoDBLogFileSize` (BP/4 as a power of
     two, floor 128 MB, cap 16 GB, #1749), then READS THE VALUE BACK: an exec error or a runtime
     that did not take the value falls back to the restart cookie (ExecScriptSQL only reports
     error 1238, a silently failed redo resize would defeat the anti-OOM point of #1749). Older
     releases: no statement, the generated config already carries the size and the memory step
     sets the restart cookie (`redoLogRestartOnly`). Why last: a redo shrink waits for the checkpoint to pass the new
     end and must not sit in front of the memory release; a redo grow needs the new file's
     worth of free disk during the switch. Before this, a memory step moved the buffer pool
     live but left the redo at its boot-time size: after a shrink to 1 DBU the redo could
     again exceed the whole cgroup (the #1749 recovery problem).
   - anti-OOM ordering: **grow** = cgroup up → buffer pool up; **shrink** = buffer pool down →
     (deferred, async-aware) cgroup down, never below live memory
     (`completePendingCgroupShrink`).
   - the cap follows the load **both ways**: `DriveDynamicResize` steps an axis up (+1 DBU) when
     any server saturates it for `prov-db-scale-up-config-in-plan-speed`, and
     `driveDynamicShrink` moves it down when **every** live server under-uses it
     (consumed ≤ config × `prov-db-cap-shrink-pct`) for `prov-db-scale-down-config-in-plan-speed`:
     in one move, **aligned to the DBU** = the smallest whole DBU that keeps every server's peak
     consumption under the high-water mark (`1 - prov-db-cap-safety-pct`), bounded by the
     **undercommit floor** `prov-db-undercommit-pct` (the pendant of the overcommit ceiling:
     floor(plan × (1 - pct/100)) DBU per node, never under 1 DBU). Memory first then cpu. Grow
     always wins; one move per window either way.

2. **The container ceiling — only on recreate.** The docker `--memory` in the OpenSVC
   `container#db` run_args (`GetDBContainerMemoryCapMB`) is the outer hard limit, set at
   container **create**. It is the plan tier (`prov-db-resource-align`, default `plan` →
   `(plan DBU / #nodes) × mem-ratio`), deliberately above `prov-db-memory` so the live resize
   has headroom to grow into. It cannot change without recreating the container.

**`prov-orchestrator-deployment-upgrade-on-start`** (default on) is what applies (2). On each
node (re)start in a rolling restart/upgrade, `UpgradeDatabaseDeploymentOnStart` (prov.go)
re-renders and pushes the full deployment BEFORE start, so the recreated container comes up on
the current service config — the plan-driven ceiling, run_args, env; the image the service
runs is kept, #1861, and is in any case the explicit release pinned by the last provision or
rolling upgrade, see `doc/implementation/cluster/DATABASE_IMAGE_PINNING.md` — instead of the
one written at the last provision. OpenSVC v3 → `OpenSVCUpdateDatabaseTemplate` (full re-push);
K8s → the on-develop image-update path (container resources stay owned by `k8sResizer`).
Non-fatal in the rolling loop: a push failure leaves the previous cap and never breaks the
restart. So: the live path moves working memory under the ceiling with no restart; this gate
raises the ceiling itself, on the next restart, when the plan grows past it.

## Live-resize timing: `prov-db-dynamic-resize-policy`

The live memory resize adjusts `innodb_buffer_pool_size`. On a MariaDB without the modern
instant/resizable buffer pool (MDEV-29445), that resize is *chunked* — quantized to a
non-dynamic `innodb_buffer_pool_chunk_size` grid (re-tuning it needs a restart) **and** it can
**stall** the workload while it runs (especially a shrink, which withdraws pages). We do **not**
block the resize on old releases — we control *when* it happens so a stall lands at a chosen
time. Two orthogonal timing knobs:

- **`prov-db-scale-*-speed`** (existing) — *how long* saturation must persist before a resize is
  **triggered** (the sustained-saturation throttle; see the gate section above).
- **`prov-db-dynamic-resize-policy`** (this) — *when* a triggered memory resize is **applied**:
  - **`scale-speed`** (default) — apply immediately; cadence is the scale-speed timeframe. (No
    separate "live" value — that IS the scale-speed-governed default.)
  - **`daily-time`** — apply only inside the daily window `prov-db-dynamic-resize-daily-time`
    (`HH:MM`, server-local), so any buffer-pool-resize stall is contained to an off-peak hour.

**Release facts (checked 2026-09-16, MariaDB KB + developers@ thread):**
- `innodb_buffer_pool_size` is dynamic since MariaDB 10.2.2 / MySQL 5.7.5; before MDEV-29445
  the resize is chunked and **blocks the workload** (running transactions must finish, new ones
  needing the pool wait, nested ones may fail; a shrink is the longest) — hence `daily-time`.
- **MariaDB 10.11.12 / 11.4.6 / 11.8.2** (MDEV-29445): chunks removed; new **read-only startup**
  `innodb_buffer_pool_size_max`, **default = the startup `innodb_buffer_pool_size`**. A runtime
  grow above it is refused with warning 1292 and the value stays → our live memory grow
  **silently no-ops** on those releases unless the configurator sets `_max` at startup and the
  grow path verifies the value (#1803). Also MDEV-37557 (resize commits memory at once → crash
  risk under pressure), MDEV-32339 (a shrink may not release memory → `completePendingCgroupShrink`
  may wait forever).
- PostgreSQL: `shared_buffers` is startup-only → restart cookie.

`maintenance` and `restart` are deliberately **not** policy values: a resize deferred to a
restart already rides the maintenance window via the deployment-upgrade-on-start gate, so they
collapse into "defer to restart" (`prov-db-dynamic-resource = off`), not a resize-timing mode.

Mechanics (`cluster_resize_dynamic.go`): the memory branch of `ResizeDynamicResources` is gated
by `dynamicMemoryResizeApplyAllowedNow()` — under `daily-time` outside the window it skips the
apply; `DriveDailyDynamicResize()` (called per tick from `SetStatus`) reconciles live memory to
the provisioned target once per day when the window opens (`LastDynamicResizeDay` guard,
`dynamicMemoryResizeDue` decides grow/shrink and skips a no-op). CPU/IO tuning never routes
through the gate (no stall) and is unaffected.

**Gated by jobs execution.** A live memory resize never runs on a server while a dbjob
(backup/optimize/reseed) is executing there (`server.IsRunningJobs`) — a buffer-pool resize or
cgroup change under a heavy job risks OOM/contention and could fail the job. This gate applies
to BOTH policies: `scale-speed` skips a busy server (retries on the next trigger), and because
backups typically run at the same off-peak hour as the daily window, `daily-time` opens a
`dynamicResizeWindowMinutes` (60 min) window from the daily time and **waits** for the job to
finish (`anyServerRunningJobs`) — the day is marked done only once the resize actually applies,
so a backup running at `03:00` just delays the resize to the first idle moment in the window
rather than skipping the day.

## Status / TODO

Implemented: the substrate above, plus the per-axis **emission** of consumed metrics
(`service_*` raw + `dbu_*` DBU translation, srv_snd.go) and the **GUI graph** that reads
them — `ChartGroupedDBU` (grouped bars per axis: real conso → DBU, pivot max line, plan
line = the configurator ceiling the GUI reads but does not own).
Follow-ups: `SetPlan` wiring — the plan is a **client-set DBU size** (whole units); a
**+1/−1 DBU resizes `prov-db-*`** at the locked ratio (except admin-immutable resources)
and is **NOT** derived from them, driven by `AddDBU`/`RemoveDBU`. Also `SetServerAgent` /
`SetAgentCapacity` from physical monitoring (#1778),
per-cluster/agent/minute **emission** (the data), then the burst/overcommit **policy**
and the heatmap.

**APU plan — now wired (Compute track, apps + proxies unified).** The two stateless
Compute workloads the configurator provisions — app deployments (`cluster.Apps`) and
proxies (`cluster.Proxies`, ProxySQL/HAProxy/MaxScale) — share ONE Compute/APU track,
keyed `AppKey{Cluster, App, Kind}` with `Kind` = `app` | `proxy`. `RefreshComputePlanAPU`
(per tick from `SetStatus`) projects each unit's configured resources (`prov-app-*` /
`prov-proxy-*`) into APU via the Compute profile (`ComputeUsedAPU`) and records the plan
(`SetAppPlan`); `AppPlanByCluster` / `AppPlanByClusterKind` aggregate it (`APUAggregate`,
3 axes, no io), mirroring `PlanByCluster` on the DBU track. The plan is deterministic
from config, so no sensor is needed. **Still open:** the APU **consumed** sensor (a
compute sensor reading the app/proxy container cgroups, like the DB sensor feeds
`IngestDBUMaxes`) — until it lands `AppConsumedByCluster` reads zero; and apps use
cluster-level app sizing (per-app `AppConfig` matching is a refinement).

Resize gates — **step 1 now wired** (2026-09): the memory grow branch of `ResizeDynamicResources`
calls `resourceManagerAllowsGrow` **before** the infra feasibility. A within-plan grow passes
untouched; a grow PAST the plan is gated on `CanGrowBeyondPlan` (the commercial overcommit budget)
AND, when the node's `AgentCapacity` is known, on the physical free pool (`UsableCeilingDBU(agent)`
must cover `ConsumedByAgent(agent) + (target − plan)`). A refusal logs and skips the live grow —
the client must raise the plan (the `IsNeedResourceCapUp` claim).

### Dynamic-resize trigger — the QPS-driven escalation (CPU → memory → IOPS)

`DriveDynamicResize` (per tick from `SetStatus`, gated by the existing
`prov-db-dynamic-resource` — no separate flag, the dynamic resize IS this trigger) grows the axis
the database is **actually binding on**, one +1 DBU step per scale-up window. The order is not
arbitrary and it is not per-axis-independent — the axes are coupled through the buffer pool, so
the driver uses **QPS as the objective** and lets the DB tell us which resource is short instead
of guessing:

1. **CPU first.** If any node's cores are pinned (`cpu` in `CanScaleConfigInPlan(true)`), nothing
   else moves throughput — grow CPU. A CPU-bound server will not answer a memory or IOPS grow with
   more QPS, so this must be checked before the throughput lever.
2. **Memory is the first throughput lever.** A bigger buffer pool cuts IO on **both** sides — read
   misses (`Innodb_buffer_pool_reads` → disk reads) *and* forced eviction / dirty-page flushes
   (`Innodb_buffer_pool_wait_free` → disk writes). So **IO saturation is usually relieved by
   memory, not IOPS.** When throughput-limited (mem or io due) and not CPU-bound, grow memory.
3. **IOPS is the last resort.** After a memory step, the next window compares cluster QPS
   (`currentClusterQPS`, the master's `Queries` delta) against the pre-grow value. If the step
   bought **> `dynamicResizeQPSMarginPct` (5 %)** more QPS, memory was the constraint → keep
   growing memory. If QPS **plateaued**, the working set now fits / the cache is no longer the
   bottleneck → the IO is *genuine* (not eviction) → escalate to a **+1 DBU IOPS** step. Buying
   IOPS before this point would only paper over an undersized cache.

So the loop is a hill-climb: **CPU (if pinned) → memory (while it pays off) → IOPS (once memory
stops paying off)**, with QPS measured over the scale-up window at each step (verify-after-action,
same cooldown as the resize convergence check). `growAxisInPlan` clamps every step to the per-node
plan ceiling (memory `GetDBContainerMemoryCapMB`, cpu `floor(plan)` cores, io `plan × 1000` iops),
records the axis + pre-grow QPS for the next window's plateau test, and applies live via the axis
setter. One step per scale-up window (cooldown), skipped during failover, hill-climb memory reset
when nothing is constrained.

**In-flight gate** (`isMemoryResizeInFlight`): a new memory resize is never stacked on one that has
not converged — both `ResizeDynamicResources` (memory) and `DriveDynamicResize` skip while the
runtime `INNODB_BUFFER_POOL_SIZE` is still off its target (async InnoDB resize) or a
`PendingCgroupShrink` is outstanding. This turns the cooldown from "wait 1 minute" into "wait until
the pool actually reached its new size", closing the grow-vs-async-resize / grow-vs-pending-shrink /
double-SET-GLOBAL races.

**Physical depth.** Memory grow is physically effective (buffer-pool grow under the container
ceiling, `pg_mem_limit` + pg update). **CPU is too, since 2026-09-14**, when the cap lives on the
om3 PG slice (`prov-db-docker-run-args-limit` off): `openSVCResizeCPU` writes `pg_cpu_quota` in
the om3 syntax and re-applies it live (`openSVCApplyPGKeywords` → `PGUpdateInstanceV3`), on top
of the `SET GLOBAL` re-tune. **IOPS has no cgroup primitive**: om3's process group knows cpus,
mems, cpu_shares, cpu_quota, mem limits, swappiness and `blkio_weight` — no `io.max` — so an
IOPS step stays a DB-side tuning on every agent version (a real cap is an OpenSVC feature
request). The memory hill-climb and the CPU step are the provable halves. Still open beyond that: dynamic
**shrink** (the deliberate reclaim, must clamp at the plan floor), cap-up (`IsNeedResourceCapUp`)
still a signal nothing consumes, the physical gate is instantaneous (no reserve / co-tenant
reclaim — Type-2 safety is a later step), and `overcommit_dbu` is not yet a tracked/emitted
ledger. The other resize entry
points remain `SetDB*` via the API, the CLI configurator, or a plan apply (`applyPlanSpec`). Wiring needs a **target-first** restructure
of the `SetDB*` setters (compute target → gate → mutate; today they mutate then resize). And the
**infra grow is memory-only**: `SetDBCores`/`SetDBDiskIOPS` only re-tune DB SET GLOBAL vars (no
cgroup resize; CPU cgroup limit resize is a marked follow-up), disk has no live path — so a real
multi-axis grow (needed for granularity-C on cpu/io/disk) is still missing.

## On-premise (first-class, not cloud18-only)

The whole model applies **on-premise**, not only in the cloud18 marketplace. The technical
core is identical — unit projection (DBU/APU), capacity monitoring, the mediated
claim/resize, refund on the measured gap; **only the commercial envelope changes**:
- **agent capacity** = the client's **own metal** (same physical-first monitoring);
- the "price" is a **license quota**, not a marketplace €/unit — and **over-quota is
  state + alert, NEVER a gate** on monitoring or on the running DB (F-laws);
- the claim's dynamic resize runs through **on-prem drivers** (reuse the OpenSVC
  zfs/lvm/snapshot drivers, or a client hook `prov-db-dynamic-resource-change-script`),
  not a cloud orchestrator.

So the DBU/APU contract, the claim, and the resize plugin must never assume the cloud18
marketplace is present.

## The reservation contract: per-instance, classed, rolled up

repman matches a **technical reservation contract** to **real usage** against the
**hardware quota** — three distinct things. The RM owns only the third (capacity / room /
auto-placement); the **reservation lives with each service**, and the diff (reservation −
usage) is what repman watches.

**Unit is about *what* a service provisions, not *who* provisions it.** DBU = stateful /
storage (a MariaDB/MySQL node, *or* an app-deployed **pg**/**minio/S3**); APU = stateless
compute (a proxy, *or* a stateless app like phpMyAdmin/PHP). An app can be **either** — so
neither contract is "per-node × count"; both are **sums over per-instance reservations**
classified by unit.

**The tracking primitive is per service instance, attributed to placement — never a cluster
total.** A `# APU per cluster` can't be decomposed back to a node, so it can't drive
per-node usage-diff or a correct scale delta. Each instance is a record
`{ unit, reservation, real usage, node/agent placement, class }`, keyed `AppKey{Cluster,
Name, Kind}`, rolled up **per node** (room + auto-placement) and **per cluster** (the
contract view — `prov-service-plan-dbu`/`-apu` are reporting rollups, not the primitive).

**Class decides how a ±1 is affected:**
- **Controlled** (repman orchestrates + sizes): MariaDB/MySQL topology (DBU), proxies (APU)
  → `ChangePlanUnits(±1)` is **applied**, repman resizes/places (resource-follow).
- **Uncontrolled** (apps, client-created): repman does not define them but **tracks
  reservation + usage and scales the APU reservation with usage** — apps are the *primary*
  scale target (dev PHP ≈0 CPU → large idle gap; prod PHP → unbounded growth). Class changes
  *how* we act (only its reservation/limits, never its definition), not *whether* it scales.

**Borrow — capping vs overage are two figures in two durable places.** A service's guaranteed
reservation is its Plan (`PlanDBU`/`PlanAPU`). To burst beyond it, the service **borrows** DBU/APU
from the ResourceManager pool (the slack under-consumers leave on the agent). There is **no
"provisioned" quantity** — only Plan (contract) and consumed (real usage) are real. The borrow has
two faces:

- **granted borrow = the cap.** Capping is enforcement: the cgroup cap is a concrete
  `cap = Plan + borrow` — headroom the pool lends so the workload has room above its plan — SET on
  the container (`docker --memory` / om3 `pg_mem_limit` / the live cgroup) by the resize. It lives
  **in the cgroup / orchestrator** (durable, re-read on the deployment-upgrade-on-start), never
  repman-memory-only. That service's granted borrow = `cap − plan`.
- **used overage = the bill.** `consumed − plan` (clamped ≥0) — what the service actually used
  beyond its contract. **DERIVED at query time** via `diffSeries` over the two durable Graphite
  series (`plan_dbu`/`plan_apu` and `mysql.*.dbu`/`apu.*.apu`); nothing stored, like over/under-commit.

Borrow is best-effort — it yields when a lender reclaims its reservation — and the overage is billed,
always bounded by `Σ real ≤ agent ceiling`. The RM lends from the pool; any live **pool ledger**
(Σ granted borrows, so it never over-lends the metal) must be a **rollup recomputed from those
durable sources** (each cap from the orchestrator, plan/consumed from Graphite), restored on reload
— never an in-memory-only field (T18 / the graph-flap lesson).

**Client hooks (two levels).** `prov-plan-increase-script` fires **per cluster** in `ChangePlanUnits`
when the client raises a unit's plan/contract (non-zero exit refuses the increase).
`prov-db-resource-raised-over-plan-script` fires **per service** in `resourceManagerAllowsGrow` at the
borrow moment (`target > plan`, budget + pool OK), passing `plan/target/borrow` (DBU/node) — non-zero
exit vetoes the borrow. Contract-level authorisation is per-cluster; the borrow/placement action is
per-service, matching the ledger. Both use the `prov-db-dynamic-resource-*-script` exec/env convention.

**Implemented (this pass):** the per-instance reservation / usage / placement / class ledger
(`RefreshComputePlanAPU` → `SetAppPlan`/`SetAppAgent`/`AppKey.Kind`; `IngestAppConsumedAPU` →
`SetAppConsumed`); `prov-proxy-apu` (default 2) drives the per-proxy reservation (plan ledger,
`ChangePlanUnits(APU)`, resource-follow); apps sized **per-app** from their own `AppConfig`; the APU
**contract = the `AppPlanByCluster` rollup** (`plan_apu` emit + GWARN016 read it, not the now-vestigial
`prov-service-plan-apu`). **DBU now mirrors it**: `prov-db-dbu` (default 2) is the per-node DBU
reservation (client-controlled, dynamic layer — never `/etc`-locked, fixing the admin-lock trap);
`RefreshDBUPlan` wires `SetPlan` per server; the DBU contract = the `PlanByCluster` rollup (`plan_dbu`
emit via `GetPlanDbu` + GWARN016 read it). `prov-service-plan-dbu` is now deprecated/vestigial.

**Remaining:** (1) **Borrow tracking** — per-service `BorrowDBU`/`BorrowAPU` from the RM pool; cgroup
cap = Plan + Borrow. (2) Register app-provisioned **pg/minio** as **DBU** ledger entries into
`prov-service-plan-dbu`. (3) **Consumed source** — scrape OpenSVC `/metrics/pg` (`opensvc_pg_cgroup_*`:
`cpu_usage_usec` Δ→cores, `memory_current_bytes`, io) into `Ingest*`, retiring the custom sidecar
**(needs om3 ≥ rc33: `/metrics/pg` + cgroup-v2 reads landed 2026-08-31)**. (4) ~~Real CPU cgroup
resize~~ **done** (`openSVCResizeCPU`, see "om3 process-group facts" below); IOPS cgroup cap
impossible (no `io.max` in om3 pg); "unset resets the slice" and `pg reset` do **not** exist in
any om3 release up to rc36 — always write explicit values.

**Vocabulary:** units are **DBU**/**APU**; classes **controlled**/**uncontrolled**; never
"credits" (the former app accounting, removed 2026-09-29) or "tier".

## om3 process-group facts (checked on opensvc/om3 up to v3.0.0-rc36, 2026-09-14)

- **`pg_cpu_quota` unit.** `util/pg CPUQuota.Convert`: `quota = pct × period × cpus / maxCpus / 100`,
  `cpus = 1` when no `@` is given. So a bare `300%` = 3/maxCpus of ONE core (0.125 core on a
  24-thread node — the dev3 "300% → 0.09 core" surprise). With `@all`, `cpus = maxCpus` cancels and
  `pct = cores × 100`: **`300%@all` = 3 cores on any node.** repman always emits
  `OpenSVCCPUQuotaKeyword(cores)` = `"<cores*100>%@all"`. Byte-identical rc20 → rc36. The 2.1
  agent (`drivers/pg/linux.py`, fixed in build 1876) has the OPPOSITE convention (`300%` = 3 cores,
  `@all` multiplies by the thread count) — this helper is for the v3 template/API path only.
- **Config push vs. instance start race (#1792).** `PUT /object/.../config/file` commits the file
  synchronously but the daemon reloads the instance config (`icfg`, checksum = md5 of the file)
  asynchronously. An action issued in the same second — the rolling restart's start, a pg update —
  runs on the PREVIOUS config (belair 2026-09-14: conf written 08:57:22.89, start 08:57:22, jobs
  container created 08:57:30 without the pushed mount). `WaitObjectConfigSettledV3(node, …)` polls
  `GET /instances?path&node` until `data.config.csum` equals the md5 of the (re-read) file;
  `OpenSVCUpdateDatabaseTemplate` and `openSVCApplyPGKeywords` call it before returning/acting.
- **No `io.max`**, no `pg reset`, no `"default"` value: unset pg_* keywords reset nothing on either
  agent. Always write explicit values (a very large `%@all` means "unlimited").
- **Metrics.** `/metrics/pg` with correct cgroup-v2 reads exists from **rc33** (rc31 "Latest" lacks
  it). That is the target for retiring the dbjobs/sidecar sensors.

## Laws

T7 (unified interface — capacity is orchestrator-agnostic), T16 (ratios/params in TOML
when made configurable), T18 (Graphite is the bounded history, no in-memory buffer),
T20 (one conversion source — reconcile `ComputeUsedDBUPerNode`), T6 (GUI for the editable
capacity). Commercial axis (refund %, overage, tiered price) stacks on top and never
gates the technical path.

## Billing: the month statement (2026-10-01)

Owned by the ResourceManager (`cluster/resource_manager_billing.go`), not by the clusters:
the manager holds every cluster's plans, consumption and borrows, receives the unit prices
(`SetPrices` from cloud18-marketplace-*-price and the over/under-commit percentages, refreshed
at every capacity tick) and is the one place that prices usage.

**Price source of truth (2026-10-10, #1965):** the unit prices are the instance's
(`scope:"server"`), held by the manager; a cluster never prices from its own copy of them.
Every reading and the billing feed take ONE snapshot per evaluation through
`cluster.unitPrices()` (`ResourceManager.Prices()`), so the price and the over/under
percentages of a line come from the same list. Before the manager received its first list
(`SetPrices`, at cluster init and every tick) the cluster copy is used, never zeros; without a
manager (unit tests) too. Why: the ledger keeps the price a cluster sends when it is above 0,
and the cluster copy, taken at load and then written into `<cluster>.toml` by the cluster's
periodic save, won over the instance's list: a price set through the API never reached the
bills, even across restarts (RapidSpace billed 12 / 6.67 with the instance at 14 / 11).
Tests: `TestClusterPricesFromResourceManager`, `TestBillingUsageCarriesManagerPrices`.

**Rule (Stéphane):** the price is the INTEGRAL over every monitoring period since the first
of the month of each unit family's rate, `rate = unit price × [plan + over × (100+over%)/100 −
under × under%/100]`, over = max(0, billable − plan), under = max(0, plan − billable). Five
families: `dbu` (database plan vs the servers' measured DBU, `databaseUnits` in
cluster_billing_feed.go, below), `stateful_dbu`, `apu`, `bku`, `bau` (no plan, priced only on
the partner's storage).

**Database DBU = measured use (2026-12-13).** Unit monitoring: repman monitors the units (DBU,
APU, BKU, BAU, GWU) against the technical plan (what the cluster is sized and reserved for) and
the unused-plan credit; turning them into money is the CRM's job. `databaseUnits(plan)` applies
the APU and stateful rule (`computeUnitBilling`): each running server counts max(1, ceil(measured
DBU)), the measured DBU being its last sensor reading (`DBUConsumed`, peak pivot of the four
axes); a down server (`IsDown`: failed, suspect or error-auth, on purpose) counts 0; an
unprovisioned cluster, or one with no server, counts 0, so its whole technical plan is
unused-plan credit (under-commit rate). A running server whose reading is missing or older than
`resourceSensorFreshnessWindow` (3 min) is unmeasured: it counts plan / servers (multiplied
before divided, so an all-unmeasured cluster counts exactly its technical plan), so a silent
sensor shows no unused-plan credit and nothing over the technical plan (F5: no reading is never
"idle"). Why: from the first unit ledger (2026-10-01) until this change the family counted the
config DBU per node × nodes (the technical plan when unprovisioned), on the assumption that the
dynamic resize moves the config above the plan (borrow) or below it (shrink). Since #1903
(2026-10-07) the shrink floors the config at the technical plan, so the unused-plan credit of
this family was structurally 0 on every cluster (the last non-zero one: a 2-DBU config under a
4-DBU plan on 2026-10-01/02), an unprovisioned cluster counted 100 % of its plan while APU and
BKU showed their unused units as credit, and a configuration grown above the plan counted as
over-commit while idle. The configured size is no longer read by unit monitoring. Tests:
`TestDatabaseUnits*` (cluster_billing_feed_test.go): unprovisioned technical plan 3 → unused-plan
credit 3 × unit value × 0.8, all servers down, running under the plan → credit, over the plan →
over-commit, unmeasured / stale / down servers, plan splits, no server.

**Feed:** every tick, with its compute metrics batch, a cluster calls `RecordUsage(name,
identity, usage, now)`: the manager prices the rows, accrues `Δt` (bounded by 5 min: a pause is
not billed as if the last reading had held) into the running **month statement**, and hands back
the `billing.<CLUSTER>.<family>.{plan,over,under,rate}` series for the graphs. Identity =
partner (this infrastructure's Cloud18 domain/subdomain-zone) + sponsor identities (role
sponsor, emails for SSO), captured with every tick so a cluster dropped on the 12th keeps its
12 days.

**Consumed units of the logged user:** `GET /api/me/units` (any logged user; `handlerMuxMyUnits`) answers, for the clusters the user sponsors or has access to, invoice lines per unit family: reserved (the plan, debit), borrowed (over the plan, debit), unused (under the plan, credit), in unit-months so far with the end-of-month projection, subtotal per cluster and totals per unit kind; on a Cloud18 instance (`cloud18` on) each line also carries the amount in EUR at the cluster's unit price, + debit / - credit, and its projection; elsewhere units only (the money is the provider's). Shown in the GUI under the user pill, *Consumed* tab (`UserInfoPanel`).

**Statement file = the record for the back office:** `<working dir>/Units.log` (JSON; the running month, rewritten every minute, never staged by the periodic git sync; at the month rollover the closed month is committed and pushed ONCE to the git sync repository, "Units statement YYYY-MM final", then the file starts the new month — past months are the git history of `Units.log`; `GET /api/global/price/{month}` serves the current month only); before each push the closed month is copied to `usage_<MM>.log`, committed with it and kept: a yearly rotating buffer (the same month a year later replaces it), so the month stays on disk whether or not it was pushed; formerly `billing/billing-YYYY-MM.json`
(`MonthStatement`: month, prices, per cluster partner / sponsors / rows with the unit-months and
EUR, totals, projection), written atomically every minute (`Tick`, from
ProduceContractedCapacityState) and reloaded at start; at the month change the file is closed
`final: true` and one line per cluster goes to the log (module billing). Graphite retention for
`billing.*` is 35 days (share/schemas.conf) so a restart can re-integrate the month to date of
every live cluster from the series (`BackfillFromGraphite`, once, when graphite answers): memory is
the working copy, the file is the truth for a dropped cluster, graphite the recovery.

**API/GUI/MCP:** `GET /api/global/price[/{YYYY-MM}]` (global-admin-show; running or past month, +
the list of months on disk), `GET /api/clusters/{clusterName}/price` (cluster ACL), the "Month
statement per cluster" table on the Resource Manager page, MCP `get-cluster-price` and
`get-cloud18-cluster-price` (reads the cluster route on the remote infrastructure). Tests
`TestUnitRate`, `TestResourceManagerBillingAccrualAndStatement` (accrual, gap, reload, backfill,
rollover).

## Per axis: grow and shrink as the code runs them (2026-10-01)

`DriveDynamicResize` (cluster_resize_dynamic.go) each tick, active only, not in failover, one step per
scale-up window, never while a memory resize is in flight. Evidence = the per-server tracked states
`ResourceConsumedOverConfigAxes` / `ResourceConsumedUnderConfigAxes` sustained over the window
(`canScaleSustained`, graphite-backed for windows over 1 min), plus `BufferPoolMemGrowDue` for memory.

| axis | grow (growAxisInPlan) | gate | shrink (driveDynamicShrink / dynamicShrinkTarget) | floor | applied by |
|---|---|---|---|---|---|
| cpu | priority 1 when cpu is due: +1 core | overPlanGrowAllowed (envelope, node pool, client hook) else ERR00112 | all servers under cpu: smallest DBU keeping the peak under the mark | UndercommitFloorDBU | SetDBCores → SET GLOBAL re-tune + openSVCResizeCPU (pg_cpu_quota) |
| mem | when mem or io is due and no plateau: +1 DBU of memory, clamped to GetDBContainerMemoryCapMB | in-flight gate; over plan by ResizeDynamicResources | first in the shrink order | UndercommitFloorDBU | SetDBMemorySize → buffer pool live, pg_mem_limit deferred on shrink, redo follows |
| io | only after a memory step that bought no QPS (plateau check) or memory at its ceiling: +1000 IOPS | overPlanGrowAllowed | all servers under io: plan or peak+margin on the grid | the plan (cap, not consumption) | SetDBDiskIOPS → innodb_io_capacity/_max, write threads; no cgroup primitive |
| disk | followDiskUsage: declaration follows the datadir in whole GB, applied first and alone | within plan free, else the envelope | all servers under disk: plan or peak+margin on the grid | the plan | SetDBDiskSize → applyDiskResize → om3 volume resize (grow only on rc40, WARN0226 refusal, WARN0221 quota above) |

Shrink order: mem, cpu, disk, io, one axis per tick, only when nothing is saturated.
