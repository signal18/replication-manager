# Offline License — Cloud18 plan for air-gapped / PCI instances

*repman-side (this public repo). The signing/generation pipeline is back-office
and documented in the private BO repo — never here (T15).*

## Problem
Some instances (PCI, air-gapped) run with **no internet**, so they cannot reach
the CRM to learn their Cloud18 **subscription plan**, and plan-gated features stay
disabled. The online path is `server.syncSubscriptionPlanFromCRM()`.

## Design
A **signed offline license file** is the offline courier of the same plan the CRM
would return. The client obtains a per-identity license artifact through their
Signal18 GitLab account (from a machine that has internet) and drops it on the
offline instance; repman verifies it **offline** and loads the plan into memory.

### Trust
- **Ed25519**, reusing the **existing plugin-signing keypair**. repman verifies
  with the already-embedded public key (`plugin-signing-public-key` /
  `Conf.PluginSigningPublicKey`) — the same key that verifies plugins. No new key
  material in repman.
- Only the **public key** is embedded in repman (the verifier). The `license.json`
  and its detached `license.sig` are **delivered/downloaded**, never embedded —
  they are per-client, generated after the binary is built, so they cannot be
  baked in. (Contrast plugins, whose binary + `.sig` are static and ship embedded
  together.)

### Identity binding
The signed payload carries `domain / sub-domain / sub-domain-zone`. repman accepts
a license **only** if that identity matches this instance's own `cloud18-domain` /
`cloud18-sub-domain` / `cloud18-sub-domain-zone`. A license copied to another
instance is rejected.

### No expiry — revocation = key rotation
No expiry field: a license is valid as long as the embedded public key verifies it.
To revoke/refresh, rotate the signing key — a new release embeds a new public key,
invalidating every license signed with the old one. Nothing time-based to drift on
an air-gapped box.

### Soft enforcement
Missing file / bad signature / identity mismatch / wrong (rotated) key ⇒ the plan
falls back to its default (`free`), plan-gated features are unavailable, and a
`GWARN015@license` WARN state is raised. **Monitoring is never blocked** — the plan
is self-declared/soft; the license is a cryptographically-vouched courier, not a
DRM lock.

## Config (TOML)
Single switch — no redundant boolean:
- `cloud18-license-file` — path to `license.json`. **Empty (default) = normal
  online CRM path.** When set, the instance sources its plan from this file and
  does **not** call the CRM.
- Verification key: reuses `plugin-signing-public-key`.

## `license.json` shape
```json
{
  "domain": "client",
  "subDomain": "site",
  "subDomainZone": "fr-1",
  "plan": "partner",
  "issuedAt": "2026-08-19T00:00:00Z",
  "nonce": "<random>"
}
```
`license.sig` = raw Ed25519 signature over the exact bytes of `license.json`,
alongside it (also accepts `license.json.sig`).

## Code
- `server/license.go` — `OfflineLicense` + `loadOfflineLicensePlan()` (read →
  verify Ed25519 → identity check → `persistInstanceSubscriptionPlan()`).
- `server/server.go` — post-config-load: `cloud18-license-file` set ⇒
  `loadOfflineLicensePlan()`, else `syncSubscriptionPlanFromCRM()`.
- `config/error.go` — `GWARN015` license-invalid state template.

## Follow-ups
- GUI surface showing license status (loaded / valid / identity / plan) so an
  operator can see why plan-gated features are (un)available (T6).
- Continuous re-evaluation of the WARN state across ticks (stamped once at startup
  load today).
- **BO side (private repo):** generate + sign + publish the per-client license.

## The licence decides whether a commercial plugin starts (T34, 4.0.3 / 3.1.55)

- **Read by itself at each pull.** repman reads `license.json` + `license.sig` from the root of its
  `-pull` repository at start and after every pull (git pull, license-pull), with no setting
  (`server/license.go` `readInstanceLicence`); `cloud18-license-file` stays an override (and then the
  licence is also the courier of the plan, as before). The signature (the plugin key), the identity
  (domain, sub-domain, zone) and the end (`expiresAt`) are verified. A missing file changes nothing; a
  refused one (another identity: a copied licence, a bad signature) opens GWARN015 and never takes back
  a licence held before.
- **The licence plugin** (`plugin-licence`, an air-gapped seat) is a paid licence when it is installed
  (signature verified by the pull). `plugin-licence identity` prints its URI and end; one of another
  identity is not held; one built before that mode is held as the instance's own.
- **The rule** (`config.CommercialPluginsLicensed`): a commercial plugin (tier `enterprise`: archive,
  replication plugins; on 3.1 also the built-in `enterprise-*` log plugins, skipped by `RunLogPlugins` (`logplugin.IsCommercialBuiltin`) and named in GWARN031 only on an instance that declares a support or partner plan) starts with a paid
  licence of the instance (kind `support`, or none for a licence signed before kinds), valid or expired
  (paid is kept for life), or a test licence (kind `test`) still running. No licence, a licence of
  another identity, an ended test licence: it is not started, nothing is deleted, and GWARN031 names the
  plugins and the reason while one is installed. Free plugins never depend on a licence.
- **Nothing else is cut by a licence.** The end of a licence no longer turns arbitration off nor pauses a
  standby monitor (arbitration once unlocked stays unlocked on its release line,
  `HEARTBEAT_AND_ARBITRATION.md`); the plan is never overwritten by a licence of a registered instance.
- **Reading details.** A file is verified once per content and identity; a refused file is verified again
  at every read (a refusal can depend on the moment: no identity yet before the registration, a key
  unreadable), and a registration made after the first read is taken at the next one. A later file
  replaces the licence held only when it grants at least as much (paid before test, then the later end).
  The licence plugin is held only for the instance's own identity; one built before its `identity` mode
  (recognised by its answer: "decode error", exit 1) is held as the instance's own; any other failure
  holds nothing and is asked again. The licences are read from disk at each start: a failed first clone of
  the `-pull` keeps the commercial plugins stopped until the first pull. A test licence's end is read
  against the instance's clock (soft enforcement).
- **A licence that ends stops what it let run, by itself.** The verdict (`config.CommercialPluginsLicensed`)
  is evaluated again at each change of the licences held (each licence read, at every pull) and otherwise at
  most once per `LicenceCheckInterval` (a minute), never at every tick; every gate reads the last verdict.
  When it turns negative (a test licence ended, no licence): a running commercial replication plugin is
  stopped by the supervisor at its next pass (`CheckReplicationPlugins`), ERR00132 naming the plugin, the
  cluster, the reason and that its link, state and position are kept (T27: nothing deleted, no channel
  touched); archive and snapshot operations of a commercial plugin are refused when they start; on 3.1 the
  built-in `enterprise-*` log plugins are skipped. When a licence lets them again they start again by
  themselves, no restart. A paid licence, valid or expired, never stops anything; free plugins, monitoring,
  failover and arbitration are never touched.
