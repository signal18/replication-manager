# Server variables read: the complete `gtid_executed`

## The defect

`ServerMonitor.Refresh` reads the variables of a MySQL or Percona 5.7+ server from
`performance_schema.global_variables`, whose `VARIABLE_VALUE` is `varchar(1024)`. A `gtid_executed` longer than
1,024 characters (many UUIDs after repeated failovers and reprovisions, or fragmented intervals) came back cut, and
everything made from it read a smaller set:

- `server.Variables["GTID_EXECUTED"]`: the errant transaction check (`IsNotHavingMySQLErrantTransaction`), which
  feeds `GTID_SUBSET` with it. A set cut inside a UUID is malformed (error 1772), the caller discards the error and the
  check passes: it saw no errant transaction.
- `GTIDExecuted`, `GTIDBinlogPos`, `CurrentGtid`: the election reference (`failedPrimaryGTIDFor`), the rejoin
  comparison, the API.

Measured on MySQL 8.0.46, 8.4.13 and Percona 8.0.46, 8.4.11: the column is `varchar(1024)` and the value is its first
1,024 characters; `SHOW GLOBAL VARIABLES` cuts it the same way.

## The correction

`dbhelper.GetServerVariables` / `GetServerVariablesCase` run the statement `GetVariables` / `GetVariablesCase` run, with
one difference: the value expression of the `GTID_EXECUTED` row is the server's own value.

```sql
CASE WHEN UPPER(Variable_name) = 'GTID_EXECUTED' THEN @@GLOBAL.gtid_executed ELSE Variable_Value END
```

- One statement, as before: the same round trips, no second read, no length threshold to keep in step with the column
  width. The result column is typed `MEDIUMTEXT`/`VARCHAR` by the server, not by the table; every other row is
  unchanged (measured: same rows, same values).
- Scope: only the monitored database server (`Refresh`, both its reads) opts in. ProxySQL, Spider and every other
  caller of `GetVariables`/`GetVariablesCase` run the statement they always ran, byte for byte (unit-tested). Only MySQL
  and Percona 5.7+ get the expression: MariaDB has no such variable (error 1193), PostgreSQL has no GTID, MySQL
  before 5.7 reads `information_schema`.
- The history is read whatever `gtid_mode` is now: a server with `gtid_mode=OFF` and an executed history returns it.
- Privileges: the read needs nothing the variables read does not (a USAGE-only user reads both).
- UPPER and case-preserving forms follow `GetVariablesCase` (`UPPER(...)` around the whole expression).

## Acquisition outcomes

On the checked path (the server read of a MySQL/Percona 5.7+ server) the reader is also checked to the end (`rows.Err()`, which the
legacy reader never looked at) and a read that failed returns no `GTID_EXECUTED`, whatever the stream had already delivered. The monitor
tells six outcomes apart:

| outcome | `GTID_EXECUTED` returned | error |
|---|---|---|
| a non-empty set | the set | no |
| a legitimately empty set (no GTID ever executed: the variable exists, empty) | `""` | no |
| the row is missing | absent | no |
| the query fails | absent | yes |
| the stream or a `Scan` fails before the row | absent | yes |
| the stream or a `Scan` fails after the row | absent (the delivered set was not acquired by a read that did not complete) | yes |

Only the checked path changes. The legacy reader, MariaDB, PostgreSQL and MySQL before 5.7 read and fail as they always did.

## The published snapshot

The GTID snapshot of a MySQL/Percona server is `GTIDExecuted` (the set), `GTIDBinlogPos` and `CurrentGtid` (the lists made from it) and
`HashUUID` (the hash of the server's UUID, the identity the election adds for the primary's own transactions; it is made with the same
function as the identities of the lists, and the election reads it with `GTIDBinlogPos`), with `server.Variables["GTID_EXECUTED"]`.
On the MySQL/Percona 5.7+ path `Refresh` publishes them together, from the one upper-cased variables read that acquired the set (`setMySQLGTIDSnapshot`), right
after that read and before the case-kept read, so that a failure of the case-kept read leaves them consistent with `Variables`.
After `Refresh` returns they describe the same read. Outside that path (MySQL before 5.7, an unknown flavor; MariaDB and PostgreSQL never used it) the GTID
fields and `HashUUID` keep their publication point, after the case-kept read, and neither the early publication nor the retention below applies. (Concurrent readers can still see `Variables` while it is rebuilt: its
`Clear` then `Store` is not atomic. That is existing and not changed here.)

