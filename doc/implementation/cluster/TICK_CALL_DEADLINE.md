# The monitoring tick: no call waits past the connect timeout, #2616 (3.1 of #2615)

## The rule

A call the monitoring tick makes to a database server returns within `db-servers-connect-timeout`
(`Conf.Timeout`, 5 s when unset), read through one helper, `Cluster.dbConnectTimeout`. A server that a
network partition cut off costs the tick that much at most. Before this change it could cost the read
timeout of the server's pool (`db-servers-read-timeout`, an hour by default). No new parameter and no
default change.

## Why

During a real partition the isolated monitor stopped monitoring for the whole split. A goroutine dump taken
30 s into the split showed each cluster's tick in IO wait on:

```
Cluster.tickBody -> CheckFailed -> isFoundCandidateMaster -> electFailoverCandidate
  -> isSlaveElectable -> dbhelper.CheckSlavePrerequisites -> db.Ping()
```

The ping ran on the replica's pooled connection with no deadline, so it inherited the pool's read timeout.
That tick ran no arbitration, no minority fail-safe and no state change until the heal. In the lab (one
site isolated for 61 s, ProxySQL in front, a write every 0.5 s), the old master and the new one were both
writable for 16 to 25 s during the split, on every release tested from 3.1.30 to 4.0.5. The check has
run at every tick since 2017, and the read timeout dates from the same year. The split-brain regtests
never cut the network: their simulator (`cluster_splitbrain_simulator.go`) fakes the loss inside the
monitor, so they could not see it.

## The bounded calls

| Call on the tick | Where | How |
|---|---|---|
| Replica prerequisites of the candidate election | `isSlaveElectable` -> `dbhelper.CheckSlavePrerequisites` | `PingContext`, then the `LOG_BIN` row of the same variables table as before (`GetVariableByNameToUpperContext`), under one deadline. The meaning is unchanged: OFF is not electable, and a read that fails says nothing. PostgreSQL: the ping only, as before. A replica without a pool or a version is not electable. |
| A replica the last check could not connect to | `isSlaveElectable` | Not pinged again. It raises ERR00040 and the log line of a failed ping. See below. |
| The fresh-node check of a StandAlone server the last check could not connect to | `checkFreshNodeStates` | Not read. The server counts as not fresh, not connected, and raises WARN0237 when the automatic reseed is on, as a failed read did. The other callers of `CheckFreshNode` (rejoin, backup) are unchanged. |
| Errant transactions (MySQL GTID) | `IsNotHavingMySQLErrantTransaction` -> `dbhelper.HaveErrantTransactions` | `QueryRowxContext`. |
| Minority fail-safe: the master read-only | `arbitratorMinorityFailSafe` -> `ServerMonitor.SetReadOnlyContext` | `dbhelper.SetReadOnlyContext`, `SetSuperReadOnlyContext`, `PostgresSetDefaultReadOnlyContext`. |
| Minority fail-safe: the read-lock freeze (opt-in) | `arbitratorMinorityFailSafe` -> `FreezeWithReadLockContext` | The statement opens the session, bounded by ctx and the DSN's connect timeout. A deadline that fires after the lock was taken closes the connection, which releases the lock. |
| External false-positive probe (opt-in) | `isExternalOk` | An HTTP client with the timeout. |

The former functions remain as wrappers with `context.Background()`, so each has one implementation.

### Why the election skips a replica the check could not connect to

Bounding the ping alone was not enough. The election pings every replica in turn, at every tick, so with
two replicas cut off the tick of the isolated monitor took about 15 s. The fail-safe needs three
consecutive unreachable answers from the arbitrator (`arbitration-verdict-streak`), so it came after the
61 s split. The server check has just tried the replica within the connect timeout. When it could not
connect, the ping on the pool cannot succeed in a partition, and outside one it would only succeed if the
replica came back in the same tick. The check's verdict is split:

