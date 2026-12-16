# Replication user at provisioning (#2360, #2628)

## Problem

The OpenSVC and Kubernetes database containers receive one credential: `MYSQL_ROOT_PASSWORD`.
Nothing else created the replication user. So a cluster whose `replication-credential` is not the
database user (`db-servers-credential`) never replicated: the replicas retried with IO error 1045,
and ERR00007 ("must have REPLICATION SLAVE privilege") stayed open on every server.

It worked only when replication ran as root, the default (`replication-credential = root:mariadb`),
or when the database-app path copied the database credential into it.

## Where it runs: once, in the common provisioning, for every orchestrator (#2628)

`Cluster.Bootstrap()` (`cluster/prov.go`) is the provisioning: `ProvisionServices()` brings the
services up, then `Bootstrap()` bootstraps replication. A backend (OpenSVC, Kubernetes, on-premise,
localhost, SlapOS, reached through the orchestrator interface) only gets the machine or container up
and the database started, then reports done. What every backend needs after that runs once, in
`ProvisionServices()`, in this order:

1. the backends report, one result per server; the provision cookie of a server is set when its
   backend reported it done (unchanged);
2. `WaitDatabaseCanConn()`: every database answers (bounded by `monitoring-wait-retry` x the ticker);
3. `afterDatabasesProvisioned(servers)` (`cluster/prov_replication_user.go`): the replication user on
   each database server this provisioning brought up;
4. the proxies; then `Bootstrap()` bootstraps replication.

`Bootstrap()` is only called from repman provisioning paths: the services provision API, a child
cluster, the regtest harness. It is never called on a database repman did not create (F1).

Before #2628 the step lived in three places: inside the localhost backend (on its first start, on the
root socket), in `Bootstrap()` for the other backends, and an on-premise copy was being added. The
`Bootstrap()` copy picked its servers by their provision cookie and skipped every server whose
`IsMaxscale` was set; see "Which servers".

It is skipped when:

- `prov-db-create-replication-user` is off (T14; on by default, a GUI switch in the dynamic settings);
  the localhost copy ignored the switch, the common step honours it;
- there is no replication credential, or its user is the database user, which already exists
  everywhere;
- the topology is active-passive, or the cluster has one server: no replication, the same gate as
  the replication bootstrap that follows.

The provisioning of one server (`InitDatabaseService`: the add-server action, the rolling reprovision
of the action workflow) does not run the step: its reprovision is followed by a reseed, which brings
the master's accounts, and changing what a reseed starts from is an HA change of its own. The
localhost backend used to create the user there too; it no longer does, like every other backend.

## Servers not reachable yet

The servers were just provisioned: a name may not resolve, or a port may not answer, yet. A dev
instance on MySQL 8.0.41 had db3 still missing from DNS 36 s after the provision began.
`WaitDatabaseCanConn` did not catch it, because it only checks that a connection object exists,
and db3 still had one from its previous life. db3 got no account and its replica never connected.

So each server is tried again until it answers, every monitoring tick, within the budget of
`WaitDatabaseCanConn` (`monitoring-wait-retry` x the ticker). Only "cannot reach it yet" and "engine
not known yet" are retried; an error from the server itself is final. While retries remain the
failure is logged at debug; the last attempt logs it as a warning.

## Which servers (F1)

