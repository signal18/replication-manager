# licence-builder (#2309)

`replication-manager-pro license-builder` builds, for one seat of a client under support, the
licence package its replication-manager loads with `license-pull` (see
`doc/implementation/server/LICENSE_PULL.md`), and tests it on the monitor it runs beside before
it is handed over. It runs on the dev image, beside a regular monitor.

## The package of a seat

- The plugins of the client's replication-manager release: `make plugins` in a clone of that
  release (`git clone --depth 1 --branch <version>`, kept per version), signed by the Makefile with
  the Signal18 plugin key (`plugin-keys` fetches it from the signer repo with
  `PLUGIN_SIGNER_USER` / `PLUGIN_SIGNER_TOKEN`).
- The seat's licence plugin, `plugin-licence`: `make plugin-licence LICENCE_URI=<uri>
  [LICENCE_EXPIRY=<end>]` in the builder's own source, set at build time so the signature covers it.
  Two forms: an **air-gapped** seat is `<company>.<expiry YYYYMM>.<seat>` (expiry in the URI); a
  **registered (online)** instance is its full identity URI `<domain>.<subdomain>.<zone>` with the
  expiry — the contract end — carried separately in `LICENCE_EXPIRY` (`YYYY-MM-DD` or `YYYYMM`),
  since the full URI has no `YYYYMM` slot. It must speak the release's log plugin wire, or the build
  fails.
- The manifest: company, URI, wire, platform, build time (two builds of one seat are two packages
  for `license-pull`'s checksum).
- No public key: every release ships `share/plugins/plugin-signing.pub`, so a package cannot bring
  a key of its own.

## One request

1. Clone the release (once per version), `make plugins` for the platform.
2. `make plugin-licence` with the seat's URI; the wire of both trees must match.
3. Write `<uri>.tar.gz` to the packages dir.
4. Remove every plugin built, in both trees, and what a previous test left on the monitor
   (`<datadir>/.pull/plugins`, `<datadir>/plugins`): the test loads the package's plugins only.
5. Copy the package into the monitor's datadir and call `license-pull` on the monitor's API, as the
   GUI button does. Every plugin of the package must be loaded; an `unchanged` answer is a failure.

One request at a time; queue bounded to 64, history to the last 50 results (F4).

## Air-gapped vs online

`airGapped` is really "the client has no registered URI" (repman present, not internet-connected).
The modes differ in identity, expiry and delivery:

- **Air-gapped** (`airGapped:true`): URI `<company>.<YYYYMM>.<seat>`, expiry in the URI. Steps 1–5
  above build the full `<uri>.tar.gz` (release plugins + licence plugin) and test it with
  `license-pull`. The seat URI reads like any URI (domain = company, subdomain = `YYYYMM`, zone =
  seat), so its repo is `<company>/<YYYYMM>-<seat>-pull`: one rule for every client, a URI names a
  `-pull` repo and the builder pushes there. A seat has no replication-manager that registers, so
  the builder creates that project first (`ensurePullProject`): in the client's existing GitLab
  group `<company>` (looked up by path, never created; a missing group fails the build), private
  and empty, with the settings of a registration (`githelper.GitLabCreateProjectIn`); an existing
  project is used as is; nothing is ever deleted. Then one commit (`deliverToPull`, the online
  step) carries:
  - `packages/<uri>.tar.gz`, the tested package: the client downloads it, copies it into the
    replication-manager data directory and loads it with `license-pull` (Global Settings → Cloud
    Settings → Load licence package). This is how an air-gapped instance installs its licence.
  - every plugin of the package (binary + `.sig`) under `plugins/`, the same layout as online
    (the `.sig` there is not read by a pull: see the conflict below).

  A rebuild of the same seat stages nothing new: the package already in the repo is kept when its
  files and manifest match the new one apart from the build time (`samePackage`), so the `-pull`
  history does not grow with each rebuild (F3); the plugins are compared byte for byte by git.
  The first push into the empty project sets its default branch (`git push origin HEAD`). The
  package also stays in the packages dir (`GET /packages/<uri>.tar.gz`) as an admin's copy.

  **Token requirement:** creating the project needs the builder's GitLab token
  (`LICENSE_BUILDER_GIT_TOKEN`) with the **`api`** scope and its account **Maintainer** (or more) of
  the client's group. `read_repository` / `write_repository` alone serve registered instances
  only (their project exists: replication-manager created it at registration); with them an
  air-gapped build fails at the project step, with that requirement in its error.
- **Online** (`airGapped:false`): URI is the instance's full `<domain>.<subdomain>.<zone>`, expiry
  passed separately (`LICENCE_EXPIRY`, the contract end). Only the `plugin-licence` is built (no
  release plugins, no `license-pull` self-test — that exercises the air-gapped install path); the
  signed binary **and its `.sig`** are pushed into the instance's `-pull` repo
  `<domain>/<subdomain>-<zone>-pull` under `plugins/`, the same directory the enterprise plugins
  live in.

  **Resolved by the embedded signature (#2526):** the `plugin-licence` binary carries its own
  signature, so a registered instance accepts it from its `-pull` repo; no `.sig` is pushed next
  to a signed binary any more (`collectPlugins`, `deliverToPull`, `WritePackage` keep a `.sig` only
  for a binary built before). The licence file (`license.json` + `license.sig`) is unchanged.
  What follows is the conflict as it was.

  **Known conflict with the signature rule (#2519).** repman verifies a pulled plugin only against
  the `.sig` its installed release ships (`<ShareDir>/plugins/<name>.sig`); a `.sig` in the `-pull`
  repo is never used (`syncPluginsFromPull`, `server/server_git.go`, and the plugin loaders). A
  per-seat licence plugin is built after the release, so no release ships its `.sig`: a registered
  instance refuses it ("skipping pull plugin plugin-licence: cannot read signature"). The `.sig`
  pushed next to it is not read. Open, not redesigned here. The existing signed artifact that does
  not need an embedded `.sig` is the offline licence (`cloud18-license-file`, `license.json` +
  `license.sig`, `server/license.go`): a per-instance payload verified with the release's public
  key and bound to the instance's domain/sub-domain/zone. (The air-gapped `license-pull` path is
  not affected: it extracts the package's `.sig` into `<ShareDir>/plugins`, where the verify reads.)
  The git token rides an `Authorization` header, never the remote URL or any error (F10); unchanged
  content (same wire/expiry already there) is a no-op.

## API

Every call needs a Cloud18 realm token (signature, issuer, expiry) from an allowed client (`azp`,
default `cloud18-crm`) of a signal18-admin (`groups` `/signal18-admins` or realm role
`signal18-admin`), the rule the CRM applies.

- `POST /queue` `{company, uri, seat, expiry, airGapped, version, platform}`: 202, 400 when invalid
  or the queue is full.
- `GET /queue`: `{pending, current, results}`, each result with its state (`queued`, `building`,
  `testing`, `done`, `failed`), error, package and the plugins loaded.
- `GET /packages/<uri>.tar.gz`: the built air-gapped package, an admin's copy (the client takes
  it from `packages/<uri>.tar.gz` in the seat's `-pull` repo).

## Environment

| Variable | Default |
|---|---|
| `LICENSE_BUILDER_ADDR` | `:10010` |
| `LICENSE_BUILDER_REPO_URL` | `https://github.com/signal18/replication-manager.git` |
| `LICENSE_BUILDER_SOURCE_DIR` | `/go/src/github.com/signal18/replication-manager` |
| `LICENSE_BUILDER_WORK_DIR` / `_OUT_DIR` | `/var/lib/license-builder/work` / `/packages` |
| `LICENSE_BUILDER_DATADIR` | `/var/lib/replication-manager` |
| `LICENSE_BUILDER_MONITOR_URL` | `https://127.0.0.1:10005` (loopback only) |
| `LICENSE_BUILDER_MONITOR_USER` / `_PASSWORD` | `admin` / required |
| `PLUGIN_SIGNER_USER` / `PLUGIN_SIGNER_TOKEN` | required |
| `LICENSE_BUILDER_GIT_BASE_URL` | `https://gitlab.signal18.io` (the `-pull` repos' GitLab) |
| `LICENSE_BUILDER_GIT_USER` / `_GIT_TOKEN` | `oauth2` / required for `-pull` delivery; `api` scope + Maintainer of the client's group for an air-gapped seat (project creation) |
| `LICENSE_BUILDER_ISSUER_URL` | the Cloud18 realm |
| `LICENSE_BUILDER_ALLOWED_CLIENTS` | `cloud18-crm` |

The monitor beside it must not pull a `-pull` repo (`git-url-pull` empty): `license-pull` refuses
then.
