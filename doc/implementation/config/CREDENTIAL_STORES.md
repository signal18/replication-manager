# Credential stores: one interface for config, local store and Vault

Status (2026-11-14): the user's password rotation (the ban of a compromised user) and the two
levels of secrets are implemented in #2383 (PR #2376, not merged): see "A user's password
rotation" and "Two levels, every store the same" below, which list where each piece lives.
Not built yet: the move of a renamed cluster's secrets. User documentation: docs.signal18.io,
Security, "Password rotation and credential stores".

Earlier status: step 1 (`secret_kv-config`, the chain) implemented in `plugins/kvstore`; versioned
stores (#2227) designed and closed 2026-10-28: rules 1-12, 15, 16 implemented with the API,
the GUI and the Cloud18 vault offer; rule 14 (the vault's policies) and the offer's catalogue
file are the back-office's, to do; rule 13 is out of #2227 (branch
`feat/vault-secrets-copy-2227`, not merged):
see "Implementation" below. Issues: #2017 (cause), #2041 (local store wins at start), #2057
(Vault settings and setter), #2227 (versioned stores). Related laws: T2 (one way to do a
thing), T25 (tracked files written only by the save callback).

## Why

**#2017.** A credential set at runtime is reverted by the next database or proxy tag
added or dropped, then saved, then loaded at the next restart (preprod belair-mcs:
ErrorAuth after the restart). Reproduced on develop by
`TestTagChangeKeepsRuntimeCredentials` (branch `fix/2017-tag-reverts-credentials`).

**The cause is not the tag functions.** Rereading the config must be safe from anywhere,
at any time. The cause is the writers:

- every setter (API settings, global settings, register, rotation, event replay, secret
  store restore: about 40 `Conf.Secrets.Set` calls) writes the new value into
  `Conf.Secrets`, the in-memory copy, and never into its source;
- `DecryptSecretsFromConfig` rebuilds `Conf.Secrets` from `DynamicFlagMap`, then
  `ImmuableFlagMap`, then `DefaultFlagMap`. `DynamicFlagMap` is filled only at load, by
  `inject.toml` and by the peer event replay;
- so any reread (`SetClusterCredentialsFromConfig`, called by the four tag functions and at
  init) brings back the value loaded at start, and the next save writes it.

Today the place a credential lives is spread over the config maps, the secret version
store and Vault, with a different code path for each, and nothing guarantees they agree.
This design puts them behind one interface, with one read rule and one write rule.

## The interface

```go
// A place a credential lives. Repman reads and writes credentials only through it.
type CredentialStore interface {
    Name() string                                    // the credential's source, shown in the GUI
    Get(key string) (value string, ok bool, err error)
    Set(key, value string) error                     // a new current value (a new version if versioned)
    CanSet(key string) error                         // nil, or why not (shown in the GUI)
    Versioned() bool                                 // keeps history: a rotation can be undone
    Generates() bool                                 // makes its own passwords (Vault database engine)
}
```

| Implementation | Plugin | Holds | Set | Versioned | Generates |
|---|---|---|---|---|---|
| `PinnedConfig` (`config.toml`, `cluster.d`: today `ImmuableFlagMap`) | `secret_kv-config`, internal | the pinned value, or a Vault path | refused: repman never writes it | no | no |
| `DynamicConfig` (`<cluster>.toml`, written by `SaveCallBack`: today `DynamicFlagMap`) | `secret_kv-config`, internal | the encrypted value, or a Vault path | yes, when `monitoring-save-config` is on | no | no |
| `LocalSecretStore` (today `SecretVersionStore`) | `secret_kv-localstore`, external | encrypted versions | yes, with an encryption key and `monitoring-secret-versioning` on | **yes** | no |
| `VaultKV` (`VaultConfigStoreV2`) | `secret_kv-vault`, **free** | the value at a path | `Patch` at the path, as the rotation already does | **yes** (Vault versions) | no |
| `VaultDbEngine` (`VaultDbEngine`) | `secret_kv-vault`, **free** | nothing repman sets | refused | yes | **yes** (`rotate-role`) |

## Versioned stores: every secret in every active store (#2227)

Design closed 2026-10-28. It replaces the single store of "the four chains" below for the
choice of where a credential lives; the interface, the chain's one write point and the
cache stay.

### The stores

Two plugins:

