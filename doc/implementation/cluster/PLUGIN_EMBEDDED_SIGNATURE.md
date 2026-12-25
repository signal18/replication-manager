# Plugin embedded signature (#2526)

A plugin's signature is in the plugin binary itself. It is the only proof that Signal18 built
the binary. A plugin runs on a replication-manager as long as it is delivered and its wire
version is the one that replication-manager speaks for the plugin's family. There is no `.sig`
beside the plugin and no dependence on a `.sig` shipped with a release.

Before this, a plugin was verified against the detached `<name>.sig` the installed release
shipped in `ShareDir/plugins`. Any other build of the same plugin, even of the same wire, had
no matching `.sig` there: every older release refused the compatible plugins of a newer build
(WARN0206).

**Exception: the licence file.** `license.json` + `license.sig` (per client, signed with the
official key, verified with the built-in public key) is not a plugin and keeps its detached
signature. `plugin-licence`, the licence *plugin*, is a plugin and is signed like the others.

## Format (format 1)

The signature is appended to the binary. Executables ignore bytes after their image (ELF and
Mach-O load what their headers map), so the signed binary runs unchanged
(`TestSignedBinaryRuns`).

```
<binary> <meta JSON> <signature: 64 bytes> <len(meta JSON): uint32 BE> <format: uint32 BE = 1> <magic: "S18PLSIG">
```

- **meta JSON**: `{"name":"<binary name>","family":"log|replication|archive|snapshot","wire":<N>,"version":"<build version>"}`,
  at most 4096 bytes. `version` is the build's version (`git describe --tags`: `v4.0.3`, or
  `v4.0.2-30-gf3f08` for a nightly), absent from a plugin signed before it (4.0.3, 3.1.55); an older
  reader ignores it (unknown JSON key).
- **signature**: Ed25519 with the official plugin key over
  `"replication-manager-plugin-signature\0" || format (uint32 BE) || meta JSON || SHA-512(binary)`.
  The digest is computed while the file is streamed: a verification holds the trailer and the
  digest in memory, never the binary (a plugin can be tens of MB, verified at each reload).
  The domain prefix keeps a plugin signature apart from anything else the same key signs (the
  licence). The meta is inside the signed message, so the name, family and wire cannot be
  changed, and the signature cannot be moved to another plugin or another binary.
- Signing again a signed binary signs its unsigned bytes: the same key gives the same bytes
  (Ed25519 is deterministic), so a reproducible plugin build stays reproducible once signed.

Code: `plugins/signature` (`Sign`, `SignFile`, `Split`, `Verify`, `VerifyFile`, `FamilyOf`).

## Families and wire versions

The family comes from the binary name; the wire version is the one this checkout speaks:

| prefix | family | wire constant |
|---|---|---|
| `plugin-` | log | `plugins/logs/wire.WireVersion` |
| `replplugin-`, `repl-` | replication | `plugins/replication/wire.WireVersion` |
| `archiveplugin-` | archive | `plugins/archives/wire.WireVersion` |
| `snapshotplugin-` | snapshot | `pluginsig.SnapshotWireVersion` (the volume_snapshot.sh contract) |

The signing tool is built from the same checkout as the plugins, so the wire it writes is the
wire the plugin was built against.

Before this change only the archive plugins were refused on a wire mismatch by
replication-manager (their `--manifest`); a replication plugin refused itself at start
(`REPMAN_REPLPLUGIN_WIRE_VERSION`), and a log plugin was never checked. The signature check now
refuses a plugin of another wire in every family, before it is copied or run.

## Verification

One function for every family, `logplugin.VerifyPluginSignature` → `pluginsig.VerifyFile`,
called before a plugin is copied from the pull (`syncPluginsFromPull`) and before a log,
replication, archive or snapshot plugin is loaded or run. With the public key
(`plugin-signing-public-key`, shipped in `share/plugins/plugin-signing.pub`):

