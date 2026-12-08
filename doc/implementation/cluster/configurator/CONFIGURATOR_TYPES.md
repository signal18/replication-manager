# One configurator per app type (4.0.1)

Decided by Stéphane (08/12): the cluster holds a **list of configurators, one per app type**
(db, proxy, postgres, php, manticore, clickhouse, elasticsearch, kafka, valkey, memcached,
rabbitmq). The same `cluster/configurator` code serves every type (T2). Each app brings its
monitor; the monitor brings its configurator type (its moduleset). Tags are part of the
configurator, cluster-wide, per type. No compatibility layer: every path replaced here is migrated
and deleted in the same work, existing TOMLs migrated on load.

## 1. Today

- `Configurator` (cluster/configurator/configurator.go) hard-codes two modules: `DBModule`
  (`mariadb.svc.mrm.db`) and `ProxyModule` (`mariadb.svc.mrm.proxy`), their tag catalogues
  (`ConfigDBTags`, `ConfigPrxTags`), their tag lists (`DBTags`/`ProxyTags`, from `prov-db-tags` /
  `prov-proxy-tags`, and their `…Discover` twins), and their CRC accept flow (`ActiveDBCRC`,
  `PendingDBCRC`, `ActivePrxCRC`, `PendingPrxCRC`, `CheckComplianceUpdate`,
  `AcceptComplianceUpdate`, `ReloadComplianceFromDataDir`, the accepted copies on disk).
- A parallel path for apps, `cluster/app_configurator.go`: `loadAppConfiguratorModule` (embedded or
  pull copy of `moduleset_<engine>.svc.mrm.db.json`, no CRC, no accept), `renderAppConfigurator`
  (unfiltered rulesets only: no tags), keyed by `prov-app-configurator` on the app.

## 2. Target

```go
// configurator.Module: one app type's configurator part, the same code for every type
type Module struct {
    Type        string            // "db", "proxy", "manticore"...
    Moduleset   string            // collector moduleset: "mariadb.svc.mrm.db", "manticore.svc.mrm.db"
    Compliance  config.Compliance // the moduleset (embedded export, or the back office's pull copy)
    Catalogue   []*v3.Tag         // the tags its filtersets define (was ConfigDBTags / ConfigPrxTags)
    Tags        []string          // the tags in force (prov-<type>-tags)
    Discover    []string          // the tags discovered on a running server (db, proxy)
    ActiveCRC, PendingCRC uint32  // the accept flow, per type
    claims      map[string]map[string]bool // tag -> consumers that rely on it (section 4)
}

type Configurator struct {
    Modules map[string]*Module   // replaces DBModule, ProxyModule and their fields
    ...                          // the database-specific sizing (budgets, GenerateDatabaseConfig) stays,
                                 // reading Modules["db"]
}
```

- **Type registry** (code, one table): type → moduleset name → embedded file
  `share/opensvc/moduleset_<moduleset>.json` → render mode (fragments or single file, section 5).
- **Creation**: `db` and `proxy` at cluster start, as today; any other type when the first app
  of that type appears (`EnsureModule(type)`), from the embedded export or the pull copy in
  `<share>/plugins/data` (the same `ReloadComplianceFromDataDir` / CRC logic, per type).
- **The app's type**: the one its **monitor declares**. The monitor interface carries
  `ConfiguratorType() string`: each monitor declares which configurator type (moduleset) it uses.
  The mapping is **many to one**: MariaDB and MySQL share the `mariadb` moduleset (its version
  filters tell them apart), so both declare `db` even when their monitors are different instances;
  PostgreSQL declares `postgres`. Monitors may differ in instance or implementation as long as they
  implement the same interface (the PostgreSQL path is not forced into a shared monitor). The
  product monitors declare theirs (`AppProductMonitor.Product()`: valkey, memcached, manticore,
  elasticsearch, kafka, rabbitmq); monitor_clickhouse and monitor_php are written in this job
  (decided 08/12), so no type is named by `prov-app-configurator` any more.
- Cluster-scoped values (server ids, domain ids, topology, node ids) are resolved by the
  configurator in the cluster, as for `db` today (`ServerMonitor.GetEnv`).