| Plugin | What it is | Versions |
|---|---|---|
| `secret_kv-config` | built in, always there: the config (the seed) plus the local versioned file `cluster.d/<cluster>_secret_store.json` | when `monitoring-secret-versioning` is on, bounded by `monitoring-secret-versioning-keep-last` |
| `secret_kv-vault` | n entries `[[<cluster>.secret-kv]]`, each on or off: address, mount, auth (`approle`, `jwt` with the instance's Cloud18 identity), mode (`config_store_v2`, `database_engine`) | always (KV v2); repman sets `max-versions` to the same keep-last |

The local versioned file is part of `secret_kv-config`: the separate `secret_kv-localstore`
plugin of the sections below is not built, and the enterprise tiers there are left aside for now.

The vault entries follow the same model as archives and S3 providers (`config/plugin_entry.go`): name, plugin,
settings (secrets encrypted, F9), on/off, forms drawn from the manifest.

### The rules

1. **The config keeps the starting value while a store keeps versions**: the first value,
   known at provisioning or typed by an operator (`root:pass1`). With an active store keeping
   versions, a rotation or a change never writes the config: the current value and its
   versions live only in the active stores. **When no active store keeps versions**
   (versioning off, no vault entry), **the config is the store** (#2269): a change or a
   rotation writes the current value, encrypted, in the dynamic config (`<cluster>.toml`),
   which the save callback writes and the config push carries like any setting (the DR and
   the peers get it from git); the version store keeps the current and the previous value in
   memory only (`configKeeps`, 2), and `Conf.Secrets.OldValue` the previous one, until the
   next change. It needs the encryption key (`ErrNoEncryptionKeyConfig`, F9) and
   `monitoring-save-config` on (else a change would be lost at restart: refused, as before).
   Turning versioning off hands the current version to the config at the next save
   (`keepCurrentCredentialInConfig`, called by `SaveCallBack`), so a restart without the
   file reads it. `monitoring-secret-versioning` is on by default. A version is kept
   encrypted only (F9: the file is in the config push): with versioning on and no encryption
   key, the version store refuses a change (`ErrNoEncryptionKey`, before any write) and adds
   no version from a config file or a vault read, never a cleartext value; the GUI shows the
   refusal on each credential. Versioning off, the file is not written and a vault entry
   keeps its values server side: no key is needed. Provisioning, a reprovision and the regtests
   read the current version, never the starting value; the GUI shows it as the initial
   value.
1b. **Every reload restores the last value**: a restart, a config reload, a tag change, a
   peer replay, `SetClusterCredentialsFromConfig` all go through `chain.Refresh()`, which
   applies the newest version of the active stores; the config's starting value only when
   no store holds one (before the first change). This is what keeps #2017 fixed.
   At a cluster's start only, before monitoring begins, a secret the local file does not
   version (versioning off, or no version yet) is read once from the enabled vault entries
   (`Cluster.ReadVaultsAtStart`: a database engine first, else the newest version), bounded
   by `secret-kv-start-timeout` (3 s): the value becomes the current one with its own time,
   no new version. Past the timeout or on a failure the cluster starts on what it has, the
   entry is behind (WARN0271) and the full pass catches up. Never on the monitor tick.
2. **Every write is a version in every active store.** The version is made in memory at the
   write, with its time and writing instance; the file is written only by the cluster's save
   callback after `cluster.Save()` (T25) and is in the config git push (encrypted values
   only, F9; versions change only at rotations and changes, T17). Each vault through a bounded queue (T18: the latest value per key wins, a hard cap,
   drops counted) and a worker with a timeout per write, after the chain's lock: it never
   blocks the write, a provisioning or the monitor (F2). Only the active monitor writes.
3. **Read**: the newest version wins across the stores (timestamp and writing instance,
   the event log's LWW rule); the seed last. A store behind the others is a tracked state
   (WARN0271, security domain, per entry) and gets the winning version at the next pass.
4. **Full pass**: when a store is turned on, at start, and after queue drops (WARN0272).
   It runs in the worker, reads each store's current version and writes only when it
   differs: no version churn, no blocking read at load (the one exception is the bounded
   read at start of rule 1b).
5. **Paths are computed by repman, never typed**:
   ```
   <mount>/<path-prefix>/<cluster>/
       databases/<server name>/<key>
       proxies/<proxy name>/<key>
       apps/<app name>/<key>
       archives/<archive name>/<key>
   ```
   `path-prefix` is a setting of the vault entry, empty by default (then
   `<mount>/<cluster>/...`): the client lays its own Vault out with it; on Cloud18 the
   marketplace entry fills it with `<domain>/<subdomain>`. An active monitor and its standby
   share the entry, so they write the same folder. A secret the whole cluster shares (the database credential) is
   written under every server that uses it. Each key keeps the setting's name.
6. **What is a secret of the cluster**: the chain's credentials, the proxy passwords, the
   app secrets (generated password, secret variables, database user), the archive secrets.
   Instance secrets (git token, OAuth secret, the vault logins) stay instance-local and are
   never copied. *Replaced 2026-11-11: see "Two levels, every store the same".*
7. *(The orchestrator becomes a store too, 2026-11-11: see "Two levels, every store the
   same". The `env` delivery below is unchanged.)*
   **Orchestrator objects are consumers, not stores**: the OpenSVC `sec` object and the
   Kubernetes Secret get the current version at provisioning and after each rotation, as
   today. Their writers report the values they set (`CopySecret`); nothing reads them back.
   The rotation writes `MYSQL_ROOT_PASSWORD` in the OpenSVC `env` secret through the v2 or
   v3 API the agent speaks (`CreateSecretKeyValue`). A failed write is WARN0275 (security):
   the active monitor writes the current password again every `secret-kv-retry-interval`,
   in the background, and the state closes once it is written (#2255). Each write is
   numbered: a write overlapped by a later one (a rotation during a retry) leaves the state
   open, since the agent may have kept the older value, and the retry writes the current
   one. The state lives in memory: after each start (a restart, a failover to this monitor)
   the active monitor reads the secret on a v3 agent, every `secret-kv-retry-interval` until
   the agent answers, and opens WARN0275 when it differs from the current password. A
   missing secret raises nothing (a cluster monitored, not provisioned, on OpenSVC has none); a v2 agent has no read of a key, so
   on v2 a state open at a restart is lost until the next rotation.
8. **`database_engine`** is a vault store that generates: a rotation asks Vault
   (`rotate-role`); the value it returns is written as a new version to the other active
   stores; it is read from the engine first.
9. **Rotation** is allowed with a store keeping versions or with the config as the store
   (rule 1, #2269). A value set in a config file or on the command line (immutable,
   `ImmuableFlagMap`) is a starting value like the others: with a store keeping versions it
   is rotated and changed as versions, the newest version wins over it at a restart. When an
   operator edits it in the file, that edit is the current version at the next start: the
   local file keeps the value last seen in the config file (a version marked
   `from_config_file`, never pruned away) to tell the edit. With vault entries only
   (versioning off) nothing keeps that value and an edit is not told: the newest version in
   the vaults wins. **With no store keeping versions, an immutable credential is the one
   refusal** (`VersionStore.CanSet`, a held refusal): repman never writes the file and the
   config cannot hold a version over it. The other refusals of
   `canRotatePasswordsOutsideVault` are the means to keep the new value (the encryption key,
   `monitoring-save-config`); the conditions of the moment (a database down, replication
   stopped) refuse that run only.
10. **Turning a store off** stops its versions and leaves what it holds. Repman never
    deletes a secret; a removed object's secrets stay, a renamed one writes under its new
    name.
11. **Peers (active and standby)**: the file travels in the config git like
    `<cluster>.toml`; the peer reads it from there, so both see the same history. Vaults
    are shared and need nothing more.
12. **Migration, with the release (no toggle)**: the `vault-*` keys become the entry
    `vault-default`, `database_engine` included. A config value that is a Vault path is
    read once at load as the seed and written through the chain. A path pinned in a file
    is read at each start, as today, and a config state asks the operator to remove the
    pin. `SetSecretsToVault` (the old flat copy) is removed.
13. **repman's key**: OUT of #2227, a separate key-rotation issue: repman has no path that
    changes its encryption key today (it is read at start; `keygen --overwrite` replaces the
    file offline and re-encrypts nothing). The vaults encrypt their own data.
14. **Access**: an instance's vault policy writes its own clusters' spaces only; people
    read through the space policies (on the Cloud18 vault: the sponsor, the owner, the
    administrators).
15. **Never a value in a log** (F10); the log line names the store, path and key.
16. **Accepted race**: an API change made while a newer remote value is being applied may
    skip its vault writes; the next full pass repairs it.
17. **A credential is user:password, checked at the settings API** (`checkCredentialSetting`,
    `server/api_cluster.go`), before the chain is asked. Each key is decoded the way the GUI
    sends it (`SetCredentialsModal`): in clear for `db-servers-credential`,
    `replication-credential` and the three proxy credentials; base64 for
    `backup-verification-credential` and the two Cloud18 user credentials. Anything else, a user
    or a password missing, or a value in the other encoding, is refused with 400
    (`ErrInvalidCredentialFormat`); the refusal names the key and the expected format, never the
    value. An empty value clears the verification and the Cloud18 sponsor credentials only.
    Before this check, a base64 value sent for `db-servers-credential` was stored as is: no
    colon, so the whole value became the user and the password was empty. The next provision
    seeded an empty root password, and the database echoed that "user" in its access denied.
18. **Logs and states name the credential, not its user.** A database's access denied
    (`'user'@'host'`) and a replication IO error (`'user@host:port'`) quote the user of the
    credential: the monitoring states (WARN0171, ERR00004), the privilege checks (ERR00005,
    ERR00015), the replication IO error (WARN0269, the failover's IO thread check) and the
    ProxySQL user conflict (WARN0233) show `<db-servers-credential user>` or
    `<replication-credential user>` instead (`cluster/credential_log.go`). The user of a
    credential set in a config file without its colon is the whole value; it never reaches a
    log. The Credentials settings page still shows each user.
    - **Best effort:** an exact replace of those two quoted forms in the messages listed. A
      user containing `'` or `@` may also replace an unrelated quoted text (harmless). Other
      paths that print a raw connection error (proxy, backup, verification connections) are
      not covered yet.
    - **Not checked:** a value read from a config file or a vault. Only the API checks the
      format. A start-time state for a stored value without its colon is a follow-up.
    - **Empty password:** `user:` is refused through the API for every credential key,
      including the proxy credentials (a behaviour change: an empty password could be set
      before). A proxy whose admin password is empty keeps it from its config file.

### Regtest (T13)

MariaDB and MySQL in Docker: provision with `pass1`; rotate (`pass2`); reload the config;
add then drop a tag; restart repman. After each step: every server monitored with no auth
error, logged in with `pass2`; the config still holds `pass1`; the file holds both
versions. Variant with a Vault container and a vault entry on: the same, and the vault
holds `pass2` at `databases/<server>/db-servers-credential`.

Implemented as `testCredentialVersionsRotation` (in the default list, MariaDB and MySQL,
`monitoring-secret-versioning` on) and `testCredentialVersionsRotationVault` (run by name on
a cluster whose config enables a `[[<cluster>.secret-kv]]` on a Vault or OpenBao dev
container) in `regtest/test_credential_versions_rotation.go`. A repman restart is simulated
in-process as `testCredentialPersistTagReload` does: the config the server builds from the
files on disk, and the chain a start builds over it with the local file
(`Cluster.ChainAtStart`). A credential set in a config file is rotated as well (rule 9).

`testCredentialPersistTagReload` also checks rule 17 and the T16 credential exception through
the API. A verification credential without user:password is refused with 400, its value
unchanged; that key reaches no monitored server, so a wrongly accepted value never reaches a
database. A database or replication credential pinned in a config file is sent in clear, as the
GUI sends it, only when no store keeps versions, and must be refused with 409. With a store
keeping versions, it is settable as a version (rule 9) and the test sends nothing.

The app secret versions (#2306) are covered by `testAppSecretVersions` (in the default list,
`monitoring-secret-versioning` on) and `testAppSecretVersionsVault` (run by name on a cluster
whose config enables a KV `[[<cluster>.secret-kv]]`), in `regtest/test_app_secret_versions.go`.
Through repman's API, a monitor-only app (no plan reservation, so the test runs on any cluster)
gets a secret variable, a per-agent value of it, a new value, then the variable and the app are
dropped; after each save the local file holds one more version per changed secret under
`apps/<app>/<key>`, stored as one ciphertext, an unchanged value adds none, a dropped variable
or app keeps its versions, and with a vault entry each value is read back from
`apps/<app>/<key>` (`Cluster.SecretKvReadObject`). Versions persist across runs (rule 10): the
test counts from what the file holds when it starts.

### Implementation (#2227)

| Piece | Where |
|---|---|
| entry list, manifests, migration of `vault-*` (database engine included) into `vault-default`, the flat Vault fields reset | `config/secret_kv.go` (`MigrateSecretKvs`, `SyncSecretKvFromConfig`) |
| helpers shared with archives and S3 providers | `config/plugin_entry.go` |
| the versions in memory (head of the cluster's chain: the config keeps the starting value; a change refused when no store keeps versions), the file's version format (`written_by` added) | `plugins/kvstore/versions.go` (`VersionStore`), `cluster/secret_version_store.go` |
| the file written by the save callback only, staged in the config push | `Cluster.ReconcileSecretVersionStore` (called by `SaveCallBack`), `config/manager` `ClusterStagedJSONFiles` |
| the one Vault code: approle/jwt sign-in, KV v2 versions (`written-at`, `written-by` fields, `max-versions` at a secret's first write), database engine (`rotate-role`, `static-creds`) | `plugins/kvstore/vault/vault.go` (`VaultKV`) |
| bounded queue (latest version per secret, drops counted), `Version.Newer` (LWW) | `plugins/kvstore/store_queue.go` |
| chain hook after its lock (`Chain.OnSet`) | `plugins/kvstore/credstore.go` |
| layout, writes, worker, full pass, seed of bare paths, states, database engine rotation | `cluster/cluster_secret_kv.go` |
| fake Vault for the tests | `plugins/kvstore/vault/vaultfake` |

- **Settings** (TOML, T16): `[[<cluster>.secret-kv]]` with `name`, `plugin`, `enabled` and
  `address`, `mount`, `path-prefix`, `mode`, `auth`, `role-id`, `secret-id` (encrypted, left out without
  an encryption key); `secret-kv-queue-limit` (1000), `secret-kv-write-timeout` (10 s),
  `secret-kv-retry-interval` (60 s), `secret-kv-start-timeout` (3 s). An entry's `role-id` and `secret-id` are instance-local
  (never replayed), as `vault-role-id` and `vault-secret-id`.
- **Versioned secrets** (rule 1): the database credentials (`db-servers-credential`,
  `replication-credential`, `monitoring-write-heartbeat-credential`) and the proxy
  credentials. The archive secrets stay in their archive's entry, the other secrets
  (instance secrets, `backup-verification-credential`...) in the config as before; the file
  still records their history at each save.
- **The file** (`secret_kv-config`, `<cluster>/secret_store.json`): loaded at the cluster's
  start when versioning is on, written by the save callback only (T25), atomically, when a
  version changed; a standby merges the file the config pull brings (versions known by time
  and writer) and never writes it. A remote newer version is inserted with its own time and
  writer (no new version, rule 3). `ReconcileSecretVersionStore` is called by
  `SaveCallBack` only (#2041): a setter or a job marks the store dirty and asks a save. A
  reader of the history that needs the current secrets as versions at once (a backup
  recording the password version it used) calls `recordDirtySecretVersions`, which records
  them in the version store in memory and writes no file; the next save writes it. The
  history is read with `VersionStore.Versions`, which leaves the pending write alone
  (`Export` takes it).
- **Secret-store CLI tools** (`server/server_secret_store.go`): `secret-store-restore`
  restores a versioned secret as a new version of the file (offline: appended atomically,
  `AppendSecretVersionFile`; with `--apply-runtime`: through the running cluster's chain and
  its save), never into `cluster.d/<cluster>.toml`, so the config keeps its starting value;
  the other secrets go to the config file as before. `secret-store-prune` prunes a loaded
  cluster's version store (the save writes the file), offline the file as before.
  `secret-store-copy` is unchanged (an export copy). An app secret's versions
  (`apps/<app>/<key>`) are history: `--all` leaves them out, an explicit app key is refused.
- **Prune the history of one secret** (`Cluster.PruneSecretHistory`, API
  `POST /api/clusters/{cluster}/secret-kv-actions/prune-history/{key}[?dry-run=true]`, grant
  `cluster-server-credentials`, GUI: Settings, credential stores, "Version history"): a value
  that leaked is removed from the version store of the running monitor, the save writes the
  file (T25). `secret-store-prune` cannot do it: it prunes every key (the root password
  history that decrypts old backups goes with it), keeps the last N whatever they are, and
  run offline next to a live monitor it is undone by the next save, which writes the file from
  memory. Rule per key: a key the version store holds keeps its latest version and the last
  `from_config_file` one (`--keep-last 1`); any other secret (the file is only its history,
  the config is the value: `api-credentials-external`, the API accounts) keeps its latest
  version only when it decrypts to the current value, else none (the next reconcile records the
  current value again). The filter runs under the version store's lock (`VersionStore.Prune`):
  a version recorded during the prune (a rotation, a reconcile) waits for it and lands after,
  never lost between the read and the write; the current value is read before the lock (the
  chain may read the store). Pruning the database passwords' history (`db-servers-credential`
  and the root passwords) means an older backup taken with a past value may no longer be
  restored with repman's help: the GUI confirmation says so for those keys. Values are compared
  in memory, never logged or returned (F10). A
  monitor pair prunes on both monitors: the standby merges the active monitor's versions
  (rule 11) and would bring a pruned version back after a failover. Copies elsewhere (a vault
  entry, the config repo's git history, `cluster.d/<cluster>_secret_store.json` exports) are
  not touched.
- **Orchestrator and app writers** (rule 7): `reportOrchestratorSecret` after each
  successful OpenSVC `CreateSecretKeyValue*` and `k8sPatchSecretValues` (the root password
  under every database server, the shard proxy password under every shard proxy, an app's
  secret variables, git and S3 secrets under `apps/<app>`), and the app's generated password
  (`apps/<app>/app-random-password`). The instance's secrets are never copied. An app's
  secrets are reported with `Compare` (#2306): written only where an entry holds another
  value, so a provisioning that sets an unchanged value makes no vault version.
- **App secret versions** (rules 2, 6 and 10 for apps, #2306): the save callback runs
  `versionAppSecrets` before `ReconcileSecretVersionStore`. Each app secret whose value
  differs from its last version becomes a new version in the version store under
  `apps/<app name>/<key>`, written to the local file by the same save, and is queued to every
  active vault entry with `Compare` (written only where the entry holds another value, so a
  value provisioning already reported makes no new vault version). It covers every writer of
  an app (API add and modify, create and reset from a template, peer import, provisioning):
  the version is made at the save that follows the write, not at the write. This is the path
  the secrets outside the chain already take (`ReconcileSecretVersionStore` → `Record` at the
  save), without its dirty mark: every save compares the app secrets, so no writer needs a call
  and a writer added later cannot miss one. The secrets
  (`appSecretValues`): secret variables (`<name>`, a per-agent value `<name>@<agent>`), git
  clone passwords and S3 secret keys under the names provisioning writes, `app-random-password`
  and `app-db-pass`; never `SENSOR_API_KEY`. A value is encrypted whole (`GetEncryptedString`):
  an app secret is any string, and `EncryptSecretValue` would leave the part before a `:` in
  clear. Without the encryption key nothing is recorded; without the local file (versioning
  off) memory keeps the last two values of a key. The full pass queues the current app secrets
  too (`queueAppSecrets`), so an entry turned on later gets them. A removed app or secret keeps
  its versions.
- **API** (`server/api_secret_kv.go`, T6): `GET /api/clusters/{cluster}/secret-kv-list`
  (entries with `secretsSet` only, per-entry state: last write and behind/WARN0271, the
  queue's drops/WARN0272, the manifests, the copy settings, the credentials' initial source,
  current source, version count and last change); `POST .../secret-kv-actions/add`,
  `edit/{entry}`, `enable/{entry}`, `disable/{entry}`, `remove/{entry}` (409 when a config
  file sets `secret-kv`). ACL: `cluster-settings` for all; the list, enable and disable also
  `db-config-flag`, the grant a cluster's sponsor holds by default, so the sponsor turns an
  entry on or off. `secret-kv-queue-limit`, `-write-timeout`, `-retry-interval`,
  `-start-timeout` through the settings setter. No MCP tool: the archive entries have none.
- **GUI** (`share/dashboard_react`, Database Credentials): `SecretKvEntries.jsx` (entries,
  switch, state pill, form from the manifest with the archives' `SettingField`), each
  credential's current and initial source, version count and last change.
- **Cloud18 vault offer**: the catalogue file `.pull/marketplace-vault.json`, a JSON array
  the back-office pushes like `marketplace-archive.json`:
  ```json
  [{"name": "vault-fr", "title": "Cloud18 vault", "partner": "signal18",
    "address": "https://vault.example:8200", "mount": "kv", "role": "",
    "pathPrefix": "", "dc": "", "dcLocation": ""}]
  ```
  `mount` defaults to `kv`, `role` to the realm's client id, `pathPrefix` to the instance's
  name, three folders `<domain>/<sub-domain>/<zone>` (`InstanceStoreName`; `<sub-domain>-<zone>`
  is not unique: `a-b`+`c` and `a`+`b-c` are one folder). With no valid name and no
  `pathPrefix`, the offer is not given (a WARN says so). Each Cloud18-registered cluster gets
  `cloud18-<name>`, sign-in `jwt`, **on** when no other credential store of the cluster is on
  (any plugin, another offer's entry included; the vault is the central place of a registered
  cluster's credentials), off next to one that is. Only the creation chooses the switch: from
  then on it is the sponsor's (enable and disable stay open, T14), and a new catalogue updates
  its address, mount, role and prefix, never its switch. An entry an earlier release created
  off stays off until someone switches it on (a sponsor, or a one-time migration). The creation
  is logged (vault module), naming the entry and whether it came on. Its first write is a full
  pass of the cluster's store runner, off the monitor loop: bounded queue, write timeout, a
  vault out of reach only puts the entry behind (WARN0271). The entry records its origin
  (`offer = "<name>"` in the saved config); the list API gives `offer` (name, title, partner
  from the catalogue; null for the user's own entries); its edit and remove are refused (409:
  the back-office manages its settings), only enable and disable remain; a user's own entry
  cannot take a `cloud18-` name. The GUI shows a Cloud18 badge with the offer's title and
  partner and no Edit or Remove. The back-office side (the file, the
  vault's jwt role and the space policies of rule 14) is not built yet.
- **States**: WARN0271 (security, per entry: behind, or failing), WARN0272 (security: drops
  not repaired), WARN0273 (config, per key: a Vault path pinned in a file), WARN0274
  (security: a scheduled rotation skipped, #2269), WARN0275 (security: the OpenSVC env secret
  keeps an old `MYSQL_ROOT_PASSWORD`, rule 7).
- **Writers to wire later** call `Cluster.CopySecret(kind, object, key, value)`.

### Orchestrator copy through the StoreWriter queue (#2356, follow-up)

Rule 7 keeps: the orchestrator is a **consumer, not a store**, nothing is read back as a Chain
source. What changes is the *write side*. Before #2356 the OpenSVC `sec` object and the
Kubernetes `Secret` were written by bespoke provisioning code with their own WARN0275 retry,
outside the queue that drives the Vault entries. #2356 makes them `credstore.StoreWriter`s:

- `openSVCStore` / `k8sStore` (`cluster/store_orchestrator*.go`) implement `WriteAll` and a
  `ReadCurrent` used only by the WARN0275 drift reconciliation (F5: the drift is observed,
  never trusted as a source).
- The worker (`secretWritePass`) dispatches a reserved, always-on queue entry `orchestrator`
  (not a user Vault entry; the sponsor cannot turn it off) to the sink chosen by
  `prov-orchestrator`. The orchestrator copy gets the same bounded/timeout/requeue/behind
  machinery (T18, WARN0271/0272) as the Vault entries.
- A rotation keeps a **one-deep `<KEY>_OLD` history** in the flat orchestrator secret (bounded,
  F4/T18): the superseded value, for the rotation transition window and a cheap rollback,
  mirroring how the config versions its starting value.
- The copied key set gains the **admin API password** (`REPLICATION_MANAGER_PASSWORD`), queued
  to the orchestrator sink only — never the Chain/Vault (rule 6). It is queued at
  **provisioning/restart** (`openSVCCreateMaps*`); the admin credential is config-driven with no
  runtime change site, so that is its currency — not a runtime re-queue.

**Timeouts: one budget per `WriteAll`, carried by our context down to the HTTP request.** Each
sink derives one context from the pass with the store timeout (`secret-kv-write-timeout`,
`orchestratorCallContext`) and hands it to every call: on OpenSVC the `...Ctx` collector calls
(`GetSecretKeyValueV3Ctx`, `CreateSecretKeyValueCtx`), on Kubernetes the `Get` and the `Patch`.
The read, the `<KEY>_OLD` write and the write of a key share that budget; once it is spent the
remaining items are requeued without calling the agent, so N items against a dead agent end in
about one timeout, not 3·N. Each request also keeps the collector's own cap
(`ContextTimeoutSecond`, 10 s; an unset value falls back to 10 s, never "expired at once").
Nothing is abandoned in a goroutine: an earlier version wrapped each call in one
(`withinTimeout`), which left the request running after the timeout, so a stale write could land
after a newer one. **Residual window:** cancelling the request closes it on our side, but an
agent that already received the whole body may still apply it. The item is requeued and the
next pass writes the newest value; the queue keeps the newer of a requeued and a pushed version
(`Requeue` keepNewer), so the store converges.

**No certificate, no call.** When the cluster's OpenSVC p12 cannot be loaded (WARN0099),
`openSVCStore.WriteAll` and `ReadCurrent` return `errOpenSVCCertNotLoaded` at once, requeuing
everything: the store-behind state names that cause instead of a TLS error after a timeout. The
certificate state itself is described in `doc/implementation/opensvc/CLIENT_REUSE.md`.

Staged (F8): the bespoke direct writes stay as the provisioning seed; removing them and folding
WARN0275 onto `ReadCurrent` land once the T13 regtest proves the queue path. K8s uses its auth
header (`REPMAN_AUTH_HEADER`), not `REPLICATION_MANAGER_PASSWORD`, so the admin copy is
OpenSVC-only.

### A user's password rotation (the ban of a compromised user)

`POST /api/clusters/{cluster}/users/rotate-password` `{"username"}` gives one API user a new
generated password (24 characters, `GeneratePasswordLength`), returned once, never logged. It is the
way to ban a compromised user: its sessions carry its password, so they are refused from the next
request, and every API token it owns is revoked (`revokeUserAPITokens`).

- **Who:** the rotation grant (`cluster-rotate-passwords`), held by sysops and extsysops; dbops,
  extdbops and sponsors do not hold it. Another user of the instance's list (a server secret) is
  rotated only by a holder of `cluster-server-credentials` on every cluster of the instance
  (`holdsServerCredentials`), the rule of the instance's name; a user may always rotate its own
  password. No role reads a password: the new one is shown to the one who rotated it, once.
- **No escalation:** the caller rotates its own password, or that of a user holding no grant the
  caller lacks (`CanRotateFor`), on every cluster concerned: the new password is handed to the
  caller, so rotating a user with more rights would hand those over.
- **One at a time:** rotations are serialized (each reads a list, changes one entry, writes it).
- **Half-way failure:** what was rotated stays rotated and the user's tokens are revoked; the
  answer names the clusters done. Undoing it would give the compromised password back.
- **Which list:** a user of the instance's list (`api-credentials`, read by every cluster) gets the
  new password on every cluster holding it, all checked before any change; a user of a cluster's
  own list (`api-credentials-external`) on that cluster. Every other user keeps its password.
- **Repman is the reference:** `api-credentials` is versioned (`isVersionedKey`): the change is a
  version in the local store, with no OpenSVC and no Vault needed. A value set in a configuration
  file is rotated as versions (rule 9); refused only with no store keeping versions. A value edited
  in the file is taken at the next start, and at the upgrade the file's value wins once over a
  history recorded before the list was versioned (`AdoptConfigFileValue`).
- **Refused:** `system` (its key is derived from the instance key), the registered Cloud18 user and
  accounts without a local password (they sign in with Cloud18: rotate at the identity provider).
- **On disk before the answer:** a change of a server secret writes the server's file at once
  (`writeServerSecretFile`, the save callback's part for that file run synchronously, as
  `SaveConfig(wait)` does for a shutdown or a registration; atomic, a temp file and a rename, and
  ordered with the save's own write by a lock). A crash or a failover right after the answer keeps
  the ban. When the file cannot be written, the new password stays in force (undoing it would give
  the compromised one back) and the answer says so (`persistError`), as for the tokens.
- **Stores:** the instance's list is a server secret: its new version goes to every server
  credential store (Vault, OpenSVC, Kubernetes; "OpenSVC and Kubernetes stores" below) through the
  server chain's hook, and a store behind says so (`GWARN024`, `WARN0320`). A cluster's own list
  goes to that cluster's stores. The earlier copy of the list to OpenSVC by a path of its own,
  and its switch `secret-kv-copy-api-credentials`, are gone: the OpenSVC server store replaces
  them, versioned, retried and in a state when behind.
- **Tokens:** a revocation that fails (the token store not saved) is undone in memory and said in
  the answer (`tokensError`) and in the GUI: a ban with live tokens is not a ban.
- **Limits:** rotations are serialized among themselves, not with the user add, update and drop
  paths, which write the cluster's own list. A token caller is checked with its owner's grants:
  the owner could do the same directly. Rotating one's own password through a token revokes that
  token too; the answer carrying the new password is its last. Token revocation takes the clusters
  before the token store's lock, never the manager's lock under it.

### Two levels, every store the same (implemented in #2383; decided 2026-11-11, replaces rules 6 and 7)

Decided with the maintainer on 2026-11-11, in the rotation PR. Before it, an instance secret was
never copied (rule 6), OpenSVC was a consumer and not a store (rule 7), and the rotation copied the
instance's list to OpenSVC by a path of its own while Vault kept the old value. Now every store
is treated the same; only the path a level maps to differs per store.

- **The level comes from the config.** A secret whose setting is tagged `scope:"server"` is a
  server secret: one value per repman instance. Every other secret is a cluster secret: a key of
  the cluster's config. `api-credentials` gets the tag. There is no third level: the copies of
  a database or proxy credential under each server (`databases/<server>`, `proxies/<proxy>`) are
  delivery to the container that reads it, not a level, and stay as they are.
- **Entries have a level too.** The cluster entries (`[[<cluster>.secret-kv]]`) get the cluster
  secrets, as today; a sponsor may switch them on and read them (rule 14). Server secrets go only
  to server entries (`[[default.server-secret-kv]]` in the server config, `server-secret-kv`): never to a cluster entry, so a
  sponsor or a member never reads one.
- **One chain per level.** A server secret has one credential chain and one version store for the
  instance (`<working-dir>/secret_store.json`, written by the server's save callback, T25, and at
  once by a change of a server secret, and carried by its config push like the cluster files),
  not a copy per cluster: the clusters read it from there. A rotation of `api-credentials` is one
  version, not one per cluster.
- **A server secret is set in the global settings only.** `setServerSetting` asks the server
  credentials grant on every cluster, sets it through the server's chain, then every cluster reads
  it from the server and uses it (`Cluster.ApplyServerSecret`), and the server's file is written.
  Through one cluster's settings it is refused (`Cluster.SetCredential`, `ErrServerSecret`). A
  peer's event log never applies one to a cluster: the server's file in the config pull brings it.
- **The upgrade.** An older release kept versions of server secrets in each cluster's file. At
  start, before the config files' values are checked, the server reads every cluster's file and
  merges them, and writes its own file. A cluster hands them over again at each load of its file
  (`FileBinding.Loaded`), and drops its copy only once the server's file holds them; when the
  server cannot write, the cluster keeps them. A cluster's file that cannot be read is never
  overwritten (`ErrFileUnread`, read again at each save, then merged), and while one is unread the
  value in `/etc` is not taken over the versions at that start. With versioning off there is no
  versioned file: an older release kept the list in the config, which the server still reads. A
  cluster section that sets `api-credentials` is not read: the server level answers first, the
  cluster's own list is `api-credentials-external`.
- **Clocks.** Versions are ordered by time when two monitors' files merge. A new version is never
  stamped before the last one (`credstore.AfterLast`): after a failover to a monitor whose clock is
  behind, its rotation still sorts after the version it replaces, and the banned value never comes
  back as the current one. The clocks are still expected to be close (NTP): two rotations made on
  two monitors at once, each before seeing the other's, are ordered by their clocks.
- **The standby is behind until its next pull.** The server's file is on the active monitor's disk
  before the rotation is answered; it reaches the standby by the config push and pull only. A
  standby promoted before that pull still holds the old list, so the banned password works there
  until the pull (or until the operator rotates again on the new active monitor). The pair shares
  the data directory where it can, which closes the window.
- **One change of a server secret at a time.** `serverSecrets.setMu` is held by every change of a
  server secret, across the read and the write of a rotation's read-modify-write of the list, and
  by the global settings' setter: no change lands between a rotation's read and its write.
- **Only sysops and extsysops reach the server level**: they alone set the server entries and
  change a server-scope key, through one grant both hold (outside the `global` family, which
  extsysops does not get). No other role reads or writes either.
- **Plugins: config, vault, opensvc, kubernetes**, one interface. The core hands every active
  entry the same thing: a version of a key at a level (server, or cluster and its name). Where
  it lands is internal to the plugin: the core never builds a store path, and has no case per
  store. The queue is shared (versions, newest wins, retry, bounds, WARN0271). What the
  plugins do today, for reference only:

  | Level | vault | opensvc |
  |---|---|---|
  | Server | `<mount>/system/repman/<host>/<key>` | `system/sec/repman`, key `<host>_<key>` |
  | Cluster | `<mount>/<path-prefix>/<cluster>/<key>` | `<cluster>/sec/repman`, key `<key>` |

  `<host>` stands for the instance's name below. The OpenSVC cluster `env` secret (the
  `MYSQL_ROOT_PASSWORD` the containers read) stays the provisioning's delivery, written as today.
- **The instance's name** in a shared store is `<domain>/<subdomain>/<zone>`, never the URL (an
  instance may be registered and not public, an on-prem URL may be a bare hostname): the three
  existing settings `cloud18-domain`, `cloud18-sub-domain`, `cloud18-sub-domain-zone`, the
  instance's one name, registered with Cloud18 or not. There is no second set of variables for an
  unregistered instance. Register writes the name the person gives; unregister does not change
  it; Cloud18 turned off by a failed GitLab login does not change it; a licence is refused unless
  it matches it. The only rename is a change of one of the three settings (in the global settings,
  allowed while Cloud18 is off, or a registration given other values). A change of one of the
  three settings takes the server credentials grant on every cluster (`config.IsInstanceNameSetting`
  in `setServerSetting`), as a server secret does: it moves every server secret. The parts mean
  what each party gives them (an office or a country, a machine or a datacenter); they also make
  the DNS names, the GitLab repository path and the licence identity, so a rename of a licensed
  instance fails its next licence check until a licence for the new name is loaded. Name not complete (a part
  empty or not a valid folder): the server secrets stay in the local version store and every
  server store is behind with that reason.
  Active monitor only. A standby reads the list at its start, as every global setting: a list
  changed on the active monitor reaches the standby at its next start. The queue and the worker are the cluster's
  (`credstore.StoreRunner`, shared): newest wins, bounded, retried every `secret-kv-retry-interval`.
- **Who:** `/api/clusters/settings/actions/server-secret-kv` (list, `add`, `edit`, `enable`,
  `disable`, `remove`): the server credentials grant on every cluster (`serverCredentialsACL`, ACL rule
  `cluster-server-credentials`), the list included, so no other role sees an entry. Refused on a
  standby (409). Each change is a security event. GUI: the global settings, "Server Credential
  Stores" (`SecretKvEntries level='server'`).
- **States:** a server entry behind is `GWARN024` on the server's state machine, with why, and
  `WARN0320` on every cluster's security state machine (`ServerGlobals.ServerStoresBehind`) with
  the entry's name only: a cluster's members and sponsor read that state, the address, folder and
  error are the owners'.
- **OpenSVC and Kubernetes stores.** Two more plugins, server level only
  (`SecretKvPluginManifest.ServerOnly`, `SecretKvPluginAllowedAt`): `secret_kv-opensvc` writes
  the OpenSVC secret `system/sec/repman`, `secret_kv-kubernetes` the Secret `repman-system` of
  its `namespace` (a DNS-1123 label). The server has no orchestrator connection of its own: each
  entry names the `cluster` whose connection carries it (its OpenSVC agent and certificate, its
  Kubernetes client), refused at add and edit when that cluster is not monitored here or not on
  that orchestrator (`checkServerStoreCluster`), and behind with the reason at each pass when it
  goes away later (`serverKvWriter`, `failingStoreWriter`). The object is flat, so the keys are
  `<prefix>_<key>`, the prefix being the instance's name with each part's `_` doubled and the
  parts joined by one `_` (`ServerOrchestratorKeyPrefix`, the item's `Path`): `a_b/c/d` is
  `a__b_c_d`, `a/b_c/d` is `a_b__c_d`. A name part never starts or ends with `_`
  (`ValidInstanceNamePart`), so two names never share a prefix, as two Vault folders never
  coincide; a name part that did is "not named" (nothing written, behind) until it is changed. The writers are the cluster's own sinks given another
  target (`openSVCStore`/`k8sStore` with a namespace, an object and the prefixed keys,
  `Cluster.ServerOrchestratorStore`): the same budget per pass, the `<KEY>_OLD` history and the
  unchanged-skip. They are driven by the server's queue, never the cluster's: a server secret
  never enters the cluster's env secret, queue or states. A cluster's list does not take these
  plugins (dropped when read from a file, refused through the API): at the cluster level the
  orchestrator's env secret stays the reserved `orchestrator` entry. Who reads the object is the
  orchestrator's business (the OpenSVC system namespace's administrators, whoever reads Secrets
  in the namespace), said in the form. An entry's plugin never changes: remove it and add another.
  - **`<key>_OLD`**: as for a cluster's env secret, each changed key keeps the value it replaced
    under `<prefix>_<key>_OLD`, one deep. After a ban, `_OLD` holds the list with the
    compromised password, in the store's own protection; that password no longer signs in.
  - **Kubernetes namespace**: any namespace the cluster's client may write, `kube-system`
    included: give that client the narrowest role (create, get and patch on the Secret
    `repman-system` in that namespace). A cluster's own namespace works too; whoever reads
    Secrets there then reads the server secrets.
  - **Drift read**: `ReadCurrent` (the WARN0275 reconciliation) is the cluster sinks' only; a
    server store's writer refuses it (`errPrefixedReadCurrent`).
  - **The rotation's answer** counts the server stores already known behind
    (`storesBehindCount`), which may still hold the compromised password, and names them
    (`storesBehind`) only to a holder of the server credentials grant on every cluster (the
    entries are the owners', as for `WARN0320`). It is read before the new version's pass: an
    empty answer says no store was known behind, not that every store holds the new list; the
    GUI says the stores get it at their next pass, and `GWARN024` follows it.
  - **The name rule tightened**: a name part starting or ending with `_`, valid before, is now
    "not named": nothing is written and every server store is behind with the reason (the name
    is incomplete or a part is invalid). Change the part in the global settings (`cloud18-domain`, `cloud18-sub-domain`,
    `cloud18-sub-domain-zone`, while Cloud18 is off).
  - **Upgrade**: the removed copy wrote `<api host>_api-credentials` in `system/sec/repman`; that
    key stops changing. An OpenSVC server store writes `<prefix>_api-credentials` instead:
    whatever read the old key reads the new one. A config file still holding
    `secret-kv-copy-api-credentials` loads, the key ignored.
- **The move (implemented, server level).** Each server entry records the instance's name it
  holds the secrets under (`SecretKvConfig.WrittenAs`, `written-as` in its table), set at its
  first successful write. At each tick on the active monitor, an entry whose name differs from
  `InstanceStoreName` (one of the three `cloud18-*` name settings changed) is moved
  (`checkServerKvMoves`, `server_secret_kv_move.go`), in a goroutine of its own, one per entry:
  - every kept version of every server secret, each secret's oldest first, from repman's version
    store (the current value alone when it keeps none), never read from the old place, is
    written at the new place, one write per version, stopping at the first failure;
  - then `moved-to` = the new name at the old place (a Vault key `<old folder>/moved-to`, an
    orchestrator key `<old prefix>_moved-to`); what the old place holds stays. The marker is
    information: if it cannot be written (a read-only old place) a WARN says so, and the move
    still ends, the secrets being at the new place;
  - then `written-as` takes the new name (saved), the move's own behind reason is cleared (not
    another one), and a full pass writes what changed meanwhile.
  - One move at most per entry: a rename during a move, a rename back, or the entry's place
    edited, turned off or removed cancels it (it stops at its next write, the marker included,
    and commits nothing); the next tick starts the move to the newest name. A move stays listed,
    running, until its commit is done, so no tick starts a second one in between. The commit is
    a compare and set (`SetSecretKvWrittenAsIfAt`): it takes only while the entry still says it
    holds the secrets where the move started, so an edit of its place meanwhile wins. A failed
    move is kept for its retry, and dropped once the entry no longer moves.
  - Progress is the set of versions written (secret, time, writer), so a retry skips them
    whatever the list became meanwhile (a version added, a version pruned).
  - The first write records `written-as` from where the write went (the items' folder,
    `StoreRunner.WrittenItems`), never the name of the moment: a write queued under the old name
    and done after the rename records nothing.
  Until then the entry is behind (`GWARN024`, `WARN0320`: "moving from X to Y", or the failure)
  and the ordinary writes skip it (`serverKvItems`), so the newest version is never written
  before the older ones. A failed attempt starts again after `secret-kv-retry-interval`, skipping the
  versions written (kept in memory: after a restart it starts from the oldest, which adds
  versions again in a Vault's history, never loses one). A change of the entry's place (address,
  mount, prefix, cluster, namespace; not its login) forgets `written-as`: another place has
  nothing to move from.
  Limits: a list set by a config file (`server-secret-kv` pinned) is not saved, so its
  `written-as` lives until the restart (a WARN says so at the move), and a rename while repman
  is down is then not moved; a
  cluster's own rename does not move its cluster secrets yet.
- **The Cloud18 vault at the server level, marketplace partners only.** On an instance that is a
  marketplace partner taking clusters from Cloud18 users (`Config.Cloud18MarketplacePartnerPublic`:
  registered, `cloud18-subscription-plan = partner`, and an `api-public-url` others can reach,
  not the default, loopback, unspecified, link-local or private), the tick of the active monitor
  (`ensureServerMarketplaceVaults`) gives the server list the marketplace's vault offers, as the
  clusters get them (`EnsureMarketplaceVaultAt`, one code for both levels): on when no other
  server entry is on, off next to the partner's own vault. An on-prem instance (any other plan, or
  no public address) never gets it: its sysops adds a vault of their own, or none. An entry given
  once stays when the instance stops being a partner (nothing removed or moved silently); a sysops
  switches it off. Its settings are the back-office's (`ErrSecretKvOfferManaged`), its switch the
  sysops'. A list pinned in a config file gets nothing. Each entry given is a security event.
  The tick never switches an existing entry on again, and the API never deletes it
  (`ErrSecretKvOfferManaged`): a partner who does not want it switches it off and it stays off.
  When the offer moves the entry (address, mount, prefix), it is a new place, as for an edit
  (a WARN and a security event say so). The prefix is the offer's, else the instance's name
  `<cloud18-domain>/<cloud18-sub-domain>/<cloud18-sub-domain-zone>` as for the clusters' entries,
  each folder of it a real one (no empty, `.` or `..`); the instance's folder
  `system/repman/<instance name>` is below it.
  **Isolation rests on the Cloud18 Vault policy:** both levels sign in with the same Cloud18
  identity (`jwt`, the role `replication-manager`, bound to the shared client and the account's
  `sub`), so replication-manager's sign-in is a Vault identity of its own per account, separate
  from the person's browser login: only it reaches `<prefix>/system/*`, while the cluster folders
  are shared with the cluster's sponsors (set up on the Cloud18 side); a cluster sponsor's or a
  member's session never sees a server path.
- **Mandatory copies.** When the instance's clusters run on OpenSVC or Kubernetes, copying the
  server secrets to that orchestrator is not a choice, on-prem as on the marketplace: each
  orchestrator gets a server entry of its own, `cloud18-opensvc` (`system/sec/repman`) or
  `cloud18-kubernetes` (`repman-system`, in the carrying cluster's namespace), offer
  `orchestrator`, always on, written through the monitored cluster it already uses while it still
  runs there, else the first by name (`ensureServerOrchestratorStores`). A carrier that is not
  listed (a start, a reload) or no longer on that orchestrator is kept for 10 minutes
  (`serverKvCarrierGrace`) before the store moves to another cluster: a move copies every kept
  version. On a marketplace partner
  (`Cloud18MarketplacePartnerPublic`) the Cloud18 vault offer's server entry is always on too
  (switched back on at each tick, next to the partner's own vault too; the security event is
  written on that change only). Exactly these two are mandatory (`serverEntryMandatory`): offer
  `orchestrator`, and a vault offer's entry on a partner; another offer value is not, until it is
  decided there. Their disable, edit and remove are refused (409, `errServerStoreMandatory`).
  The orchestrator entry also writes the instance's user list under the key the infrastructure
  documents for it, `<api host>_api-credentials` (the host of `api-public-url`), as an alias item
  (`StoreItem.Alias`) that is never taken as the entry's place. With no public host (none, or
  `localhost`, a loopback or unspecified address, as the default `https://127.0.0.1:10005`) the
  alias is not written, with a WARN: every such instance would share the same key.
  So `system/sec/repman` holds two prefixes for the instance, by design: `<prefix>_<key>` for
  every server secret, and `<api host>_api-credentials` for the user list, both written from the
  same version in the same pass (equal, each with its `_OLD`). The server list gives both
  (`ServerSecretKvState.Path` for the folder, `AliasPath` for the host's key, two fields: a
  location stays a location for an API client). The host written is saved with the entry
  (`SecretKvConfig.AliasWrittenAs`, `alias-written-as`): when `api-public-url` names another
  host, the old host's key is never deleted; it keeps the value it had, **passwords included,
  and is never rotated again**: an admin password changed later is not in it, the one it had
  stays readable there until an operator deletes the key. Two `moved-to` markers say where the
  list is now, both naming the new key: `<old host>_moved-to` and `<new host>_moved-to` (a
  marker naming its own host's key says that key is the current one, so a move back A to B to A
  leaves no marker at A still pointing at B). A WARN and a security event
  (`server_secret_kv_alias_moved`) say it once, at the move: delete the old key in the
  orchestrator once nothing reads it (`recordServerKvAlias`). The markers are queued before the
  host is saved: a stop in between loses the queue (memory) but not the move, the next write
  queues them again. The new host is saved only once the old host's marker is written (its
  write comes back to `recordServerKvAlias`): a restart before that finds the move again at the
  next write and queues the markers again; the move waiting for its marker is kept in memory
  (`aliasPending`), so the WARN is said once per run. A failed marker write is requeued by the
  runner like any item. Limits: an
  instance upgraded from a release that wrote the alias but did not record the host has an empty
  `alias-written-as`; its first write records the host and leaves no marker, so an alias key
  left under an older host before the upgrade is not marked. `alias-written-as` is written by
  the active monitor's worker only, without the compare-and-set `written-as` has.
  **The start (fixed 2026-11-24).** The server credentials are taken from `/etc` and the pass is
  asked in `InitConfig`, before any cluster is initialised. The worker used to start there: an
  orchestrator store's carrier was not listed yet, the write failed with "cluster X, which
  carries this store, is not monitored here", the store was behind (`GWARN024`, `WARN0320` on
  every cluster) and the worker slept a whole `secret-kv-retry-interval` before the next try.
  At every start, every cluster showed the store behind for about a minute, and an `/etc` edit
  reached the store that minute late (seen on a marketplace instance: `/etc` edited, restart,
  new version taken at once, store written 61 s later; the store did hold the current value
  after that, and was rightly not rewritten at the next restart, its value being unchanged). Now
  the worker starts only once every cluster is initialised (`startServerKvWorker`,
  `clustersReady`): what is queued or due before is written once the flag is raised
  (`startServerKvWorker` right after `clustersReady.Store(true)`), the tick only retries.
  A carrier that is still missing then is a real reason, and the store is behind with it.
  **Upgrade:** this applies on-prem too. The first tick after the upgrade of an instance with a
  cluster on OpenSVC or Kubernetes adds `cloud18-opensvc` or `cloud18-kubernetes` and writes the
  server secrets there. **Orchestrator unreachable** (agent down, certificate not loaded, a
  paused cluster): the entry is behind (GWARN024 on the server, WARN0320 on every cluster) with
  the reason, and stays on; it catches up by itself once the orchestrator answers, nothing to do
  but repair the access. It cannot stall the monitor (F2): the store writes in its own
  goroutine (`credstore.StoreRunner`), every orchestrator call under the store write timeout
  (`secret-kv-write-timeout`), the rest requeued.
  These rules are repman's, not the operator's: the server list's state carries `mandatory`
  (`serverStoreMandatory`), and the GUI shows such an entry locked (its switch fixed, a
  "Mandatory" badge saying why). At the server level the GUI has no "Add OpenSVC" or
  "Add Kubernetes" button, since those copies are automatic; "Add a vault" stays, for a vault of
  the client's own.
- **The init containers' login follows the admin password.** The provisioning writes the admin
  API password where the database and proxy init containers read it to fetch their config: on
  OpenSVC `REPLICATION_MANAGER_PASSWORD` in the cluster's env secret (`seedOrchestratorPasswords`),
  on Kubernetes `REPMAN_AUTH_HEADER` (Basic `admin:<password>`) in the Secret `<cluster>-secret`
  (`k8sAPIAuthHeaderValue`, with `api-credentials-secure-config`). Nothing wrote them again: after
  an admin password change every init failed its login, fetched no config and the database started
  on its old files. Now, when a cluster applies a changed instance user list
  (`ApplyServerSecret("api-credentials")`) and admin's password changed, `followAdminPassword`
  queues the new value to that key through the cluster's orchestrator writer (`queueOrchestrator`:
  the bounded queue, its own goroutine and timeout, `<KEY>_OLD` kept, an unchanged value skipped).
  **Repair at activation** (`checkInitCredentials`, from `CheckSecretKvStores`): once each time
  the monitor becomes active (a start, a standby taking over), each login of the orchestrator
  secret is read (`ReadCurrent`, bounded, in a goroutine) and queued again when it differs: the
  init login (`REPLICATION_MANAGER_PASSWORD` / `REPMAN_AUTH_HEADER`, repaired only where the
  provisioning put it, never added) and the cluster's jobs key `JOBS_API_KEY` (`GetJobsKey`,
  published when missing: a definition maps it only once the secret holds it). An unanswered read
  is tried again every `secret-kv-retry-interval`. So a release deployed on a fleet whose
  namespaces kept an old admin password repairs them by itself, and every namespace gets its jobs
  key. Nothing is logged but the key's name.
- **The behind reason is whole.** A store's error over several lines (Vault's
  `Error making API request.` then the URL, the HTTP code and Vault's own errors) is kept on one
  line with every part, bounded to 512 bytes (`config.SecretKvBehindReason`), at both levels: the
  first line alone said nothing of why.
- **A new place gets the history.** An edit of a server entry's address, mount, path-prefix,
  cluster or namespace, or an offer that moves it, sets its `written-as` to `(new place)`
  (`ConstSecretKvWrittenAsNewPlace`, never an instance name): the move then copies every kept
  version there, oldest first, as for a rename, with no `moved-to` marker (the old place is not
  known any more), and the ordinary writes wait until it ends. An entry never written (no
  `written-as`) has nothing to copy, and an offer that moves it says nothing (no WARN, no
  security event). A move is tied to the entry's place as well as to the name
  (`config.SecretKvPlace`): a failed move is never reused for another place, and its commit
  (`SetSecretKvWrittenAsIfAt`) compares both the name and the place under `secretKvMu`, so a
  second edit of the place during the move always wins. The behind reason reads "moving from its
  old place (the store was edited) to <name>". A list pinned in a config file never saves
  `(new place)`: after a restart the entry has no `written-as` and nothing is copied, the same
  limit as for a rename.
- **The /etc writer** (`utils/etcwriter`, `server/server_etc_writer.go`). A server credential
  set in a configuration file under `/etc` (`config.toml` or a `cluster.d/*.toml` include, in
  its `[default]` section) is rotated as versions, and the versions win at the start (T16). The
  file would still hold the banned value, and give it back if the versions were lost or
  versioning turned off. After a server secret's new version is on disk (`setServerSecretLocked`,
  `applyServerSecret`), `syncEtcCredential` writes it to every such file:
  - replication-manager drops root after its start (`LimitPrivileges`): just before, it starts a
    child of its own binary (`selfexec`, the same as the backups folder mount), the hidden
    command `etc-credential-writer`, which stays root. It reads one JSON request per line on its
    stdin and answers on file descriptor 3, and dies with its parent. A replication-manager that
    keeps root writes itself (`etcwriter.Local`); one not started as root has no writer.
  - The child decides on its own what it accepts: a server secret only (its own list,
    `isServerSecretKey`), a one-line value, in the files it was given at its start (the
    configuration files read outside the working directory, never `default.toml` or a saved
    cluster file). It replaces a key already set as a one-line string in a `[default]` section,
    in the file's form (encrypted `hash_...` or plain), keeps every other line, comment, owner and
    mode, writes a temporary file then renames it, and never adds a key. Each write is bounded
    (`etcWriteTimeout`); a lost exchange stops the child (the next write says so).
  - Written, the current version is marked as the value last seen in the file
    (`VersionStore.MarkConfigFileValue`): the next start sees no operator's edit. Each write is a
    security event.
  - Not written (off, no writer, an error): the rotation's answer says so (`etcFile`), and
    `GWARN025` stays until a write succeeds.
  - `monitoring-etc-credential-writer` (server scope, default on, T14): read at the start for the
    child; off stops the writes at once. Switched by the server secrets' owners only (the server
    credentials grant on every cluster). GUI: global settings, "Write Rotated Credentials To /etc".
  - A standby's own `/etc` file is not written: it takes the new version from the config push,
    and the version wins at its start.
  - **The boundary.** The child is given, at its start and by the still-root parent, the files,
    the user the parent drops to and every group it keeps (`--uid`, `--groups`: its group and the
    supplementary ones, which the drop does not change, root's `0` among them). It resolves each
    file's links once and refuses one that this user could swap between its read and its write:
    not absolute, or the file, a folder or a link on the way (as given or resolved) owned by that
    user, writable by one of those groups, or writable by anyone (a folder only when sticky, as
    `/tmp`) (`etcwriter.Resolve`). The check runs at the child's start: a later `chown` or
    `chmod` of the chain is seen at the next start. A configuration file that is a link (as
    configuration management makes) is listed and resolved. A process that keeps root writes
    with `etcwriter.Local`, which has no user to check against. It
    reads through a descriptor opened with `O_NOFOLLOW`, a file up to 1 MB, a request line up to
    `MaxRequest`, a value up to 16 KB (T18), and removes a temporary file a killed write left. A
    bad request (too long, not JSON) gets an error answer and the child goes on; the parent checks
    the value's size before it asks. A refused file is reported in each answer; the parent then
    writes it itself when the user it runs as may (its own file). A refused file the parent cannot
    even read is reported as not checked, a failure only when no file holds the key. The key is
    matched without case (Viper reads keys so). The child logs each rewrite (the key and the file, never the
    value) on its stderr, the root side's own trail.
  - **What remains trusted.** The value comes from the parent: a compromised unprivileged
    replication-manager can make the child write a server credential's value of its choice (an
    extra admin in `api-credentials`) in those files, which then survives a wipe of the working
    directory. It already holds those credentials through the versioned store; the child adds the
    file, nothing more (no other key, file or path).
  - **Never a silent success.** When the key is set in a file but the writer found it in none it
    may write (excluded, refused, not a one-line string in `[default]`), the answer and `GWARN025`
    say so. The editor follows multi-line strings and arrays: a line inside one is never taken
    for a header or a key.
  - **A lost exchange** (a timeout of `etcWriteTimeout`, a broken pipe) kills the child: the
    writer is gone until the next start, and each rotation says so (`GWARN025`). The child may
    have written before it was killed: the file then holds the latest version, which the next
    start sees as an operator's edit with the current value (one version more, the same value).
  - **Form and metadata.** An encrypted value (`hash_…`) is written encrypted, a plain one plain:
    the file keeps its form. The rewrite keeps mode, owner and group; not ACLs, extended
    attributes or an SELinux label of the file itself (the rename in the same folder usually
    keeps the folder's label).
  - The child is started from a thread locked for its life (`selfexec.StartLocked`, shared with
    the backups folder mount), so its parent-death signal follows replication-manager. If the
    drop fails after the child started, it is stopped and replication-manager, still root,
    writes itself.
- **Not yet:** the move of a renamed cluster's secrets.

### The Cloud18 vault entry

On a Cloud18-registered instance the marketplace catalogue offers a `secret_kv-vault` entry
for the Cloud18 vault, as it offers Cloud18 storages for archives: its address comes with
the registration, it signs in with the instance's Cloud18 identity (`jwt`, #2159), no
setting to type. It comes on for a cluster with no other credential store on; the sponsor can switch it
off (or on) per cluster, and the catalogue never changes that switch again.

## Packaging: the `secret_kv` plugin family

The stores are delivered as `secret_kv` plugins, the same model as the log plugins
(`doc/implementation/cluster/LOG_PLUGINS.md`): built-in plugins compiled into the binary,
external plugins as signed executables.

| Plugin | Kind | Tier | Stores |
|---|---|---|---|
| `secret_kv-config` | **internal**: compiled into every binary, always there | free | `PinnedConfig`, `DynamicConfig` |
| `secret_kv-localstore` | **external**: executable in `<ShareDir>/plugins/` | free | `LocalSecretStore` |
| `secret_kv-vault` | built in today (planned external) | **free** | `VaultKV`, `VaultDbEngine` |

- **The interface is the plugin contract.** The internal plugin implements
  `CredentialStore` in Go. An external plugin implements the same operations (`get`,
  `set`, `can-set`, `capabilities`) over a wire protocol; repman wraps it in a
  `CredentialStore`, so the chain does not know which kind it calls.
- **The config plugin is always there**, so every repman, without any external plugin,
  runs the "No store" rows below. An external plugin missing, unsigned, unlicensed or not
  answering leaves the chain with the config only: change and rotation fall back to
  today's refusals, and a state says which plugin is missing and why.
- **Wire**: JSON over stdin/stdout like the log plugins, but one long-lived child process
  per store, one request and one answer per line, each with a timeout. Secrets only cross
  the pipe: never in arguments, environment or logs (the wire carries a `secret` type the
  logger masks).
- **Signature**: an external `secret_kv` plugin sees every password, so it is loaded only
  with a valid signature (`plugin-signing-public-key`, the `.sig` embedded in the package
  or image, never delivered apart from it). An unsigned one is refused even when
  signature checking is off for log plugins.
- **What crosses the pipe**:
  - `localstore` receives values already encrypted by repman (the encryption key never
    leaves repman) and stores ciphertext versions only;
  - `vault` receives the plain value (Vault encrypts it) and its Vault login (address,
    AppRole or token) at start.
- **Never blocks the monitor** (F2): reads happen at `chain.Refresh()`, not per tick, and a
  plugin timeout keeps the last cached value and raises a state; a write that times out is
  refused, never retried blindly.
- **Code moves**: the Vault code (`cluster/cluster_get.go` `GetVault*`, the KV and
  database engine rotation in `cluster/cluster_sec.go`) moves into `secret_kv-vault`; the
  `SecretVersionStore` moves into `secret_kv-localstore`.

## The chain

Each cluster builds an ordered chain of stores from its settings; the config always comes
last, because it is the starting value.

- **Read**: the first store of the chain that has the key wins. A config entry holding a
  Vault path is resolved by the Vault store.
- **Write**: the first store of the chain that accepts it (`CanSet == nil`), then the cache
  is refreshed. One write point: `chain.Set(key, value)`. No other code writes a secret.
- **`Conf.Secrets` is only a cache** of what the chain reads. `chain.Refresh()` rebuilds it
  and is safe to call from anywhere, at any time: every write went into a store, so a
  reread, a reload or a tag change finds the same value. This removes the cause of #2017.
- **Rotation** is allowed when a store takes the write and keeps it across a restart: a
  store keeping versions, the config as the store (#2269), or a store that `Generates`
  (that store rotates). An immutable credential needs a store keeping versions (rule 9).
- **A pin is a starting value.** A store records the pinned value it last saw. When the
  operator edits that value in the file, the file wins and its value goes into the store
  as a new version: the operator's intent beats an older stored value. Done by
  `VersionStore.TakeConfigFileValue` at a cluster's start (`takeConfigFileCredentials`,
  before the chain is read), versioning on.

## The four cases are four chains

| Chain | Read | Change | Rotation |
|---|---|---|---|
| **Vault**: `VaultKV` or `VaultDbEngine` → `DynamicConfig` → `PinnedConfig` | from Vault, at the path the config gives, pinned or not | KV: a new Vault version. Database engine: refused | KV: repman writes a new version. Database engine: Vault rotates |
| **Local**: `LocalSecretStore` → `DynamicConfig` → `PinnedConfig` | the store's latest version, else the config | a new version in the store, pinned or not | allowed (versioned) |
| **No store, not pinned**: `DynamicConfig` → `PinnedConfig` | `<cluster>.toml` | the config is the store (#2269): the current value in `<cluster>.toml`, the previous one in memory | allowed |
| **No store, pinned**: `PinnedConfig` | the file | refused: repman never writes the file | refused |

So:

- whether a value is **pinned** only matters when there is no store;
- **Vault or local** only decides who keeps the versions and who makes the passwords;
- a Vault credential is never written to repman's files: they hold the path only.

`CanSetCredential` and `canRotatePasswordsOutsideVault` (`cluster/cluster_sec.go`, #2042,
#2048) ask the chain.

## Scheduled rotation (#2269)

| Setting | Default | |
|---|---|---|
| `scheduler-rotate-passwords` | `false` | the switch (T14); on a client's cluster only with the client's agreement (F1) |
| `scheduler-rotate-passwords-cron` | `0 0 3 * * 0` | once a week, Sunday 03:00 |

The job (`rotatepasswords`, `GetRotatePasswordsFunction` in `cluster/cluster_scheduler.go`)
runs on the active monitor only and calls `ScheduledPasswordRotation`, which calls the same
`RotatePasswords` as the button. A run `CanRotatePasswords` refuses is skipped: one line in
the security log, and WARN0274 (security domain, re-added at each tick by
`CheckScheduledPasswordRotation`) until a scheduled rotation succeeds or the schedule is
switched off. A successful run writes one line in the security log too. API:
`settings/actions/switch/scheduler-rotate-passwords` and
`settings/actions/set-cron/scheduler-rotate-passwords-cron/{value}`, under the cluster
settings grant like the other scheduler settings; GUI: Settings > Scheduler, Rotate Passwords.
A cron that does not parse is refused by the setter (API, GUI: HTTP 400 from `set-cron`), the
former cron kept. One read from a config file at start cannot be scheduled (`SetScheduler`
returns the parse error) and opens WARN0274, while the schedule is on. The skip reason is in
memory: after a failover the new active monitor shows WARN0274 from its own first skipped run,
up to one cron period later.

Saved before the databases change: `RotatePasswords` sets the new values through the chain
(`SetAllRevertible`), then `WaitConfigSaved` asks for a save and waits for the config-sync gate
to complete one that started after the ask (`ConfigSavedAsOf`, the start of the last save
completed; a save whose version file was not written does not count). Only then does it change
the master's users, the replicas' channels, the proxies and the orchestrator secret. The
rotation writes no file itself (T25): the gate is still the only writer. A save that does not
come within two gate periods (30 s at least: a standby repman never saves, a busy cycle skips a
gate) puts the former values back (the stores, `Conf.Secrets` with its `OldValue`, the copies)
and the run is abandoned, nothing changed, a skipped run for the schedule. So a repman stopped
before the save starts on the former credential, and after it on the new one, which the master
holds as soon as the rotation reaches it. A stop while the servers are changed leaves the ones
not reached yet on the former password, as a failed step does (`OldValue` is in memory only). One rotation at a time (`inPasswordRotation`): the wait can outlast a cron period,
and `CanRotatePasswords` refuses a second one while it runs. Left: a save that started before
the deadline and completes after the revert writes the new values, the next save the former
ones; repman stopped between those two saves starts on a password no database took.

Outcome: a step that fails after the save (a user on the master, a replica's channel, the
orchestrator secret) is logged and the next steps still run; `RotatePasswords` then returns
`ErrRotatedWithErrors` listing them, and the scheduled run logs "done with errors" in the
security log. Not a skipped run: the new credentials are in force.

Old backups: `backupPasswordHistory` (`srv_job_backup_encryption.go`) reads the old root
passwords from the local file to open an encrypted backup taken before a rotation.
`backup-encryption` turns versioning on (`IsMonitoringSecretVersioningEnabled`), so a cluster
whose backups are encrypted with the root password always keeps the file: the config is
never its store, and every password that encrypted a backup stays in the history.

Regtest (T13): `testCredentialConfigRotationScheduled` (MariaDB and MySQL, in the default
list; versioning off and the scheduler on for the test): the schedule on with a cron of every
minute rotates the database credential; every server logs in with the new password, the
previous one is kept in memory, a config reload and a start from the files on disk run on the
new one, and `<cluster>.toml` holds it encrypted. The test waits for the run to end
(`IsInPasswordRotation`, up to two gate periods for the save) and fails when the new
credential was put back.

## What changes in code

1. **Setters**: the ~40 `Conf.Secrets.Set` calls become `chain.Set(key, value)`, with no
   exception (API settings, global settings, register, rotation, event replay, secret
   store restore, app random passwords).
2. **Refresh**: `DecryptSecretsFromConfig` and `DecryptSecretsFromVault` become one
   `chain.Refresh()`. `SetClusterCredentialsFromConfig` and the tag functions keep calling
   it, unchanged.
3. **Refusals**: `CanSetCredential` and `CanRotatePasswords` come from `chain.CanSet` and
   `Versioned` / `Generates`. The Database Credentials GUI section shows `Name()` as the
   source and `CanSet` as the refusal (today `CredentialInfo.Source` / `Refusal`).
4. **Vault setter** (#2057): in Vault mode a change is written to Vault (KV) or refused
   (database engine). Today the API setter replaces the path with the value.
5. **Start order** (#2041): the local store is read after the config, so its latest
   version wins over a pinned value; an edited pin becomes a new version.
6. **Saving**: `DynamicConfig.Set` changes the in-memory map and calls `cluster.Save()`;
   the file is written by `SaveCallBack` only (T25).
7. **Concurrency**: `chain.Set` updates its store and the cache under one lock; the maps
   behind `DynamicConfig` get that lock too (two API calls setting a secret at once must
   not write a map concurrently: a fatal error stops the monitor, F2).

## Plan

One epic issue for the interface, with these steps:

1. the interface, the internal `secret_kv-config` plugin (`PinnedConfig`, `DynamicConfig`),
   the chain and the cache; every setter on `chain.Set`: fixes #2017 (its test must
   pass), plus a set → tag → save → reload test and a `-race` test of concurrent setters;
2. the external plugin wire and its loader (signature, timeouts, state when missing);
3. the local versioned file inside `secret_kv-config` (no separate plugin), and the start order (#2041);
4. `secret_kv-vault` (free) from the Vault code, and the Vault setter (#2057);
5. versioned stores: every secret in every active store, vault entries, the Cloud18 vault entry (#2227).

## Open questions

- **Proxy and other credentials** (`proxysql-password`, `haproxy-password`,
  `mail-smtp-password`, `backup-verification-credential`…): the same chain from step 1,
  or database and replication credentials first?
- **Vault write permission**: repman logs into Vault with its own identity (AppRole or
  token), and most sites give it a policy that can only *read* the credential paths. A
  change makes repman *write* a new version there. Proposed: the vault plugin asks Vault
  what repman may do on each path (`sys/capabilities-self`) at start and at each refresh;
  when writing is not allowed, Change and Rotate are greyed with the reason ("repman's
  Vault policy is read-only on secret/db1") and a state says so, before anyone clicks.
  The alternative is to find out only when a change is refused. Either way a rotation is
  safe: it writes Vault first and keeps the old password when Vault refuses.
- **Vault is free** (settled 2026-11-13): a sysops may add their own Vault on any instance,
  registered or not, and the Cloud18 vault is the default store of a marketplace partner
  (see "The Cloud18 vault at the server level").

## Cluster accounts and the version store (#2358, #2359)

- **An added or removed account is recorded.** `addUser` and `DropUser` write `api-credentials-external`
  through the chain, then mark the version store dirty (`MarkSecretVersionStoreDirty`), as
  `setAddedProxysqlCredential` does. Before, an account added after the last start lived in memory only:
  the next start read the store's older version first (#2227 rule 1) and the account was gone, and a
  removed account came back. Known limit: removing the **last** external account leaves an empty value,
  which the store does not record (it keeps encrypted values only), so that account comes back at the
  next start; a cluster always keeps `system` there in practice.
- **users/add creates an SSO-only account for a Cloud18 identity** (`AddAPIUser`): on a Cloud18 instance,
  an email added without a password goes to `AddSSOOnlyUser`. With `AddUser`'s random password it was
  local-only (`IsLocalOnlyAccount`), so every SSO session of it (a Cloud18 login, another instance's realm
  token) was refused on each cluster ("No valid ACL", an empty `/api/clusters`). A non-email user, or an
  instance that is not Cloud18, keeps the random password `users/send-credentials` sends.
