# The engines bundle (prov-db-docker-engines-bundle)

The official MariaDB images ship the server and its standard plugins, not every engine. The S3
engine (`ha_s3.so`, package `mariadb-plugin-s3`) and the DuckDB engine (`ha_duckdb.so`, package
`mariadb-plugin-duckdb`) are separate packages of MariaDB's own repository, and the libraries they
need are not in the image either. Read on the official `mariadb:13.0.2` image (Ubuntu 26.04 base):

| Engine | Package (13.0.2, ubu2604) | Library | Needs | In the official image |
|---|---|---|---|---|
| S3 | `mariadb-plugin-s3`, 155 KB | `ha_s3.so`, 144 KB | libcurl.so.4, libz, libstdc++, libgcc_s, libc | libz only: no libcurl (and libcurl pulls libbrotli1, libgssapi-krb5-2, libidn2-0, libldap2, libnghttp2-14, libpsl5t64, librtmp1, libssh2-1t64, libssl3t64, libzstd1) |
| DuckDB | `mariadb-plugin-duckdb`, 16.5 MB | `ha_duckdb.so`, 60 MB | libatomic.so.1, libstdc++, libm, libgcc_s, libc | no libatomic |
| Spider | `mariadb-plugin-spider` (13.0.2), 340 KB | `ha_spider.so` | libc, libgcc_s, libstdc++ (no extra) | yes: only the engine is missing |
| RocksDB | `mariadb-plugin-rocksdb` (13.0.2, ubu2604), 3.5 MB | `ha_rocksdb.so` | liblz4.so.1, libsnappy.so.1, libzstd.so.1, libz, libstdc++, libgcc_s, libc; the package also declares `rocksdb-tools` and `python3` (MyRocks' hot backup tool), which apt downloads with it when the image lacks them | libzstd, liblz4 and libz; no libsnappy (declared, so fetched), no rocksdb-tools, no python3 |
| TidesDB | `mariadb-plugin-tidesdb` (13.1.2), 1 MB | `ha_tidesdb.so`, 3.5 MB | libzstd.so.1, liblz4.so.1, libsnappy.so.1, libstdc++, libm, libgcc_s, libc | libzstd and liblz4, no libsnappy |

TidesDB's package is its own source package in MariaDB's repository of each release
(`pool/main/m/mariadb-plugin-tidesdb/`), its version `<server release>-<TidesDB version>`:

| Server release | Package version | Ubuntu | Declares its libraries |
|---|---|---|---|
| 11.4.13 | 1:11.4.13-5.0.0+maria | noble | no: mariadb-server only (libsnappy1v5 must be added) |
| 11.4.14 | 1:11.4.14-5.2.1+maria | noble | yes (libsnappy1v5, liblz4-1, libzstd1) |
| 12.3.4 | 1:12.3.4-5.2.1+maria | noble, resolute | yes |
| 13.1.2 | 1:13.1.2-5.2.1+maria | noble, resolute | yes |
| 13.2.1 | 1:13.2.1-5.2.1+maria | noble, resolute | yes |

**11.8.6 and 13.0.2 have no TidesDB package:** the `tidesdb` tag on such a server makes the bundle's
download fail (its status says so) and the server opens WARN0369, the engine not loaded.

MariaDB's DuckDB image (`ghcr.io/mariadb/duckdb:<release>`, built by MariaDB's CI from the official
image plus `mariadb-plugin-duckdb`) carries the DuckDB engine, not the S3 one. No image is built for
the bundle: the engines come from MariaDB's packages of the exact server release.

