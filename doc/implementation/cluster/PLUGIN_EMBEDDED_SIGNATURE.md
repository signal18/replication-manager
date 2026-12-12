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

- **meta JSON**: `{"name":"<binary name>","family":"log|replication|archive|snapshot","wire":<N>}`,
  at most 4096 bytes.
- **signature**: Ed25519 with the official plugin key over
  `"replication-manager-plugin-signature\0" || format (uint32 BE) || meta JSON || SHA-512(binary)`.
  The digest is computed while the file is streamed: a verification holds the trailer and the
  digest in memory, never the binary (a plugin can be tens of MB, verified at each reload).
  The domain prefix keeps a plugin signature apart from anything else the same key signs (the
  licence). The meta is inside the signed message, so the name, family and wire cannot be
  changed, and the signature cannot be moved to another plugin or another binary.
- Signing again a signed binary signs its unsigned bytes: the same key gives the same bytes
  (Ed25519 is deterministic), so a reproducible plugin build stays reproducible once signed.

Code: `cluster/pluginsig` (`Sign`, `SignFile`, `Split`, `Verify`, `VerifyFile`, `FamilyOf`).

## Families and wire versions

The family comes from the binary name; the wire version is the one this checkout speaks:

| prefix | family | wire constant |
|---|---|---|
| `plugin-` | log | `cluster/logplugin/plugins/wire.WireVersion` |
| `replplugin-`, `repl-` | replication | `cluster/replplugin/wire.WireVersion` |
| `archiveplugin-` | archive | `cluster/archiveplugin/wire.WireVersion` |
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
  --private-key <key> <binary>...` signs each binary in place. No `.sig` is written;
  `--sig-dir` is accepted and ignored so older scripts run. `replication-manager plugin-sign`
  does the same.
- `make plugin-push` publishes signed binaries only (and the enterprise manifests).
- Snapshot plugins (`snapshotplugin-*`) have no public build in this repository: the enterprise
  ones are built and signed by `plugins-enterprise`, like every enterprise plugin.
- The back office copies the published directory as it is: no change.
- The licence builder takes a plugin whose signature is embedded without a `.sig`, and still
  carries a detached `.sig` for a binary built before (transition).

## Anti-downgrade

Not built. The detached-`.sig` design refused an older official build delivered through the
pull (only the release's own `.sig` matched); the embedded signature accepts it, by design. Any official plugin of the same wire is ours, so an older official plugin passes
the check. A downgrade only matters if someone who can write the pull repository or the plugin
directory replays an older official build with a known bug. If wanted: add the build version to
the signed meta, and refuse a plugin older than a minimum per family that replication-manager
carries (raised when a plugin fix must not be undone). Decision pending.
