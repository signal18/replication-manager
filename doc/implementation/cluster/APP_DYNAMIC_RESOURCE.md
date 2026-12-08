# App live resize (prov-app-dynamic-resource)

An app follows a change of its plan (`prov-app-memory`, `prov-app-cpu-cores`,
`prov-app-units`: the APU shape) live, through the path a database server follows a DBU
change. Off by default; cluster setting `prov-app-dynamic-resource`, the app sibling of
`prov-db-dynamic-resource` (Settings > Dynamic config, API settings switch/set). Code:
`cluster/app_resize_dynamic.go`; tests `app_resize_dynamic_test.go`.

## Same path as a database

| Step | Database (DBU) | App (APU) |
|---|---|---|
| Trigger | `SetDBMemorySize` / `SetDBCores` → `ResizeDynamicResources` | `App.SetSetting` (memory, cores, units) → `App.onAppResize` → `ResizeAppDynamicResources` |
| Cap backend | `resourceResizer().ConfigResize` | `resourceResizer().ConfigResizeApp` (same interface, T7) |
| OpenSVC v3 | `openSVCApplyPGKeywords`: `pg_mem_limit` / `pg_cpu_quota` in DEFAULT, wait settled, `pg update` | `openSVCApplyServicePGKeywords` (the same primitive, generalized to a service and its nodes): every node of a flex app |
| After start | `ArmOpenSVCPGCap` / `ApplyOpenSVCPGCapIfPending` (om3 applies pg keywords on a pg update only) | `App.ArmOpenSVCPGCap` at provision, start and restart, `App.ApplyOpenSVCPGCapIfPending` from the refresh once the app runs, on each node |
| Docker cap | `prov-db-docker-run-args-limit` on: `--memory/--cpus` in run_args bind | same flag: on, the app keeps its run_args cap and the resize arms the reprovision; off, the template renders the pg keywords in DEFAULT (`appCapOnSlice`) |
| Configuration | configurator values + `SET GLOBAL` | app configurator (the type its monitor declares) renders `APP_CONFIGURATOR_SCRIPT` again from the new plan (`appConfiguratorSizing`), pushed by `OpenSVCPushAppVariableMaps`; waits for the `cfg` object to load on each node |
| Apply | `SET GLOBAL` | `task#reload` on each node: the template's `APP_RELOAD_COMMAND` |
| Order | grow: cgroup then buffer pool; shrink: buffer pool then cgroup | grow: cap then reload (no reload when the cap could not grow: reprovision); shrink: reload then cap |
| Other backends | k8sResizer, change script, restart | no live app path yet: `ConfigResizeApp` returns false, the reprovision stays |

Applies of one app are serialized (`App.liveResizeMutex`) and coalesced
(`App.liveResizePending`): one runs, one waits and reads the plan in force when it starts.
The direction (grow or shrink, hence the order) is computed by the apply itself against the
cap the service runs under, read from its definition on the orchestrator (`appCapInForce`:
`pg_mem_limit` / `pg_cpu_quota`, else the docker `--memory` / `--cpus` of run_args), not
remembered: coalesced changes, a reprovision, a failed or partial resize and a restart of
replication-manager all leave it right (F5). When the definition cannot be read, the
shrink order (configuration first) is used: the safe order for a real shrink; for a real
grow the larger configuration runs under the old cap until the cap moves a moment later.

Nodes (`appInstanceNodes`): every agent of a flex app; the running node of a failover app;
all agents of a failover app whose node is not known yet, where one success is enough
(`appOnNodes`). The pg update after start is retried at most 5 times
(`appPGCapMaxAttempts`), then APPERR011 says the cap is not on the slice.
They run in a goroutine, never on the monitoring loop (F2).

## Reload hook (template-side)

`task#reload` is rendered when the app's template has a deployment variable
`APP_RELOAD_COMMAND` (env): a container of the app image in the PID and network namespaces
of `container#app` (`pidns = container#app`), the app's keys as environment, command
`sh -c 'eval "$APP_RELOAD_COMMAND"'`. What the reload does belongs to the template. For PHP
(cloud18-templates `php`): re-run `APP_CONFIGURATOR_SCRIPT` with its paths prefixed by
`/proc/1/root` (the app container's root, seen through the shared PID namespace), then
`USR2` to the php-fpm master (graceful: inherited socket, workers finish their request).

`APP_RELOAD_COMMAND` is executed with `eval` in a container of the app's own image, in the
app's PID namespace: it is template content, trusted like `prov-app-docker-cmd` (the start
command of the same container), and a secret-typed variable is never used as one.

