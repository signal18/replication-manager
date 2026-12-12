# Licence: the signed licence file, its end, the licence states

*repman side (this public repo). The signing and the delivery are back-office side and documented in
the private repositories, never here (T15).*

## What the licence is

The licence is the signed proof of the plan an instance is entitled to. It travels in two forms:

| Form | Delivered | Carries |
|---|---|---|
| **Licence file** `license.json` + `license.sig` | at the root of the instance's `-pull` repository (a git pull), in an air-gapped seat's package (`license-pull`), or a file named by `cloud18-license-file` | identity `domain/subDomain/subDomainZone`, `plan`, `kind` (`test`, `support`), `expiresAt` (last valid instant, RFC 3339; absent: no end), `issuedAt`, `nonce` |
| **Licence plugin** `plugin-licence` | in an air-gapped seat's package (`license-pull`) | its URI and end, set when it is built (`LICENCE_URI`, `LICENCE_EXPIRY`) |

Both are signed with the Signal18 plugin key and verified with the public key the release embeds
(`plugin-signing-public-key`): neither the plan nor the end can be changed by the client.

## Reading the licence file (#2525)

`server/license.go` `readLicenceFile()` runs at start and at the end of every pull
(`applyPullDir`: the git pull of the `-pull` repository and `license-pull` share it). No setting is
needed: the file is `<datadir>/.pull/license.json`, or `cloud18-license-file` when set (the override).

1. Read the file and its detached signature (`license.sig`, or `license.json.sig`).
2. The same bytes as the last file read, accepted or refused: nothing to do (no verification and no
   log line at every pull).
3. Verify the Ed25519 signature, the identity against the instance's `cloud18-domain`,
   `cloud18-sub-domain`, `cloud18-sub-domain-zone`, the plan (required) and `expiresAt`.
4. Accepted: it becomes the licence the instance holds. Refused: `GWARN015` stays open (every tick)
   until a file is accepted, and **the licence held before stays**. A file that disappears (a failed
   fetch, a free plan) changes nothing either: a licence once granted is never taken back by repman.

### The plan

- A valid licence of an enterprise plan (`support`, `support-services`, `partner`) grants the paid
  features: `Config.IsEnterprisePlan()` (arbitration, enterprise plugins) is true on the licence's
  plan, with or without a Cloud18 account (an air-gapped seat has none). A `developer` licence grants
  `EnterprisePluginsPlan()`.
- A registered instance **declares** its plan (`cloud18-subscription-plan` is the request the back
  office answers, #2159): the licence never overwrites it.
- An instance that declares no plan (not registered, or the `cloud18-license-file` offline mode) takes
  the licence's plan as its plan, persisted as before.
- The licence held is carried to the instance's and every cluster's configuration as runtime fields,
  never keys, never saved: `LicencePlan`, `LicenceKind`, `LicenceExpiresAt`, `LicenceState`,
  `LicenceExpired` (JSON `licencePlan`...). The GUI shows them in **Cloud18 → Licence**.

## One evaluation of the end, both forms

`utils/licence` (standard library only, the licence plugin binary links it):

| State | When | Effect |
|---|---|---|
| none | valid, or no end | normal |
| `WARN0315` | within 30 days of the end | warning: renew |
| `WARN0316` | ended, within the **2-month** renewal grace | warning, **full function** |
| `ERR00122` | the grace has elapsed (or the licence plugin's end cannot be read) | arbitration off, the standby monitor paused |

The grace is a constant in the signed code, never a setting. Each text names the licence, its dates
and what to do. A licence of the free plan opens no state (it grants nothing to lose).

## The licence states

- **Level and domain (T3):** the licence is the instance's, so its states are instance states
  (`repman.StateMachine`, keys `WARN0315@licence`, `WARN0316@licence`, `ERR00122@licence`, catalogue
  `config.GlobalError`), never a state per server in a cluster's HA state machine.
- `ProduceLicenceState()` runs every tick and evaluates the **best licence held** against the clock:
  the licence file, and the verdict each cluster keeps of the licence plugin it runs
  (`Cluster.LicencePluginVerdict`, set from the plugin's findings in `RunLogPlugins`). The best wins:
  a renewed licence clears the states of an older one still on disk (nothing is ever deleted).
- The states follow the date with no pull. A new licence clears them at the next tick, **no
  restart**. A new licence plugin installed by a pull resets the clusters' plugin verdicts
  (`checkLicencePluginChanged`), so even a standby monitor whose cluster ticks are paused (it never
  runs the new plugin) is released.
- `ERR00122` sets `Cluster.LicenseExpired` on every cluster: the active monitor treats arbitration as
  off (`isActiveArbitration`), the standby monitor's cluster tick is paused (`cluster.Run`). **The
  databases, their monitoring and their failover are never affected (F2).**

## Open point: the paid features after the grace

Whether, after the grace (`ERR00122`), the paid features also stop being **used** (never deleted) is
Stéphane's decision. It is implemented apart, behind `config.LicenceExpiredStopsPaidFeatures`
(`config/archive.go`), **`false` = today's behaviour** (arbitration off and the standby paused only).
Set to `true`, `Config.LicencePaidFeaturesStopped()` makes `EnterprisePluginsPlan()` false (no
enterprise archive, snapshot or replication plugin is started; one already running is not killed)
and the built-in `enterprise-*` log plugins are not run. A renewed licence resumes them at the next
tick.

## Code

- `utils/licence/licence.go`: `Evaluate`, `ParseEnd`, `SeatEnd`, `Unusable`, the keys and the grace.
- `server/license.go`: `OfflineLicense`, `readLicenceFile`, `verifyLicenceFile`,
  `ProduceLicenceState`, `checkLicencePluginChanged`, `applyLicenceToConfigs`.
- `server/server_git.go` `applyPullDir`: reads the licence after each pull.
- `cluster/cluster_license.go`: `SetLicenseExpired`, the licence plugin's verdict.
- `cluster/srv_log_plugins.go`: the licence plugin's findings become the cluster's verdict.
- `cluster/logplugin/plugins/plugin-licence/main.go`: the plugin, on `utils/licence`.
- `config/config.go` `IsEnterprisePlan`, `SetLicenceHeld`; `config/archive.go`
  `EnterprisePluginsPlan`, `LicenceExpiredStopsPaidFeatures`; `config/error.go` `GWARN015`, the
  three licence states.

## Tests

- `utils/licence/licence_test.go`: dates and boundaries of the three states, the formats of the end.
- `server/license_test.go`: the file read with no setting, the declared plan kept, the three states
  at their dates, `LicenseExpired`, a foreign or forged licence refused while the held one stays, a
  renewed licence clearing every state, an unregistered instance taking the plan.
- `cluster/cluster_license_test.go`, `cluster/logplugin/plugins/plugin-licence/main_test.go`.
- T13: on a dev instance with a test signing key (`plugin-signer keygen` / `sign`, never the official
  key), the licence file applied, near its end, ended, after the grace with a failover, renewed.
