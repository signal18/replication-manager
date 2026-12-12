# Log-plugin publishing — single owner, opt-in

Log-plugins are built by `make` (the `plugins` target, a dependency of `osc`/`pro`) and
distributed to servers at runtime through the signed-plugin store. This note defines **who
publishes to that store, and when** — the rule that keeps the store consistent with what
servers actually run.

The publisher lives inside the release pipeline; for the full CI map (workflows, triggers,
package/repo publication, tag naming rules) see
[CI_RELEASE_PIPELINE.md](CI_RELEASE_PIPELINE.md).

## The rule

> **Publishing is opt-in and single-owner.** A build publishes plugins **only** when it is
> invoked with `PLUGIN_PUSH=ON`. Exactly one build sets it: the **tag-triggered package build**.
> Every other build (docker images, nightly, dev, osc, slim, …) leaves `PLUGIN_PUSH` unset and
> therefore **skips** publishing.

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
to any other workflow.

## Enterprise plugins on dev builds (`PLUGIN_ENTERPRISE`, #2475)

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
   still succeeds. The last lines list what was built and what was not.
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
| dev image (`docker/Dockerfile.dev`) | `ON` | enterprise plugins built with the CI credentials; the image is public: their binaries and manifests are removed from `build/plugins` before it is copied into the image, their `.sig` stay in `share/plugins` (#2519) |
| dev instance (`docker/dev/run.sh`, `restart.sh`) | `ON` unless set in the environment | built only when the credentials are in the container environment; otherwise public only |
| release, nightly, package builds | unset (`OFF`) | unchanged |

**Public images never hold an enterprise binary (#2519).** `plugins-enterprise` writes the names
of the enterprise plugins it builds to `share/plugins/enterprise-plugins.list` (each name before
its build, so a failed one is listed too). The dev image removes those binaries and manifests
after its build (and fails when the credentials are given but no list was written), and its last
step runs `share/scripts/check_no_enterprise_binaries.sh <list> /`, which fails the image build
when a file named after an enterprise plugin, or its `.manifest.json`, is anywhere in the image;
`<name>.sig` is allowed. The rootless dev image builds no enterprise plugin: its check is a
tripwire.

The enterprise binaries are **not** published by `plugin-push` (it publishes the public log
plugins only); the CRM-gated enterprise channel of the signer repository stays its own
script's job. The signer clone itself (signing key, source) never enters an image: it lives in
the builder stage's `PLUGIN_KEY_DIR`, and only `build/plugins` and `share/plugins` are copied.
