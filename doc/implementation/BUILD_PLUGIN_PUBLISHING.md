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
> package build** (release) and the **nightly image** (`PLUGIN_CHANNEL=nightly`). Every other build
> (release images, dev, osc, slim, …) leaves `PLUGIN_PUSH` unset and therefore **skips**
> publishing.

## Publishing and the queue (#2519)

**No shared concurrency group.** The package build and the nightly image used to share the group
`plugin-signer-publish`; GitHub keeps one pending run per group, so a queued nightly cancelled the
queued v3.1.54 package build. Publishers write different directories, so the group is gone: the
package build is grouped per tag, and `plugin-push` retries up to 5 times, each time on the latest
`main` (reset, copy the set again, commit, push). A push that still fails fails the publishing build
(the release would otherwise ship the `.sig` of an unpublished set).

## The signature rule (#2519)

> **A plugin is verified only against the `.sig` its installed release ships**
> (`<ShareDir>/plugins/<name>.sig`, with `plugin-signing.pub`), never against a `.sig` from the
> `-pull` repository. The back office delivers **binaries only** (the enterprise set by
> subscription).

Two consequences for the builds:

- **Reproducible plugin builds.** The release images and the package are separate builds of the
  same tag, and the set the back office delivers comes from the package build. Every plugin is
  built with `-trimpath -buildvcs=false` (`PLUGIN_BUILD_FLAGS`), an empty Go build ID
  (`-ldflags -buildid=`: a Docker build and a runner build of the same source gave different IDs
  for every replication plugin) and the exact toolchain of
  `go.mod`'s `go` line (`GOTOOLCHAIN=$(PLUGIN_GO_TOOLCHAIN)`; the runner's `setup-go 1.26` and the
  images' `golang:1.26` can be patch releases apart), so no absolute build path, VCS stamp or
  toolchain difference enters the binary and every build of the tag gives the same bytes.
  Before #2519 the binaries carried the runner's path: all 31 public plugins published for 4.0.2
  failed verification against the `.sig` of the 4.0.2 `-pro` image (WARN0206).
- **Enterprise plugins in every official build.** The package build, the release images (root and
  rootless) and the nightly images build with `PLUGIN_ENTERPRISE=ON`: the release ships the `.sig`
  of every enterprise plugin (never the binaries: the images copy `share/` only, the packages
  `share/` and the server binary), and the publishing build pushes the enterprise binaries of that
  same build to `enterprise/`. A publishing build without the switch, without signer credentials,
  or with an enterprise plugin that fails to build or sign, **fails** instead of printing a line.
- **Never an enterprise binary in a public artifact.** The images and packages are public (the
  release archives hold the replication-manager binaries only); the enterprise binaries go to the private signer repository only. `make
  plugins-enterprise` writes their names to `share/plugins/enterprise-plugins.list`, and
  `share/scripts/check_no_enterprise_binaries.sh` fails the build when a file of one of those names
  (or its `.manifest.json`) is in an image (last step of every Dockerfile that ships `share/`), in
  the package content or the built `.deb`/`.rpm` (`package_linux.sh`). The official Dockerfiles
  and `package_linux.sh` pass `--require`: built with the enterprise plugins, a missing list fails
  the check instead of turning it off.

## One set per release (#2523)

> **A release publishes into its own directory, `plugins/<os-arch>/[<line>/]releases/<version>/`**
> (its enterprise plugins in `enterprise/` inside), and `<os-arch>/replication-manager-<version>`
> points at it. No later build rewrites it.

Until #2523 a release published into its line's `wire-v<N>/` (`plugins/<os-arch>/[<line>/]wire-v<N>/`)
after removing it, and every release symlink of the line pointed at that one directory. An
instance verifies a delivered plugin only against the `.sig` of its own release, so from the
next release on, every instance still on an older one received binaries of another build and
refused all of them (WARN0206). Measured: an instance on 3.1.43 received the 3.1.54 set and refused
its 30 plugins; the symlinks of 3.1.50 to 3.1.53 resolved to the same directory.

| Channel | Directory | Symlink | Rewritten by |
|---|---|---|---|
| release | `plugins/<os-arch>/[<line>/]releases/<version>/` (`PLUGIN_PUBLISH_SUBDIR`) | `<os-arch>/replication-manager-<version>` | a rebuild of the same tag only |
| nightly | `plugins/<os-arch>/[<line>/]nightly/wire-v<N>/` | none | every nightly build of the line (unchanged) |

- `<version>` is `VERSION` (`git describe --abbrev=0 --tags`). A release set is published by its
  tag's build only: a release publish on a commit that is not the tag (`FULLVERSION` differs from
  `VERSION`) fails instead of publishing under the previous tag's name.
- The back office needs no change: it resolves a release by its exact symlink
  (`readlink -f`) and copies the directory it points at, whatever its name; a nightly build by
  the line's `nightly` entry of the signer's `release-lines.json`.