## PHP sizing tokens

`appConfiguratorSizing` gives the `php` ruleset (collector, T21) its tokens:
`SVC_CONF_ENV_PHP_OPCACHE_MEMORY` (memory/16 within 64-256 MB),
`SVC_CONF_ENV_PHP_FPM_MAX_CHILDREN` ((memory − 128 MB − opcache) / 64 MB, 2 to 8 per core),
`..._MIN_SPARE_SERVERS` (children/8, at least 1), `..._MAX_SPARE_SERVERS` (children/2),
`..._START_SERVERS` (half way), `SVC_CONF_ENV_PHP_MEMORY_LIMIT` (256 MB within
[128 MB, pool/2]). The files themselves are the ruleset's (`moduleset_php.svc.mrm.db.json`,
a collector export, never hand-written). The moduleset is read at each render, like the
database configurator reads its own: the copy the back office pushes through the pull repo
(`ShareDir/plugins/data/moduleset_<engine>.svc.mrm.db.json`, synced by
`syncPluginDataFromPull`) wins when it parses and has rulesets, so a ruleset changed on the
collector reaches the apps at their next render without a new binary; otherwise the export
embedded in the binary (`share/opensvc/`, listed in `share/embed.go`) is used.

A configurator is not always a database. The app configurator first served PostgreSQL,
where the app IS a database engine server of the cluster (a monitored server, its agents in
`prov-db-agents`, the database plan and priority, rendered from `server.GetEnv()`). Those
decisions now go through one rule, `isDatabaseEngineApp` (monitor mode rdbms or postgres): a `php`
configurator configures an application runtime, so the app stays an app, sized and rendered
from its own APU plan. Before this rule, adding a `php` app registered it as a database
server and its render failed on the missing PHP tokens.

## Failure

A failed live resize leaves the plan stored but not in force: it arms the reprovision
cookie (the plan applies there) and raises APPERR011. A later successful live resize clears
that cookie only if nothing else armed or consumed it since (`liveResizeArmedReprov`, reset by
`SetReprovCookie` and `DelReprovisionCookie`), and clears the state. An app whose service was written before its
template had a reload command has no `task#reload` yet: the reload is skipped with a warning
until `update-opensvc-template` or a reprovision adds it.

## State and log

A failed live resize sets `App.LiveResizeError`, raised as `APPERR011` (WARN, app level,
cleared by the next successful one). The app log (module app) carries every step and the
replayable commands (F11): `om <svc> instance pg update --node <n>`,
`om <svc> instance run --rid task#reload --node <n>`.

## Disk (08/12, `app_resize_disk.go`)

With `prov-app-dynamic-resource` on, a new `prov-app-disk-size` moves the app's volumes live
instead of arming the reprovision, like a database server's disk (#1854): the volumes that
follow the disk (deployment volumes without a size of their own, `volume#N size = {env.size}`)
get `env.size` written on the app's service, then the om3 resize action on each volume object
`<namespace>/vol/<name>` (`ResourceResizer.ResizeAppDisk` -> `openSVCResizeAppDisk` ->
`openSVCResizeVolume`, the code the server path uses), followed through the instance monitors.
A refusal or a resize that does not settle is `APPERR023` (WARN, app level, cleared by the next
move that goes through), never a reprovision: the volume is data. A shrink the orchestrator does
not honour leaves the volume above the declared disk (logged). A volume not made yet (the app not
provisioned) is left to its provision. OpenSVC v2, the collector API, a change script and
Kubernetes have no live path: the reprovision as before. Replayable (F11): `om <ns>/vol/<name>
resize <N>g`.

## Limits

- The cpu quota is computed on the node of the app's first agent (SMT factor).
- Disk: OpenSVC v3 only (above); a volume with its own size does not follow the app's disk.
- A monitored database server deployed as an app follows `prov-db-dynamic-resource`.
- No automatic APU-driven grow/shrink yet: the trigger is the plan change.