## 3. Tags, per type, cluster-wide

- **Key** (T16/T19): `prov-<type>-tags`, the naming of `prov-db-tags` and `prov-proxy-tags`:
  `prov-manticore-tags`, `prov-elasticsearch-tags`, `prov-clickhouse-tags`, `prov-kafka-tags`,
  `prov-valkey-tags`, `prov-memcached-tags`, `prov-rabbitmq-tags`, `prov-php-tags`,
  `prov-postgres-tags`. Values without the type prefix, like the database tags: the filterset
  `manticore.storage.columnar` is matched by `columnar` (`filterMatchesTag`, the type's own
  moduleset only).
- **API** (T6): the routes of `add-db-tag` / `drop-db-tag` generalised:
  `settings/actions/add-tag/{type}/{tag}`, `drop-tag/{type}/{tag}`; the db and proxy routes are
  re-pointed to them and removed (no compatibility layer: the GUI calls the new ones). ACL: the
  grant of the db tags. Swagger regenerated.
- **GUI**: the Configs page shows one pill block per type present in the cluster (the catalogue of
  its moduleset), the db and proxy blocks being two of them.
- **Accept flow**: `compliance-diff` and `accept-compliance` take the type; WARN0168 names it.

## 4. Who sets a tag (consumers)

- A consumer that relies on a functionality ensures its tag: an analytic CDC index ensures its
  target type's tags (`EnsureTag(type, tag, consumer)`, consumer `index:<name>`); a user's add is
  consumer `user`.
- Claims are re-derived at every start (each index ensures its tags when its configuration is
  written, `writeReplPluginIndexes`), so they need no storage of their own; the list in
  `prov-<type>-tags` stays the source of what is in force.
- **Conflicts**: each type declares its exclusive groups in the registry (manticore
  `storage`: columnar | rowwise; elasticsearch `source`: …). A tag conflicting with one in force
  and claimed by another consumer (or the user) is **refused**: a state of the config domain
  (new WARN code: type, tag, the holder), never a silent swap.
- A drop by the user of a tag a consumer still claims is refused, saying which consumer.

## 5. Rendering

- One function renders a type's files: its moduleset's unfiltered rulesets plus the rulesets whose
  filter matches a tag in force (`IsFilterInTags(type, filter)`), with the env of the app (its
  plan) or of the server (`db`). The db path keeps its tarball, conf.d symlinks and
  preserved/delta/agreed flow; the app path keeps `APP_CONFIGURATOR_SCRIPT` and the Configurator
  tab and endpoint (now listing the tags applied).
- **Fragments** where the engine reads them (verified 08/12 on the catalogue images): ClickHouse
  config.d/users.d, Valkey `include` (last), RabbitMQ conf.d, Elasticsearch jvm.options.d, one file
  per tag ruleset. **Single file** otherwise (Manticore, Kafka, elasticsearch.yml, Memcached
  command line): the #1495 deployment option. Manticore keeps the first value of a duplicated key:
  its merge replaces, never appends.
- **DDL tags**: the CDC destination reads its target type's tags (`wire.Config.TargetTags`, filled
  where the index resolves its target app) and applies them to the tables/indexes of a **new
  version** only. A DDL tag change on a running index marks it "reload required" (the existing
  `ReloadRequired`); the live table is never altered.

## 6. Migration on load (no compatibility layer)

- `prov-db-tags`, `prov-proxy-tags`: unchanged keys, now read into `Modules["db"]` / `["proxy"]`.
- `prov-app-configurator`: the type of an app whose monitor gives one is the monitor's; the key is
  dropped from those apps on load. It stays only for apps whose monitor has no type yet (loose ends).
- Accepted compliance copies on disk (`accepted_compliance_*`): renamed per type on load.
- Deleted: `DBModule`, `ProxyModule`, `ConfigDBTags`, `ConfigPrxTags`, `DBTags`, `ProxyTags`,
  `…Discover`, `Active/PendingDBCRC`, `Active/PendingPrxCRC` fields; `loadAppConfiguratorModule`,
  `loadAppConfiguratorModuleFrom`, `renderAppConfigurator`; the add/drop db/proxy tag routes.