**Our ColumnStore image** (`signal18/mariadb-columnstore:<release>`, `docker/columnstore/Dockerfile`)
is the official `mariadb:<release>` plus `mariadb-plugin-columnstore` and CMAPI: the same
`mariadb-server` package, the same MariaDB repository. The bundle takes it as an official image, so
one database service carries ColumnStore (the image's) with S3 and DuckDB (the bundle's): tags
`mcs,s3,duckdb`. The bundle links the image's plugins first, `ha_columnstore.so` included, so the
server's `--plugin-dir` on the bundle still finds ColumnStore; the image's entrypoint sees the
`--plugin-dir=...` command (it starts with `-`) and starts ColumnStore's processes as before. How
the engines share the container's memory: [CONFIGURATOR_ENGINE_MEMORY.md](CONFIGURATOR_ENGINE_MEMORY.md).

## How it works

The shape is the xtrabackup bundle's (`prov_xtrabackup_bundle.go`,
[XTRABACKUP_BUNDLE_INJECTION.md](XTRABACKUP_BUNDLE_INJECTION.md)), with which it shares the script
reader and the command builder (`bundleScript`, `bundleShellCommand`).

- **Which engines:** the server's db tags. `s3` fetches `mariadb-plugin-s3`, `duckdb`
  `mariadb-plugin-duckdb`, `myrocks` (the configurator's existing tag) `mariadb-plugin-rocksdb`,
  `tidesdb` `mariadb-plugin-tidesdb` with the extra package `libsnappy1v5`
  (`enginesBundleTagEngines`, `enginesBundleEngines`, `prov_engines_bundle.go`). An extra is a library
  a package needs without declaring it; apt downloads it only when the image lacks it. No such tag, an image
  that is not an official MariaDB one (`mariadb`, `ghcr.io/mariadb/mariadb`,
  `ghcr.io/mariadb/duckdb`, `signal18/mariadb-columnstore`), or the switch off: nothing is rendered, the service is exactly what it
  was.
- **The init container** (OpenSVC `container#04`, blocking, optional, before `container#db`, in the
  service's network: `netns = container#01`, as the database's, or apt reaches nothing (dev4-dwh
  30/11: without it, `apt-get update` exited 0 with "Temporary failure resolving" and every engine
  was "cannot download"; that warning is now part of the download's failure reason);
  Kubernetes, an init container) runs the **database's own image**, so its packages are those of the
  exact server release, as root, with the bundle directory mounted at `/bundle`. It runs
  `share/scripts/engines_bundle.sh`, carried base64-encoded in its command:
  1. it links every plugin of the image into `/bundle/plugin`, always, first;
  2. for each engine the image lacks, unless `/bundle/<engine>.release` already names the server's
     release: `apt-get update`, `apt-get install --download-only` of the package and its extras
     (apt downloads only what the image lacks), **unpinned**, then **one rule for every engine**:
     the package is kept only if its `Depends` names `mariadb-server (= <the image's release>)`
     (`dpkg-deb -f`), else the status is `failed ... is not built for <release>`. An engine's version
     need not be the server's (TidesDB's is `<release>-<engine version>`), and the image's repository
     is its release's own, so the check makes the exact match certain rather than assumed. Then
     `dpkg-deb -x` of each package, the engine copied into `/bundle/plugin`, its libraries into
     `/bundle/lib`, the release written into `/bundle/<engine>.release`;
  3. `/bundle/status`: `ok <release> <engines>`, or `failed <engine>: <reason>[; ...]; ok <release>
     <engines fetched>`. An engine that cannot be fetched (its package missing from the release's
     repository, built for another release, too big) is recorded and the next engine is fetched:
     one engine never keeps the others from the server (dev4-dwh 30/11: no `mariadb-plugin-duckdb`
     for 13.0.2 on ubu2604 kept RocksDB out). A failure of the bundle itself (the mount, the image,
     `apt-get update`) still ends it with `failed <reason>`.
  It never fails the container: the database starts with or without the engines. The fetch is
  bounded (512 MB) and keeps 128 MB free on the volume.
- **The database container** mounts the bundle read-only at `/usr/lib/mysql/plugin-bundle`, takes
  `--plugin-dir=/usr/lib/mysql/plugin-bundle/plugin` on its command line (after a Galera bootstrap
  option when there is one) and `LD_LIBRARY_PATH=/usr/lib/mysql/plugin-bundle/lib`
  (`openSVCAddEnginesBundleToDBContainer`, `k8sAddEnginesBundle`). The plugin directory is on the
  command line, rendered with the bundle, never in a configuration file: a server without the
  bundle never points at a directory that is not there.
- **Survives a recreate:** on OpenSVC the bundle is in the service volume (`{name}/engines`, made
  with the volume's directories): a new container finds the release markers and fetches nothing, no
  network needed. On Kubernetes it is an `emptyDir`: a new pod fetches again.
- **A failed fetch is a state, not a broken server:** the standard plugins are linked first, so the
  server always starts; the engine of a tag that the server has not loaded opens **WARN0369**
  (configuration domain, server level), checked with the plugins every 60 ticks
  (`checkEnginesBundle`, preserved between): its text points to the bundle's status file.
- **Off switch (T14):** `prov-db-docker-engines-bundle` (default on: the tags are the request; off,
  the image must ship the engines), in the GUI under the database orchestrator settings.

Network: `apt-get` reaches MariaDB's repository (which the official image configures) and the
distribution's, once per release and engine.

## The Spider shard proxy

A shard proxy is a MariaDB server whose Spider tables front the shards, so it always needs Spider:
the bundle fetches it **without a tag** (`shardProxyEnginesBundle`), on an official MariaDB image
(`prov-proxy-docker-shardproxy-img`) whose data is on a volume (`prov-proxy-disk-type` volume, the
bundle being a directory of that volume), with the same switch. The proxy service
(`OpenSVCGetProxyTemplateSectionMap`, `prov_opensvc_prx.go`) gets the same init container
(`container#04`, image `{env.shardproxy_img}`), and `container#prx` the same read-only mount,
`--plugin-dir` and `LD_LIBRARY_PATH` as a database (`openSVCAddEnginesBundleToDBContainer`, shared).
The default image is the official `mariadb:13.0.2` (the maintainer's choice, 2026-11-30): its Spider
comes from the bundle. The former default, `signal18/mariadb104-spider` (MariaDB 10.4, pushed
2020-02-18, never updated), ships Spider itself and is not an official image: a cluster that sets it
explicitly keeps it, and nothing is rendered for it. The shard proxy has no Kubernetes path; the
legacy OpenSVC collector template (`GetPodDockerShardproxyTemplate`, v2 collector path) is not wired.

How Spider is loaded: `ShardProxyCreateSystemTable` installs the procedure `spider_plugin_installer`,
which runs `INSTALL PLUGIN spider SONAME 'ha_spider.so'` when the plugin is not there; the `spider`
db tag's `mariadb_command` runs `INSTALL SONAME 'ha_spider'`. Both resolve the library in
`plugin_dir`, the bundle's on an official image, so they work unchanged.

Only the default changed (`prov-proxy-docker-shardproxy-img`, `server/server.go`): a cluster's own
setting is kept. The OpenSVC modulesets do not carry the image (it is the service's
`shardproxy_img` environment value, from the setting), so the collector has nothing to change.

## The configurator tags, for the collector (T21)

The tags are created on the collector, then exported; `share/opensvc` is never edited by hand.

**`s3`** (existing: filterset `mariadb.engine.s3`, ruleset 1103
`mariadb.svc.mrm.db.cnf.generic.engines3`, variable `db_cnf_engine_s3`): no change. Its
`plugin_load_add=ha_s3.so` finds the engine in the bundle's directory, which the command line sets;
a `plugin_dir` line in the file would point every server with the tag at the bundle, including one
rendered without it.

**`duckdb`** (started on 2026-11-26, not on the collector export yet): the back office's tag file
`compliance/tags/engine.duckdb.json`, applied by `compliance_tags.py`, on the model of
`engine.s3.json`:

```json
{
  "category": "engine",
  "tag": "duckdb",
  "file_var": "db_cnf_engine_duckdb",
  "file_name": "engine_duckdb.cnf",
  "link_var": "link_engine_duckdb",
  "link_order": 1,
  "ruleset": "mariadb.svc.mrm.db.cnf.generic.engineduckdb",
  "fmt": [
    "# mariadb_version: 11.4.13",
    "# mariadb_documentation: https://mariadb.com/kb/en/duckdb-storage-engine/",
    "# mariadb_command: INSTALL SONAME 'ha_duckdb';",
    "# The engine comes from MariaDB's DuckDB image, or from the engines bundle on the official image",
    "# (prov-db-docker-engines-bundle): the server's plugin directory is then the bundle's.",
    "",
    "[mariadb]",
    "plugin_load_add=ha_duckdb.so"
  ]
}
```

`plugin-maturity`: the DuckDB engine is gamma. MariaDB's default `plugin_maturity` is one level below
the server's, so a stable server (13.0.2) loads a gamma plugin with no line; a line
`loose_plugin_maturity=gamma` is needed only on a server that is not stable. To verify in the test
below.

`loose_`: the engines' own options take the `loose_` prefix (an unknown option then never stops the
server, as in the `s3` file); `plugin_load_add` of a library that is missing is logged and the
server goes on, which WARN0369 then reports.

**`myrocks`** (existing: filterset `mariadb.engine.myrocks`, ruleset
`mariadb.svc.mrm.db.cnf.generic.enginerocksdb`, variable `db_cnf_engine_myrocks`): no change. Its
`plugin-load-add=ha_rocksdb.so` finds the engine in the bundle's directory, which the command line
sets, and its `loose_rocksdb_*` options are already the tuning MyRocks needs. RocksDB is stable in
13.0.2: no maturity line. The package's Depends names `mariadb-server (= 1:13.0.2+maria~ubu2604)`:
the bundle's release rule applies as for the other engines. No new tag: the engine-switch advice
names `myrocks` too (`engineTags`).

**`tidesdb`** (already exported: `engine_tidesdb.cnf`, `plugin-load-add=ha_tidesdb.so`,
`plugin-maturity=beta`): no change. TidesDB is beta, and a stable server's default maturity admits
gamma only, so the tag's `plugin-maturity=beta` is needed; its `plugin-load-add` finds the engine
through the command line's plugin directory.

## Test (on an instance, needs the maintainer's go)

1. Provision a one-node test cluster with `mariadb:13.0.2` and the `s3` and `duckdb` tags.
2. `SHOW ENGINES` lists S3 and DUCKDB; `{name}/engines/status` says `ok`.
3. Recreate `container#db`: both engines again, no download (the markers match).
4. Recreate it with the network to the repositories cut: the server starts, the engines are there.

## Files

- `cluster/prov_engines_bundle.go`: the engines, the init container, the database container's mount,
  plugin directory and library path (OpenSVC and Kubernetes), WARN0369.
- `share/scripts/engines_bundle.sh`: the script (embedded, `share/embed.go`).
- `cluster/prov_opensvc_db.go`: `container#04`, the database container, the volume directory.
- `cluster/prov_k8s_db.go`: the Kubernetes counterpart's call.
- `cluster/prov_opensvc_prx.go`: the shard proxy's init container, container and volume directory.
- `cluster/prov_xtrabackup_bundle.go`: `bundleScript`, `bundleShellCommand`, shared.
- Tests: `cluster/prov_engines_bundle_test.go` (the engines, the OpenSVC and Kubernetes sections, the
  ENGINES value with the extras, and the script with stand-ins for dpkg-query, apt-get and dpkg-deb:
  a fetch, a failed download, no network on a second run, TidesDB's versioning, a package of
  another release refused, an extra downloaded only when missing, Spider), and the shard proxy's
  rendered sections (official image, historical image, no volume, switch off).
