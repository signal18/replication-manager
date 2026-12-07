# Election while the master is down: the progress of a MySQL or Percona replica (#2451)

Code: `cluster/cluster_fail.go` (`failedPrimaryGTID`, `buildFailedPrimaryGTID`, `newFailedPrimaryGTID`,
`failedMasterSeqnos`), `utils/gtid/gtid.go` (`Identity`, `List.MergeByIdentity`). Tests:
`cluster/cluster_fail_gtid_identity_test.go`, `cluster/cluster_fail_ignored_donor_test.go`, `utils/gtid/gtid_identity_test.go`, and the named-only regtest
`testElectionPendingRelayLogCatchUp` (`regtest/test_election_gtid_pending_catchup.go`).

## What is ranked

`electFailoverCandidate` and `electSwitchoverCandidate` rank the replicas by the sequences of a GTID list and elect
the highest. With a live master the list is the replica's `SlaveGtid`, filtered as described in "While the master is alive" below. With the master failed (`stateFailed`) it is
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
     (`GetMasterFromReplication`, the topology's own resolution), leaving out the replicas the election excludes (see
     "Excluded replicas");
  3. the master's own untagged UUID (`HashUUID`), when known.
- **Progress** (`failedPrimaryGTID.progress`): `executed.MergeByIdentity(retrieved)`, then the entries whose identity
  is relevant, then the existing `GetSeqNos()`. An identity that is not relevant contributes nothing, whichever set
  holds it (an independent channel, an errant origin). The reference decides which identities count, never how far
  they went: a replica can hold more than the master's last snapshot.
- **Compatibility fallback:** when none of the three sources establishes an identity (no reference, no UUID, no
  attributed retrieved set), `newFailedPrimaryGTID` returns `nil` and every replica keeps the former reading
  (`receivedGtid`, domain of the master). This keeps behaviour unchanged where nothing can be said, and does not
  resolve the case of a replica whose retrieved set was cleared in that corner.

The comparator, the ties, the eligibility rules, the errant-transaction, semi-sync and divergence checks, MariaDB,
PostgreSQL and replicas without GTID replication are unchanged. The ranking while the master is alive is described in
"While the master is alive" below.

## While the master is alive

`electSwitchoverCandidate` (the planned switchover) and `electFailoverCandidate` (reached every monitoring tick by
`isFoundCandidateMaster`, which only tests for "no candidate") rank a replica by `liveMasterSeqnos`.

- **What was wrong.** They kept `SlaveGtid.GetSeqDomainIdNos(master.DomainID)`. For a MySQL or Percona master the DomainID is 0 and
  `gtid.NewMySQLList` puts the untagged groups of every UUID on domain 0 and every tag on another domain, so the filter summed the
  untagged groups of every UUID and dropped every tagged group. A replica behind only in a tag tied with the current one and the
  first candidate won; the untagged progress of an unrelated UUID (an external source) was counted. A domain is a MariaDB replication
  stream; for MySQL the namespace of a sequence is the UUID plus its optional tag, and the same tag under two UUIDs is two sequences.
- **What it is now.** For a replica on the MySQL or Percona GTID path, the score is its **executed** progress on the identities of the
  master's history: the identities of the master's cached executed set (`GTIDBinlogPos`), the master's own untagged UUID and the
  identities of the Retrieved sets of the replicas whose managed channel has the master as its source and that the election does not exclude (membership only: received
  sequences never count while the master is alive). It is the same reference as the failed master's (`masterGTIDFor`, read once per
  election, before the loop) and the same score (`failedPrimaryGTID.progress`, with no Retrieved set). An identity outside the
  reference counts for nothing, whichever set holds it; a historical UUID of the master carrying the same tag is its own identity.
- **Unchanged.** The preferred host (a switchover returns it before ranking), the eligibility checks (a switchover excludes an
  ineligible candidate before ranking), the refusal of `electFailoverCandidate` when the highest score belongs to an ineligible
  replica, and the positional fallback when every score is 0. A master that is not on the MySQL or Percona
  GTID path (MariaDB, PostgreSQL, an unsupported or unknown version; the test is the master's own engine and version, it need not be a
  replica or have a replication channel), a replica off that path, and an election with no identity established keep the domain filter.
