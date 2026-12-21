# First arming of a master: the replicas are the proof

Issue: #2508 (ERR00147: #2544). Code: `cluster/cluster_topo.go` (`TopologyDiscover`),
`cluster/cluster_topo_arming.go`, `utils/dbhelper/replication_postgres.go` (PostgreSQL subscriptions).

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
- **Active of an arbitrated pair, after its peer failed over alone** (#2538): the elected master may have no
  replica (its old master, its only replica, is down), so no replica proves it. When no replica answers, the
  active takes the master its peer elected in its last failover or switchover, if that server answers,
  replicates from no server and no other server answers (`masterFromPeerElection`,
  HEARTBEAT_AND_ARBITRATION.md, "A restart of the active after its peer failed over alone").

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

## A server the replicas lead to that is down: kept as the failed master, never set Master (#2677)

The inference reads every replica of the cluster, an ignored one included: a child cluster's server
replicating from the master (listed here as an ignored server) and a replica in
`db-servers-ignored-hosts` prove the master like any other replica. That is unchanged, and it is what
arms a live master whose only running replicas are ignored after a start or a reload (a master with
one reporting replica the operator never wants promoted; a parent whose own replicas are down while
its child replicates from it).

What changed is what the discovery does with the server the replicas lead to
(`setMasterFromReplicas`):

- it answers: it is armed, set Master, as before;
- it is down for the failure detection: Failed or refused (`IsFailed`), or its last check failed with
  its failures at `failover-falsepositive-ping-counter` (`DatabaseDown`): it becomes the master again
  (the same pointer as before) but is **not set Master**. Its state and previous state stay as the
  detection set them, no promotion time is recorded, and the start guard of the election
  (`HaveNoMasterOnStart`) is not lifted. A count left from before a check that answered is no
  failure: a Suspect server keeps its count until its state changes.

### Why

A parent cluster whose master and own replicas are down while a child cluster's server still
replicates from the master. At every pass `TopologyClusterDown` found no live replica of the
cluster's own (`aliveSlaves` leaves ignored servers out) and dropped the master; the inference then
found it again through the child's link and set it Master. The dead master read Master in the GUI,
the failover never saw a failed master and ERR00002 (waiting for a manual failover) never opened. A
cluster stop and start hit it: the stopped master was not restarted and the stop's hold was lifted too
early (worked around in the stop and start code, which reads the failed checks: `DatabaseDown`).

Now the dead master reads Failed: in manual mode ERR00002 opens; in automatic mode the failover sees
the master failure (with every replica of the cluster's own down there is no candidate, as without a
child). When the master comes back its check reintroduces it (its previous state is Failed) and the
discovery arms it again as the last non-replica server, opened to writes by the active as before.

Two other fixes were weighed and left out:

- Inference from the replicas `aliveSlaves` counts only: a master whose only running replicas are
  ignored would no longer be armed after a start or a reload (nothing else arms a server while no
  master is known: a standalone server stays Suspect), the cluster left with no master (ERR00012).
- The inference arming nothing when the server is down: `FailedMasterDiscovery` would then point the
  master at it through the child's link and set its previous state Master at every pass. Each pass's
  failed check would read Master to Failed (an alert, the state script, the proxies updated), and a
  master back before its own replicas would stay Failed (the return path reintroduces a server whose
  previous state is Failed).

Unchanged: while no replica of the cluster's own is alive, `TopologyClusterDown` drops the master and
saves it as the last seen master at every pass, as before, and the inference finds it again in the
same pass.

## The master is kept, its state too (#2544)

Once armed, the master stays armed; a short failure of its check (Suspect, fewer failures than
`failover-falsepositive-ping-counter`) does not unarm it, and the last-non-slave branch of the discovery sets
it master again at every pass, on a standby as on the active (the standby's side restored by #2544):
`MASTER_BACK_FROM_SUSPECT.md`.

## Tests

- Unit: `cluster/cluster_topo_arming_test.go` (direct replicas, relay tier, a replica from outside,
  two roots with their replicas in ERR00147's text, a ring, no replica; the source by host, IP, bracketed
  IP, server id while connected, an alias, another port, an id 0, one lookup for an unresolvable name; a
  PostgreSQL standby; the targets; a check in flight; the hint once per change; a child's server and an
  ignored replica proving the master; the server the replicas lead to armed when it answers, kept
  Failed, refused or Suspect when its checks fail, a short failure and a count left from before arming
  it; the dead master of #2677 found through the child's link and kept Failed).
  `utils/dbhelper/replication_postgres_test.go`
  (`TestParsePostgresConninfo`, the port-first connection string included; `TestPostgresSubscriptionSource`).
- Regtests, run by name (`regtest/test_first_arming_proof.go`): `testFirstArmingDumpCountAlone` (fails
  before the fix, passes after) and `testFirstArmingReplicaProof` (passes before and after: a master armed
  again within three ticks of a fresh start, replication running and with the replicas' IO threads
  stopped).
- The master back from Suspect: `MASTER_BACK_FROM_SUSPECT.md` (unit test, regtest `testStandbyMasterBackFromSuspect`).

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
