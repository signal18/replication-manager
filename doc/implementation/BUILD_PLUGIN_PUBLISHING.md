# Log-plugin publishing — single owner, opt-in

Log-plugins are built by `make` (the `plugins` target, a dependency of `osc`/`pro`) and
distributed to servers at runtime through the signed-plugin store. This note defines **who
publishes to that store, and when** — the rule that keeps the store consistent with what
servers actually run.

The publisher lives inside the release pipeline; for the full CI map (workflows, triggers,
package/repo publication, tag naming rules) see
[CI_RELEASE_PIPELINE.md](CI_RELEASE_PIPELINE.md).

## The rule

> **Publishing is opt-in and single-owner per channel.** A build publishes plugins **only** when
> it is invoked with `PLUGIN_PUSH=ON`. Two builds set it, one per channel: the **tag-triggered
> package build** (release) and the **nightly image** (`PLUGIN_CHANNEL=nightly`); they share the
> `plugin-signer-publish` concurrency group, so they never push at the same time. Every other build
> (release images, dev, osc, slim, …) leaves `PLUGIN_PUSH` unset and therefore **skips**
> publishing.

## The signature rule (#2519)

> **A plugin is verified only against the `.sig` its installed release ships**
> (`<ShareDir>/plugins/<name>.sig`, with `plugin-signing.pub`), never against a `.sig` from the
> `-pull` repository. The back office delivers **binaries only** (the enterprise set by
> subscription).

Two consequences for the builds:

- **Reproducible plugin builds.** The release images and the package are separate builds of the
  same tag, and the set the back office delivers comes from the package build. Every plugin is
  built with `-trimpath -buildvcs=false` (`PLUGIN_BUILD_FLAGS`), so no absolute build path or VCS
  stamp enters the binary and every build of the tag gives the same bytes (same Go toolchain).
  Before #2519 the binaries carried the runner's path: all 31 public plugins published for 4.0.2
  failed verification against the `.sig` of the 4.0.2 `-pro` image (WARN0206).
- **Enterprise plugins in every official build.** The package build, the release images (root and
  rootless) and the nightly images build with `PLUGIN_ENTERPRISE=ON`: the release ships the `.sig`
  of every enterprise plugin (never the binaries: the images copy `share/` only, the packages
  `share/` and the server binary), and the publishing build pushes the enterprise binaries of that
  same build to `enterprise/`. A publishing build without the switch, without signer credentials,
  or with an enterprise plugin that fails to build or sign, **fails** instead of printing a line.
- **Never an enterprise binary in a public artifact.** The images, packages and release archives
  are public; the enterprise binaries go to the private signer repository only. `make
  plugins-enterprise` writes their names to `share/plugins/enterprise-plugins.list`, and
  `share/scripts/check_no_enterprise_binaries.sh` fails the build when a file of one of those names
  (or its `.manifest.json`) is in an image (last step of every Dockerfile that ships `share/`), in
  the package content or the built `.deb`/`.rpm` (`package_linux.sh`); `release-binaries.yml` checks
  each archive holds its one `replication-manager` binary. The dev image drops the enterprise
  binaries after its build: a dev instance receives them through the back office like any other.

## Why the package build is the publisher

Plugins are platform-specific — one set per OS/arch, grouped by the plugin **wire protocol
version** (`WireVersion` in `cluster/logplugin/plugins/wire/wire.go`). The publisher must
therefore cover **every architecture we ship**, and must do so without two publishers racing.

The **package build** (`.github/workflows/build-packages.yml` → `package_linux.sh`) is the only
place that already satisfies both:
- it runs on **release tags**,
- it builds **every arch** — `amd64` then `arm64` — **sequentially, in one job on one runner**,
- it already holds the store credentials.

Because the arches build sequentially in a single job, each publishes its own arch one after the
other — **all arches covered, no concurrent push, no ref race.** The docker image builds are the
wrong place: the release image is single-arch, and making it multi-arch would run two publishers
concurrently.

## The gate in `make` (opt-in only)

The Makefile `plugins` target reduces to:

```
if PLUGIN_PUSH = ON  -> publish
else                 -> skip   (unset / anything-but-ON)
```

This is deliberately two-state. An earlier three-state version auto-published whenever signer
credentials happened to be present, which meant several unrelated build variants published
independently and inconsistently — the source of both the "who published what" confusion and the
concurrent-push races. Opt-in makes publishing an explicit, owned action.

## How it breaks (and the guard against it)

