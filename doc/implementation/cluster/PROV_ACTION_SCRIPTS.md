# Pre and post scripts around the orchestrator actions (#2693)

F6: every action replication-manager runs on a service through the orchestrator interface can be
prepared, checked, vetoed or completed by the client's own program. One pre-script and one
post-script per type and action, the same on every backend, run from one place.

## 1. Keys (T16, T19)

`prov-<type>-<action>-pre-script`, `prov-<type>-<action>-post-script`, one `config.Config` string
field each (`ProvDbStopPreScript`...), one flag each (`server/server.go`), cluster scope. The list is
`config.ProvActionScriptActions` (`config/prov_action_scripts.go`), the actions of the
`Orchestrator` sub-interfaces (`cluster/orchestrator.go`) the common code runs on a service:

| Type | Interface | Actions |
|---|---|---|
| `db` | `DatabaseOrchestrator` | provision, unprovision, start, stop, restart, freeze, unfreeze, update-config (`UpdateDatabaseServiceConfig`), upgrade |
| `proxy` | `ProxyOrchestrator` | provision, unprovision, start, stop |
| `app` | `AppOrchestrator` | provision, unprovision, start, stop, restart, update-config (`UpdateAppConfig`), reload |
| `host` | `HostOrchestrator` | provision, unprovision (`HostTarget`: a server's or a proxy's VM), start, stop, reboot (a server's VM) |

No script: the getters, abort, clear state, `RemoveDatabaseBootstrapOption`, the definition refresh
and push, the resource caps, the secret facet; the failover and switchover keep
`failover-pre-script` / `failover-post-script`; the action-workflow replace scripts
(`prov-*-action-script`, `CLUSTER_ACTION_WORKFLOW.md` 5) are a separate mechanism.

`config.ProvActionScriptField(key)` is the field by its mapstructure tag (reflection, built once):
the settings API and the tests set a key through it; `ProvActionScript(type, action, phase)` reads
it trimmed. An empty key runs nothing: the off-switch (T14).

### Former names

The alias map (`config.GetKeyAliasMap`, viper `RegisterAlias`, the deprecated-key warning of the
GUI) reads the 8 former hooks as post scripts, for good:

| Former | Key |
|---|---|
| `prov-db-bootstrap-script` / `prov-proxy-bootstrap-script` | `prov-{db,proxy}-provision-post-script` |
| `prov-db-cleanup-script` / `prov-proxy-cleanup-script` | `prov-{db,proxy}-unprovision-post-script` |
| `prov-db-start-script` / `prov-proxy-start-script` | `prov-{db,proxy}-start-post-script` |
| `prov-db-stop-script` / `prov-proxy-stop-script` | `prov-{db,proxy}-stop-post-script` |

The new key wins when a section sets both: viper's `registerAlias` moves the legacy value over
the current key, so `initAlias` puts the current value back above it (`v.Set`), and the immutable
map keeps the current key's value. This applies to every alias of the map (a section setting both
names is a misconfiguration; the current name was meant).

