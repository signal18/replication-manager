# App configurator

`cluster/app_configurator.go`. An app template names an engine with `prov-app-configurator`
(`php`, `postgres`, the product engines as their modulesets come). The engine's moduleset,
an export of the OpenSVC collector (`share/opensvc/moduleset_<engine>.svc.mrm.db.json`, or the
back office's copy in `<share>/plugins/data` when it parses: `loadAppConfiguratorModuleFrom`),
is rendered with tokens computed from a plan and handed to the container as one config key,
`APP_CONFIGURATOR_SCRIPT`: a shell script writing each file at its path. The template's start
command runs it before the engine (`printenv APP_CONFIGURATOR_SCRIPT | sh; exec ...`), so a
resize followed by a restart re-renders the files.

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
| `engine` | `prov-app-configurator`, empty when the app names none |
| `source` | `pull` (the back office's copy) or `embedded` |
| `plan`, `memoryMb`, `cores`, `iops` | `app` or `database`, and the values the render used |
| `tokens` | the tokens the moduleset uses (path tokens excepted) and their values |
| `files` | `{path, content}` as the start command writes them |
| `error` | why the render fails (unknown engine, a token the app cannot provide) |

A token whose name says it is a secret (`config.IsSecretVariableName`: password, secret,
access/secret key...) reads `<redacted>` in `tokens` and in the files (F10). ACL: the rule
`/configurator` on `GrantProvAppProvision`, the grant that reads the app's service definition.

GUI: the app page has a **Configurator** tab (`Pages/ClusterApp/components/Configurator`, read
only); the engine is edited in **App Overview** as *Configurator Engine*
(`/settings/actions/set/prov-app-configurator/<engine>`, checked against the modulesets by
`App.SetSetting`). A new engine applies at the next start.
