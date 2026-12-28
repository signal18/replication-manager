# The database monitor (monitor_rdbms) in plugins/monitors/rdbms: its seam

Issue #2702. Status: steps 1 to 3 of section 4 done. The maintainer's priority: the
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

## 3. The seam

The orchestrators' pattern (SERVICE_DESCRIPTION.md): plain data across the boundary, a narrow set
of verbs, the cluster keeping what is the cluster's.

```go
package rdbms // plugins/monitors/rdbms, never imports cluster

// Observation: what one check read of a database server. Plain data, embedded in ServerMonitor
// so every field and predicate is promoted: the HA paths keep reading server.Variables,
// server.HasGtidStrictMode(), unchanged, and the JSON keeps its keys.
type Observation struct {
    DBVersion  *version.Version
    Variables  *config.StringsMap
    Status     *config.StringsMap
    PrevStatus *config.StringsMap
    // next steps: the replication channels, the GTID positions, the binary log position,
    // read_only, the users and grants, the processlist summary
}

func (o *Observation) HasGtidStrictMode() bool // ... the pure predicates (srv_has.go today)

// Engine: the reads of one engine family (F1), every call under ctx's deadline (F2), and its checks.
type Engine interface {
    // Refresh: the reads of the monitor's check (the read part of ServerMonitor.Refresh), in its order and under its conditions, each with
    // its statement and its error; it stops where the check stops (a failed variables read, a full
    // disk, a MaxScale relay). The cluster applies each read where it always did, so what the
    // refresh does between two reads sees the same values as before.
    Refresh(ctx context.Context, db *sqlx.DB, prev *Observation, s RefreshSettings) (*RefreshReads, error)
    // Checks: the findings of one group of checks on an observation; the cluster opens each as its
    // state (clusterError[Key] with Args, its severity, origin and level), exactly as before
    Checks(o *Observation, s Settings) []Finding
}

// RefreshReads: what one Refresh read, each read with its statement and its error; Refresh is the
// name repman always gave this phase (ServerMonitor.Refresh, T19), and the type names no other
// identifier. The Observation is what the server keeps.

type Finding struct { Key, Severity, From, Domain string; Args []interface{}; Text string }
type Settings struct { /* the group, the server URL and the few config keys the checks read */ }
```

What stays in the cluster: `ServerMonitor` itself (the topology object the HA paths act on), the
connection pool and its lifecycle, every state write (a finding becomes a state there, so T3/T5
stay in one place), every action (event scheduler, files, jobs), the cluster-level checks
(cluster_chk.go: they compare servers), `Row`, the replication interface.

The common monitor interface, when it is built, is derived from this seam: the database monitor
is the reference (Refresh, Checks, the findings, the states set by the cluster), and the app
monitors (Kafka, Redis/Valkey and every one added later) adopt it when they move to
`plugins/monitors`; their simpler contract (`AppProductMonitor.Check`) is reshaped to it, never
the reverse.

## 4. The steps, each a commit on develop with its golden

1. **Predicates** (done): golden `cluster/testdata/rdbms_predicates.golden.json`
   (44 engine predicates, 7 engine versions, every variable and status they read and every value
   they compare with), then `rdbms.Observation` embedded in `ServerMonitor` with the pure
   predicates moved onto it. No call site changes (promotion), no JSON change.
2. **Refresh**: the engine reads of `ServerMonitor.Refresh` gathered into `Engine.Refresh`, applied by `Refresh`
   where they always were. Golden first: a whole `Refresh` of MariaDB, MySQL and PostgreSQL servers
   against a scripted database (`cluster/testdata/rdbms_refresh.golden.json`): what it read and
   wrote, the states it opened and resolved, the files it saved, the server's fields.
3. **Checks**: the per-server checks of srv_chk.go that read only the Observation and the
   Settings move to `Engine.Checks`, the cluster opening the states. Golden: the states of step 2.
   Done: 27 settings and version checks, then the states of a failed read (ERR00073 events,
   ERR00075 processlist, ERR00014 and WARN0100 binlog dump threads, WARN0122 metadata locks) as
   the read groups of `Checks` (`Settings.Reads`), each opened where the cluster applies its read
   (a finding may name no server, `NoServer`, as ERR00073 always did); the PFS slow query consumer,
   the PostgreSQL WAL archiver and the ColumnStore probe read in `Refresh`, their states (WARN0232,
   ERR00142) checks. `pg_is_in_recovery()` stays in the native link read (the replication
   interface, cluster side). What stays in cluster/srv*.go writes or acts (enforcement, jobs,
   rejoin, backups), compares servers (privileges, grants, binlog budget) or is the connection's
   (TLS fallback, extra port).
4. **The HA interface** (design for the maintainer, never coded before his choice): what the
   failover, switchover, rejoin and election need of a server, as an interface the
   `ServerMonitor` answers; written with its case matrix.

## 5. Proof of the boundary

```sh
go list -deps ./plugins/monitors/... | grep -x github.com/signal18/replication-manager/cluster   # empty
```

## 6. Two layers: the monitor observes, the HA actions have their own connection (for the maintainer)

The maintainer's rule: the failover, the switchover and the rejoin never use the monitor's
connection. They need the information to connect (host, port, user, credential, TLS, timeouts)
and open their own connection from it. So there are two layers, never one:

- **The monitoring interface**: `Engine.Refresh` and `Engine.Checks`, read only (F1). It owns the
  monitor's connection pool. Nothing in it writes, and the Observation holds no action.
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

## 7. The app monitors adopt the interface (done, #2702)

The product monitors of the apps (ClickHouse, Elasticsearch, Kafka, Manticore, Memcached, PHP,
RabbitMQ, Redis/Valkey, RustFS) moved from `cluster/monitor_app_<product>.go` to
`plugins/monitors/<product>`, one package each, none importing the cluster. Their interface,
`monitors.Monitor` in `plugins/monitors`, is the database monitor's for a product:

```go
type Monitor interface {
    Product() string; ConfiguratorType() string; Graphs() []Graph
    Refresh(ctx context.Context, t Target) (*Status, error) // the reads, under ctx's deadline (F1, F2)
    Checks(st *Status, prev *Status) []Finding             // the findings of what Refresh read
}
```

`Refresh` builds the status of what it read and keeps what its checks need and the status does
not show in `Status.Observed` (never published); `Checks` returns the findings; `monitors.Check`
runs both and drops the observation; the cluster (`probeProduct`) publishes the status and opens
each finding as the app's state, debounced (`recordProductFindings`), in its domain
(`appProductStateDomain`), as before. The former `AppProductMonitor.Check` returned the status with
its findings already in it; each product's status builder was split in two (status, checks) with
the same values, the same findings in the same order. `AppProductStatus`, `AppProductTarget`,
`AppProductMonitor`... stay the cluster's names (aliases) of the `monitors` types. The binary links
the monitors through `plugins/monitors/builtin` (the server package, and the cluster tests).
Proof: the status goldens (`plugins/monitors/<product>/testdata`), the declarations golden
(`plugins/monitors/testdata`) and the cluster's states golden
(`cluster/testdata/monitor_app_states.golden.json`) byte-identical.

