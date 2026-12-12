# First arming of a master: the replicas are the proof

Issue: #2508. Code: `cluster/cluster_topo.go` (`TopologyDiscover`), `cluster/cluster_topo_arming.go`,
`utils/dbhelper/replication_postgres.go` (PostgreSQL subscriptions).

## The rule

When no master is known (a start of replication-manager, a reload or a fresh start of a cluster), the
topology discovery designates ("arms") the server **every replica of the cluster replicates from**,
directly or through an intermediate replica, read on the replicas themselves. It never arms a server
for the binlog dump threads it has, nor, on PostgreSQL, for its WAL senders and unused replication
slots: that count is logged as a hint.

Once a master is armed nothing here changes: it stays armed from pass to pass (sticky), and the
split-brain branch, failover, switchover and rejoin are untouched. A cluster of one server is still its
own master (the one-server rule). The active-passive target, Galera and group replication keep their
own election.

## Why: a binlog dump thread is not a replica

The discovery used to arm the "last non slave": any server that is not a replica and has at least one
binlog dump thread. A binlog dump thread is any session that reads the binary logs:

- replication-manager's own binlog readers (binary log metadata, positions): they run on every server,
  a standalone one included, with the monitoring user and a server id of replication-manager's pool;
- a CDC (Debezium and the like), a backup tool reading binary logs remotely;
- on PostgreSQL, `pg_stat_replication` also lists `pg_receivewal` and `pg_recvlogical`, which look like
  a standby or a subscriber from the primary's side (same view, same client address when they run on a
  server of the cluster), and an unused replication slot is no connection at all.

Proven on a test cluster before the fix:

- MariaDB 11.4, two standalone servers, no master: 300 binary log rotations on the second one made
  replication-manager's binlog metadata reader open a dump session on it; the discovery counted it,
  armed that server as master and opened it to writes (`read_only` OFF), with no replica anywhere
  (regtest `testFirstArmingDumpCountAlone`, FAIL on the code before the fix).
- PostgreSQL 17, a primary and its streaming standby, the standby stopped: two unused replication slots
  on the primary, or one `pg_recvlogical` session, armed the primary at the first pass after a fresh
  start. With nothing on it, no master.

## What changed

| Place | Before | Now |
|---|---|---|
| Server loop, a server that is not a replica, with dump threads, while no master is known and it was never armed | armed ("last non slave"), opened to writes | not armed; the count is logged once per change: `Server X has N binlog dump thread(s) and no master is known: not armed for them, ...` |
| Same, the master already armed (state Master), or a master known | re-armed every pass, split brain handled | unchanged |
| Inference from the replicas: targets | `master-slave` and `columnstore` only | every target but `active-passive`, `multi-master-wsrep`, `multi-master-grprep`: the PostgreSQL ones, `multi-tier-slave`, `binlog-server`, `multi-master`, `multi-master-ring` included (they were armed by the count alone) |
| Inference: when | from the second pass after a start (`runOnceAfterTopology`) | from the first pass, unless a server's check of that pass is still running (`CheckLate`): it waits for the next pass |
| Inference: what a replica points to | its source host and port strings equal to the server's | `replicaSource`: the server whose id the replica reads from its source while connected (`Master_Server_Id`, IO thread running), else the source host and port as written, as the server's resolved IP, or once the name is resolved (an alias, a CNAME, `sameServerAddress`) |
| Inference: which server | the one every replica points to directly | `masterFromReplicas`: the one every replica leads to, following intermediate replicas; nothing when a replica comes from outside the cluster, when the replicas lead to two servers, or in a ring |
| PostgreSQL subscription status | source host, port, user by position in `subconninfo` (2nd, 4th, 3rd word) with `ltrim(x, 'host=')`, which strips the characters h, o, s, t, = | `postgresSubscriptionSource` reads the connection string by key (`parsePostgresConninfo`: any order, spaces around `=`, quoted values, escapes, URIs); the string, which may hold the password, is not kept in the row |

