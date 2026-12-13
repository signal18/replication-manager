# First arming of a master: the replicas are the proof

Issue: #2508 (and #2544: the master back from Suspect, ERR00147). Code: `cluster/cluster_topo.go`
(`TopologyDiscover`), `cluster/cluster_topo_arming.go`, `cluster/srv.go` (`Ping`),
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

## Replicas that lead to different servers: ERR00147 (#2544)

While no master is known, replicas that lead to two servers or more arm nothing, as before, and the
discovery raises ERR00147 next to ERR00012: it names each server the replicas lead to, with its replicas
(`db1:3306 (replicas db2:3306, db3:3306), db4:3306 (replica db5:3306)`), so the operator sees which
servers are in conflict before bootstrapping replication or repointing replicas. ERROR, cluster level, HA
domain (the topology state machine). `masterFromReplicas` returns the servers with their replicas
(`replicaRoot`) and the discovery raises the state; a pass whose inference waits for a check still running
keeps it open (`PreserveState`). A replica whose source is outside the cluster, or a ring, is no conflict
of two servers: no state, as before.

## The master is kept, its state too: back from Suspect (#2544)

A check of the master that fails (a name lookup timeout, a refused connection) counts a failure and moves
the master from Master to Suspect; `failover-falsepositive-ping-counter` failures declare it Failed. When
the master answers before that, the server check (`Ping`, `isMasterBackFromSuspect`) sets it back to Master
and resets its failure count, nothing written on the server. Before, only the topology pass brought it
back:

| Monitor | Before | Now |
|---|---|---|
| Active, master with replicas attached | back to Master by the pass of the failed check, which re-arms the master it knows (`SetMaster`), the count reset at the next check | unchanged: that pass re-arms it, the next check resets the count |
| Active, master with no replica attached (no binlog dump thread) | Suspect for good, the count kept | Master again at the check that reads it, the count at 0 |
| Standby (arbitration) | Suspect for good, the count kept: `standbyDesignateMaster` keeps the master it knows as it is | Master again at the check that reads it, the count at 0 |

What it changes:

- The master pointer does not move: only its state and its count return to what they were. Not `SetMaster`:
  the master did not change, so no master change time is recorded (`MasterChangeTs`, the anchor of the
  rejoin guards, `srv_rejoin_guard.go`).
- A blip no longer adds to a count kept from an earlier one: before, the standby could declare a live master
  Failed after fewer failed checks than `failover-falsepositive-ping-counter` (one, after four earlier
  blips), and it showed the master down (`IsDown`) while it served.
- Unchanged: a master that reached Failed (its return goes through the unconnected state, the rejoin and
  the discovery, as before), the designated master of active-passive and the lone server (their own
  branch), Galera and group replication members (their own checks), the failover, switchover, election and
  rejoin decisions, the replication links (T27).
- Known and left as it is: the active's pass that re-arms a Suspect master records a master change time
  (`SetMaster` on a server that is not Master), once per failed check.

## Tests

- Unit: `cluster/cluster_topo_arming_test.go` (direct replicas, relay tier, a replica from outside,
  two roots with their replicas in ERR00147's text, a ring, no replica; the source by host, IP, bracketed
  IP, server id while connected, an alias, another port, an id 0, one lookup for an unresolvable name; a
  PostgreSQL standby; the targets; a check in flight; the hint once per change).
  `cluster/srv_master_back_test.go` (the master back from Suspect: active and standby, not another server,
  not a Failed master, not Galera or group replication). `utils/dbhelper/replication_postgres_test.go`
  (`TestParsePostgresConninfo`, the port-first connection string included; `TestPostgresSubscriptionSource`).
- Regtests, run by name (`regtest/test_first_arming_proof.go`): `testFirstArmingDumpCountAlone` (fails
  before the fix, passes after) and `testFirstArmingReplicaProof` (passes before and after: a master armed
  again within three ticks of a fresh start, replication running and with the replicas' IO threads
  stopped).
- Regtest `testStandbyMasterBackFromSuspect` (in the list run by `all`): one failed check of the master
  (the split-brain simulator's cut of this monitor's connection to it, lifted as soon as the check failed
  once), then it must be Master again within a tick of answering, its count at 0, the same master, no
  failover, no master change recorded on the standby. On an arbitrated pair it runs on the standby (the
  active skips it); a cluster without arbitration plays the standby, then runs the same blip as active. It
  fails before the fix on the standby (dev3, 2026-12-13: still Suspect, count 1, 15 s after the master
  answered).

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