- Directories and symlinks published before #2523 are left as they are: the symlinks of the
  older releases still point at their line's `wire-v<N>/`, which holds the last set written
  there (checked in the store: 3.1.54 for 3.1, 4.0.2 for 4.0). A rebuild of an old tag runs that
  tag's own Makefile, so it cannot move them either; a rebuild of a tag cut after #2523 rewrites
  that tag's own `releases/<version>/` with the same bytes (reproducible builds).
- **Restoring an older release's set.** The store's history still holds the exact set each
  release's package build published (the package build was the publisher): checked on 3.1.42,
  3.1.43, 3.1.48 and 3.1.54, every binary of that commit verifies against the `.sig` of the
  release's official deb. A maintainer can recreate `releases/<version>/` from that commit's
  `wire-v<N>/` tree and repoint the release symlink, with git plumbing only (no rebuild). This
  serves package installs only: the images of those releases were separate, non-reproducible
  builds, no published binary matches their `.sig`, and a rebuild does not reproduce them
  either (checked on 3.1.43): an image install gets its plugins by upgrading. The procedure, in a
  clone of the store, for release `<v>` published by commit `<c>` from `plugins/<os-arch>/wire-v<N>`
  (the commit is in `git log --grep "\[<v>\]"`; no binary is downloaded, the blobs are reused):

  ```
  git fetch origin main
  new=$(
    # a scratch index of its own, in a subshell: the shell's index is never touched
    export GIT_INDEX_FILE="$(git rev-parse --git-dir)/restore-<v>.index"
    git read-tree FETCH_HEAD
    old=plugins/<os-arch>/wire-v<N>/
    git ls-tree -r <c> "$old" | while read -r mode type blob path; do
      git update-index --add --cacheinfo "$mode,$blob,plugins/<os-arch>/releases/<v>/${path#"$old"}"; done
    link=$(printf '%s' ../plugins/<os-arch>/releases/<v> | git hash-object -w --stdin)
    git update-index --add --cacheinfo "120000,$link,<os-arch>/replication-manager-<v>"
    git commit-tree "$(git write-tree)" -p FETCH_HEAD -m "plugins(release) [<os-arch>] → releases/<v>: restored from <c>"
  )
  git push origin "$new:main"    # the maintainer's decision, a test branch first
  ```
  The relative path is kept (an `enterprise/` subdirectory, if the old set had one, stays one).
  The scratch index stays in the clone's `.git` and can be deleted afterwards.
- The store grows by one set per release and platform. Plugin builds are reproducible, so a
  plugin whose source and toolchain did not change between two releases has the same bytes and
  git stores it once.
- `PLUGIN_SIGNER_PUBLISH_BRANCH` (default `main`) is the signer branch `plugin-push` fetches and
  pushes; a delivery test publishes to a test branch and runs the back office with
  `SIGNER_BRANCH` set to it (create the test branch from `main` first: `plugin-push` fetches it
  before publishing). The signing keys always come from `main` (`plugin-keys`).

## Why the package build is the publisher

Plugins are platform-specific — one set per OS/arch and per release (the nightly set per plugin
**wire protocol version**, `WireVersion` in `cluster/logplugin/plugins/wire/wire.go`). The publisher must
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

1. Copies the source (the signer branch's, or the clone's `source/`) to
   `build/plugins-enterprise-src/source/`, rewrites each copied `replace ... =>
   ../../../replication-manager` to `../../../..` (this checkout, by a relative, fixed path), and
   builds there with `go build -mod=mod`: the plugin is compiled against **this** checkout,
   whatever directory the signer clone sits in. The build info records replace paths as written,
   so the relative path keeps the enterprise binaries reproducible wherever the checkout sits
   (an absolute one made the image and package builds differ, #2519). Nothing is written inside
   the clone (`plugin-push` commits the clone with `git add -A`).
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
| dev image (`docker/Dockerfile.dev`) | `ON` | enterprise plugins built with the CI credentials; `build/plugins` is copied into the image |
| dev instance (`docker/dev/run.sh`, `restart.sh`) | `ON` unless set in the environment | built only when the credentials are in the container environment; otherwise public only |
| package build (`build-packages.yml`), release images, nightly images (`docker-build-push.yml`) | `ON` | the `.sig` of every enterprise plugin in `share/plugins` (shipped); the publishing build pushes the binaries, `.sig` and manifest to `enterprise/` |
| a local `make` | unset (`OFF`) | public plugins only |

**The enterprise list.** `plugins-enterprise` removes `share/plugins/enterprise-plugins.list`, then
writes the name of each enterprise plugin before building it (a failed one is listed too).
`share/scripts/check_no_enterprise_binaries.sh [--require] <list> <dir|->` fails when a file named
after one of them, or its `.manifest.json`, is in the tree (or in a listing on stdin); `<name>.sig`
is allowed.

`plugin-push` publishes the enterprise binaries in `enterprise/` of the set's directory, each
with its `.sig` and manifest (the `.sig` there is the build's record; instances verify against the
copy their release ships). The back office copies `enterprise/` only to the instances whose plan
includes the enterprise plugins. The signer clone itself (signing key, source) never enters an image: it lives in
the builder stage's `PLUGIN_KEY_DIR`, and only `build/plugins` and `share/plugins` are copied.
