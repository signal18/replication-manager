# The database monitor (monitor_rdbms) in plugins/monitors/rdbms: its seam

Issue #2702. Status: design; step 1 (section 4) done. The maintainer's priority: the
database monitor first, the app monitors after.

## 1. What it is today

`ServerMonitor` (cluster/srv*.go) is the database monitor of MariaDB, MySQL, Percona and
PostgreSQL, and the cluster's central object at the same time:

- 55 non-test `srv*.go` files, about 40,000 lines, using about 400 distinct members of `Cluster`;
- about 320 fields, read and written directly by the HA paths: failover (`cluster_fail.go` alone
  reads about 120 distinct members), switchover, rejoin, election, arbitration, topology
  detection, and about 140 other non-test cluster files;
- its per-tick check, `Ping` then `Refresh` (srv.go, about 1,600 lines), interleaves four things:
  the engine reads (version, variables, status, replication channels, GTID, binary logs, users,
  processlist), the predicates over them (`Has*`/`Is*`, srv_has.go), the states (about 170
  distinct ERR/WARN codes set from srv*.go and cluster_chk.go), and actions (event scheduler on a
  failover, preserved variables files, jobs reconcile, binary log metadata).

The engines do not split by package: MariaDB, MySQL and Percona share every read, their
differences are version branches inside dbhelper (T1); PostgreSQL is the one real branch
(`IsPostgreSQL`, about 110 in dbhelper, about 100 in cluster). One package
`plugins/monitors/rdbms`, the PostgreSQL code beside the MySQL-family code in it, matches the code
as it is; a `postgresql` subpackage comes when its reads stop sharing the MySQL-family's
Observation.

## 2. Why it does not move in one pass

The HA paths read the server's fields directly. A package boundary at `ServerMonitor` would need
either an interface of about 300 methods (a delegating relay, refused) or every HA path rewritten
against a new interface at once: a change to failover, switchover, rejoin and election that the
HA rules allow only with its written case matrix and a lab run, never as a package move.

## 3. The seam: the common monitor contract

The database monitor is one product monitor under the contract every product monitor answers
(cluster/monitor.go `Monitor`, cluster/monitor_app.go `AppProductMonitor`; their plain data move
to `plugins/monitors` with the app monitors, PACKAGE_SPLIT.md). One contract and one registry for
every product, MariaDB/MySQL/PostgreSQL included; no verb of its own:

- **collect**: the cluster asks the monitor to refresh (`Check(ctx, target)`); what a product does
  underneath is its own business. For the database monitor it is the read part of today's
  `Refresh`: version, variables, status, the binary log position, users, events, processlist,
  plugins... on the pool the cluster keeps for the server (the target carries it, with the
  settings the reads depend on);
- **status**: what the product collected. For the database monitor its Observation (version,
  variables, status, replication status...), embedded in `ServerMonitor` so every field and
  predicate is promoted: the HA paths keep reading `server.Variables`,
  `server.HasGtidStrictMode()`, unchanged, and the JSON keeps its keys;
- **findings**: what its checks found, returned with the status like the app findings (key,
  severity, text); the cluster sets the states, exactly as today (T3/T5 in one place).

What stays in the cluster: `ServerMonitor` itself (the topology object the HA paths act on), the
connection pool and its lifecycle, every state write, every action (event scheduler, files,
jobs), the cluster-level checks (cluster_chk.go: they compare servers), `Row`, the replication
interface.

## 4. The steps, each a commit on develop with its golden

1. **Predicates** (done): golden `cluster/testdata/rdbms_predicates.golden.json`
   (44 engine predicates, 7 engine versions, every variable and status they read and every value
   they compare with), then `rdbms.Observation` embedded in `ServerMonitor` with the pure
   predicates moved onto it. No call site changes (promotion), no JSON change.
2. **Collect**: the reads of `Refresh` gathered into the database monitor's collect, applied by
   `Refresh` where they always were. Golden first: a whole `Refresh` of MariaDB, MySQL and
   PostgreSQL servers against a scripted database
   (`cluster/testdata/rdbms_refresh.golden.json`): what it read and wrote, the states, the server.
3. **Findings**: the per-server checks that read only the Observation and the settings move to the
   database monitor and come back as findings with its status; the cluster sets the states.
   Golden: the same.
4. **The common contract**: the database monitor registered beside the app product monitors, on
   the shared plain data of `plugins/monitors`.
5. **The HA actions** (design for the maintainer, never coded before his choice): section 6.

## 5. Proof of the boundary

```sh
go list -deps ./plugins/monitors/... | grep -x github.com/signal18/replication-manager/cluster   # empty
```

## 6. Two layers: the monitor collects, the HA actions have their own connection (for the maintainer)

The maintainer's rule: the failover, the switchover and the rejoin never use the monitor's
connection. They need the information to connect (host, port, user, credential, TLS, timeouts)
and open their own connection from it. So there are two layers, never one:

- **The monitor**: the common monitor contract (section 3): collect (refresh), status and
  findings, the states set by the cluster. It uses the monitor's connection pool, and its status
  holds no action.
- **The HA actions**: a distinct engine actions layer (fence writes, end sessions, flush,
  positions, promote, subscriptions...), opened by the failover, switchover and rejoin with their
  own connection, built from the server's connection information. It is not part of the
  monitoring interface nor of the Observation.

### The gap today

