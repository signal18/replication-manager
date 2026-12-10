# Replication filters: what the GUI shows and what the election checks

A server's replication may leave data out at two places, and repman reads both where the election
reads them (`isFailoverCandidate`, `cluster/cluster_chk.go`):

- **On a master, the binlog filters** (`SHOW MASTER STATUS`: `Binlog_Do_DB`, `Binlog_Ignore_DB`; MySQL
  8.4 `SHOW BINARY LOG STATUS`): what never reaches the binlog, so never any replica and never any
  CDC capture. Compared by `IsEqualBinlogFilters` (`check-binlog-filters`, default on).
- **On a replica, the replication filters**, per channel (`SHOW SLAVE STATUS`: `Replicate_Do_DB`,
  `Replicate_Ignore_DB`, `Replicate_Do_Table`, `Replicate_Ignore_Table`, `Replicate_Wild_Do_Table`,
  `Replicate_Wild_Ignore_Table`; MySQL's `Replicate_Rewrite_DB`; MariaDB's rewrites are the
  `replicate_rewrite_db` variable, not in its slave status): what the replica does not apply.
  Compared by `IsEqualReplicationFilters` (`check-replication-filters`, default on).
- **On a CDC publisher, its publish pattern** (`replication-plugin-publish-tables`): the same kind of
  filter, at the stream.

PostgreSQL has none of these: the block is empty there.

## The Filters block (card and expanded row, no column)

`Filters.jsx` shows only the non-empty ones: a master's binlog filters; on its replicas, "filtered
at the source" when the master has some; each channel's filters and rewrites; the publisher's
pattern; whether each election check is on. A replica whose filters differ from the master's
(`FiltersDiffer`, `srv_filters.go`, the election's own comparisons) says which; with the matching
check on it is not a failover candidate, and **WARN0374** (topology, server level) says so every
tick: the refusal was a log line of each election.

Fixed on the way: `SlaveStatus` tagged `Replicate_Wild_Do_Table` as `Replicate_Do_Wild_Table`, so
that filter was never read from a row.

## Filters on the master, per replica: MDEV-9345

MariaDB MDEV-9345 ("Replication to enable filtering on master",
https://jira.mariadb.org/browse/MDEV-9345; open, stalled, targeted at 14.1) would filter in the
binlog dump thread, before the events are sent, with per-replica-account rules that mimic the
replication filters, the binlog keeping every event (point-in-time recovery intact). Once MariaDB
ships it, a child cluster or a CDC capture could take its rules through its replication account
instead of a replica's filters or a publish pattern. Nothing is built for it now.