The three copies of the subscription status query (`getSlaveStatusRaw`, `getAllSlavesStatusRaw`, the
PostgreSQL vendor) are one: `postgresSubscriptionStatusQuery`.

## Per topology

- **master-slave (MariaDB, MySQL)**: the replicas name the master, the master is armed on the first
  pass (or the next one). A replica with its IO thread stopped still names it. Standalone servers with
  dump sessions only stay without a master (ERR00010, ERR00012) until replication is bootstrapped or a
  server rejoined.
- **Relay tier** (`replication-multi-tier-slave`, an intermediate replica): A <- B <- C arms A. Before,
  A was armed by the count from B; with B's replication stopped no master was found at all, C pointing
  to B.
- **Binlog server** (MaxScale relay): the chain goes through the relay to the master.
- **Multi-master pair and ring**: every server replicates from another, a ring has no root, the
  inference arms nothing and their own election (the first read-write server) is unchanged. A pair with
  one direction down is a master-slave: the server the other replicates from.
- **Galera, group replication**: unchanged, the inference does not run, their members elect.
- **Active-passive target**: unchanged, the inference does not run; the preferred (else first running)
  server is armed from the second pass by its rule. The count no longer arms another server before it.
- **PostgreSQL WAL streaming (pg-stream)**: the standby's WAL receiver row names the primary as written
  in `primary_conninfo` (`sender_host`, a name on a provisioned cluster; `primary_conninfo` when the
  receiver is down), the primary is armed from its standby. WAL senders and slots are a hint.
- **PostgreSQL logical replication (pg-logical)**: the subscriber's subscription row names the
  publisher. A subscriber whose apply worker is down keeps its row (`pg_stat_subscription` lists it
  without a pid): the publisher stays provable. The unused-slot count that kept it designated before
  (October 2026) is a hint now.
- **One server**: unchanged (it is its own master).
- **Standby replication-manager** (arbitration, not active): takes its master from the same proof,
  never from the count, and never opens it to writes.
- **Minority** (failed arbitrator): unchanged, nothing is re-designated.

## The first pass

The inference used to wait for the second pass after a start, so that every server's replica flag came
from a real check. The server checks now run before the discovery of the pass and are waited for, up to
their deadline. On the first pass the inference runs unless one of them is still running: a replica
read as a standalone server on that pass would leave the other replicas to designate their
intermediate replica. Later passes run it as before.

## Name resolution

Only while no master is known, only for a replica whose source matches no server as written (host
string or resolved IP), and only for a name: one lookup tells whether the name resolves at all (an
unresolvable name costs one bounded lookup, not one per server), then `sameServerAddress` compares it
with each server.

## Tests

- Unit: `cluster/cluster_topo_arming_test.go` (direct replicas, relay tier, a replica from outside,
  two roots, a ring, no replica; the source by host, IP, bracketed IP, server id while connected, an
  alias, another port, an id 0, one lookup for an unresolvable name; a PostgreSQL standby; the targets;
  a check in flight; the hint once per change). `utils/dbhelper/replication_postgres_test.go`
  (`TestParsePostgresConninfo`, the port-first connection string included; `TestPostgresSubscriptionSource`).
- Regtests, run by name (`regtest/test_first_arming_proof.go`): `testFirstArmingDumpCountAlone` (fails
  before the fix, passes after) and `testFirstArmingReplicaProof` (passes before and after: a master armed
  again within three ticks of a fresh start, replication running and with the replicas' IO threads
  stopped).

## A topology forgotten during a failover (regtests)

Four failover regtests (`testFailoverSemisyncAutoRejoin{Safe,Unsafe}MSMXXXR*`) simulate a restart of the
monitoring with `ForgetTopology` (master, virtual master and replicas set to nil, found again by the next
discovery). They called it a fixed 15 s after stopping the master, from the test goroutine, with no lock.
The failover usually started after it and found the master again through the replicas; on the regtest run
of this issue (dev3, 2026-12-11) the failover started in that same second: the forget landed between the
election and `openNewMaster`, `cluster.master` was nil there, and the panic ended the cluster's monitoring
(before the per-tick recovery). The topology discovery did not take part: it runs in the tick, before
`CheckFailed`, never during a failover of the tick.

