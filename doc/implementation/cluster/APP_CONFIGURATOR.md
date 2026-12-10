# App configurator

`cluster/app_configurator.go`, `cluster/configurator/app_render.go`. An app's configurator type is
the one **its monitor declares** (`App.ConfiguratorType`, CONFIGURATOR_TYPES.md): its database
server's (`rdbms` → `db`, `postgres` → `postgres`), else its product monitor's (`clickhouse`, `php`,
`manticore`, `elasticsearch`, `kafka`, `memcached`, `redis` → `valkey`, `rabbitmq`); a check without
a monitor (`port`, `ping`, `http`...) declares none. The cluster's configurator part of that type
(`Configurator.EnsureModule(type)`: the collector's export embedded in `share/opensvc/`, or the back
office's pull copy in `<share>/plugins/data` when it parses, with the per-type accept flow) renders
the files (`Configurator.RenderAppFiles`: the unfiltered rulesets of `<moduleset>.cnf` and those whose
filter matches a tag in force of the type, `prov-<type>-tags`) with tokens computed from a plan. They
are handed to the container as one config key, `APP_CONFIGURATOR_SCRIPT`: a shell script writing each
file at its path. The template's start command runs it before the engine (`printenv
APP_CONFIGURATOR_SCRIPT | sh; exec ...`), so a resize followed by a restart re-renders the files.

`prov-app-configurator`, the key that named the engine before the configurator types, is a load-only
field: `migrateAppConfigurator` turns it into the monitor mode that declares that type when an app
configuration is loaded (`newAppList`, saved without the key) or a template is read (add, reset),
then clears it.

## Engines

Each engine's tokens are computed in `appConfiguratorSizing` (one map; Manticore's in
`manticoreConfiguratorSizing`); its moduleset is created on the collector from a file of the back
office's `compliance/modulesets/` (`compliance_modulesets.py`), exported to `share/opensvc` and
embedded (`share/embed.go`). Each moduleset has one ruleset `<engine>.svc.mrm.db.cnf.generic` of
`file` variables under `<engine>.svc.mrm.db.cnf`.

| engine | collector moduleset | file | sizing |
|---|---|---|---|
| clickhouse | 368 | config.d / users.d `zz-cloud18-sizing.xml` | max_server_memory_usage 85%, mark and uncompressed caches mem/16, index marks mem/64, query cache mem/32; per query 60%, max_threads cores, spill at 25%; merge pool left at 16 (under 20 free entries MergeTree refuses mutations) |
| elasticsearch | 372 | `jvm.options.d/cloud18-heap.options` | heap mem/2, 256 MB to 31 GB |
| kafka | 374 | `/opt/kafka/config/cloud18-sizing.env` (sourced by the start command) | KAFKA_HEAP_OPTS mem/3, at most 6 GB; network threads cores (3..32), I/O threads 2*cores (8..64) |
| memcached | 376 | `/tmp/cloud18-sizing.env` (sourced) | -m 75%, -t cores (4..64) |
| valkey | 378 | `/tmp/cloud18-valkey.conf` (the server's config file) | maxmemory 70% allkeys-lru, io-threads cores (1..8) |
| rabbitmq | 380 | `conf.d/90-cloud18-sizing.conf` | vm_memory_high_watermark.absolute 60% |

The app containers have no memory limit (the templates read the cgroup before and found none, so
memcached fell back to 512 MB and Valkey had no maxmemory): the plan is the only source. The script
sets `umask 022`: the start command writes as root, the engine reads as its own user, and Valkey's
entrypoint leaves 0077. Checked on dev3 (08/12) with a 1 GB, 1 core app of each engine, under the
runtime the cluster gives them: the values read back from the engines (ClickHouse system tables, the
JVM arguments, memcached's command line, Valkey's file, RabbitMQ's environment).

## Which plan

- An app whose engine is a database (`postgres`, `mariadb`, `mysql`) and that is a monitored
  server of the cluster renders from the **database plan** (`server.GetEnv()`, prov-db-*);
  the app plan only initialized it (`initDBSizingFromEngineApp`).
- Any other app renders from **its own plan** (`appConfiguratorSizing`: memory, cores, iops).

## The view: `GET /api/clusters/{cluster}/apps/{app}/configurator`

`renderAppConfigurator(app, redact)` is the one render. The script is made from it unredacted
(`AppConfiguratorScript`); the API returns it redacted (`AppConfiguratorView`), without
restarting or re-provisioning anything:

| field | |
|---|---|
| `type` | the configurator type the app's monitor declares, empty when none |
| `moduleset` | the collector moduleset of the type |
| `tags` | the tags of the type (`prov-<type>-tags`) that selected a ruleset |
| `source` | `pull` (the back office's copy), `embedded` or `accepted` (approval mode) |
| `plan`, `memoryMb`, `cores`, `iops` | `app` or `database`, and the values the render used |
| `tokens` | the tokens the moduleset uses (path tokens excepted) and their values |
| `files` | `{path, content}` as the start command writes them |
| `error` | why the render fails (a token the app cannot provide, no file for an app) |

A token whose name says it is a secret (`config.IsSecretVariableName`: password, secret,
access/secret key...) reads `<redacted>` in `tokens` and in the files (F10). ACL: the rule
`/configurator` on `GrantProvAppProvision`, the grant that reads the app's service definition.

GUI: the app page has a **Configurator** tab (`Pages/ClusterApp/components/Configurator`, read
only): the type, the moduleset and its copy, the tags applied, the plan, the tokens and the files.
The type follows the monitor mode, edited in **App Overview** (`app-monitor-mode`); a new type
applies at the next start.

## PHP: the pool status of the php monitor

The php moduleset (collector 366) serves the pool status the php product monitor reads
(`monitor_app_php.go`) in a **tagged** ruleset, `php.svc.mrm.db.cnf.monitorstatus` on filterset
`php.monitor.status` (ruleset 1207, source in the back office's `compliance/modulesets/`): a pool
fragment `pm.status_path = /fpm-status` on its own listener `pm.status_listen = 127.0.0.1:9181`
(answers while the pool is busy), and an nginx `conf.d/zz-cloud18-fpm-status.conf` server on port 9180
(`phpFPMStatusPort`, not routed: the cluster network only) passing to it. The php monitor ensures the
php tag `status` (`AppProductMonitorTags`, claimed by `monitor:php`) when a php app appears, so a 4.0.1
cluster renders it; a 3.1 instance, which renders the unfiltered rulesets only, never does (a change
of an unfiltered ruleset reaches every 3.1 app of every client at the next back-office refresh: never
for a 4.0.1 feature). An app whose files predate it gets the config state APPERR024 until its next
reprovision.
