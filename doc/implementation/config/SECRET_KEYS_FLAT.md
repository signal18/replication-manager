# Credentials held as flat secrets, and the alert URLs that are plain settings

## Context

`config.SecretKeys` lists the flat config keys repman holds as secrets. A listed key is masked
on the API (`Config.MaskSecretsJSON`: REST and MCP), saved encrypted, and carried as
ciphertext in the config event log. #2264 listed eight keys that held credentials and had not
been listed: their values were returned in clear by `GET /api/clusters/{name}`, written in clear
to the saved `<cluster>.toml` and `event-changed.*.log`, and printed by the "API receive set
setting" log line, decoded from base64.

Four of the eight stay secrets:

| Key | What it holds |
|---|---|
| `monitoring-tunnel-credential` | retired SSH tunnel `user:password`: ignored, still masked while an old config holds it |
| `registry-consul-credential` | Consul `user:password` |
| `registry-consul-token` | Consul token (no reader yet) |
| `mysqlrouter-pass` | MySQL Router password (no reader yet) |

The other four, the alert URLs, are plain settings again since #2342: see "Alert URLs" below.

## What a flat secret needs

Listing a key in `SecretKeys` alone breaks it. Each of these keys needs all of the following:

1. **A save case.** It is listed in `SecretKeys`, and both `Cluster.GetEncryptedValueFromMemory`
   and `ReplicationManager.GetEncryptedValueFromMemory` have a case returning
   `GetStableEncryptedValue(key, GetDecryptedValue(key))`. The default branch returns `""`, so
   a listed key without a case is saved empty and its event wipes it on the peers.
2. **Readers read the secret.** After a save, the struct field holds the ciphertext
   (`user:hash_…`: `EncryptSecretValue` keeps the part before the first `:` in clear), so a
   reader uses `Conf.GetDecryptedValue(key)`, never the field. A test against `""` can stay on
   the field.
3. **Setters write through the chain.** `CredentialChain().Set(key, value)` comes first, then the
   field. The save encrypts the chain's value, so a setter that sets the field alone is reverted
   at the next save.
4. **The change log masks it.** `GetApiChangeLogFormat` prints `****` for every key of
   `SecretKeys`, read from the tag: nothing to add to its list. The same line is printed when a
   peer's event is replayed (`setClusterSetting`), with the value the replay decrypted.

## No encryption key: a secret is never saved in clear

The saved files of a cluster (`<cluster>.toml`, `immutable.toml`, `cache.toml`, `overwrite.toml`)
and of the instance (`default.toml`, `immutable.toml`, `overwrite.toml`) hold each secret as
`GetStableEncryptedValue` gives it. Without a key (`monitoring-key-path`: no key file and none
could be created, or a key file repman cannot read), `EncryptSecretValue` returns its argument,
so the rule is enforced in two places, the same for every key:

- **A change is refused.** The stores of the chain that write the saved config, `DynamicConfig`
  and `ArchiveStore`, refuse a change in their `CanSet` when no key can be loaded and the change
  would be written (monitoring-save-config on): `ErrNoEncryptionKeyConfig`, naming the key, never
  the value. The versioned store already refused it. In static mode (memory only) the change is
  taken. `CanSet` comes first, so the GUI shows the refusal, and an operation that acts before it
  stores (the restic password change re-keys the repository) checks it before acting. `CanSet`
  has no value: without a key, clearing a secret or setting a Vault path is refused as well;
  restore the key first.
- **A value already held in clear is left out.** A value loaded from a file written before, or
  set by a path outside the chain, is not encrypted at the save: `GetStableEncryptedValue`
  returns `ok` false, each writer leaves the key out of its file (no line at all: an empty one
  would blank the value at the next start) and records it in `config.WithheldSecrets`, by file.
  The value stays in memory: a restart before the key is restored loses a value set at runtime
  (the configuration files keep theirs). A file that left a key out is written again at each
  save, so the key comes back encrypted at the first save after the key can be read.
  `IsEncryptedSecretValue` (the same check as the orchestrator blocks) decides: every password
  part a ciphertext or empty. A cached or loaded value is reused only when it passes it. A
  ciphertext the instance cannot decrypt is written as it is. The overwrite files, written from the
  marshalled struct, go through `Config.EncryptSecretInTree`: a secret left in clear becomes its
  ciphertext or is left out; a Vault path stays.
- **The event log** never records a value in clear: its events come from the saved files. A
  key left out is not an unset (`emitConfigChangeEvents` skips it: a peer would drop its own
  value). The provenance kept in `event-log-state.json` drops a secret's value in clear.