There is no app hook to alias (`prov-app-action-script` is the action workflow's). The former
command-line flags are not kept, as for the other aliases.

**Arguments of a former name.** The old hooks passed `host port user password cluster`. A script
still set under a former name (`cluster.provScriptLegacyArgs`: the former name is among the
deprecated keys the configuration files of the cluster or `[default]` use) keeps that command
line, so it does not break; the password is masked in the logged command line, and a warning is
logged once per key (orchestrator module) telling to move it to the new key and read the password
from the environment. When the former arguments go away is the maintainer's decision; nothing removes
them today. The new keys never
put a credential on the command line. A section that sets the new key and a `[default]` that keeps
the former name gives the new key's script the former arguments: moving the key everywhere ends it.

## 2. The one place

`cluster/prov_action_scripts.go`:

- `runProvAction(a provAction, act func() error)`: pre-script, then `act`, then post-script.
- `scriptedOrchestrator` embeds the backend and overrides each action method of section 1 with
  `runProvAction`. The accessors hand it out: `Orchestrator()`, `orchestrator(server)`,
  `serviceOrchestrator()` (the base backend of proxmox, script, openstack wrapped too),
  `proxyOrchestrator`, `proxyServiceOrchestrator` (the localhost backend of a standby HAProxy
  too). Every caller of an action gets the scripts, the API host actions and the app action
  members included, without touching a call site; wrapped once (`withActionScripts`).
  `rawOrchestrator()` is the backend itself, for a type check (`*proxmoxOrchestrator`);
  `unwrapOrchestrator` for a value at hand.
- The five database actions whose generic path is in `prov.go` bracket that path:
  `RestartDatabaseService` (the backend's restart, or stop, wait, start), `UpgradeDatabaseService`
  (the backend's upgrade, or the two-phase pull), `FreezeDatabaseService`,
  `UnfreezeDatabaseService`, `UpdateDatabaseServiceConfig` (a backend without it: a no-op that
  counts as done, the scripts may be the client's own). The decorator passes these five through,
  so they never run twice. The stop and start inside a generic restart or upgrade run their own
  scripts: `restart-pre, stop-pre, stop, stop-post, start-pre, start, start-post, restart-post`.

The eight copied functions of `cluster/prov_scripts.go` and their calls in `prov.go` are gone
(T2). Behaviour changes for the former keys: the provision post-script runs once the provision has
answered (the old bootstrap hook started beside it, while it ran), inside the provisioning
goroutine; it is bounded by a timeout.

## 3. Contract

Program: the key's value, an executable of the replication-manager host. Run by
`runBoundedScript` (`orchestrator_script.go`), shared with the script backend: own process group,
killed with its children at the timeout, stdout and stderr bounded at 1 MiB (F4), each line logged
in module `orchestrator` (stderr WARNING, stdout DEBUG) with every secret of its environment masked
(`scriptRedactor`, F10).

Timeout: `cluster.scriptTimeout`: `prov-orchestrator-script-timeout` (default 600 s) for provision
and unprovision, a third of it otherwise. No new key: the old hooks had no timeout at all (F2: a
hung script held the action and its locks).

Arguments: `host port user cluster` (app and host: no user; former names: section 1).

Environment: `GetExecEnv()` plus the variables of the script contract (`ORCHESTRATOR_INTERFACE.md`
4.2, the same names, T19): `REPLICATION_MANAGER_ORCHESTRATOR`, `_ORCHESTRATOR_TYPE`, `_ACTION`,
`_KIND` (`database`, `proxy`, `app`, `host`), `_SERVER_HOST`, `_SERVER_PORT`, `_SERVER_NAME`,
`_SERVER_ID`, `_DB_USER` / `_DB_PASSWORD` (a server, and its host) or `_PROXY_USER` /
`_PROXY_PASSWORD` (a proxy, and its host), `_NODE` (an app); new: `_PHASE` (`pre`, `post`),
`_ACTION_STATUS` (post only: `success`, `failure`).

Logged before the run (F11): `<key> for the <action> of <target>: <program> <args>`, the empty
arguments quoted (`quoteArgs`), a legacy password as `*****`: the operator replays it with the
environment above.

## 4. Failure (T3, T5)

`provScriptFailurePolicy`, one table, the default decided with the feature:

| Phase | Effect | State |
|---|---|---|
| pre | cancels the action: `act` is not run, the caller gets `ErrProvActionCanceled` wrapped with the script's exit and last stderr line | ERR00153 |
| post | undoes nothing: the action's own result is returned | WARN0393 |

The post-script runs whatever the action returned (as the old hooks did), `_ACTION_STATUS` says
which. A backend without the action (`ErrOrchestratorNotSupported`) did nothing: no post-script
(the pre-script has run; this is the null orchestrator, or an app on a backend without apps).

States: server level (the server's or the proxy's URL; an app's carries no server URL, the text
names the app), HA machine (`StateMachine`), as the orchestrator failures (ERR00149, design 2.4):
the action asked of the orchestrator did not happen (ERROR: the server cannot be stopped,
provisioned... until someone fixes the script) or happened without the client's follow-up
(WARNING: a risk). Kept in `cluster.provScriptFailures` by `target@key` (bounded: one per service
and key), opened per tick by `CheckProvScriptFailures` (next to `CheckOrchestratorFailures`),
closed by the next successful run of the same script on the same target, when its key is emptied,
or when the target leaves the cluster (a removed server, proxy or app: F4), matched by identity (server and proxy URL, app Id), never by pointer: a reload that rebuilds the objects keeps the state open (F7). An app's state carries no
server URL: it shows at the cluster level, its text names the app. `monitoring-ignore-errors` mutes them.

| State | Text |
|---|---|
| ERR00153 | `<key> failed before the <action> of <target> (<exit>): <last line> -- the action was canceled, nothing was done; fix the script or empty the key` |
| WARN0393 | `<key> failed after the <action> of <target> (<exit>): <last line> -- the action stays done, the script's own work may be missing` |

ERR00150 and ERR00152 are skipped: a reverted change used the first, a design note names the second
(one code, one meaning).

**HA paths: a pre-script can cancel them, an explicit choice.** No HA code changed. A failing
pre-script cancels the action wherever it is asked, the HA paths included:

- the PostgreSQL switchover (`cluster_fail_postgres.go`) stops the old primary through
  `StopDatabaseService`: a failing `prov-db-stop-pre-script` makes it stop there ("Could not stop
  primary"), the old primary's next start left armed as a standby of the candidate, as for a failed
  orchestrator stop; its rejoin restarts through `RestartDatabaseService` (a failing
  `prov-db-restart-pre-script` leaves it unrestarted, logged). The failover of a dead primary calls no
  stop: never blocked;
- the volume snapshot (`srv_volume_snapshot.go`: stop, snapshot, start), the cluster stop and start
  (`cluster_services_stop.go`, `cluster_services_start.go`), the cluster action workflow (rolling
  restart, upgrade, reprovision: the step fails and the member is restored, ERR00143), provision and
  unprovision.

The old stop and start hooks ran in the same places (after the action). The client who sets a
pre-script asks for that veto; a script that hangs is killed at its timeout and counts as failed.
Skipping the pre-scripts on some paths, or a failure that does not cancel, is one line of
`provScriptFailurePolicy` or of `runProvAction`. No replication link is stopped, repointed or reset
by this change (T27).

**What "after" means.** The post-script follows the orchestrator call's return, not the database's
state: OpenSVC and Kubernetes accept a stop or a start and return (dev3: post-script 4 ms after the
pre-script), the database goes down or up afterwards. A post-script that needs the database down
(unmount a volume) or up waits for it itself (`REPLICATION_MANAGER_URL` and the API).

The failure policy table carries `cancels` for the post phase too: false by default; set to true,
a failed post-script after a successful action returns its error (it never undoes the action).

## 5. API, GUI, ACL (T6)

- Settings API: `POST /api/clusters/{cluster}/settings/actions/set/{key}/{base64 path}`, the case
  `config.IsProvActionScriptKey` in `setClusterSetting`: base64 like every path, an executable or
  empty (`resolveExecutablePath`); refused when the key is set under `/etc`
  (`immutableClusterSetting`, T16). The change log decodes the path. Cluster scope, so no global
  settings case (`setServerSetting` takes `scope:"server"` keys only); `[default]` in the
  configuration file gives every cluster a default. No new endpoint: Swagger unchanged.
- ACL: a script is a program run on the replication-manager host, the instance admin's, never a
  cluster owner's: exclusive rules `global-settings` for `set/<key>` and `clear/<key>`
  (`cluster_acl_rules.go`, appended to the exclusive table, as `backup-snapshot-script`).
- GUI: Configs, Databases / Proxies / Apps, Provisioning, accordion **Action Scripts**
  (`ProvActionScripts.jsx`): one row per action, its pre and post script; the databases tab shows
  the host actions too. Read-only without the global settings grant.

## 6. Tests

`cluster/prov_action_scripts_test.go` on a recording backend whose actions write to the log the
script writes to:

- every action of `ProvActionScriptActions`, through the accessor or the cluster function, runs
  pre, action, post in that order (and every action has a case);
- the accessors hand out the scripted orchestrator, once;
- a failing pre-script cancels the action (not run, `ErrProvActionCanceled`, ERR00153) and its
  state closes when the script succeeds; a failing post-script keeps the action (WARN0393), a failed
  action's post-script gets `failure`; an empty key runs nothing and drops its state; a backend
  without the action gets no post-script;
- arguments `host port user cluster`, the credentials in the environment, the command line logged,
  no secret in the log or the state; a former name keeps `host port user password cluster`, logged
  masked.

`config/prov_action_scripts_test.go`: 50 keys with fields, the 8 aliases. `server/server_reload_test.go`
`TestReconstructLiveClusterConfig_ProvActionScriptAliases`: a former name in a cluster section and
in `[DEFAULT]` read as the post script, the new key winning when both are set;
`TestReconstructLiveClusterConfig_CurrentKeyWinsOverAlias`: the same for an older alias (`logfile`).
Also: a failure state goes with a server removed from the cluster; a generic restart nests the stop
scripts, each post-script with its own action's status.
