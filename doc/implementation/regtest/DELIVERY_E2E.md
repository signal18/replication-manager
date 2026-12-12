# Delivery end-to-end test (#2522)

The release gate for plugin delivery: it checks, against a release or a release candidate, how a
client instance receives and runs its plugins, from the published artifacts to the plugins the
instance loads. It exists because two releases shipped while no instance could load the plugins
delivered to it (#2519): every build signed its own build of the plugins, the published set came
from another build, and no official build shipped the signature of an enterprise plugin. Nothing
between the build and the publication looked at it.

Files: `regtest/delivery/`

| File | Role |
|---|---|
| `delivery_e2e.sh` | the driver: scenarios, report, evidence |
| `artifacts.py` | lists, and extracts the plugin files of, an artifact without installing it: a container image (registry API, layers and whiteouts applied), a deb, an rpm, a tar or zip archive; standard library only |
| `sigcheck/` | verifies delivered binaries against a release's signatures with repman's own function (`logplugin.VerifyPluginSignature`) |
| `instance_boot.sh` | the start command of an instance under test (installs the package in package mode, writes its config, starts repman) |

## The rule it checks

A plugin is verified only against the `.sig` its installed release ships (`<ShareDir>/plugins`).
The back office delivers binaries only, into the instance's `-pull` repository, the enterprise set
only to an instance whose plan includes it. Public artifacts ship the signatures of every plugin,
public and enterprise, never an enterprise binary.

## Scenarios

| # | Check | How |
|---|---|---|
| 1 | Public artifacts: no enterprise binary, every signature | Every image variant of the release (and the moving `dev`/`nightly` tags), the deb and rpm packages, the release archives are listed (`artifacts.py`). FAIL on: a file named like an enterprise plugin; a server artifact (one that ships repman) missing the `.sig` of any expected plugin or `plugin-signing.pub`; two server artifacts carrying different signatures for one plugin (they signed different builds: a delivered binary can match only one of them); an artifact that is not published or not readable. Expected plugins = every plugin a server artifact signs, every enterprise plugin (plugin modules of the plugin store's `source/`, and `enterprise/` sets), every plugin of the release's set in the store. |
| 2 | Plan with enterprise plugins, official artifact | Two instances: the `-pro` image as is, and a plain Debian with the official deb installed. Each is a registered instance as a client runs it (its own config, project tokens for its config and `-pull` repositories in the test group). The back office's harvest fills a test database, the real `inject_plugins.sh` delivers into the `-pull` repository from a test branch of the plugin store, the instance pulls. FAIL on: a plugin the release signs that was not delivered; an enterprise plugin not delivered; a delivered binary that fails the release's signature check (`sigcheck`, the exact check repman runs); WARN0206 in the instance's alerts; a delivered log plugin the instance does not list as loaded (`/api/clusters/{c}/plugins`); nothing delivered (the back office's reason is quoted). |
| 3 | Plan without enterprise plugins | Same, plan `free`; an enterprise plugin is committed in the `-pull` repository before the delivery. FAIL when an enterprise plugin is still there after it, or as in 2 for the public set. |
| 4 | The previous release keeps its own set | An instance on the previous release's `-pro` image, plan with enterprise plugins, after the release under test is in the plugin store branch: as 2, against the previous release's signatures. |
| 5 | Licence | SKIP: needs a registration identity in the CRM (pending decision). |
| 6 | Git access survives token expiry | SKIP: needs a registration identity in the CRM (pending decision). |
| 7 | No churn | A second harvest and delivery with nothing changed: FAIL when any `-pull` repository got a commit. The licence part is SKIP (CRM). |

The plan an instance gets comes from its own config, as the back office reads it
(`clusters_config`, harvested from the instance's config repository): no CRM is involved in 1-4 and 7.

## Isolation

- Instances are apps of a development repman, in their own cluster (`DLV_CLUSTER`, default
  `delivery-e2e`), provisioned through its API: never a container started by hand.
- Their config and `-pull` repositories live in a test git group (`DLV_GITLAB_GROUP`); each run
  recreates them empty.
- The back office runs from a checkout of its repository, its real `inject_cluster_state.sh` and
  `inject_plugins.sh`, with the test overrides they take (`DB_*`, `DB_PASSWORD`, `REPOS_DIR`,
  `SIGNER_CLONE`, `BO_STATE_DIR`, `SIGNER_BRANCH`, `PLUGIN_SIGNER_*`) on a test database
  (refused when named `dbaas`) and a test branch of the plugin store (refused when `main`). The
  harvest of `clusters` and `clusters_config` repeats the SQL of the back office's
  `inject_db_from_git.sh` on the test group only (that script walks every project of the git
  server with an admin token).
- Secrets come from the environment and go to 0600 files or request bodies, never to a printed
  command line or a URL.

## Running it

```
DLV_VERSION=v4.0.3 DLV_PREV_VERSION=v4.0.2 \
DLV_REPMAN_API=... DLV_REPMAN_USER=... DLV_REPMAN_PASSWORD=... \
DLV_GITLAB_TOKEN=... DLV_SIGNER_REPO=... DLV_SIGNER_TOKEN=... DLV_SIGNER_BRANCH=test/... \
DLV_BO_DIR=... DLV_BO_DB_HOST=... DLV_BO_DB_PASSWORD=... \
  regtest/delivery/delivery_e2e.sh
```

A candidate that is not published yet is given by its artifacts: `DLV_IMAGES`, `DLV_PRO_IMAGE`
(any registry; `DLV_REGISTRY_USER`/`DLV_REGISTRY_PASSWORD` for a private one), `DLV_PACKAGES`,
`DLV_PKG_DEBS` (client then server package), `DLV_ARCHIVES` (URLs or paths;
`DLV_DOWNLOAD_TOKEN` for private URLs), and its plugin set published to the test branch of the
plugin store. `DLV_SCENARIOS` selects scenarios; `delivery_e2e.sh cleanup` removes the test apps.

Output: one line per scenario (PASS, FAIL, SKIP) with its evidence in one line, the files under
`$DLV_WORKDIR/<run>/evidence/`; exit 1 when any scenario fails. The environment of the
development instances (hosts, secrets) is described in the private infrastructure reference.

## Not yet

- The CI gate: the job the release workflows wait for before publishing, and a nightly run,
  waits for the decision on how the gate blocks publishing.
- Scenarios 5 and 6 wait for the CRM test identity.
- Package install is tested with the deb; the rpm is checked in scenario 1 only.