1. read the trailer; none → **unsigned**;
2. Ed25519 check → **bad signature** (tampered, or not built by Signal18);
3. the signed name is the binary's name on disk → else **wrong name** (signature of another plugin);
4. the signed family and wire are the ones this replication-manager speaks for that name → else
   **wrong wire version**.

**Transition**: a binary with no trailer (built before this change) is accepted when a detached
`ShareDir/plugins/<name>.sig` verifies the whole binary. Nothing else: a binary with a trailer
that fails is never rescued by a `.sig`. Such a binary has no signed name or wire, so the
signature check does not refuse it on the wire: as before, an archive plugin is still refused
on its `--manifest` wire, a replication plugin refuses itself at start, a log plugin is not
checked. New builds write no `.sig`, so the fallback serves only what an instance already holds
from a release before this change. Removal: in the next release line (4.1) or the first release
after every supported release line signs embedded, whichever comes first; until then it stays.

**Verify, then use the same path**: the check reads the file, then the loader copies or runs it
from its path. Whoever can write the plugin directory between the two can swap the file; that
was so before (pre-existing), and that writer can already change what replication-manager runs.

A refusal is the state WARN0206 "Plugin <name> rejected: <reason>" on every cluster:
- log plugins: per cluster, at each reload (as before);
- a plugin of the pull not copied, a replication, archive or snapshot plugin not run: process
  wide (`cluster/plugin_refusals.go`), until the plugin passes or the pull no longer holds it.

No signing key configured (`plugin-signing-public-key` empty): no verification, as before
(source and dev builds).

## Build and publishing

- `make plugin-sigs` (and `plugins-enterprise`, `plugin-licence`): `plugin-signer sign
  --build-version "$(FULLVERSION)" --private-key <key> <binary>...` signs each binary in place, the
  build version inside the signed data. No `.sig` is written; `--sig-dir` is accepted and ignored so
  older scripts run. `replication-manager plugin-sign` does the same (its own version).
- `make plugin-push` publishes signed binaries only (and the enterprise manifests), in the
  **embedded-signature directories**: `plugins/<os-arch>/<line>/embedded/wire-v<N>/` (release, with
  the `replication-manager-<version>` symlink) and `plugins/<os-arch>/<line>/embedded/nightly/wire-v<N>/`
  (nightly). 3.1 publishes under `3.1/embedded/`. `<N>` is the **set wire**,
  `pluginsig.PluginSetWireVersion` (Makefile `PLUGIN_SET_WIRE`): one number for the whole set, raised
  by one whenever the wire of any family goes up (log, replication, archive, snapshot, orchestrator,
  assistant), never a second set name beside it (`TestPluginSetWireFollowsFamilyWires` fails when a
  family wire moves alone). The releases of one set wire share a set, replaced at each publish, and an
  instance refuses a plugin of another family wire, so the releases of the older set wire keep their
  set and their release symlinks. Set wire 4 = log wire 4 with orchestrator wire 1; set wire 5 (from
  the 4.0 nightly `v4.0.3-477`) = orchestrator wire 2. Two nightly sets then exist under a line: the
  back office delivers each nightly the set of its own wire, from the line's `embeddedWires` entries
  of the signer's `release-lines.json` (`wire`, `since` = the first nightly build of that wire,
  `nightly` = its directory; the last entry whose `since` the build's version reaches), updated in the
  same change as the bump. A release resolves through its own symlink, as before.
- Snapshot plugins (`snapshotplugin-*`) have no public build in this repository: the enterprise
  ones are built and signed by `plugins-enterprise`, like every enterprise plugin.
- The licence builder takes a plugin whose signature is embedded without a `.sig`, and still
  carries a detached `.sig` for a binary built before (transition).

## Transition: never an embedded set to an older build

Every replication-manager build before the embedded signature (3.1.54 and older, 4.0.2 and older,
the 4.0 nightlies before `49b95d29e`) verifies a delivered plugin only against the `.sig` its own
release shipped: it refuses every plugin of an embedded set, the free ones too. So:

