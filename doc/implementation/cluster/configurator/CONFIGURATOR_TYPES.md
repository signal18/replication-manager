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
- **Single-file rendering (#1495, built 09/12, `configurator/single_file.go`).** `Configurator.SingleFile(t)`:
  always for a type whose registry entry has `Fragments: false` (manticore, kafka, memcached), by
  choice for `db` (`prov-db-config-single-file`, off by default); the other types keep their
  fragments. One merge for every format (`mergeConfigText`): sections (`[name]`) and blocks
  (`name {` ... `}`) matched by name; in a section, a key of the later file replaces every line of
  that key in place (so a key the base repeats, Manticore's `listen`, stays as it is unless a tag
  sets it), a new key is appended to its section, a new section at the end; comments ride with the
  key that follows them.
  - **Apps** (`RenderAppFiles`): the unfiltered rulesets first, then the tags' in ruleset name order;
    a tag's file of the same path as an earlier one is merged into it. Before, the configurator
    script wrote both, the tag's over the base: a no-include type could not have a config tag. A
    tagged ruleset of such a type writes the main file's path with only its section. First one: the
    Manticore tag `slowlog` (collector ruleset 1219, filterset `manticore.log.slowlog`), a `searchd`
    block with `query_log`, `query_log_min_msec = 1000`, `query_log_format = sphinxql`.
  - **Database** (`GenerateDatabaseConfig`, `consolidateConfD`): the fragments are written in
    `replication-manager.d` and linked into `conf.d` as before, then every `conf.d` entry is read in
    name order (the order of `!includedir`), merged with the option-file rules (`loose_x`, `loose-x`
    and `x` are one option, `config.NormalizeConfigVarName`; `*_add`, `plugin_load`, `replicate_*`,
    `binlog_do_db`, `binlog_ignore_db` and `!include*` add up, an identical line once) into
    `conf.d/replication-manager.cnf`, the entries removed. The fragments stay in
    `replication-manager.d`: the tags' sources, which the dynamic config reads. **Version-aware
    filter**: the options the server's own config check found unknown (dbjobs `--help --verbose`,
    `PreservedSource = unknown-variable`, and the running server not reporting them:
    `ServerMonitor.unknownConfigVariables`) are left out, each listed in a comment at the top of the
    file and logged; a server never checked yet gets every option. In fragment mode nothing changes
    (`loose_` keeps such options harmless). custom.d (preserved, delta, agreed) still overrides.
    **The check reads the unfiltered merge** (`check.d/replication-manager.cnf`, beside conf.d,
    never included by my.cnf): dbjobs' `create_dummy_config_file` includes `check.d` instead of
    `conf.d` when it is there. Reading the filtered file, the check never saw again the options it had
    marked, the marks live in the monitor's memory, so after a repman restart the next render put them
    back, the next check marked them, the next render dropped them: the file flipped at every restart.
    Now the check gives the same marks in both modes. A dbjobs before it reads conf.d (today's
    behaviour); a repman before it writes no check.d and the new dbjobs reads conf.d. Tests:
    `TestGeneratedDBConfigSingleFile` (the check file is the same whatever was found before),
    `share/scripts/tests/single_file_check/docker_check.sh` (MariaDB marks the option in both modes;
    MySQL 8.0 marks no `loose_` option in either: its `--help --verbose` does not report one).
    A test pins that the single file gives the server exactly the options of the fragments
    (`TestGeneratedDBConfigSingleFile`, the real moduleset).
  - API: `prov-db-config-single-file` through the settings switch; the app configurator view
    carries `singleFile`. GUI: **Config In One File** (Configs > Databases > System Resources), the
    app's Configurator tab says *one file, tags merged* or *fragments*.