- `ForgetTopology` takes `reloadMu` (the tick's lock, held from discovery to `CheckFailed` and the switchover
  channel), so it waits for a failover or switchover the tick runs and takes effect after it; then the
  cluster lock, as the discovery writes the same fields. A failover, switchover or other change holding the
  failover state outside the tick (API, MCP, provisioning) refuses it, logged. During a failover the election
  decides; nothing outside it moves the master pointer.
- The four tests wait for the failover to end (`WaitFailover`) before forgetting.
- Regtest `testFailoverForgetTopologyDuringPromotion` asks the forget the moment the failover has set the
  master pointer on its elected replica: the forget must take effect once that failover has ended and been
  counted, and the monitoring find the elected master again, writable, with no second failover. Unit tests:
  `cluster/cluster_forget_topology_test.go`.

## The saved master: the master survives a restart (design for review, branch feature/saved-master)

Rule 3 of #2508: the master role is preserved across a restart of replication-manager; the saved master
is declared master again after the restart, and the role is cancelled when the master changed meanwhile
(another server promoted, or the saved master now replicates from another server). Without it, the proof
rule alone leaves a cluster with no master after a restart while its replicas are down (seen on a preprod
replication-manager: master up, its only replica down, ERR00012 and ERR00021 after the restart).
Code: `cluster/cluster_topo_saved_master.go`. Not merged: for Stéphane's review.

### What is saved: lastMaster, extended

No new field. `lastMaster` of `clusterstate.json` (written by the config-sync gate only, T25) already
carried the master seen when the whole cluster went down, which a full Galera start bootstraps. For the
targets whose master is the server its replicas replicate from (master-slave, ColumnStore, relay tier,
binlog server, PostgreSQL streaming and logical: `keepsSavedMaster`), it now carries the master armed by
the discovery, updated when the master changes (a failover, a switchover: T17), kept while the master is
lost, emptied by a deliberate action (a replication bootstrap or its cleanup, the unprovision of the
cluster). Removing a replica's link (reset-slave-all) does not empty it: the master stays the master
(rule 2) and is saved; and a cleanup that leaves a replica's link defined (it stops every channel and
removes none, T27) is followed by the proof of that link at the next pass, which arms and saves its master
again. Galera and the other targets keep their `lastmaster` as before. The in-memory `lastmaster`
pointer keeps its meaning (the master seen when the cluster went down, which the rejoin re-crowns): it is
not moved by this, so the rejoin's "rediscovering same master from last seen master" path acts in the same
situations as before (it would otherwise act on the minority after a split, and re-crown a contested
saved master without the checks below).

The key is always written now (`"lastMaster": ""` when there is none): its absence marks a state saved by
4.0.1 or before.

### The decision, at the discovery of a start or a reload, before any other arming

Taken once every server's check reached a verdict, read or failed, never on the isolated minority
(`IsFailedArbitrator`). The server check now records its verdict (`lastCheck`: none yet, read, failed;
`answeredLastCheck`): the monitor's state cannot say it, a standalone server stays Suspect while no master
is known. The first check of a new monitor only opens its connection pool and reads nothing: at a start or
a reload, the servers are read at the second pass (a first version decided on the first pass and lost the
upgrade decision on dev3, "no server answers"). A check with no verdict after 10 passes (a check past its
deadline) counts its server as not answering.