States, read from the record at each tick, the names only (F10):

| Code | Level, domain | While |
|---|---|---|
| `ERR00151` | cluster, config (`ConfigStateMachine`), ERROR | a file of the cluster left a secret out |
| `GERR006` | instance, ERROR | a file of the instance left a secret out |
| `GERR007` | instance, ERROR | the key file is there and gives no key to encrypt with (`Config.KeyUnreadable`): it cannot be read, or it was read with an error (an empty file, a directory) |

The start logs `GERR007`'s text as an error instead of the information line "No existing password
encryption key" when the key file is there. A missing key file stays `ERR00090`.

The checks (`Config.CanEncrypt` for the refusal, `Config.KeyUnreadable` for `GERR007`) read the key
file into a local and never set `SecretKey`: the key is loaded where it always was, by
`GetEncryptedString` at the next encryption, so a file made readable is used from the next save on
and the API and the tick add no writer of the key the saves read. `crypto.ReadKey` closes the file.

An empty key file or a directory at `monitoring-key-path` is read with an error and gave a key of
zeros, a known key. The bytes read stay loaded so the values they encrypted are still read
(`keyReadErr`), but they never encrypt a new value: `GetEncryptedString` returns it as it is and the
savers leave it out, as without a key, and `GERR007` stays open until a restart with a whole key.
The values encrypted with the zeros are not read by a new key: set them again after that restart.
A permission refused, on the contrary, loads nothing: once the file is readable the next save loads
the key and `GERR007` closes, no restart needed.

Known limit: a key file shorter than a key (1 to 15 bytes, `echo > key` writes one) is read without
an error and padded with zeros (`crypto.ReadKey` reads once), so it still encrypts, under a key as
easy to guess. It is left so: refusing it would leave the values it encrypted unreadable, and the
decrypt command uses the same reader. A key made by repman (`keygen`, the start) is 16 bytes.

Tests: `config/secret_save_test.go`, `config/credstore/nokey_test.go`,
`cluster/cluster_secret_withheld_test.go`, `server/secret_withheld_test.go`.

## Legacy key names of a secret

`config.GetKeyAliasMap` maps the legacy key names to the current ones, and three of them name a
secret: `rpluser` (`replication-credential`), `api-user` and `api-credential`
(`api-credentials`). A legacy name is not in `SecretKeys`, so a value kept under it is written
in clear by every save that iterates a config map. Viper's `AllKeys` lists every registered
alias, and `Get` resolves it to the current key's value: the load of a cluster section put
`rpluser = "user:password"` into the immutable map, and `SaveImmutableConfig` wrote it in
clear to `<cluster>/immutable.toml`, which the config git repo stages (F9).

The rule: a config map keeps a value under its current name only.

- The loads (`InitConfig`, `GetClusterConfig`: the `[default]`, `[saved-default]`, cluster and
  `[saved-<cluster>]` loops) store each key as `config.CanonicalKey(key)`.
- `GetImmuableFlag` falls back to the current name for a legacy name.
- `SaveImmutableConfig`, the server's `SaveImmutable` and `GetImmutableChecksum` skip a legacy
  name (`config.IsAliasKey`), in case a map still holds one.
- `ImmuableFlagValues` masks a legacy name of a secret like the secret.

A new legacy name of a secret needs nothing more; `TestLegacySecretAliasesAudited` lists them so
the review sees it. Tests: `config/key_alias_secret_test.go`,
`cluster/cluster_legacy_secret_save_test.go` (the save callback's files never hold the value or
the legacy name), `server/server_legacy_secret_key_test.go` (the load keeps the current name).

## Alert channel secrets

