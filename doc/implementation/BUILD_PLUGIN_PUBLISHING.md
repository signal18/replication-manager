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

## Reproducible plugin builds (#2519, 3.1.55)

Each plugin carries its own signature (embedded at build, #2526, `PLUGIN_EMBEDDED_SIGNATURE.md`), so
one set per wire version serves every release of that wire: the release channel keeps publishing to
`plugins/<os-arch>/wire-v<N>/` with the `replication-manager-<version>` symlink.

- **Reproducible plugin builds.** Every plugin is built with `-trimpath -buildvcs=false`
  (`PLUGIN_BUILD_FLAGS`), an empty Go build ID (`-ldflags -buildid=`) and the exact toolchain of
  `go.mod`'s `go` line (`GOTOOLCHAIN=$(PLUGIN_GO_TOOLCHAIN)`): every build of a tag gives the same bytes.
  The rootless images build with the official signer key, as the root ones.
- **A failed publish fails the build**, and `plugin-push` retries on the latest store branch (another
  publisher may have pushed in between).
- `PLUGIN_SIGNER_PUBLISH_BRANCH` (default `main`) is the store branch `plugin-push` publishes to;
  a delivery test uses a test branch created from `main` first.
- The package build is grouped per tag: a group shared with the nightly cancelled a queued tag
  build (v3.1.54).
- The 3.1 line has no external enterprise plugins (they are built into the binary): its sets hold the
  public plugins only.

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

## The published set is the built set (#2549)

`plugin-push` publishes every public plugin the build signs, all families: the log plugins, the
replication plugins (`replplugin-*`) and the archive plugins (`archiveplugin-*`), one Makefile list
`PLUGIN_SIGNED_NAMES` shared with `plugin-sigs`; the enterprise ones go to `enterprise/`. Until
#2549 the copy took `PLUGIN_NAMES` (log plugins) only: the 4.0.3 and 3.1.55 sets held no
replication and no archive plugin, and no instance on the official image received them.

The copy is `share/scripts/plugin_publish_set.sh publish`, which ends with its `check`: every
plugin binary of `build/plugins` (no dot in the name, `plugin-licence` excepted: one per seat) is
published, the same bytes, at the root or in `enterprise/`, and nothing else is. A difference fails
the push, so the release fails instead of shipping a partial set. The CI job runs
`share/scripts/tests/plugin_publish_set/check.sh` on every PR: the real names of the checkout
(`make plugin-signed-names`), fake binaries, every family published, and the check failing when one
built plugin is missing.

## The official key, loud (#2549)

The official public key's SHA-256 is `pluginsig.OfficialKeyFingerprint` (the key itself is in the
signer repo and in every official build). `plugin-sigs` runs `plugin-signer check-key` on the key it
ships in `share/plugins/plugin-signing.pub`: not the official one (a build without
`PLUGIN_SIGNER_USER` + `PLUGIN_SIGNER_TOKEN`, signing with the local keypair of
`~/.replication-manager`), it prints a banner and goes on; a publishing build (`PLUGIN_PUSH=ON`)
fails. At run time, `ProducePluginKeyStates` opens GWARN032 while `plugin-signing-public-key` is a
readable key that is not the official one: the instance refuses every delivered plugin. Read again
only when the key file's path or mtime changes.

A pulled plugin file refused while the installed copy of that plugin verifies (a stale file in the
pull: the plugin keeps running) is one instance-level GWARN033@<plugin> naming the pulled file, not
a WARN0206 on every cluster; a refused file with no valid installed copy (the plugin is missing)
stays WARN0206 on every cluster. Both last while the pull holds the refused file.

## Adding an arch

Publishing follows wherever the package build compiles. To publish plugins for a new arch, add it
to the package build's per-arch sequence (`build-packages.yml`) — do **not** add `PLUGIN_PUSH=ON`
to any other workflow.