| The saved master | Decision |
|---|---|
| no longer a server of the cluster | dropped, WARN0389 |
| answers, replicates from a server | dropped, WARN0389 ("it replicates from X"); the replicas decide |
| answers, a replica answering does not lead to it (another root, a source outside the cluster) | dropped, WARN0389; the replicas decide |
| answers, every replica answering leads to it | armed (the proof of #2508), no state |
| answers, no replica answers, no contender | re-declared, CINF0044 (held 10 minutes) |
| answers, no replica answers, a contender | no master, ERR00146 while it lasts |
| does not answer | kept, decided once it answers; if the replicas prove another master meanwhile, dropped, WARN0389 |

A contender is a server answering, not a replica, read-write, and ahead of the saved master: it holds
transactions the saved master does not (MariaDB domain by domain, `gtidNotAheadOf`; MySQL and Percona
identity by identity, `gtidFirstAhead`; PostgreSQL primaries, a server without binary log or GTID, and two
flavors are not compared and count as contenders).

### The ambiguous case (to confirm with Stéphane)

Two standalone servers, no replica, the saved master answering, and another server promoted by hand while
replication-manager was stopped. Not decided by Stéphane. Implemented: the saved master wins unless another
server is read-write with a GTID ahead of it (it took writes the saved master does not have: arming the
saved master would leave them on a second writable server); then no master and ERR00146 asks the operator
to bootstrap replication or to make one of the two a replica of the other (or read-only). The decision is
taken again at every pass while owed: once the other server is read-only, or a replica of the saved master,
the saved master is re-declared; once the saved master replicates from the other, the other is proven.

### The upgrade (no lastMaster key)

A state saved by 4.0.1 or before has no `lastMaster` key when its cluster never went down (when it did,
the key names the master seen then, and it is decided as a saved master: possibly stale, the checks above
drop it when it replicates from the newer master). For that first decision only: the server answering
alone, not a replica, with no replica answering, is armed (CINF0045): what the discovery of those releases
armed from its binlog dump threads. Two servers answering, or a replica answering, arm nothing: the
replicas decide. Then the master is saved and the next start re-declares or drops it. No state file at
all (a new cluster, a working directory lost) is not an upgrade: the proof rule alone.

### Checked and not reused

- Crash records (`crashes` of `clusterstate.json`): a crash naming the saved master as the old master can
  predate a switchover back to it; what the servers show (their replication, their GTID) decides (F5).
- `failover-restart-unsafe`: unchanged. Its safe mode (a cluster down restarts on its last master only)
  is what the decision does: a saved master not answering is waited for. Its unsafe mode adds nothing at a
  restart: a server is armed only on proof or as the saved master.

### Limits

- The server_id is not saved (`lastMaster` is an address): another server answering at the saved address
  is not told apart.
- A saved master reprovisioned empty while replication-manager was stopped, its replicas down, is
  re-declared (as 3.1 armed it from its binlog dump threads).
- A relay tier whose intermediate replica does not answer: the replicas behind it lead to it, the saved
  master is dropped and the replicas decide (as #2508 does).
- A state of 4.0.1 whose `lastMaster` is stale (the cluster went down once, the master moved since: the old
  code cleared it only when the rejoin re-crowned it): decided as a saved master. Answering as a replica of
  the newer master, it is dropped and that master proven; answering standalone, the newer master ahead of
  it is a contender (ERR00146); not answering, it is waited for and the lone server rule of the upgrade does
  not run: no master until the replicas prove one, as 4.0.1 does.

### Tests

- Unit: `cluster/cluster_topo_saved_master_test.go`.
- Regtests, run by name on a master and its replicas: `testSavedMasterReplicasDown` (fails before the
  change), `testSavedMasterChanged` (switchover with the saved master frozen, `FreezeSavedMaster`),
  `testSavedMasterUpgrade` (`ForgetSavedMasterAsUpgrade`). A real restart of replication-manager: the same
  cases with the replicas stopped before the restart.
- The first-arming tests whose case is a cluster with no master (`testFirstArmingTwoStandalone`,
  `testFirstArmingDumpCountAlone`, `testFirstArmingSlotsAlone`) forget the saved master before their fresh
  start (`ForgetSavedMaster`): otherwise the fresh start re-declares the master the servers had, as a
  restart now does (for `testFirstArmingSlotsAlone`, the primary with its standby stopped).