- **Release-series option lists (#2696, 24/12, `configurator/db_variables.go`).** The single-file
  filter above learns what a server does not know only after a first check. The configurator now
  knows it before: one list per flavor and release series (MariaDB adds no option in a patch
  release), `share/opensvc/variables/<flavor>-<major>.<minor>.txt`, the options `mariadbd` /
  `mysqld --verbose --help` prints on the official image of the series' latest patch, every plugin
  of the image loaded, normalized (`config.NormalizeConfigVarName`), sorted, one per line;
  `SOURCES.txt` records the version each list was taken from. Captured by
  `share/scripts/capture_db_variables.sh` (one container at a time, 1 GB, removed after;
  `go run ./tools/dbvariables` parses the print) or by the manual workflow *Capture database option
  lists*, which returns the lists as an artifact to commit. Embedded (share/embed.go).
  - **The version**: `DBVersionEnv`, the one `FilterOptimizerSwitch` reads (the monitored version,
    else the image's at a first provision: `configVersion`). Its flavor and major.minor pick the
    list (`SeriesVariables`). No version: nothing filtered, an INFO log line. No list for the
    series (Percona, a series not captured): nothing filtered, config state CINF0045.
    A guessed version is no version: a server that never answered (a replication-manager start,
    a first provision) deployed from an image whose tag names none (`mariadb:latest`, which
    `configVersion` takes for MariaDB 99.0 for the S3 and optimizer_switch lines) is rendered
    unfiltered, no CINF0045 (`DBConfigFacts.VersionGuessed`). Every render with no version asks
    to be rendered again (`DBConfigResult.VersionUnknown`): the refresh that reads the version
    renders it once more, aside from the tick (`renderOnceVersionKnown`, srv_cnf_series.go), so
    the filter applies from the first monitored read, not at the next config fetch.
  - **What is judged**: the options of the groups the server reads (`[mysqld]`, `[server]`,
    `[mariadb]`, `[mariadbd]`, `[galera]`, and the group of its own series, `[mariadb-11.4]`); never
    `[client]`, `[mysqldump]`, `[sst]`, `[mariabackup]` or another series' group. `skip_`,
    `disable_`, `enable_`, `maximum_` in front of a known option, and the abbreviation of one
    (`ignore_db_dir` for `ignore_db_dirs`: the server takes a unique prefix), are known. An option
    the running server reports is never left out (F5). An option whose family (the word before
    its first `_`) no option of the list shares is not judged (`List.Judges`): a plugin the
    capture did not load (spider, rocksdb, the engines bundle, a Galera build on MySQL) or another
    flavor's (`aria_` on MySQL); the server's own check judges it. With the default tags plus
    wsrep, spider, myrocks, audit and defrag, the filter leaves out 32 options on MariaDB 10.6, 41
    on 11.4 and 11.8 (the removed InnoDB ones, the MySQL-only replication and group replication
    ones), 79 on MySQL 8.0 and 86 on 8.4 (the MariaDB-only ones of the shared templates: query
    cache, parallel replication, gtid_domain_id, server_audit), measured 24/12.
  - **Both modes**: each template `.cnf` is filtered when it is written (`WriteDatabaseConfigFile`,
    after `FilterOptimizerSwitch`), the line commented out with its reason, so the fragments, the
    single file and `check.d` agree. The deployed `01_preserved.cnf` and `02_delta.cnf` (custom.d)
    lose the options the series does not know too.
  - **The off-switch** (T14): `prov-db-config-series-filter` (cluster scope, dynamic, on by
    default; GUI Configs, "Config By Release Series"; API settings switch). Off: `newDBOptionFilter`
    gives no list, so nothing is left out and the result names no series; the configuration is the
    one of before, byte for byte (`TestGenerateDatabaseConfigSeriesFilterOff`, for 10.6, 11.4,
    11.8, MySQL 8.0, 8.4); the imposed values and `ResolveConfigValue` are unchanged; the config
    states CINF0045, WARN0394, WARN0395 are not raised (`assertConfigSeriesStates`).
  - **The reconciliation stays**: the server's check (`unknown-variable`) still marks what a list
    missed; those marks still leave the single file as before, and when the list names them the
    config state WARN0395 says the list needs a new capture. Not for a plugin's option when the server does not
    load the plugin: the capture loads every plugin of the image. A plugin's options carry the
    plugin's name, and the list holds the plugin's enable option (`server_audit` for
    `server_audit_file_path`): an option whose owner option (`List.OwnerOption`, the longest
    option of the list prefixing it) the server reports no `<owner>_*` variable of is a plugin
    not loaded, not a miss of the list.
  - **Values imposed by version** (`configurator/db_imposed.go`): a file variable's value may carry
    `"imposed": [{"flavor": "MariaDB", "from": "11.4", "to": "", "section": "", "name": "...",
    "value": "..."}]` beside `path` and `fmt` (from inclusive, to exclusive, both optional;
    section empty: the file's server groups). The line of the option is rewritten in place (its
    spelling kept), or added to the group. Why there: the key is one more field of the object the
    tree's `ruleset.json` already writes as `$value`, so the tree, the export's `var_value` and the
    collector's variable (the feed writes `var_value` as built) carry it with no change to
    utils/moduleset or the feed, and a file without it is byte for byte the file of before
    (`TestImposedValuesTravelInTheFileValue`). No template imposes a value yet.
  - **Precedence, one function** (`ResolveConfigValue`, the maintainer's rule): an option the
    series does not know is not written, whatever sets it, even the client's preserved value
    (config state WARN0394: the server, the option, the preserved source); otherwise the preserved
    value (server-specific or cluster-level) wins; then the imposed value; then the template's.
  - Tests: `TestResolveConfigValue`, `TestFilterCnfBySeries`, `TestFilterPreservedBySeries`,
    `TestImposeValues`, `TestGenerateDatabaseConfigSeriesUnfiltered` (no version, no list: the
    render of before), `TestEmbeddedSeriesLists`, utils/dbvariables.

### Includes and tags per product (checked 09/12; app tag catalogues 09/12)

Every app type has a tag catalogue (Stéphane, 09/12: every monitor's moduleset gets one). A tag is a
contextual ruleset `<moduleset>.cnf.<tag>` on its filterset `<product>.<family>.<tag>`, sourced in the
back office as `compliance/tags/<filterset>.json` (with a `moduleset` key: `compliance_modulesets.py`
puts it in that moduleset; `compliance_tags.py` keeps the db tags), applied to the collector and
exported (T21). Exclusive groups: `configurator/tag_claims.go`. User doc: Provisioning > Apps,
"Configuration tags of each type".

| Type | Product reads includes | What the configurator renders | Tags that change a file |
|---|---|---|---|
| db (MariaDB, MySQL) | yes, `!includedir` | fragments in `replication-manager.d` linked into `conf.d`, or one `replication-manager.cnf` (choice) | yes, every db tag (the whole catalogue) |
| postgres | yes, `include_dir = 'replication-manager.d'` (the template's postgresql.conf) | `01_memory.conf`, `02_vacuum.conf`, `03_wal.conf` | `walsizing` (its monitor's); taken at the next start (a dev app started before the tag still runs 1 GB) |
| clickhouse | yes, `config.d`, `users.d` | `zz-cloud18-sizing.xml` in each, one file per tag | `slowlog`, `zstd`, `analytic` (`zz-cloud18-<tag>.xml`), `lowmemory` (`zzz-` files, read after the sizing) |
| elasticsearch | `jvm.options.d` yes; `elasticsearch.yml` no | the heap file in `jvm.options.d` only | none: its tags are DDL (index tables of a new version) |
| manticore | no | `manticore.conf` whole, tags merged into it | `slowlog` (#1495); its other tags are DDL |
| kafka | no (server.properties, environment) | an environment file, tags merged into it (`export KAFKA_*`) | `zstd`, `retentionshort` / `retentionlong` (exclusive) |
| valkey | yes, `include` | `/tmp/cloud18-valkey.conf`, tags merged into it; `appendonly yes` set in it, no longer on the template's command line (a file cannot override that) | `cache` / `persistent` (exclusive), `slowlog` |
| memcached | no (command line) | an environment file, tags merged into it; the template's `-c` and `-I` read it | `largeitems`, `manyconnections` |
| rabbitmq | yes, `conf.d` | `conf.d/90-cloud18-sizing.conf`, `91-`/`92-` per tag | `quorum`, `diskguard` |
| php | yes, `pool.d`, `conf.d` | one file in each, plus the status pool and the nginx status server | `status` (its monitor's) |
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
  `prov-<type>-tags`; a tag that selects a file of the type's apps pushes their configuration
  (`Orchestrator().UpdateAppConfig`, in its own goroutine) and asks for a restart (the app's restart
  cookie), as a database tag does: a configuration fragment never asks for a reprovision (fixed 08/12:
  a first build marked the apps for a reprovision, which every client PostgreSQL server would have
  asked at the upgrade).
  Claims and conflicts (`configurator/tag_claims.go`): `EnsureTag(type, tag, consumer)`, the exclusive
  groups in a registry (manticore: columnar | rowwise), a tag in force nobody claimed since the start
  is the user's; a conflict is refused (`*TagConflict`, HTTP 409) and opens WARN0382 (config domain)
  while it stands; a drop of a tag an index claims is refused naming it. Accept per type:
  `accept-compliance/{type}` beside `accept-compliance` (every type); the pending moduleset of a type is
  the back office's pull copy or the one the binary carries (`candidateModule`: a binary upgrade is a
  pending change in approval mode, before only a pull copy was); WARN0168 stays while another type
  waits. GUI: Configs > Apps, one block per app type the cluster has (its moduleset, its catalogue as
  pills, the claims, the per-type Accept). The configurator part of a type exists from the first app
  of the type (`newAppList`), with the tags its monitor relies on (`appMonitorTags`, claimed by
  `monitor:<name>`: php `status`, postgres `walsizing`).
- 2e: T13 regtests for db and proxy at each sub-step (dev3, cluster dev3): after 2b and after 2c
  switchover and failover PASS, ProxySQL stale offline row PASS; proxy read backend reconciliation
  and config cookie push basic FAIL as on the baseline of 13:58 (before this job); the failover test
  leaves its old master stopped (db2), and the next test's `DisableSemisync` dereferenced its nil
  connection: the run-test API answered with a recovered panic. Fixed 08/12 (older than this work, on
  its path): `setSemisync` returns an error naming a server without a connection, through
  `dbhelper.SetSemiSync{Master,Slave}Enabled` (the master switch got its PostgreSQL early return, T23).
- **A configuration of 4.0.1 never reaches a 3.1 app** (08/12, after an untagged php ruleset change
  was reverted on the collector before any refresh took it): the modulesets are shared with the 3.1
  instances through the back office's refresh, and 3.1 renders the unfiltered rulesets of every app
  type it knows. A 4.0.1 addition to an app moduleset is a TAGGED ruleset (a filterset
  `<engine>.<category>.<tag>`, `compliance_modulesets.py`'s `filterset`), the tag ensured by the 4.0.1
  consumer (a monitor, an index); 3.1 has no tag for an app type.

### Step 3 (08/12): DDL tags of the CDC destinations

On the collector as empty contextual rulesets on their filtersets (manticore 1212-1216, elasticsearch
1209-1211) (the catalogue of the type; source
in the back office's `compliance/modulesets/`), applied by the destination plugin to the tables of a
**new version** only (`wire.Config.TargetTags`, filled where an index resolves its target app; the
plugin keeps per index the DDL signature its table was made with, `wire.Applied.DDL`, and marks an
index reload required when the target's tags give another one: `cdc/ddltags.go`):

| Type | Tag (filterset) | DDL |
|---|---|---|
| manticore | `columnar` (storage), default | `engine='columnar'` |
| manticore | `rowwise` (storage), exclusive with columnar | `engine='rowwise'` (no docstore copy) |
| manticore | `notextsearch` (text) | strings `string attribute` (no full-text field) |
| manticore | `nofastfetch` (docstore) | `fast_fetch='0'` on every attribute of a columnar table: the `.spds` of a columnar table is the fast-fetch copy of its attributes (9.23 GB of a 177-chunk test index; 391 KB -> 80 KB measured on 20k rows) |
| manticore | `compression` (docstore) | `docstore_compression='lz4hc'` |
| elasticsearch | `keywordonly` (mapping) | strings `keyword` only, no full-text subfield |
| elasticsearch | `noindexnumerics` (mapping) | numeric fields `index: false`, doc values kept (aggregations, sorts, a range filter on doc values); **kept indexed: the partition column and the key columns** (the destination's key and the source tables' key columns, `filterColumnsOf`: what the index definition already knows a reader filters on); another filtered column gets an index option when a client needs it (decided 08/12) |
| elasticsearch | `bestcompression` (storage) | `index.codec: best_compression` |

Dropped (08/12): Manticore `nosecondary` (32.1.3 builds the secondary indexes whatever the option:
the attribute option `secondary_index='0'` and the table option `secondary_indexes='0'` are accepted
silently, the `.spidx` files still written; the searchd setting acts at query time only) and
`stored` (a stored text field cannot be filtered on; no consumer needs highlights: added when a
full-text consumer asks), and Elasticsearch `nosource` (the CDC reads its documents back: `_source`
cannot be dropped, `enabled: false` breaks its updates; and on the basic licence 8.17.4 accepts
`index.mapping.source.mode = synthetic` and silently keeps the source `STORED`, seen live on dev3).

### Step 4 (08/12): the analytic defaults

The first index put into an app of a type gives the type its analytic tags (`AnalyticTargetTags`,
`indexTargetDefaultTags`) as the user's tags (unclaimed: the user may drop any; a later put never sets
back a dropped one; a default excluding a tag in force is skipped): Manticore columnar, notextsearch,
nofastfetch, compression; Elasticsearch keywordonly, noindexnumerics, bestcompression.

### PostgreSQL WAL base sizing (08/12)

Collector ruleset `postgres.svc.mrm.db.cnf.walsizing` (1217) on filterset `postgres.storage.walsizing`,
file `replication-manager.d/03_wal.conf`: `max_wal_size` = `SVC_CONF_ENV_PG_MAX_WAL_SIZE` (5% of the
plan's disk within [4 GB, 64 GB], `configurator.PGMaxWalSizeMB`, from prov-db-disk-size for an engine
server, the app's disk otherwise), `min_wal_size` 2GB, `checkpoint_timeout` 15min,
`checkpoint_completion_target` 0.9, `wal_compression` lz4 (PostgreSQL 15+; the template runs 17). The
PostgreSQL monitor ensures the tag (`appMonitorTags`), so every 4.0.1 PostgreSQL app renders it and a
3.1 one never does.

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
| Manticore version build: rt_mem_limit and idle writers (proposed 08/12) | not coded. Measured on the test host (214M rows into 16 GB, 4.0.1 head, 23.5 min, about 152k rows/s): every RT partition of a version keeps `rt_mem_limit='134217728'` (128 MB), so each flushes a disk chunk every 128 MB ("forcibly saved", 0.5 to 6 s each building the columnar attributes; 20+ disk chunks per partition) and the writers wait meanwhile (no REPLACE running in 7 of 10 samples, searchd 0 to 5.4 of 16 cores, the plugin 0.9 core; write part 1140 s and apply checkpoint 1212 s over 25 parts). Proposal: a larger `rt_mem_limit` for a version's partitions while it is built (sized from the app's memory and the partition count, about 512 MB to 1 GB each within the plan), set back after the switch, and the next part's writes overlapped with the previous part's saves. Expected 1.5 to 2x on the load | Stéphane to decide |
| ColumnStore `/dev/shm` of an existing server (bug, 08/12) | being fixed (main). On the test host after the 4.0.1 deploy: the service definition repman renders asks `[volume#03] {name}-shm size = 2g` (`columnstoreShmSize`), but the volume object `dm-dwh/vol/db1-shm`, created before, keeps `size = 512mi`; after update-opensvc-template and a restart through repman both the database and the jobs containers see a 512 MB `/dev/shm`. dbjobs' cpimport preflight needs 1 GB or more, so every ColumnStore server upgraded to 4.0.1 would fall back to LOAD DATA silently (WARN0383 at best). Fix: the template/config push resizes an existing shm volume, as the app disk live grow does | ColumnStore cpimport bench after the fix is deployed |
| An app's plan change reaching its configurator (bug, fixed 09/12) | fixed: every push of an app's variable maps (OpenSVCPushAppVariableMaps: update-opensvc-config, apply-config, the live resize) writes a marker key `repman-maps-<digest>` in its config object, the digest of what repman renders (plan memory and cores, the configurator's script, the deployment variables); the restart action reads the orchestrator (`AppConfigCurrent`) and pushes the maps after refreshing the definition when the marker is not the current digest. The state is the orchestrator's, not repman's memory: a repman killed between the change and the restart, or a change made while it was down, is still caught (F5). Before, a grow without a live cap (docker --memory in run_args) only set the reprovision cookie, and a restart refreshed the definition alone: an Elasticsearch app at 64 GB started with its 8 GB heap (test host). An app provisioned before has no marker: its first restart pushes once. A database server is not concerned: its configuration is rendered from prov-db-* at each start (checked on the test host) | - |
| Elasticsearch `indexsort` tag (proposed 08/12) | not coded. Measured on the test host (214M documents, 16 shards on one 16-core node, 4.0.1 head): the warehouse/district cube (a composite aggregation on the two key columns with 3 sums and a filter) spends its shard time in the composite (collect 3.3 s, build 2.2 s per shard, query 0.05 s), against 0.86 s for a plain sum over every document; nothing read from disk. A DDL tag `indexsort` (filterset `elasticsearch.mapping.indexsort`) would give a new version `index.sort.field` on the destination's key columns (the group keys of the analytic cubes), so a composite on a prefix of them reads in index order. Separate finding, not a tag: a search runs 5 shards of a node at a time by default (`max_concurrent_shard_requests`): 12.5 s -> 4.4 s with 16 for the same cube | Stéphane to decide the tag; measure on a new version first |

For this job:

| Item | State |
|---|---|
| ClickHouse and PHP have no product monitor | done 08/12 (2b): monitor_clickhouse, monitor_php; `prov-app-configurator` migrated and deleted |
| Single-file rendering for engines without fragments depends on #1495 | done 09/12 (section 5): no-include types merge their tags into their one file (Manticore `slowlog` the first), the database can choose one `replication-manager.cnf` with the server's unknown options left out |
| PostgreSQL | decided: the configurator type comes from the monitor instance (MariaDB/MySQL monitor → `db`, PostgreSQL monitor → `postgres`), every monitor implementing the same interface |
| PostgreSQL WAL sizing | done 08/12: tagged ruleset 1217, ensured by the PostgreSQL monitor (section 7b); not yet seen live on a PostgreSQL app (dev3 test per engine) |
| Failover regtest cleanup | the failover regtest leaves its old master stopped (the next tests see a failed server); the API panic it caused is fixed (section 7b) | owners of the regtest |
| Index claims | no index relies on a tag yet (the analytic defaults are the user's); `ReleaseTypeTag` is there for the first consumer that does |
| dev3 test per engine | done 08/12 (dev3-cdcver, dev3, dev3-cdcpg, release/4.0.1 head): ClickHouse monitor values live (26.8.57.3, memory against its 85% limit, 62 parts, 24M rows); PostgreSQL db1 renders `03_wal.conf` (max_wal_size 4096MB, the floor) with the tag claimed by `monitor:postgres`; php1 added from the template gets the tag `status`, its configuration pushed, after a restart the pool status read live (pool www, processes, accepted connections); manticore1 reachable on IPv4 after the listen change (config pushed + app restart); the first Manticore index put set the analytic defaults; a new Manticore version made with `engine='columnar'`, `string attribute`, `fast_fetch='0'`, `docstore_compression='lz4hc'` (SHOW CREATE TABLE); an Elasticsearch version with `best_compression`, keyword-only strings, numerics `index:false` except the key columns; `target_tags` rewritten in the index TOMLs at each tag change. The reload-required mark on a tag change is unit-tested; live, the index under test never had a current version (next row), each restart rebuilt it with the new tags |
| CDC: an app-target index never switches its version (to the CDC owner) | seen on dev3-cdcver 08/12, index `sales_mt` into manticore1 (and `sales_es` into elasticsearch1 the same way): after its init read all 24,018,100 rows the index stays `waiting`, its version stays `building` (`index-sales_mt.applied.json`: `versions.cdcver_mt.sales_mt.building` = a8f87989..., no `current`); every plugin restart (each index TOML rewrite) drops it as "interrupted by a stop of its reader" and builds it again from scratch. The index was re-put with another SQL (an alias for `id`): the reader's `state.json` still lists the old SQL in `liveIndexes`, its `inits` key `sales_mt@b828fb17` while its version is keyed `sales_mt@ba8145fb` |
| A php app whose operator chose an http check | the migration gives it `app-monitor-mode php` (its type needs its monitor); a custom `app-monitor-path` / expected status is no longer checked (the routes still are). Accepted 08/12: the php monitor checks the site (`GET /`) and the pool |
| Accept flow per type | done 08/12 (2c): `accept-compliance/{type}`, a binary upgrade pending in approval mode |
