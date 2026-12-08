# An app's configuration is configuration of its cluster

Step 2 of the deploy/monitor model (`DEPLOY_VS_MONITOR_MODEL.md` 3.9, "the app template is
configuration"), first unification of the app config into the product config. The model,
decided: the template model is kept; an app, once instantiated from its template, is dynamic
config TOML in its own bracketed section of its cluster's config.

## 1. The section

Each app is one entry of the cluster's dynamic config, `<working dir>/<cluster>/<cluster>.toml`:

```toml
[saved-<cluster>]
title = "<cluster>"
...

[[saved-<cluster>.apps]]
  name = "www"
  app-host = "www"
  app-port = "80"
  prov-app-template = "grav/grav"
  prov-app-template-version = "sha256:4f0c..."
  prov-app-template-overrides = ["prov-app-memory", "variables.GRAV_ENV"]
  ...

  [saved-<cluster>.apps.deployment]
    [[saved-<cluster>.apps.deployment.routes]]
    ...
```

- **Name (T19):** `apps` is the key of the cluster's app list (`config.Config.Apps`,
  `mapstructure:"apps"`); the saved section's loader already reads it, nothing new is coined.
  `name` is the app's name (the old file's name, `App.Name`), the key the event log diffs by.
- **Content:** an entry holds exactly what `apps/<app>.toml` held (the TOML of `AppConfig`), plus
  its name. One parser reads both stores (`parseAppConfig`): canonicalization, paths, volumes,
  routes, the host's fallback to the name. An app reads the same from either.
- **Writer (T25):** `SaveConfigFile` renders the entries (`AppsToml`) after the other lists
  (archives, indexes, credential stores, plugins). Nothing else writes them. The file is pushed to
  the config repo with the cluster's config (`PushConfigToGit` stages `<cluster>/*.toml`), so an
  app is in git for the first time.
