# The database monitor (monitor_rdbms) in plugins/monitors/rdbms: its seam

Issue #2702. Status: design; the first step (section 4) has its golden on develop. The maintainer's priority: the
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

// Engine: the reads of one engine family, read only (F1), every call under ctx's deadline (F2).
type Engine interface {
    Observe(ctx context.Context, db *sqlx.DB, prev *Observation) (*Observation, error)
    // Checks: the findings of one observation; the cluster opens each as its state
    // (clusterError[Key] with Args, its domain and level), exactly as the app findings
    Checks(o *Observation, s Settings) []Finding
}

type Finding struct { Key, Domain string; Args []interface{} }
type Settings struct { /* the few config keys the checks read, copied per call */ }
```

What stays in the cluster: `ServerMonitor` itself (the topology object the HA paths act on), the
connection pool and its lifecycle, every state write (a finding becomes a state there, so T3/T5
stay in one place), every action (event scheduler, files, jobs), the cluster-level checks
(cluster_chk.go: they compare servers), `Row`, the replication interface.

## 4. The steps, each a commit on develop with its golden

1. **Predicates** (golden recorded with this note, the move next): golden `cluster/testdata/rdbms_predicates.golden.json`
   (44 engine predicates, 7 engine versions, every variable and status they read and every value
   they compare with), then `rdbms.Observation` embedded in `ServerMonitor` with the pure
   predicates moved onto it. No call site changes (promotion), no JSON change.
2. **Observe**: the engine reads of `Refresh` gathered into `Engine.Observe`, the cluster copying
   nothing (the Observation is the fields). Golden first: a sqlmock-driven `Refresh` of a MariaDB,
   a MySQL and a PostgreSQL server, the server's JSON and its states recorded.
3. **Checks**: the per-server checks of srv_chk.go that read only the Observation and the
   Settings move to `Engine.Checks`, the cluster opening the states. Golden: the states of step 2.
4. **The HA interface** (design for the maintainer, never coded before his choice): what the
   failover, switchover, rejoin and election need of a server, as an interface the
   `ServerMonitor` answers; written with its case matrix.

## 5. Proof of the boundary

```sh
go list -deps ./plugins/monitors/... | grep -x github.com/signal18/replication-manager/cluster   # empty
```