- `serverCheckFailed`: the check could not connect.
- `serverCheckUnread`: the check connected but could not read the server (Refresh failed).

Only `serverCheckFailed` skips the ping. A replica that was connected but not read is pinged as before,
bounded. `answeredLastCheck` (`serverCheckRead`) is unchanged.

Some checks connect and then return before reading the server: the pool was just assigned, or a failover
is running. Before, such a check kept the last verdict. It now turns a `serverCheckFailed` verdict into
`serverCheckUnread` (`connectedNotRead`) and leaves any other verdict as it was. So a replica that answers
again is pinged by the election from its first connecting check on, a failover included. A replica whose
checks still cannot connect is skipped until one connects.

### Why the fresh-node check skips the same servers

When the minority fail-safe cannot reach the cluster's master, it still leaves that master StandAlone
(the master it detaches). The fresh-node check reads every StandAlone server at every tick, on the
server's pool and without a deadline. In the lab, one cluster had all its servers on the other side.
Its tick on the isolated monitor stopped in `GetSystemCatalogAge` from its fail-safe until the heal, and
it would have stayed there for the read timeout in a longer split. The check could not connect, so the
reads are skipped.

## Not changed

| Call | Why |
|---|---|
| The server check (`Ping`, `Refresh`) | Its connect is bounded by the connect timeout (the DSN's `timeout=`). On 3.1 the tick waits for the checks without a deadline: see "3.1 only" below. |
| The arbitrator report and election | They already have a client timeout. |
| The peer reads | Their session has a 5 s client timeout. |
| MaxScale maxinfo | Its client has a timeout. |
| The heal reconciliation (#1591) | A separate subject. |

### Remaining exposure

Some calls on the tick are still made without a deadline on a server that answered its check in the same
tick. A partition that starts between that check and one of these calls holds the tick on the call until
the heal or the read timeout. Two examples:

- the fresh-node reads of a StandAlone server that answered;
- the read-only switches of `TopologyDiscover` on the master;
- the ProxySQL refresh of the tick, whose admin calls wait for the ProxySQL client's 5 s dial and 15 s read
  once its connect succeeded (seen once in the lab, see below).

A server whose check failed is never read this way. Bounding every call of the tick, for example with one
context per tick, is a separate change: #2619.

**3.1 only.** `TopologyDiscover` waits for the server checks of the tick without a deadline (`wg.Wait`).
The 4.0 line waits for each check at most until its deadline. On 3.1, a server cut off while its check is
reading it (after the connect, which is bounded) holds the tick until the read timeout. That is a race with
the start of the partition. Bounding it means bringing the 4.0 check deadline to 3.1, which is a separate
change.

## PostgreSQL

With lib/pq a deadline bounds two things: the connect (also bounded by `connect_timeout`, which the
monitor's DSN sets to `db-servers-connect-timeout`) and the wait for a connection from the pool. It does
not interrupt a statement already in flight on an open connection. At the deadline, lib/pq marks the
connection bad and sends a cancel request on a new connection, whose dial is bounded by 10 s. The
statement returns when the server answers or when the TCP stack gives up. The MySQL driver closes the
socket at the deadline instead. On PostgreSQL, then, a standby cut off after its connection was opened can
still hold the call. Bounding the PostgreSQL socket itself (for example `TCP_USER_TIMEOUT` on the pool's
dialer) is a separate change. `PostgresExecReadWriteContext` does not send its session reset once ctx has
run out, because lib/pq closes the connection of a cancelled statement.

## Tests

- `utils/dbhelper/tick_deadline_test.go` uses a fake server that accepts connections and never answers,
  behind a pool with a 3600 s read timeout. Each call returns within its deadline: the replica
  prerequisites (MariaDB, and PostgreSQL for the connect), the errant-transaction check, and the read-only
  switches (MariaDB/MySQL and PostgreSQL). `TestCheckSlavePrerequisitesLogBin` checks that the `LOG_BIN`
  meaning is unchanged.
- `cluster/tick_deadline_test.go` runs the candidate election (a replica that was read, one connected but
  not read, one the check could not connect to, with its ERR00040) and the minority fail-safe, each within
  the connect timeout.

## Lab proof

The lab is a two-site pair (main and DR monitors, an arbitrator on the DR side, ProxySQL, a write every
0.5 s). The main site is isolated for 61 s with iptables. Goroutine dumps of the isolated monitor were
taken every 2 s from 20 to 44 s into the split.

Results on the final code, three runs per line. The 4.0.5 and 3.1.57 release heads carry the fix. Runs 1 and 2 predate the last code commit (the stale-verdict fix), which does not change this scenario.

| Line | Run | Tick goroutines in IO wait (20 dumps, 20-62 s) | Fail-safe: tested cluster / cut cluster | Both writable during the split | Both writable after the heal | Acknowledged writes lost |
|---|---|---|---|---|---|---|
| 4.0.5 + fix | 1 | none | +50 s / +43 s | 9.3 s | 0 s | 0 |
| 4.0.5 + fix | 2 | none | +52 s / +43 s | 11.7 s | 0 s | 0 |
| 4.0.5 + fix | 3 | none | +47 s / +39 s | 6.7 s | 0 s | 0 |
| 3.1.57 + fix | 1 | none | +46 s / +38 s | 6.0 s | 0 s | 0 |
| 3.1.57 + fix | 2 | none | +45 s / +39 s | 5.0 s | 0 s | 0 |
| 3.1.57 + fix | 3 | the election ping, 2 dumps (bounded, 5 s) | after the split / +39 s | 21.4 s | not ended | 135 on the DR's master only |

- **The tick.**
  - In every dump, each tick goroutine is either sleeping between ticks, waiting for bounded work of its own tick, or, once, in the bounded election ping.
  - The goroutines seen in IO wait across consecutive dumps are bounded connects only: the server check's connect, a ProxySQL connect inside a server check (5 s dial and 15 s read), and an on-premise SSH connect.
  - Each cluster made an arbitration attempt at least every 12-19 s of the split, up to the heal. Before the fresh-node skip, the cut cluster made none from its fail-safe to the heal (23 s).
- **During the split.**
  - The DR promotes 40-41 s after the cut. The isolated monitor sets its master read-only 45-52 s after the cut.
  - That delay is the split-brain detection (20-29 s) plus three unreachable arbitrator answers, at the pace of the isolated tick (6-9 s, most of it the bounded checks of the cut servers).
  - Closing those 5-12 s would mean changing that timing, which is not this change.
- **3.1.57 run 3.** The tested cluster's first tick after the cut was held about 35 s by its ProxySQL refresh. That refresh had connected just before the cut, and each of its admin calls then waited for the ProxySQL client's own 15 s read timeout and 5 s dial.
  - The split brain was seen at +49 s, the fail-safe came after the split, and the heal ended as before the fix: two writable masters.
  - This is the remaining exposure described above (a call made after a successful connect in the same tick), here bounded by ProxySQL's timeouts and not by the read timeout. It is tracked in #2619.
- **At the heal.**
  - In the other five runs, the old master stays read-only and out of the writer hostgroup, and the main takes Active back with the DR's master. In one 4.0.5 run, the active knew no master at the end of the observation.
  - The old master is not always rejoined in this lab: there is no backup to reseed from, and its position can be invalid on the new master.
  - A transaction found on the old master alone is captured as lost events and was never acknowledged.
- **Before the fix** (same harness): both writable 16-25 s during the split, and the fail-safe never ran during it. At the heal there were two writable masters that never ended, on 4.0.4, 4.0.5, 3.1.49, 3.1.50 and 3.1.57.
- **The heal reconciliation (#1591)** is not changed. One intermediate 3.1.57 run, with the fail-safe working, still ended with the main keeping its old master and opening it again after the heal.