The HA code reuses the monitor's connection: `cluster_fail.go` calls `server.Conn`, the
monitor's pool, 18 times (`cluster.master.Conn` 8, `cluster.oldMaster.Conn` 3,
`cluster.vmaster.Conn` 3, `server.Conn` 3, `sl.Conn` 1). Only a few checks open a fresh
connection with `GetNewDBConn` (cluster_chk.go:779 and :1122). Across the HA files
(`cluster_fail*.go`, `cluster_topo*.go`, `cluster_chk.go`, `cluster_split*.go`, `srv_rejoin*.go`)
there are about 50 `dbhelper.X(server.Conn, ...)` calls and 8 hand-written PostgreSQL statements on
`server.Conn`, and the HA code branches on the engine to choose them. The maintainer calls this
very dangerous: a failover then shares the pool, the deadlines and the state of the monitor it
must not depend on (F2). Nothing of the target is coded; the HA paths are not touched until his
choice (section 4, step 4).

### The HA actions the calls would become

Inventory on develop, 2026-12-23 (file:line), grouped into the actions of the HA layer, MariaDB /
MySQL and PostgreSQL side by side. Each would run on the HA layer's own connection.

| HA action | MariaDB / MySQL today | PostgreSQL today |
|---|---|---|
| **Fence writes** (read-only on/off) | `SetReadOnly` srv_rejoin.go:1140; `SetMaxConnections` cluster_fail.go:393, 1758 | default_transaction_read_only through `server.SetReadOnly` (already a server method) |
| **End client sessions** | `KillThreads` cluster_fail.go:294 | `PostgresTerminateClientBackends` cluster_fail_postgres_logical.go:138 |
| **Flush / freeze** | `FlushTables` cluster_fail.go:281; `FlushTablesNoLog` cluster_fail.go:95, 1581; `MariaDBFlushTablesNoLogTimeout` cluster_fail.go:88 | none (no equivalent) |
| **Long-running writes guard** | `CheckLongRunningWrites` cluster_fail.go:616, 642; `GetLongRunningWrites` cluster_fail.go:664 | none (a gap: no guard) |
| **Write position** (where the source is) | `GetMasterStatus` cluster_fail.go:233, srv_rejoin.go:1427 | `pg_current_wal_lsn()` raw, cluster_fail_postgres.go:395 |
| **Received / applied position** (where a replica is) | read from the slave status (Replication.Row) | `PostgresReceivedLSN` cluster_fail_postgres.go:131, 205; `pg_last_wal_replay_lsn()` raw, cluster_fail_postgres.go:403; `PostgresDDLLogMaxID` cluster_fail_postgres_logical.go:352 |
| **Binary log reset / rotate** | `ResetMaster` cluster_fail.go:224; `FlushBinaryLogsLocal` cluster_fail.go:229 | none (WAL) |
| **GTID state** | `SetGTIDBinlogState` srv_rejoin.go:659; `GetVariableByName` (GTID variables) srv_rejoin.go:636, srv_rejoin_flashback_drop.go:162 | none |
| **Replicas attached** | `GetBinlogDumpThreads` srv_rejoin_flashback_drop.go:176 | `pg_stat_wal_receiver` raw, cluster_fail_postgres.go:290 |
| **Consistency checks** | `HaveErrantTransactions` cluster_chk.go:1321-1322; `HaveExtraEvents` srv_rejoin.go:1297; `GetTableChecksumResult` cluster_chk.go:924, 928; `CheckSlavePrerequisites` cluster_fail.go:1427 | `PostgresSubscriberCaughtUp` cluster_fail_postgres.go:407, cluster_fail_postgres_logical.go:143 |
| **Role read** (is it a standby) | the slave status / read_only (Observation) | `pg_is_in_recovery()` raw, cluster_fail_postgres.go:310, 336, 354, 400 |
| **Promote** | `Replication.Promote` (RESET SLAVE ALL on the channel) + fence off | `PostgresSetPrimary` cluster_fail_postgres.go:151 (pg_promote) |
| **Event scheduler** | `SetEventStatus` cluster_fail.go:694, 1728 | none |
| **Logical subscriptions** | n/a | `PostgresEnsurePublication` cluster_fail_postgres_logical.go:67; `PostgresDropSubscription` :72, :244; `PostgresSubscriptionName` cluster_fail_postgres.go:406, cluster_fail_postgres_logical.go:240, 267; `PostgresDropReplicationSlot` :288; `PostgresSubscriptionNeedsRefresh` :362; `PostgresRefreshSubscription` :366 |

What the replication plugin interface (`cluster/replication.go`, `Replication` and
`ReplicationPlugin`: one interface, a link type is a plugin) already covers:

- the link verbs: `Start/Stop`, `Start/StopCopyEvents`, `Start/StopApplyEvents`, `ResetPositions`,
  `SetPosition`, `SkipEvent`, `ChangeSource`, `Promote`, `Remove`, `Rejoin`, `Configure`,
  `RotateCredential`, `Status`, `WaitCaughtUp`. The HA code already calls them for the native
  MariaDB/MySQL channels; they too run today on the target's monitor connection (`server.Conn`),
  the same gap;
- not yet: the PostgreSQL logical subscription calls above are link verbs too (`Create` on the
  source side = `PostgresEnsurePublication`; `Remove` = `PostgresDropSubscription` +
  `PostgresDropReplicationSlot`; `Rejoin`/refresh = `PostgresRefreshSubscription`; `WaitCaughtUp`
  = `PostgresSubscriberCaughtUp`; `Promote` = `PostgresSetPrimary` for streaming). They belong on
  the PostgreSQL replication plugin;
- what is the server's and not a link's (fence, sessions, flush, write position, binary log reset,
  GTID state, consistency checks, event scheduler, the role read) is the HA actions layer's, one
  verb each for MariaDB/MySQL and PostgreSQL, never the monitor's.

`dbhelper.SendQuote` (cluster_chk.go:846) is a pure quoting helper, no connection.