Publishing a plugin set is coupled to a value in the source tree: **`WireVersion`**. Bumping it
(a normal feature change) silently obsoletes every already-distributed plugin set, because
servers on the new wire version can't use the old sets. If the next release doesn't publish a set
for the new wire version, servers get **no plugins** — and it surfaces far downstream, not at the
commit.

**Guard:** a release-time check that fails the build when, for the current `WireVersion`, the
store has no published set for the shipped arches. That turns "silent, discovered weeks later in
the field" into "red release build." (Recommended follow-up; see the `plugins`/`plugin-push`
targets for the paths involved.)

## Adding an arch

Publishing follows wherever the package build compiles. To publish plugins for a new arch, add it
to the package build's per-arch sequence (`build-packages.yml`) — do **not** add `PLUGIN_PUSH=ON`
to any other workflow (the nightly image is the nightly channel's publisher).

## Enterprise plugins (`PLUGIN_ENTERPRISE`, #2475, #2519)

The enterprise plugins are closed source: each one is a Go module of the private signer
repository, `source/<name>/` (`main.go`, `<name>.manifest.json`, `go.mod`). They are never in
this repository. `make plugins` builds them next to the public plugins when **both** hold:

- `PLUGIN_ENTERPRISE=ON` (default `OFF`), and
- the signer credentials (`PLUGIN_SIGNER_USER` + `PLUGIN_SIGNER_TOKEN`) are set, so
  `plugin-keys` has cloned the signer repository into `PLUGIN_SIGNER_CLONE`.

Otherwise the target prints one line saying why, and the build is the public set only, as
before.

What the `plugins-enterprise` target does, for every `source/<name>/` holding a `go.mod` and a
`main.go`:

1. Copies its `go.mod`/`go.sum` to `build/plugins-enterprise/<name>.{mod,sum}`, the
   `replace ... => ../../../replication-manager` lines rewritten to the checkout being built
   (`$(CURDIR)`), and builds with `go build -modfile=<that copy> -mod=mod`: the plugin is
   compiled against **this** checkout, whatever directory the signer clone sits in. Nothing is
   written inside the clone (`plugin-push` commits the clone with `git add -A`).
2. Writes the binary to `build/plugins/<name>` (same static, `CGO_ENABLED=0` flags as the public
   plugins), signs it with the same key (`share/plugins/<name>.sig`), and copies
   `<name>.manifest.json` next to the binary, where repman reads the sidecar.
3. A plugin that fails to build or sign gets an `ERROR` line, its outputs are removed, and the
   loop goes on: the other enterprise plugins and the public set are unaffected, and `make`
   still succeeds, except in a publishing build (`PLUGIN_PUSH=ON`), which then fails. The last
   lines list what was built and what was not.
4. Refused before any build, with an `ERROR` line: a `source/<name>/` named like a public
   plugin (it could otherwise overwrite or, on failure, remove the public binary and its
   `.sig`), and a module that requires replication-manager with no `replace` the rewrite turns
   into this checkout.

Notes: `-mod=mod` may download modules, so an offline build fails those plugins (only). An
enterprise plugin removed from the signer source stays in `build/plugins` and `share/plugins`
until `make plugins-clean`. The clone's `.git/config` holds the credential URL (existing
`plugin-keys` behaviour); it stays in the builder stage of the dev image.

Who sets the switch:

| Build | `PLUGIN_ENTERPRISE` | Result |
|---|---|---|
| dev image (`docker/Dockerfile.dev`) | `ON` | enterprise plugins built with the CI credentials, their `.sig` kept in `share/plugins`, their binaries removed before `build/plugins` is copied into the (public) image |
| dev instance (`docker/dev/run.sh`, `restart.sh`) | `ON` unless set in the environment | built only when the credentials are in the container environment; otherwise public only |
| package build (`build-packages.yml`), release images, nightly images (`docker-build-push.yml`) | `ON` | the `.sig` of every enterprise plugin in `share/plugins` (shipped); the publishing build pushes the binaries, `.sig` and manifest to `enterprise/` |
| a local `make` | unset (`OFF`) | public plugins only |

`plugin-push` publishes the enterprise binaries in `enterprise/` of the wire directory, each
with its `.sig` and manifest (the `.sig` there is the build's record; instances verify against the
copy their release ships). The back office copies `enterprise/` only to the instances whose plan
includes the enterprise plugins. The signer clone itself (signing key, source) never enters an image: it lives in
the builder stage's `PLUGIN_KEY_DIR`, and only `build/plugins` and `share/plugins` are copied.