- **Secrets (F9):** an app's secrets are kept encrypted in memory (`hash_...`) and written as they
  are. A secret an old file held in clear (a template literal from before #2248) is encrypted
  once, at the load (`encryptAppSecrets`): the ciphertext is then stable from save to save.
- **Pinned list:** an `apps` table in a file under `/etc` pins the list (the immutable rule of
  T16): the files stay the store and the section is not written, as for the other lists.

## 2. The write paths

Every direct write of an app file now asks for the save:

| Before | Now |
|---|---|
| `ClearAppProvisioned` → `SaveApp` | `cluster.Save()` |
| `ProvisionAppDatabase` (twice) → `SaveAppConfigs` | `cluster.Save()` |
| `RemoveAppMonitor` (renamed the file to `toml.bak`) | the rename is kept for an old file, then `cluster.Save()`: the entry leaves the section |
| `ImportAppConfig` (wrote `apps/<host>.toml` then loaded it) | the content is parsed and added directly, then `cluster.Save()`; no file |
| `handlerMuxAppSaveAsTemplate` → `SaveApp(app, templatePath)` (wrote the app file AND the template) | `SaveAppAsTemplate`: the template file only, a template is not the app's config |
| `RenewAppAPIToken` → `SaveApp` | `persistAppNow`: `WaitConfigSaved` (the gate's save completes) before the old token is revoked; the file while the switch is off |
| `ApplyS3ProviderSync` → `SaveApp` | `persistAppNow`, the rollback kept on failure |
| `LoadAppConfig` rewrote a legacy-shaped file in place | only while the switch is off; with the section the save writes the canonical entry |
| `SaveCallBack` → `SaveAppConfigs` | only while the switch is off |

`SaveApp` / `SaveAppConfigs` remain the file writers of the switched-off mode, called by the save
only.

## 3. Migration

At the start (`LoadAppConfigs` → `loadAppConfigsFromSection`):

1. the section's entries are read from the file and parsed (the list the saved-section loader
   decoded is dropped: it skipped the checks and normalization an app gets);
2. each `apps/<app>.toml` whose app is not in the section is loaded as before: the migration;
3. the next save writes the section, then renames each migrated file `<app>.toml.migrated`
   (`retireMigratedAppFiles`): a backup, never deleted, never read again;
4. a file whose app IS in the section is not read. When it reads the same as the entry (secrets
   compared in clear), it is renamed like a migrated one. When it differs, it stays as it is and
   the app carries **APPERR020** (config domain, WARN) until someone removes it: the entry wins.

Nothing of the app changes in memory: the rendered service definition is the same, so no refresh
or reprovision is triggered. Gate (T13 and the brief): `TestAppsSectionRoundTripFixtures` reads a
directory of real app files (`APP_CONFIG_SECTION_FIXTURES`, a read-only copy, never committed: the
files hold the instances' secrets) through the file store and through the section and requires
the same marshalled config, a deep-equal `AppConfig`, the same rendered OpenSVC sections and the
same decrypted secrets; on a live instance, every app's `templateMD5` (the hash of its rendered
definition) is compared before and after the migration.

**Off-switch (T14):** `app-config-in-section` (cluster setting, default on, Settings → Dynamic
config). Off: the save writes `apps/<app>.toml` files again and drops the section; the event log
does not emit the drop as a removal (a peer replaying it would drop the apps). The next start
reads the section's apps if any are left, the files otherwise.

`config.Apps` is no longer replaced by a reload (`ReloadConfig` keeps the loaded list): a reload
decodes the saved entries again without their checks, while the running apps hold the loaded
ones.

## 4. Peers and DR: the event log

`flattenTomlValues` diffs an app as one value: key `apps.<name>`, value the entry without its name.
Its nested tables (routes, paths, variables) have no name to diff by, and an app is the unit of a
template reset. A peer replays it with `ApplyPeerAppEntry`: the app's config is replaced whole (the
same parser, its name checked like a file's), an unknown app is added, an `unset` drops the app
from the lists only (`dropAppFromList`): the peer that removed it withdrew its service, routes and
DNS; this repman touches neither the orchestrator nor the gateway. The re-save after a replay
renders the same bytes (same parser, ciphertexts kept as received), so the echo is subtracted by
the provenance and nothing bounces; peers share the repman key, as for every replicated secret. Two peers changing different keys of the
same app at the same moment keep the last one: accepted (active/standby).

## 5. Template version, overrides, drift

- **`prov-app-template-version`**: `sha256:<hex>` of the template's canonical content
  (`AppTemplateVersion`, after `CanonicalizeAppContent`: a change of layout alone that survives
  the canonicalization, a comment for instance, is a new version and raises the drift). Recorded at the app's creation and at every reset from a template. An app
  saved before it records the current version at the first drift check: it starts without drift.
- **`prov-app-template-overrides`**: the keys an operator set on purpose, the preserved variables
  of an app. A template-owned setting by its name (`prov-app-memory`, the settings
  `ApplyTemplateOwnedProjection` overwrites), a deployment variable as `variables.<NAME>`. Marked by
  the API when the operator sets a setting (`settings/actions/set`) or modifies or adds a variable;
  identity settings (host, port, database account) are the app's own and are never overwritten, so
  never listed. A reset keeps an overridden setting's value and an overridden variable's value and
  type (added back when the template has none). The reset preview lists each override with the
  template's value and "override kept". `settings/actions/template-override/clear/{key}` forgets one.
- **The monitor mode is template-owned** (`app-monitor-mode`, which declares the configurator type,
  CONFIGURATOR_TYPES.md; it replaced `prov-app-configurator`, 08/12): a reset sets it from the
  catalogue with the start command that runs the configurator's script, so an app made before its
  template had a configurator moves to it with one `apply-template`; an operator's mode set on
  purpose is an override, kept.
- **Drift, APPERR019** (config domain, WARN, `ConfigStateMachine`): the template's current
  version differs from the app's. Checked on the template refresh (`GetAppTemplates`, every 300
  ticks) and right after a template is saved, deleted, copied locally or refreshed from its
  repository through the API, never per tick (T17); a template that cannot be read changes nothing.
