# App configurator

`cluster/app_configurator.go`. An app template names an engine with `prov-app-configurator`
(`php`, `postgres`, the product engines as their modulesets come). The engine's moduleset,
an export of the OpenSVC collector (`share/opensvc/moduleset_<engine>.svc.mrm.db.json`, or the
back office's copy in `<share>/plugins/data` when it parses: `loadAppConfiguratorModuleFrom`),
is rendered with tokens computed from a plan and handed to the container as one config key,
`APP_CONFIGURATOR_SCRIPT`: a shell script writing each file at its path. The template's start
command runs it before the engine (`printenv APP_CONFIGURATOR_SCRIPT | sh; exec ...`), so a
resize followed by a restart re-renders the files.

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
