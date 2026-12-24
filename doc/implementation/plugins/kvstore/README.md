# The credential stores under plugins/kvstore

The credential and secret stores were in `config/credstore` (one package: the interface, the
chain, the versions, the local file, Vault, the write queue), and the rules of the orchestrator
secret sinks in `plugins/orchestrators/store.go`. They are now a family of their own, in the
layout of every plugins family (the family directory holds the interface, each backend is a
package of its own, nothing imports `cluster`):

```
plugins/kvstore/              the family: CredentialStore, StoreWriter, the chain (Chain and its
                              config stores, ArchiveStore, PinnedConfig, DynamicConfig), the
                              versions (VersionStore, FileVersion), the levels (Scope,
                              ServerLevel), the write queue (StoreQueue, StoreRunner) and the
                              sink rules (sink.go: OldKeySuffix, OldAndSkip, CallContext,
                              StoreKey), LooksEncrypted (the F9 backstop)
plugins/kvstore/localfile/    the versioned local file of secret_kv-config (LocalFile,
                              FileBinding, LoadVersionFile, WriteVersionFile, PruneVersions,
                              AutoPrune)
plugins/kvstore/vault/        secret_kv-vault (VaultKV, VaultSettings, NewPrimaryVault): a
                              CredentialStore and a StoreWriter over HashiCorp Vault
plugins/kvstore/vault/vaultfake/  the in-memory Vault of the tests
```

The code already called these stores "kv" (`cluster/cluster_secret_kv.go`,
`server/server_secret_kv.go`, the `secret_kv-*` entries); the family is named `kvstore`.

Proof: `go list -deps ./plugins/kvstore/... | grep -x github.com/signal18/replication-manager/cluster`
is empty.

## Where the OpenSVC and Kubernetes secret sinks live

They stay with their orchestrator: `plugins/orchestrators/opensvc/store.go` (the namespace's
`sec` object, through the collector or agent API) and `plugins/orchestrators/kubernetes/store.go`
(the namespace's Secret). Each is what its orchestrator's `Namespace.Secrets` returns: a
`kvstore.StoreWriter`.

Why there and not under `plugins/kvstore/<name>`:

- the maintainer's model: an orchestrator's `Namespace` exposes its `Secrets`; the sink is part
  of the orchestrator's contract (`plugins/orchestrators/interface.go`), as its services and
  volumes are;
- a sink is the backend's client calling the backend's API (the OpenSVC client and its
  credentials, the Kubernetes clientset of the orchestrator); moving it would make
  `plugins/kvstore` depend on the orchestrator clients, or copy them (T2);
- what every sink must do the same way is the family's, not the orchestrator's: the one-deep
  `_OLD` history (`OldKeySuffix`, `OldAndSkip`, bounded on purpose: F4/T18), one budget per call
  (`CallContext`, which is `Timeout.Context`, the budget the Vault writer uses too), the key an
  item is written under (`StoreKey`). These rules moved from `plugins/orchestrators/store.go` to
  `plugins/kvstore/sink.go`: one implementation, every sink calls it.

So the interface is in `plugins/kvstore`, the implementation is where the backend's client lives,
and no rule is duplicated.

## What did not change

Only packages moved; no behaviour changed:

- encryption at rest (F9): the local file and the config refuse a value they cannot encrypt
  (`ErrNoEncryptionKey`, `ErrVersionNotEncrypted`, `LooksEncrypted`), unchanged;
- credential rotation: a versioned store (the local file of monitoring-secret-versioning, Vault
  KV v2) still wins over a value pinned in `/etc` (T16 exception), through the same chain order;
- the write queue keeps its bound and drop policy (`DefaultStoreQueueLimit`,
  `DefaultStoreWriteTimeout`, T18), the settings and their defaults are the same keys;
- the tests moved with their code; the Vault tests run on `vaultfake` only, no real Vault and no
  real-looking secret in a fixture (F10, T31).

Design of the stores themselves: `doc/implementation/config/CREDENTIAL_STORES.md` and
`CREDENTIAL_CHAIN.md`.