## 7. Order of work

1. This design (committed first).
2. Plumbing: `Modules`, per-type tags and claims, routes, GUI, accept flow per type, DB/proxy
   migrated without behaviour change (unit tests + T13 regtests for db and proxy), the app path
   moved onto it and deleted.
3. Manticore tags (notextsearch, nosecondary, columnar/rowwise, stored, compression) and
   Elasticsearch tags (nosource, keywordonly, noindexnumerics with filtered exceptions,
   bestcompression): on the collector (T21) and in the plugins' DDL.
4. The analytic child templates carry the analytic tags by default.
5. dev3 test per engine. 6. User and technical docs.

## 7b. Progress

- 2a done (32434ca80): `Configurator.Modules`, the per-type load/reload/CRC/accept/save, the
  `prov-<type>-tags` keys, every tag caller on the per-type functions, WARN0168 and the compliance
  diff per type (GUI), `ConfiguratorType()` on the monitor interface and the product monitors.
- 2b done (08/12): monitor_clickhouse and monitor_php (MONITOR_PLUGIN.md 4c; the php moduleset
  serves the pool status the php monitor reads in a ruleset tagged `status`, which the php monitor
  ensures, collector 366 ruleset 1207, APP_CONFIGURATOR.md: a 3.1 instance never renders a tagged
  ruleset); the app path on
  the type modules: `App.ConfiguratorType()` from its server or its monitor mode
  (`appConfiguratorTypeOf`: `rdbms` db, `postgres` postgres, a product monitor's),
  `Configurator.EnsureModule(type)` with the per-type accepted copy (approval mode) and a
  copy-on-write insertion in `Modules`, `Configurator.RenderAppFiles(type, env)` filtered by the
  type's tags; deleted: `loadAppConfiguratorModule`, `loadAppConfiguratorModuleFrom`,
  `renderAppConfigurator`, `renderAppConfiguratorFiles`, `appConfiguratorPluginDataDir`, the
  `prov-app-configurator` setting, its GUI field and its template ownership (`app-monitor-mode` is
  template-owned instead). `isDatabaseEngineApp` = monitor mode `rdbms` or `postgres`; the
  registration no longer sets the mode. Migration (`migrateAppConfigurator`): on load (`newAppList`,
  saved without the key) and on every template read (add, reset); `prov-app-configurator` is a
  load-only field (`toml:",omitempty"`, `json:"-"`). The Configurator tab and endpoint show the type,
  the moduleset and the tags applied. Templates: the 4.0.1 catalogue is the `release/4.0.1` branch of
  the templates repository (app-monitor-mode, no prov-app-configurator, clickhouse), the default
  `prov-app-template-repo-branch` of 4.0.1 (`config.DefaultAppTemplateRepoBranch`); `main` stays the
  3.1 catalogue (3.1 has no product modulesets).
- 2c done (08/12): `settings/actions/add-tag/{type}/{tag}` and `drop-tag/{type}/{tag}` replace the
  db and proxy routes (deleted; the GUI, the regtests, the Cloud18 infra calls and the MCP
  instructions use the new ones; ACL: the db config grant, the proxy config grant for the proxy type,
  the longest pattern winning). `Cluster.AddTypeTag/DropTypeTag/ReleaseTypeTag` (cluster_type_tags.go)
  keep the db and proxy effects (applied live, restart cookies) and, for the other types, write
  `prov-<type>-tags` and mark the type's apps for a reprovision (their files render the tag).
  Claims and conflicts (`configurator/tag_claims.go`): `EnsureTag(type, tag, consumer)`, the exclusive
  groups in a registry (manticore: columnar | rowwise), a tag in force nobody claimed since the start
  is the user's; a conflict is refused (`*TagConflict`, HTTP 409) and opens WARN0382 (config domain)
  while it stands; a drop of a tag an index claims is refused naming it. Accept per type:
  `accept-compliance/{type}` beside `accept-compliance` (every type); the pending moduleset of a type is
  the back office's pull copy or the one the binary carries (`candidateModule`: a binary upgrade is a
  pending change in approval mode, before only a pull copy was); WARN0168 stays while another type
  waits. GUI: Configs > Apps, one block per app type the cluster has (its moduleset, its catalogue as
  pills, the claims, the per-type Accept). The configurator part of a type exists from the first app
  of the type (`newAppList`). The consumers (the analytic CDC indexes) call `AddTypeTag` with
  `index:<name>` in step 3, where their tags are defined.
