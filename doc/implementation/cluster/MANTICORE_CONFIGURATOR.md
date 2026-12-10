# Manticore configurator: searchd sized from the app plan

A Manticore app (template `manticore`, `app-monitor-mode = manticore`, whose monitor declares the manticore configurator) gets its searchd
configuration from the configurator (`cluster/app_configurator.go`), like PHP and PostgreSQL: the
moduleset `manticore.svc.mrm.db` (collector modulesets 370 ⊃ 369, rulesets 1196 ⊃ 1195, file
variable `manticore_searchd_conf`; the collector is the reference, T21; its source in the back
office repo `compliance/modulesets/manticore.svc.mrm.db.json`, created with
`compliance_modulesets.py`; export in `share/opensvc/moduleset_manticore.svc.mrm.db.json`,
embedded) renders `/etc/manticoresearch/manticore.conf` from the app's plan, written by
`APP_CONFIGURATOR_SCRIPT` before the image's entrypoint starts searchd (the template's start
command). The image reads that file as its configuration and adds its `searchd_*` variables
(`searchd_binlog_flush`).

## Why

searchd has no memory cap of its own. At 16 GB, a 214M-row index written into 29 partition tables
beside a live index was OOM-killed three times (a test host, 07-08/12), its RAM chunks already at
128 MB each: what grew was what multiplies with the disk chunks. Two owners of searchd's memory:

- **The tables' RAM chunks**: each table's `rt_mem_limit`, set by the CDC (`manticore_layout.go`:
  an eighth of the app's memory shared by an index's partitions, never over fewer than the threads;
  a version reloading beside the live index takes as much again: a quarter in all).
- **searchd's caches**, from this configuration, sized by `manticoreConfiguratorSizing`:

| Setting | Token | Value | Why |
|---|---|---|---|
| `threads` | `SVC_CONF_ENV_MANTICORE_THREADS` | the cores, 64 at most | the image's default is the node's cores, not the app's |
| `secondary_index_block_cache` | `SVC_CONF_ENV_MANTICORE_SI_BLOCK_CACHE_MB` | 1 MB per 16 GB, 1 to 8 MB | per attribute AND per disk chunk: its 8 MB default times 14 attributes times hundreds of chunks passes the memory |
| `docstore_cache_size` | `SVC_CONF_ENV_MANTICORE_DOCSTORE_CACHE_MB` | a 128th, 8 to 256 MB | stored fields |
| `qcache_max_bytes` | `SVC_CONF_ENV_MANTICORE_QCACHE_BYTES` | a 128th, 16 to 256 MB | result sets |
| `parallel_chunk_merges` | `SVC_CONF_ENV_MANTICORE_PARALLEL_CHUNK_MERGES` | 1 | one chunk merge at a time beside the loads |
| `max_open_files` | | `max` | a table of many chunks holds many files (the container's limit: `prov-app-docker-nofile`) |

The listeners are every IPv4 address (`9312`, `9306:mysql`, `9308:http`; 08/12, before 127.0.0.1
only, unreachable on an IPv4 network: the monitor and the CDC got "connection refused" on dev3); on
an IPv6-only network the app's v6fwd sidecar forwards each IPv6 address to 127.0.0.1 (socat binds
the specific IPv6 addresses, no conflict with the IPv4 sockets). Manticore has no authentication: the
`manticore` template has no route, so its ports stay inside the cluster network, like
Elasticsearch's and Valkey's. `pid_file` and `data_dir` are the image's. Checked: searchd 32.1.3 starts on the rendered file and takes every setting.

## The load settings given back (CDC)

A table made for an init holds its merges (`optimize_cutoff = 100000`) until the init's end; an
init cut by a stop, a kill or a crash left them held for good (45 disk chunks never merged). The
first write of a table outside an init in a process reads its tables' settings (SHOW CREATE TABLE)
and gives back the merges and a RAM chunk above its share (`restoreLoadSettings`,
`manticore_settings.go`): read from the tables, never from memory, so a restart after a crash
finds them.
