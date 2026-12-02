# Election while the master is down: the progress of a MySQL or Percona replica (#2451)

Code: `cluster/cluster_fail.go` (`failedPrimaryGTID`, `buildFailedPrimaryGTID`, `newFailedPrimaryGTID`,
`failedMasterSeqnos`), `utils/gtid/gtid.go` (`Identity`, `List.MergeByIdentity`). Tests:
`cluster/cluster_fail_gtid_identity_test.go`, `utils/gtid/gtid_identity_test.go`, and the named-only regtest
`testElectionPendingRelayLogCatchUp` (`regtest/test_election_gtid_pending_catchup.go`).

## What is ranked

`electFailoverCandidate` and `electSwitchoverCandidate` rank the replicas by the sequences of a GTID list and elect
the highest. With a live master the list is the replica's `SlaveGtid`. With the master failed (`stateFailed`) it is
what the replica received from the master. For MySQL and Percona that was the `Retrieved_Gtid_Set` of the managed
channel, read through `gtid.NewMySQLList` (one entry per UUID, and per tag of that UUID; the sequence is the upper
endpoint of the highest interval).

## The problem this change fixes

`Retrieved_Gtid_Set` is not the replica's progress. MySQL clears it on `RESET REPLICA`, on `CHANGE REPLICATION
SOURCE` (also to the same host) and on a restart with `relay_log_recovery=ON` (the repman server template sets it).
The replica keeps everything it applied in `gtid_executed`, but its retrieved set stays empty until the first
transaction it receives afterwards. Ranked by the retrieved set alone, a replica that applied everything scores 0
against a replica that merely received less, and the election can pick the second one. Transactions only the first
had are then missing on the new master.

## What the failed-master score is now

For a replica on the MySQL or Percona GTID path, the score is its progress on the identities that belong to the
failed master's history: for each such identity, the higher of its executed and its retrieved sequence.

- **Identity** (`gtid.Identity{ServerID, DomainID}`): the UUID and, for a tagged GTID, its tag. A transaction's
  origin; the server that delivered it does not change it.
- **Relevant identities**, read once per election, before the loop, so that every replica is ranked against the
  same set:
  1. those of the master's last-known executed set (`GTIDBinlogPos`, the last refresh that completed; it survives
     the failure and is not modified);
  2. those of the retrieved sets of the replicas whose managed channel has the failed master as its source
     (`GetMasterFromReplication`, the topology's own resolution);
  3. the master's own untagged UUID (`HashUUID`), when known.
- **Progress** (`failedPrimaryGTID.progress`): `executed.MergeByIdentity(retrieved)`, then the entries whose identity
  is relevant, then the existing `GetSeqNos()`. An identity that is not relevant contributes nothing, whichever set
  holds it (an independent channel, an errant origin). The reference decides which identities count, never how far
  they went: a replica can hold more than the master's last snapshot.
- **Compatibility fallback:** when none of the three sources establishes an identity (no reference, no UUID, no
  attributed retrieved set), `newFailedPrimaryGTID` returns `nil` and every replica keeps the former reading
  (`receivedGtid`, domain of the master). This keeps behaviour unchanged where nothing can be said, and does not
  resolve the case of a replica whose retrieved set was cleared in that corner.

The comparator, the ties, the eligibility rules, the errant-transaction, semi-sync and divergence checks, the
live-master path, MariaDB, PostgreSQL and replicas without GTID replication are unchanged.

## Why `utils/gtid` carries the merge, and why `Merge` is untouched

MariaDB has one sequence per domain: the DomainID alone is the key, whatever the server (`List.Merge` groups by
DomainID, and is used by the MariaDB mydumper reseed). MySQL has one independent sequence per UUID (and per tag
of a UUID): a ranking or a merge keyed by DomainID alone would put all untagged UUIDs on one key. Note the
difference between the two operations: `GetSeqDomainIdNos(d)` only **filters** the entries of one domain, it does
not merge anything; `Merge` is the domain-**keyed** merge, with MariaDB semantics (the last receiver entry of a
domain wins, the argument replaces it only if strictly greater, random order). `Merge` is not changed; its contract
is documented and pinned by `TestMergeContract`, which passes on the previous `gtid.go` too.
`MergeByIdentity` is the identity-keyed operation for MySQL lists: the highest sequence per identity over all the
entries of both lists, in order of first appearance, as copies.

## Diagnostic

Each election call writes one line to the election log, after the relevant identities are read and never per replica
(`failedPrimaryGTIDSources`, `logFailedPrimaryGTID`): how many identities were established and how many entries each source
gave (the master's last-known executed set, the Retrieved sets of the attributed replicas, the master's own UUID). Counts
only: no GTID text. A missing last-known executed set alone is not the fallback while another source gives an identity.

- Master failed, at least one replica of the cluster on the MySQL or Percona GTID path, identities established: INFO during a
  failover attempt (`forcingLog`), DEBUG on a monitoring tick.
- Same, no identity established (the compatibility fallback, which may understate a replica with an empty Retrieved set):
  WARN during a failover attempt, DEBUG on a tick, as `elecSkipLevel` does, because `electFailoverCandidate` also runs on every
  tick while the master is failed.
- Master alive, or no replica on that path (MariaDB, PostgreSQL, no GTID replication, another cluster): no line.

It is a diagnostic of one call, not a tracked state: no state is added.

## Limits

- The score is a scalar sum of upper endpoints. It does not preserve interval coverage (it is not a GTID-set
  containment test).
- `GTIDBinlogPos` is the complete `gtid_executed`: the server variables read of the monitor takes that one value from
  `@@GLOBAL.gtid_executed`, because `performance_schema.global_variables` cuts it at 1,024 characters (see
  `doc/implementation/utils/dbhelper/SERVER_VARIABLES_GTID_EXECUTED.md`).
- The reference is not persisted: after a repman restart while the master is already down, only the other two
  sources are available.
- The attribution depends on the topology's resolution of a channel's source; a replica below a relay or on an
  external source adds no identity.
- Tags, a replica below a relay and the unattributed paths are covered by unit tests only.

## Channels (T27)

The change only ranks. It stops, repoints and resets no channel. The regtest stops the receiver of one replica
through `ReplicationLink().StopCopyEvents(LinkByTest)` and shuts the primary down on a disposable test cluster; its
cleanup starts the threads again and resets or removes nothing.

## Test

Unit: `go test ./utils/gtid/` and `go test ./cluster/ -run 'FailedPrimaryGTID|IsReplicatingFromFailedMaster'`.
Regtest (T13), by name only, on a MySQL or Percona master-slave cluster of one master and two replicas:
`/api/clusters/<cluster>/tests/actions/run/testElectionPendingRelayLogCatchUp`.