When a read did not acquire the set (the outcomes with no `GTID_EXECUTED` above):

- Nothing of that read's set is published, and the snapshot of the last read that did acquire one stays: the fields keep it, and
  `Variables["GTID_EXECUTED"]` is made from that cached snapshot (not from what the map held). It is not fresh: nothing marks it as
  such, and no freshness policy is added.
- Before a first acquisition nothing is held: the fields stay at their zero value (the election reads that as "no reference"),
  `HashUUID` stays 0 and `Variables` has no `GTID_EXECUTED`. No empty set is manufactured as if it had been read.
- The only log is a debug line with the URL and no set. The rest of `Refresh` is not newly aborted by the absence of the row alone
  (a failed read returns early, as it did).
- A server that cannot be reached at all returns before the variables read (`Ping`): nothing changes.

The latest snapshot replaces the previous one; nothing accumulates.

### What the retained snapshot means for the errant check (source reading, not run)

`IsNotHavingMySQLErrantTransaction` reads `Variables` of the master (`SERVER_UUID`, `GTID_EXECUTED`, and through `HasMySQLGTID()`
`ENFORCE_GTID_CONSISTENCY` and `GTID_MODE`, which it checks independently) and `Variables["GTID_EXECUTED"]` of each replica. A read
that did not acquire the set can fail in two different ways, and the change treats them the same only for `GTID_EXECUTED`:

- **Complete query failure** (the statement fails, no row is delivered). `Variables` is emptied, as it always was. On the master
  side both `HasMySQLGTID()` variables are then absent, so the check returns early; that is unchanged by this change. On a replica
  whose read failed, the check now compares its last acquired set instead of an empty one (`GTID_SUBSET('', master)` passed
  silently).
- **Partial-read failure** (a stream or `Scan` failure after some rows). The partial-map contract is unchanged: the rows delivered
  before the failure are published in `Variables`. A partial map may already hold `ENFORCE_GTID_CONSISTENCY` or `GTID_MODE`, so
  `HasMySQLGTID()` can be true and the check can then run on the master with whatever the partial map holds. Its `GTID_EXECUTED` is
  the retained snapshot (absent before a first acquisition), never the set the failed read delivered; its `SERVER_UUID` and the other
  variables are whichever rows arrived (the order of the variables table decides), so the input of the check can be incomplete for
  reasons that have nothing to do with the snapshot. The change neither hardens nor alters that contract.

A retained snapshot is the last set a read acquired, and it can be stale. Stale is not safe by itself: after a reseed or a reset, a
topology change, when it is compared with a partial map, or when the two sets were sampled at different instants, it can raise a
warning the live set would not, or hide one it would. The change corrects the input of the check and of the election; the errant-check
algorithm, the partial-map contract and the freshness policy (none) are unchanged. The election reads the master's GTID fields, never
`Variables`.

## Tests

- `utils/dbhelper/status_variables_gtid_test.go`: legacy statements byte for byte; the engine/version scope; the
  six outcomes of the checked read and the unchanged legacy, MariaDB and MySQL 5.6 reads; a real server (`TEST_DB_DSN` and `TEST_DB_GTID_HISTORY=1`, disposable database only).
- `cluster/srv_gtid_executed_test.go`: `Refresh` on a mocked connection: the complete snapshot (set, lists, `HashUUID`,
  `Variables`); short and legitimately empty sets (acquired); the query failing, the stream or a `Scan` failing before or after the
  GTID row, and a missing row, each with and without a previous snapshot; the case-kept read failing after the upper-cased one;
  a later success replacing a retained snapshot; MySQL 5.6 and MariaDB unchanged.
