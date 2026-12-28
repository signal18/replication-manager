# The MariaDB S3 engine backend (prov-db-s3-provider)

replication-manager writes the backend of the MariaDB S3 storage engine (ha_s3: endpoint, bucket,
region, keys) into the database nodes' configuration, from the cluster's S3 provider library. The
S3 CDC destination needs it: before this, the plugin assumed a bucket configured by hand.

## The setting

`prov-db-s3-provider` (`config.Config.ProvDbS3Provider`, json `provDbS3Provider`): the name of
an S3 provider of the cluster (`config.S3Provider`, `cluster/cluster_s3_providers.go`, the library
the app S3 mounts and the backups folder mount already use). A string, empty by default (no
backend). TOML and hot reload like its siblings; set through
`/api/clusters/{c}/settings/actions/set/prov-db-s3-provider/{value}` (rule `/settings`, grant
cluster settings). GUI: Configs, DB configuration, row "S3 Engine Provider" (a select of the
cluster's providers, under Memory Allocation).

The setter (`Cluster.SetProvDbS3Provider`) refuses a provider that cannot back the engine:

- unknown;
- no bucket (`S3Provider.Bucket`): the engine has one bucket for all its tables;
- reached with the Cloud18 SSO: its keys are short-lived, the engine reads its keys at start;
- a value holding a line break (it would break the cnf line).

A custom provider gives its endpoint, region, bucket and keys. An app provider (a sibling S3 app)
gives its host:port in plain http, as the app S3 mounts reach it, its bucket and no keys (an app
provider carries none). The app provider's `ProviderApp` is its host:port; it is parsed directly,
without the cluster lock `appEndpointByURL` takes: the resolution runs inside the config rendering
(`ServerMonitor.GetEnv`), whose callers may hold that lock.

## The placeholders

`ServerMonitor.GetEnv` (cluster/srv_cnf.go) adds `Cluster.S3EngineBackend().env()`
(cluster/cluster_s3_engine.go):

| Placeholder | Value |
|---|---|
| `%%ENV:SVC_CONF_ENV_S3_BACKEND%%` | a line break when a backend is set, empty otherwise |
| `%%ENV:SVC_CONF_ENV_S3_HOST_NAME%%` | the endpoint's host |
| `%%ENV:SVC_CONF_ENV_S3_PORT%%` | its port, `0` (MariaDB's default port) when it has none |
| `%%ENV:SVC_CONF_ENV_S3_USE_HTTP%%` | `ON` for http (and an app), `OFF` for https |
| `%%ENV:SVC_CONF_ENV_S3_BUCKET%%` | the provider's bucket |
| `%%ENV:SVC_CONF_ENV_S3_REGION%%` | its region |
| `%%ENV:SVC_CONF_ENV_S3_ACCESS_KEY%%` | its access key (empty for an app) |
| `%%ENV:SVC_CONF_ENV_S3_SECRET_KEY%%` | its secret key (empty for an app) |
| `%%ENV:SVC_CONF_ENV_S3_PATH_STYLE%%` | a line break when the backend needs path-style URLs and the server accepts `Path`, empty otherwise |

Each connection line of the template is written `#%%ENV:SVC_CONF_ENV_S3_BACKEND%%loose_s3_x=...`.
With a backend the placeholder is a line break: the `#` becomes an empty comment line and the
setting a line of its own. Without one it is empty and the line stays commented, exactly as the
file was before. A replication-manager that does not know the placeholder renders it empty
(`misc.ExtractKey` replaces an unknown placeholder by ""), so an instance running an older release
that picks up the new moduleset keeps the lines commented: an uncommented `loose_s3_port=` with an
empty value could stop MariaDB at start.

## Path-style addressing (`s3_protocol_version`)

With `s3_protocol_version = Auto` (MariaDB's default, what the file left before) MariaDB 12 builds
virtual-host URLs, `https://<bucket>.<host>/…`: on MinIO, the Cloud18 storage or any S3 that does
not serve `<bucket>.<host>` in its DNS and certificate, every `ENGINE=S3` fails with "Couldn't
resolve host name". The line `#%%ENV:SVC_CONF_ENV_S3_PATH_STYLE%%loose_s3_protocol_version=Path`
asks for `https://<host>/<bucket>/…` instead. The placeholder is a line break when:

- the backend is set and its host is not Amazon's (`s3HostIsAWS`: `amazonaws.com`,
  `*.amazonaws.com`, `*.amazonaws.com.cn` keep MariaDB's default); an app provider is path-style;
- and the server's `s3_protocol_version` accepts `Path` (`s3PathStyleSupported`): MariaDB from
  10.6.17, 10.11.7, 11.0.5, 11.1.4, 11.2.3, 11.3.2, and every release from 11.4 (MDEV-32884; before
  it the variable knew only Auto/Amazon/Original and ignored its value). An older server, an unknown
  version (not monitored yet, the next render fixes it) and MySQL keep the line commented: an
  unknown enum value could stop the plugin from loading.

The decision is per server (`env(server.DBVersion)` in `ServerMonitor.GetEnv`), so a cluster
mixing versions gets the right file on each node. An older replication-manager renders the
placeholder empty: the line stays commented, as before.

## The ruleset text (T21)

The collector's variable `db_cnf_engine_s3` (ruleset `mariadb.svc.mrm.db.cnf.generic`, file
`replication-manager.d/engine_s3.cnf`, symlink `conf.d/01_engine_s3.cnf` in the contextual ruleset
`mariadb.svc.mrm.db.cnf.generic.engines3` on filterset `mariadb.engine.s3`). Its `fmt`:

```
# mariadb_version: 10.5.3
# mariadb_documentation: https://mariadb.com/kb/en/s3-storage-engine/
# The S3 variables are read at start only (no mariadb_command). The backend is the S3 provider named
# by the cluster setting prov-db-s3-provider; with none (or a replication-manager that does not know
# the placeholders), every connection line below stays commented.

[mariadb]
plugin_load_add=ha_s3.so
loose_s3=on
# Primary and replica share same S3 tables.
loose_s3_slave_ignore_updates=1
#%%ENV:SVC_CONF_ENV_S3_BACKEND%%loose_s3_host_name=%%ENV:SVC_CONF_ENV_S3_HOST_NAME%%
#%%ENV:SVC_CONF_ENV_S3_BACKEND%%loose_s3_port=%%ENV:SVC_CONF_ENV_S3_PORT%%
#%%ENV:SVC_CONF_ENV_S3_BACKEND%%loose_s3_use_http=%%ENV:SVC_CONF_ENV_S3_USE_HTTP%%
#%%ENV:SVC_CONF_ENV_S3_BACKEND%%loose_s3_bucket=%%ENV:SVC_CONF_ENV_S3_BUCKET%%
#%%ENV:SVC_CONF_ENV_S3_BACKEND%%loose_s3_region=%%ENV:SVC_CONF_ENV_S3_REGION%%
#%%ENV:SVC_CONF_ENV_S3_BACKEND%%loose_s3_access_key=%%ENV:SVC_CONF_ENV_S3_ACCESS_KEY%%
#%%ENV:SVC_CONF_ENV_S3_BACKEND%%loose_s3_secret_key=%%ENV:SVC_CONF_ENV_S3_SECRET_KEY%%
# Path-style URLs (<host>/<bucket>) for any S3 that is not Amazon's, on the MariaDB releases that know it.
#%%ENV:SVC_CONF_ENV_S3_PATH_STYLE%%loose_s3_protocol_version=Path
loose_s3_pagecache_buffer_size=%%ENV:SVC_CONF_ENV_S3_CACHE_SIZE%%M
```

The previous first line, `# mariadb_command: SET GLOBAL s3_pagecache_buffer_size=...`, is gone:
the S3 variables are not dynamic, the statement failed. The file is kept in the back-office repo
as `compliance/tags/engine.s3.json` (`compliance_tags.py` sets the collector's variable back to it);
`share/opensvc/moduleset_mariadb.svc.mrm.db.json` is the untouched export. The unit test
`TestS3EngineBackend*` renders this same text.

## The restart rule

The S3 variables are read at start only. `Cluster.s3EngineBackendChanged`, with the `s3` db tag on,
sets the config cookies (`SetConfigChangeCookie`: new config to deploy, variables to refresh) and
the restart cookie on every database (`SetDBRestartCookie`, the "restart needed" state), the same
as a db tag change without the dynamic path. Nothing restarts on its own. It runs when:

- the setting changes (`SetProvDbS3Provider`, from the API or a peer's config event);
- the named provider is updated in a way that changes the rendered backend (`UpdateS3Provider`
  compares `s3EngineBackendOf` before and after) or removed (`RemoveS3Provider`), out of the
  provider lock (the cookies write files).

Not covered: an app provider whose app moves to another host:port (the rendered value changes at
the next config render, no cookie is set).

## The secret

- The secret key is written in `engine_s3.cnf` on the node: MariaDB reads it only there. It
  travels in the config tarball like every rendered file (the root password is in it already).
- Never in a JSON: `S3Provider.MarshalJSON` omits the keys; `s3EngineBackend` tags them `json:"-"`;
  the MCP view (`s3ProviderViews`) has no key field.
- Never logged: `s3EngineBackend.String` prints whether keys exist, never their value; the debug
  dump of a read cnf (`formatIniSectionRedacted`) redacts `*_access_key` and `*_secret_key`.
- Never in the variables map: `config.CredentialConfigVars` (`s3_access_key`, `s3_secret_key`)
  are left out by `VariablesMap.loadFromSection` for every source (config, deployed, preserved),
  so they reach neither the API JSON of the variables nor the config deltas. MariaDB itself shows
  a set key as `*****` in SHOW VARIABLES.

## The CDC refusal

`cdc.TargetRefuser` (plugins/replication/cdc/destination.go): a destination that needs something of
the target server. The core asks it before making or loading anything: at `-create` every table
gets the reason, at an index's schema (`applySchema`) the apply stops with it.
`cdc.S3EngineRefusal` is the S3 destination's: `dbhelper.GetS3EngineBackend` reads the S3 engine's
support (`information_schema.ENGINES`, through `GetEngineSupport`) and `s3_bucket`, `s3_host_name`
and whether `s3_access_key` is set (`SHOW GLOBAL VARIABLES`; the key's value is never kept). It
refuses: no engine loaded; no bucket or host; or MariaDB's defaults (bucket `MariaDB` on
`s3.amazonaws.com` with no access key: nobody set the backend). PostgreSQL (T23): no S3 engine,
`GetS3EngineBackend` returns `ErrNoStorageEngine` like `GetEngineSupport`; MySQL has no S3 engine
and is refused as "not loaded".

## A child cluster with the S3 engine

`ChildClusterSpec.S3Provider` (`s3Provider` of `POST /api/clusters/{parent}/actions/create-child`,
`s3_provider` of the MCP tool `cluster-create-child`, a select in the GUI's create-child form):
a provider of the PARENT's library. The plan (`childS3Provider`) refuses an unknown name (with the
parent's names), a provider that cannot back the engine, a staging cluster, and a destination whose
plugin needs the `s3` tag (the S3 CDC destination) without one. At the creation
(`Cluster.UseS3EngineProviderOf`), before any server is provisioned: the provider is copied into the
child's library through `AddS3Provider` + `SaveS3Providers` (keys encrypted at rest, never through a
JSON), the `s3` db tag is added and `prov-db-s3-provider` is set.

The MCP tool `list-cluster-s3-providers` lists a cluster's providers (name, mode, endpoint or app
host:port, bucket, region, Cloud18 SSO), never their keys; ACL: the REST list's rule
(`/s3providers`, grant cluster settings).