- **Publish side:** an embedded set is never published into a directory an older instance resolves
  to (`<line>/[nightly/]wire-v<N>/`, `wire-v<N>/`, `releases/<version>/`, and the release symlinks
  pointing there): it goes to `<line>/embedded/...` only (Makefile `PLUGIN_SIGNATURE_DIR`). Older
  releases keep their own sets, untouched.
- **Back office side** (dbaas-portal `scripts/inject_plugins.sh`): an instance is resolved to an
  embedded set only when its build reads it: it reports `repmgrPluginSignature` (`pluginsig.Scheme`,
  `embedded-v1`) in its cluster state, or its version is at least the line's `embeddedSince` in the
  signer's `release-lines.json` (the builds between the first embedded build and the one that reports
  the field: `v4.0.2-25` for 4.0). A release resolves through its own symlink (an embedded release's
  symlink points at its embedded directory); an embedded-aware nightly to the set of its own set
  wire (the line's `embeddedWires` in release-lines.json, above), else the line's `embedded` nightly
  directory, else the one `wire-v*` directory under `<line>/embedded/nightly/`. Every other instance keeps resolving as before.
- A release before the embedded signature keeps receiving the set of its own build: the release
  symlink of the older releases that pointed at a shared `wire-v<N>/` directory overwritten by a later
  release had to be repointed to a restored set (`releases/v3.1.40`, `releases/v3.1.43`); the 3.1.44 to
  3.1.54 and 4.0.1/4.0.2 symlinks still point at shared directories that no embedded build writes
  any more.

## Build version and minimum per family

The signed meta carries the plugin's build version. `pluginsig.MinBuildVersion` is the oldest build
this replication-manager runs per family (log, replication, archive, snapshot): a plugin older, or one
without a version while a minimum is set, is refused (`ErrTooOld`, WARN0206 with the reason). Every
minimum is empty today (every build accepted); one is raised only when a fix in a plugin must not be
undone by an older build still delivered somewhere. Versions compare as `X.Y.Z`, then the commit count
of a nightly (`v4.0.2-30-g…` is after `v4.0.2-25-g…`, before `v4.0.3`; an `-rc1` compares equal to its
release). A plugin accepted through a detached `.sig` (built before the embedded signature) carries no
version: it is refused as soon as its family has a minimum. Raising a minimum refuses every older signed
plugin of the family, and every unversioned one.

## Commercial plugins and the licence

The signature proves origin; the licence grants the right to run (T34). A commercial plugin (tier
`enterprise`: archive, snapshot and replication plugins) starts only when the instance holds a licence
of its own identity: a paid licence valid or expired, or a test licence still running
(`config.CommercialPluginsLicensed`). See `doc/implementation/cloud18/OFFLINE_LICENSE.md`.

## Air-gapped seats: the detached .sig of a licence package

A seat package (licence builder) carries the plugins of its release and their detached `.sig`. Before 3.1.55 /
4.0.3, license-pull wrote those `.sig` into `ShareDir/plugins`, files a package upgrade replaces: after the
upgrade every seat plugin built before the embedded signature was refused (measured: 32 of 40 refused on a
seat upgraded 3.1.54 -> 3.1.55). Now:
- license-pull writes them to `<datadir>/licence-sigs` (`server/server_license_pull.go`), and every plugin
  check also reads a detached `.sig` there (`pluginsig.SetLicenceSigDirs`, set at start and at each pull);
- the package's pre-install script (`scripts/pre_install.sh`, deb and rpm) copies the `.sig` found in
  `/usr/share/replication-manager/plugins` to `/var/lib/replication-manager/licence-sigs` before the previous
  package's files are removed, so a seat upgraded from an earlier release loads with no new license-pull;
- the licence builder adds a detached `.sig` over the embedded-signed binary (the key of `make plugin-keys`),
  so a seat built now loads on a release before the embedded signature too.