- 2e: T13 regtests for db and proxy at each sub-step.

## 8. Loose ends (updated at each milestone; nothing is done while one is open without a decision)

From today's work (08/12), before this job:

| Item | State | Decision needed / next |
|---|---|---|
| Configurator view (API + tab) | API proved on dev3; the tab never opened in a browser | a browser check at the plumbing milestone |
| Product modulesets 368-380 | closed 08/12: sources and refresh export in the back office (`compliance/modulesets/`, `generate-compliance-refresh.sh`); new tag files of step 3 go to `compliance/tags/` | - |
| Analytic tag | coded and on the collector; an existing analytic child does not carry it until an index is put (given at child creation and index put) | add it to the existing test child at its next deploy |
| App disk live grow | coded, tested on dev3; not deployed on the test host; its cluster needs `prov-app-dynamic-resource` on and the Manticore app's `prov-app-disk-size` raised | at the next test host deploy |
| Secret redaction | config-files API and the variables JSON; other surfaces not audited | audit the other endpoints that serve config or variables |
| False UNKNOWN | the jobs container mounts the engines bundle: only after its template is re-rendered; never checked live on a bundle server | check on the first bundle server re-rendered |
| MyRocks bulk load | not run live; `SET sql_log_bin` needs SUPER/BINLOG ADMIN | first live RocksDB version load |
| DuckDB concurrent version load | not measured live (target >= 1M rows/s) | next DuckDB reload on the test host |
| ColumnStore versions on by default | RENAME tested; never a full versioned reload on a ColumnStore child | next ColumnStore reload |
| Views over DuckDB tables | fail on 12.3.4 (error 122), unrelated to the swap | check the test child's cube views |
| Index created stopped | impossible: a put always starts the init | bug to file |
| Pre-existing test failures | TestAppReloadSandboxTask, TestNoOrchestratorDispatchOutsideRegistry, TestK8SParity_NoExplicitStopTimeoutWhereOpenSVCHasNone, TestChildTypesListed; TestInstancePeerLogin flaky | owners to fix |

For this job:

| Item | State |
|---|---|
| ClickHouse and PHP have no product monitor | done 08/12 (2b): monitor_clickhouse, monitor_php; `prov-app-configurator` migrated and deleted |
| Single-file rendering for engines without fragments depends on #1495 | decided: the Manticore/ES tags of step 3 are DDL first; config-level tags for Manticore/Kafka after #1495 |
| PostgreSQL | decided: the configurator type comes from the monitor instance (MariaDB/MySQL monitor → `db`, PostgreSQL monitor → `postgres`), every monitor implementing the same interface |
| PostgreSQL WAL sizing | to do on the collector (postgres moduleset, T21) as **base sizing** (decided: a 1 GB max_wal_size is wrong for any sized server; measured on an analytic PostgreSQL: 76 checkpoints in 36 min, the load from 161k to about 50k rows/s): max_wal_size 5% of prov-db-disk-size within [4 GB, 64 GB] (bounded, F3), min_wal_size 2 GB, checkpoint_timeout 15 min, checkpoint_completion_target 0.9, wal_compression lz4; a token for max_wal_size computed from the disk |
| A php app whose operator chose an http check | the migration gives it `app-monitor-mode php` (its type needs its monitor); a custom `app-monitor-path` / expected status is no longer checked (the routes still are). Accepted 08/12: the php monitor checks the site (`GET /`) and the pool |
| Accept flow per type | done 08/12 (2c): `accept-compliance/{type}`, a binary upgrade pending in approval mode |