The alert channels added with the channel registry (#2458) hold three flat secrets, with the
four steps above: `alert-alertmanager-password`, `alert-alertmanager-bearer-token` and
`alert-telegram-bot-token` (`Cluster.SetAlertChannelSecret` writes through the chain, the
channels read `GetDecryptedValue`). Their json names are the mechanical camelCase of the key
(`alertTelegramBotToken`), so the mask finds them. The Alertmanager URL and the Telegram API
URL are plain settings, like the other alert URLs: the Telegram bot token lives in its own key,
never in the URL setting. See `doc/implementation/cluster/ALERT_CHANNELS.md`.

## Alert URLs

`alert-slack-url`, `cloud18-alert-slack-url`, `alert-teams-url` and `alert-teams-proxy-url` were
secrets from v3.1.47 to v3.1.48 (#2264). They are plain settings again (#2342): the back office
reads a client's configuration to find why an integration does not post, and an encrypted URL
hides the host, the channel and the token.

- They are not in `SecretKeys` and not in the save-case lists. The setters and the readers use
  the config fields, and the API shows them.
- `notFlatSecrets` in `config/secret_keys_test.go` lists them with that reason, so the guard on
  credential-like key names accepts them.
- How sensitive the URLs are (a webhook URL is a bearer credential; the Teams proxy URL can carry
  `user:password@`) is left for a separate discussion.

### A config saved by v3.1.47 or v3.1.48

Such a config holds each URL as `https:hash_<hex>`: `EncryptSecretValue` splits on the first `:`
and encrypts everything after it, so the host is encrypted too. Removing the keys from
`SecretKeys` alone leaves the field as that string, and every send fails with
`http: no Host in request URL`.

`Config.DecryptLegacyEncryptedURLs` reads the encrypted form back as the URL, with
`GetDecryptedEmbedded` (it decrypts every `hash_<hex>` token of a string, so it gives back the
whole URL from the form above). `Cluster.SetClusterCredentialsFromConfig` runs it on the cluster
config at start and at each reload, before `InitFromConf` configures the Slack hooks. The next
save writes the URL in plain.

- A field is read as the encrypted form only when the whole value is what `EncryptSecretValue`
  writes for a URL (`legacyEncryptedURLRe`: comma-separated parts, each an optional clear prefix
  up to a `:` and a `hash_<hex>` token). A plain URL that only contains `hash_` is left alone.
- The decrypted value must contain `://`. The cipher has no integrity check, so a token that
  another key encrypted decrypts to bytes, not an error; such a value is left as it was.
- A value in the encrypted form that is not read (no encryption key, another key, a token the
  decrypt leaves as it is) is logged as a warning with the key name, never the value, and the
  alert is not sent until the URL is set again. A value that is read is logged as information.

It runs on the cluster config only. Every reader of the four fields reads `cluster.Conf`; the
server-level `repman.Conf` values are not used to send an alert.

### Peer replay and the logs

- A peer event for one of these keys carries the URL as the peer saved it. A peer still on
  v3.1.47 or v3.1.48 sends it encrypted: the next start or reload of this repman reads it back.
- The config event log now records the URLs in plain.
- The API change log still prints `****` for them (the `****` case of `GetApiChangeLogFormat`
  lists them).
- A runtime change of `alert-slack-url` through the API updates the URL (`LogSlack.SetURL`) but
  does not activate the Slack hook: the hook is activated at cluster start, and only when the URL
  is already set.

## URLs and Vault

`Config.IsPath` decides whether a secret value is a Vault path to resolve. It returns false
for a value containing `://`: a URL is never a Vault path. Before #2264, a webhook URL
was taken for a path when a secret-kv entry or Vault was configured, and the URL was logged
as the path that could not be read.

## Peer replay of a secret

`applyPeerConfigEvent` decrypts a secret event and applies it through `setClusterSetting`. The
replay sets the secret's value along with the peer's ciphertext, so the readers of item 2 get
the value on the peer.

## Send errors

The Teams client and the Slack hook return HTTP errors that quote the webhook URL
(`Post "https://…": …`). `sendMsTeams` removes the URL from the error it logs. slackman
registers each hook wrapped in `urlRedactingHook`, which removes the URL from the error logrus
prints when a hook fails. This stays with the URLs plain.

## Not covered

`backup-restic-additional-env` (it may carry `AWS_SESSION_TOKEN`) is an archive setting, so
it belongs in `archiveSecretKeys`. As a flat key, the decrypt drops its comma-separated parts of
one character or less.

## Tests

- `config/secret_keys_test.go`:
  - every string `Config` key named like a credential is in `SecretKeys`, or in
    `notFlatSecrets` with the reason (the four alert URLs are there);
  - the tunnel and Consul credentials and the router password are masked in the API JSON;
  - `IsPath` on URLs;
  - `DecryptLegacyEncryptedURLs`: the four URLs, a plain URL left alone (also one containing
    `hash_<hex>`), and the encrypted form reported unread with no key, with another key and
    with an unreadable token.
- `cluster/cluster_secret_url_test.go`:
  - set → API JSON → save of the four URLs: shown on the API, saved in plain;
  - a config saved encrypted: the start reads the URLs, the next save writes them in plain (the
    test fails when the decrypt call is disabled);
  - every secret key has a save case.
- `server/server_eventlog_secret_test.go`: a plain peer event sets the URL; a legacy encrypted
  one is read back after a reload.