- **Apply** (`settings/actions/apply-template`, grants app-deployment AND app-provision): the reset
  from the app's own template, overrides kept, `WaitConfigSaved` (answered by the API), then, in
  the background, the cluster action `apply-config` over the app's instances
  (`CLUSTER_ACTION_WORKFLOW.md`): each stopped, its definition (`RefreshAppServiceDefinition`)
  and its config and secret maps (`UpdateAppConfig`) pushed, started and waited back in its
  monitor state, one after the other. An orchestrator without the push answers "not supported":
  that instance is started again on its previous definition and ERR00143 names it.

The moduleset belongs to the monitor plugin, not to the app: an app selects its monitor
(`app-monitor-mode`) and gets the moduleset through it. No moduleset key in the app's entry.

## 6. Derived apps: the cluster's members as apps (step 1)

The cluster's repman config is the **cluster view** (topology and HA rules, workflows, replication
links and CDC indexes, the plan and units, alerts, ACLs, users) and the **defaults of its members**
(`prov-db-*`, `prov-proxy-*`, shared credentials, orchestrator and agents). Each member is the
cluster's defaults + its app's template + its overrides.

Step 1, in this change (`app_derived.go`, `GET /api/clusters/{cluster}/topology/derived-apps`):
every database server and every proxy is shown as an app derived at read time:

| | Database server | Proxy |
|---|---|---|
| implicit template | `rdbms/<flavor>` (the flavor the server reports, else the image's) | `proxy/<type>` |
| `app-monitor-mode` | `rdbms` | `proxy` |
| plan (the app's model: size + units) | `prov-db-memory/cpu-cores/disk-size`, DBU per node from the ledger (`GetConfigDBUPerNode`), the cluster plan's share; **the cluster plan wins over any template size**, as for a PostgreSQL engine app | `prov-proxy-*`, APU plan from the ledger (`KindProxy`) |
| consumption | the server's DBU reading (`DBUConsumed`) | the ledger's consumed APU |
| inherits | the `prov-db-*` defaults, orchestrator | the `prov-proxy-*` defaults, orchestrator |
| overrides | its agent, when it is not the cluster's agent list | its agent, likewise |

It is a view: never in `cluster.Apps`, so never checked by the apps' loop (no double monitoring),
never provisioned, refreshed or resized through it; never written (no section entry, no file,
nothing in `/etc`). The servers keep their ServerMonitor, the proxies their proxy monitor. The GUI
shows them under the apps list, flagged "derived from cluster config, read-only". Size never
appears as an override today: the database and proxy sizes are cluster-wide.

**Step 2 (out of scope, described only):** the derived entries are written as
`[[saved-<cluster>.apps]]` entries with `derived-from = "cluster"`, holding only their overrides
(the rest stays inherited from the cluster's defaults at read time); the database and proxy
renderers (`GenerateDBTemplateMap`, `OpenSVCGetProxyTemplateSectionMap`) read the member through
its App; the gate is the identity of every rendered definition, byte for byte, on OpenSVC and
Kubernetes; then a per-member size becomes an override like an app's, under the cluster plan.

## 7. API, ACL, GUI

| Endpoint | ACL |
|---|---|
| `POST .../apps/{app}/settings/actions/apply-template` | app-deployment + app-provision |
| `POST .../apps/{app}/settings/actions/template-override/clear/{key}` | app-deployment |
| `GET .../topology/derived-apps` | read, as `topology/apps` |
| switch `app-config-in-section` | cluster settings |

GUI: the app page's "Template Configuration" section (template, version, drift, overrides with
clear, preview template vs app, apply), the derived members under the apps list, the switch in
Settings → Dynamic config.