The user is created on the servers this provisioning brought up: the list `ProvisionServices` handed
to the backends (the cluster's own servers, `ownServers`, in the Galera order), passed to the step,
never re-derived from a marker file. The step runs only when `WaitDatabaseCanConn` saw every one of
them answer; a provisioning where one failed returns before it.

These servers are databases repman itself provisioned. A `ServerMonitor` starts with
`IsMaxscale = true` until its first successful read (`newServerMonitor`: no command is sent to a
server before it is discovered), and the failover state of the provisioning keeps the monitor from
reading the servers, so right after a provisioning a filter on `IsMaxscale` skipped every server:
"created on 0 of 0", then IO error 1045 and ERR00007 (#2627). The guard stays for every discovered
server; it does not apply to the servers repman just created. A summary line gives "created on N of
M provisioned servers", and the servers where it failed are named.

The engine is read with `SELECT version()` on the dedicated connection. The monitor's `Refresh()`
is never called, because it would race the monitor loop on the server's state.

## Every node, outside the binary log

The user is created on **every** server, each on its own, with `SET SESSION sql_log_bin=0`:

- **Every node:** any of them may be promoted by a failover and must then accept the replicas.
- **Outside the binary log:** created on the primary with logging on, the account would be a
  transaction that replicates. A replica that already holds it would stop on it, and a node that
  creates it on its own would carry an errant GTID.

`sql_log_bin` is a session setting, so the work runs on a connection of its own. That is a
`GetNewDBConn()` pool closed afterwards, never the monitor's pool. The helper also sets
`sql_log_bin=1` back.

## One helper per engine (T1/T23)

`dbhelper.CreateReplicationUser(ctx, conn, version, host, user, password)` takes the engine from the
server's version:

| Engine | Statements |
|---|---|
| MariaDB | `SET SESSION sql_log_bin=0`; `CREATE USER IF NOT EXISTS 'u'@'%' IDENTIFIED BY PASSWORD '<hash>'` (the hash, never the password, #2024); `GRANT REPLICATION SLAVE ON *.*`; `sql_log_bin=1` |
| MySQL, Percona | Same, `IDENTIFIED BY '<password>'`. The 8.x `caching_sha2_password` default is handled on the replica side (#2218, `GET_SOURCE_PUBLIC_KEY`). |
| PostgreSQL | `CREATE ROLE "u" WITH REPLICATION LOGIN PASSWORD ...` when the role is absent, `ALTER ROLE "u" WITH REPLICATION` when it exists. No binary log; `pg_hba` stays with the provisioning. |

On every engine:

- **Grant:** `REPLICATION SLAVE` is the alias of `REPLICATION REPLICA` on MariaDB 10.5+ and MySQL
  8.0.22+.
- **Existing account:** it keeps its password. Only the grant is added, if it was missing.
- **Engine not known yet:** a server never read is read once (`Refresh`). If its engine is still
  unknown, or its version read failed, it is skipped with a warning, never sent another engine's SQL.
- **Host:** `%`, since the replicas connect from addresses the provisioning does not know.

## Logging (F10/F11)

- **SQL log:** the statements go to the SQL log with the password masked.
- **Success:** an INFO line names the user, the server and the statements.
- **Failure:** a WARN line names the user and the server, and the server keeps **WARN0390**
  (`ErrReplicationUserNotCreated`, HA domain, server level): the user, the server, the reason, never
  the password (T3, F7). The bootstrap goes on; ERR00007 names the consequence. WARN0390 is a WARNING,
  not an ERROR: an ERROR in the HA state machine stops the topology discovery (`CanMonitor`), and the
  replica that cannot connect is ERR00007 already.
- **WARN0390 goes** when a later provisioning creates the account, when the server is unprovisioned
  (`ForgetInstance`), or when the monitor sees the account with its replication grant on the server
  (`CheckPrivileges`, `monitoring-check-grants`): what is observed wins over what was reported (F5).

## Localhost provisioning

`prov_localhost_db.go` no longer creates the replication user (#2628): the common step does, over
TCP with the database user, as on every other backend. The first start of a localhost server grants
`all` to the database user on `localhost`, `%` and `127.0.0.1`; the last two now carry
`WITH GRANT OPTION`, as the first did, so the database user can grant the replication privilege, as
the root account of a container can. The grant statements are logged with the password masked
(F10). The other statements of that function are #2033.

## Tests

- **Engine branches:** `utils/dbhelper/replication_user_test.go` covers MariaDB (the hash is sent,
  logging is turned off then back on), MySQL (the password is sent, logging comes back after a failed
  CREATE USER), and PostgreSQL (a new role, an existing role). No logged statement holds the password.
- **Skip rules:** `cluster/prov_replication_user_test.go` covers the switch off, the replication user
  being the database user, and no credential; `TestAfterDatabasesProvisionedGate` one server and
  active-passive. No server is touched in any of them.
- **Servers not discovered yet (#2627):** `TestCreateReplicationUserOnServersNotYetDiscovered`, two
  servers with `IsMaxscale` set as `newServerMonitor` leaves them, a sqlmock each: the statements run
  on both, the discovery flag is untouched.
- **Failure state:** `TestCreateReplicationUserFailureIsAServerState` (a refused GRANT on one server:
  WARN0390 on that server only, with the reason, without the password; cleared again) and
  `TestCreateReplicationUserUnreachable` (a server that never answers).
- **Retries:** the same file checks that a server answering late is created on a later attempt, that one
  never answering gets a last attempt told so, and that a final error is not retried.
- **T13:** the gate is a provisioned cluster with a separate replication user, replicating after the
  bootstrap.

## Notes

- **Host `%`.** The account is open to every host, because the replicas connect from addresses
  the provisioning does not know. A deployment that wants it bound to a subnet changes the host
  afterwards; a configuration key for it can come later.
- **`super_read_only`.** On MySQL, `super_read_only=ON` would make `CREATE USER` fail. Fresh
  containers do not have it, and the failure would be a warning.
- **Localhost provisioning.** It now creates `'repl'@'%'` with the replication grant only, where
  it used to create the account on `localhost`, `%` and `127.0.0.1` with `ALL`. Replication
  connects over TCP, which `%` matches. The anonymous accounts that could match more specifically
  are dropped earlier in the same function. The localhost pool uses one connection, so its
  `sql_log_bin=0` applies to every statement.
- **Release notes.** The switch is on by default, so a re-bootstrap of an existing cluster with
  its own replication user now creates that user.