- **One visible consequence.** Tagged progress now counts, so the FoundCandidateMaster check can answer "no candidate" while the replica
  ahead only in a tag is ineligible (ERR00032), as it already does for an untagged lead.
- **Limits.** The cached reference is the last snapshot the monitor acquired; a failed read keeps the previous one, so it can be older
  than a tick and an identity born since is missing from it. The Retrieved identities of the attributed replicas add the ones they
  already received; neither source is a guarantee of a complete reference, and neither gives the provenance of a transaction (the
  identity is the origin; the channel that delivered it is not known). The score is a sum of upper endpoints, not interval containment.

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

- Master failed, at least one replica of the cluster that the election does not exclude on the MySQL or Percona GTID path, identities established: INFO during a
  failover attempt (`forcingLog`), DEBUG on a monitoring tick.
- Same, no identity established (the compatibility fallback, which may understate a replica with an empty Retrieved set):
  WARN during a failover attempt, DEBUG on a tick, as `elecSkipLevel` does, because `electFailoverCandidate` also runs on every
  tick while the master is failed.
- Master alive, or no replica on that path that the election keeps (MariaDB, PostgreSQL, no GTID replication, another cluster, ignored or
  ruled out by its monitor plugin): no line.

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
  external source adds no identity (the same attribution is used while the master is alive).
- Tags are covered by native runtime runs of a failed-primary election and of a live-primary switchover on MySQL 8.4.13 and Percona 8.4.11-12
  (untagged history, two tags of one UUID, one native multi-interval group, replicas of different progress). An independent external source
  with untagged transactions on a replica's extra channel was exercised by native runs, failed-primary and live. A replica below a relay, a
  replica whose managed channel does not have the master as its source, and the same tag under several UUIDs (a historical primary, an
  external source) are covered by unit tests only: the multi-tier regtest could not establish its premise (inconclusive), and no runtime run
  carried a tag under a second UUID.

## Excluded replicas

Release `4845bb091` decides that an ignored server takes no part in the failover election at any step: `electFailoverCandidate` sets
`Ignoredconf` for a server that is on the ignore list, belongs to another cluster, or is ruled out by its monitor plugin
(`!isFailoverCandidate`) and skips it before any comparison; `electSwitchoverCandidate` skips the same servers. That includes the
reference: `masterGTIDFor` applies the same predicate first, before the managed channel of a replica is read, the replica is counted or an
identity is added, so an excluded replica adds no identity and cannot change the score or the rank of another replica. A replica donates only
through the Retrieved_Gtid_Set of its managed channel (membership); its executed set adds no identity directly. The reference then decides which
sequences in the OTHER replicas' executed and retrieved sets count in their scores: that is how an identity only an excluded replica had
received could raise another replica's score. The master's last-known executed set and its own UUID still seed the reference; an identity only an excluded replica holds is not recovered from it, which can leave a
stale reference less complete. The predicate is not `isSlaveElectable`: a replica that cannot be promoted now (SQL thread stopped, semi-sync out of
sync) still donates, and the refusal of `electFailoverCandidate` when the highest score belongs to such a replica is unchanged.
`ServerMonitor.IsFailoverCandidate` is constant `true`, so for a database server the monitor-plugin clause is parity with the election and
is not exercised by the unit tests.

## Channels (T27)

The change only ranks. It stops, repoints and resets no channel. The regtest stops the receiver of one replica
through `ReplicationLink().StopCopyEvents(LinkByTest)` and shuts the primary down on a disposable test cluster; its
cleanup starts the threads again and resets or removes nothing.

This describes the election change only. The statements that failover, switchover, rejoin and reseed send for a
MySQL or Percona replica's managed channel name that channel (`FOR CHANNEL`) since #2453, so promotion removes
only the managed channel: see `REPLICATION_INTERFACE.md`, "The managed link's channel on MySQL and Percona".

## Test

Unit: `go test ./utils/gtid/` and `go test ./cluster/ -run 'FailedPrimaryGTID|IsReplicatingFromFailedMaster|LiveGTID|IgnoredDonor'`.
Regtest (T13), by name only, on a MySQL or Percona master-slave cluster of one master and two replicas:
`/api/clusters/<cluster>/tests/actions/run/testElectionPendingRelayLogCatchUp`.
