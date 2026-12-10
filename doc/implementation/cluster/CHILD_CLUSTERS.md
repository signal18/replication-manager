# Staging and child clusters created in one call (#1988, #1997)

A staging or child cluster is a cluster seeded from a parent and replicating from it, on
the parent's replication-manager (the seed reads the parent's backup locally). They share
one creation (`server/server_child_cluster.go`) and differ in two things:

| | Staging | Child |
|---|---|---|
| Purpose | the dev team tests on production data | test a migration (another release, later another storage engine) under the parent's real writes |
| Default name | `<parent>-staging` | `<parent>-child` |
| Databases (default) | 3 | 2 |
| Own `replication-source-name` | `staging` | `child` |
| `topology-staging` | on | off |
| After the seed | one replica detached (`RefreshStaging`): 1 Master, 1 Slave, 1 StandAlone, the proxy tracking the StandAlone for the dev team | every node keeps replicating: 1 Master, N-1 Slaves |

## Surface

- `POST /api/clusters/{parent}/actions/create-staging` and `create-child`, body
  `{name, dbImage, dbCount, confirm}`. `confirm=false` returns the plan (`ChildPlan`), `true`
  starts the creation (202).
- Rights: `cluster-staging` (staging) or `cluster-replication` (child) on the parent, ACL
  rules `/actions/create-staging` and `/actions/create-child`, and the cluster-creation
  authorisation of the add route (`clusterAddAuthorize`, Cloud18 self-service rules
  included).
- MCP `cluster-create-staging` and `cluster-create-child` call the route over the loopback
  with the caller's own credential (`CreateChildClusterAs`): the same checks as REST.
- GUI: cluster menu Provision > New Staging Cluster, New Child Cluster: the same modal
  (`CreateStagingModal`, `kind`), the plan or the refusal first, Create after a Check.
- The kinds of child come from the back end with each plan (`childTypes`, `childTypesOf`), one per
  **replication plugin type**, never a storage engine (01/12): the value is the plugin
  (`repl-mariadb-mariadb-native`, or `repl-mysql-mysql-native` under a MySQL parent, with the
  Staging option; `repl-mariadb-mariadb-cdc`; `repl-columnstore-columnstore-native`, topology
  columnstore), the label its manifest's ("Native", "MariaDB CDC", "ColumnStore native"). The
  MariaDB CDC kind carries the engine per index (InnoDB, Aria, TidesDB, RocksDB, ColumnStore, DuckDB,
  S3, packed Aria, `childEngines`, see CDC_CORE.md): ColumnStore is written by the MariaDB CDC plugin
  itself (a consolidated apply), DuckDB applied by its apply provider, the enterprise DuckDB plugin
  (the index still a link of the MariaDB CDC plugin, CDC_CORE.md "Engine apply providers"), S3 by its
  own enterprise plugin behind the scenes; none
  is a kind (one MariaDB child, every MariaDB engine, every
  stream in it). Each kind is enabled, or
  listed disabled with its reason: "plugin not installed on this instance", "requires the
  enterprise plan" (for the DuckDB and S3 engines, followed by the plugin that writes them),
  "engine not loadable". Never hidden. The user picks an engine, never a plugin.
  The child's engines are its own (fixed 30/11: they followed the parent's loaded plugins, so
  RocksDB needed the myrocks tag on the parent): an engine that is not built in is enabled when
  the engines bundle can load it on the image the child runs (`EnginesBundleLoads`: the bundle on,
  an official MariaDB image) or the parent's image already carries it, and the child gets the tag
  of each index's engine (`childEngineTags`: myrocks, tidesdb, mcs with localinfile, duckdb, s3, and `analytic` for any
  index: CDC_CORE.md) on top of the parent's
  tags at its creation; the plan lists them. A refused plan (confirm false: no logical backup on the
  parent, name taken...) still answers them: HTTP 400 with `{refusal, childTypes, action, plan}`
  (`writePlanRefusal`), the modal shows the reason, keeps every kind, the mode and the index rows
  editable, and the notes of the plan computed before the refusal. The missing logical backup is
  checked last (after the form is planned), so the other checks still run. `action` leads past
  the refusal (`childRefusal`), the refusal text kept:
  - `logical-backup` (no logical backup, or its file gone): "Take a logical backup now" runs the
    backup-logical action of the parent's backup server (`serverId`), then the modal asks the plan
    again every 20 s until that refusal is gone (30 min at most);
  - `backup-type`: the parent's backup-logical-type cannot seed (mysqldump or mydumper needed);
  - `capacity` (no room in the plan pot): where the quota is raised, `resource-manager-infra-quota-pct`
    in the global settings (Resources, Declared capacity, Quota, live), or in the configuration under
    /etc when it is set there (`immutable`, a restart), or lower the child's DBU.
  The modal's first plan is an empty form: missing tables (table mode) or indexes (index mode)
  are a note of the plan, refused only at the creation (confirm true).
- An analytic (CDC) child has a **mode** (`mode`, `childModeOf`): **table** (default), the
  `tables` pattern, each table keeping its schema and name on the child; or **index**, named
  `indexes` with the keys of `replication-plugin-index` (`name`, `sql`, `slaveSchema`,
  `slaveTable`, `targetEngine`, `partitionColumn`, `partitionPeriod`): a name and a SELECT each, `all`
  refused (the reserved stream name), no name twice, its engine one of the list and, for DuckDB and
  S3, its plugin installed and granted (`childIndexEngineOf`). The
  indexes are set on the child before its seed; in index mode the seed restores no backup of the parent and sets
  no channel from it (`seedAnalyticIndexChild`): the indexes are the child's whole data, each filled
  by its own init (a SELECT on a consistent snapshot of the parent) then the binlog. A child seeded
  before this kept its native channel: it is left as it is (T27), a new seed sets none. The MCP
  `cluster-create-child` takes `mode` and `indexes` (a JSON array). The child master's card shows
  the mode, and the tables or the index names.

## Plan checks, in order

1. The parent's logical backup (`Cluster.ParentLogicalBackup`): a backup server holding a
   logical backup of a type that can seed (mysqldump or mydumper) still on disk. Without it
   nothing is created (#1989).
2. The parent is not itself staging; it runs on OpenSVC or Kubernetes (new servers are
   provisioned); the name is a plain name not taken; `dbCount` 1 to 5.
3. Channels: the parent's `replication-source-name` and the child's own must differ.
4. Capacity, last (`childCapacityCheck`): the new cluster's reservation, DBU per node × `dbCount`
   (DBU profile) and the proxy's `prov-proxy-apu` (APU), must fit the plan pot plus what the
   clusters for sale hold above their floors (`ResourceManager.CanPlanIncrease`, the gate of every
   plan sold; the for-sale room behind `cloud18-self-service-clusters-can-consume-for-sale`,
   RESOURCE_MANAGER.md "The clusters for sale in the ledger"). The plan (confirm false, the
   MCP tools included: they call the route) and the creation run the same function, the creation
   again before `createCluster`, so an exhausted pot refuses both with the same message and
   creates nothing. Before, the plan said yes and the creation checked only a DBU delta over the
   default (`ChangePlanUnits`), never the new cluster's base reservation.
   Test: `TestChildCapacityCheckPlanAndCreation`.

## Two channels, two names

- Child master to parent master: the **parent's** `replication-source-name`, the same name on
  both sides (`ReseedFromParentCluster`, `parent.Conf.MasterConn`). The parent adopts the
  child master through it (`AddChildServers`) and lists the cluster as its child
  (`GetChildClusters`).
- Child master to child replicas: the child's own `replication-source-name`, set before the
  bootstrap. With the parent's name, the child master was seen as a Relay of an outside
  master and the cluster as masterless (dev3 regtest, ERR00002).

## Creation

Synchronous: `createCluster` (shared with the add route), then the parent's orchestrator,
orchestrator cluster, image (or `dbImage`), GTID domain (`prov-db-domain` = the CRC32 of the
new cluster's name, `ReplicationDomainOfName`: the parent's + 1 gave two children of one
parent the same domain, #2124), own `replication-source-name`, the parent's
`backup-logical-type`, the parent's `db-servers-credential` and `replication-credential`
(same name same password, staging doc: provisioned identical, nothing restored), the
parent as `replication-multisource-head-clusters`, `topology-staging` for a staging cluster;
`db1..dbN` and one proxy of the parent's type with the parent's proxy credential and login
user (the rendered ProxySQL declares admin and external, admin only connects locally); the DB
resource sized from the per-node DBU before the servers are provisioned
(`AlignDBResourceToPlan`, #2132), DBU per node through `ChangePlanUnits` after the servers.

On the parent's image, the child also gets the parent's dump, restore and binlog client paths
(`backup-mysqldump-path`, `backup-mysqlclient-path`, `backup-mysqlbinlog-path`, cluster
settings since #2103, only the ones that differ) and its `prov-db-docker-xtrabackup-img`
before provisioning (on a MySQL/Percona image the jobs container gets socat from it). A key
set in the main `config.toml` is immutable and not saved per cluster: the child's copied
value is lost at the next restart. Keep these keys out of the main file.

Background: `WaitOrchestratorNodes` (a new cluster loads its node list on its own tick:
provisioning before it failed with "Agent not found"), `Bootstrap` (a regular master-slave
under the child's own channel name), a master, then the seed: `SeedFromParent` (staging:
reseed of the master from the parent's backup, the first replica in sync, `RefreshStaging`
detaches it) or `SeedChildFromParent` (child: the reseed; its replicas catch up through the
master's binlog); a logical backup of the new master is started. The restore on the master,
the parent backup freshness, the waits and the refresh: `SEED_FROM_PARENT.md`.

The seed loads the data only (`JobReseedMyLoaderFromParent`: `mysql` and `sys` never loaded,
no account replayed; mysqldump with restore-user off skips the accounts): the new cluster
keeps its own system tables and release (#1991).

Progress: `StagingCreation` on the new `Cluster` (not a `ServerMonitor`, rebuilt at every
reload), raised every tick: CINF0014 while it runs, WARN0239 with the step and the reason
where it stopped. A half-built cluster is kept, never dropped behind the creator's back.

## Found on the way (same branch)

- #1989 `ReseedFromParentCluster` returned success when the parent had no logical backup,
  and panicked without a backup server.
- #1991 a myloader reseed with restore-user off still loaded the accounts on MariaDB 10.4+
  (`mysql.global_priv`): every grant table is now set aside.
- #1994 Unprovision waited on monitor states its own failover state had stopped: every
  delete hung about 4 minutes; it now ends on the orchestrator's answers (removed or not
  found), 2 s on dev3.
- #1995 the OpenSVC unprovision left the `-sec` volumes and, on om3, the cluster's
  `cfg/env` and `sec/env`.

## A child of a CDC destination: the CDC tables

A parent that is itself a CDC destination writes its feed's own tables into
`replication_manager_schema` (`cdc_position`, and the `cdc_<index>_...` intermediate tables), in its
binlog. They mean nothing on the child, whose own replication plugin keeps its own there (the seed
drops the target's `cdc_%` tables for a fresh start, nothing else of the schema). So the analytic
child's seed appends `replication_manager_schema.cdc\_%` (the `_` escaped) to its channel's
`replicate_wild_ignore_table`, on that channel only (`default_master_connection`), the channel's own
rules kept, once (`dbhelper.AddChannelReplicateWildIgnoreTable`), and renders the same list into the
server's configuration for the next start (`replPluginReplicateIgnoreLine`, the backslash doubled as
an option file reads it, the default channel's option without a prefix). Without it the channel
stopped on the first position row of the parent. The other tables of that schema (replication-
manager's own, and on the dev instances the TPC-C tables) replicate as before.

## A parent/child link that stops (#2473)

One rule for every link between two clusters, whatever its plugin (a native channel of a
child or staging cluster, a CDC feed, the S3 feed of a child on another instance, any future
plugin), found the way `GetChildClusters` / `isSourceOf` find a child
(`parentLinks`, `cluster_external_replica.go`):

- Every server's JSON carries `crossClusterLink`: the child's master (a link to its parent)
  and every external replica the parent lists. The GUI's signal after the engine logo reads
  it and nothing else.
- The link stopped, by the monitor's own rule for a replica (`replicaRowState`, a last error
  included, `externalReplicaState`):
  - on the parent, the external replica is `SlaveErr`, the state of any stopped replica. It is
    not one of the parent's servers, so the parent's proxies, its rejoin on leaving
    `SlaveErr` and its lost-events checks, which loop over those, never see it;
  - on the child, `WARN0368` (server level, HA domain) on the child's master: server, parent
    cluster, channel, IO and SQL threads, last error (credential users redacted). Set every
    tick, it closes on the first tick the link runs again. The master's own state, its
    cluster's proxies, rejoin and election are unchanged.
- A link repman moves (09/12, T27): when the parent's master changes (a switchover, a failover),
  `followReplPluginSource` rewrites the CDC feed's TOML to the new master and records the move on
  the feed's target server (`recordLinkChange`: "repointed from <old> to <new>" by "switchover of
  <parent>" or "failover of <parent>", `replSourceMoveReason`), which is WARN0352 until the link runs
  again. While that move is recorded and the link has no error, its stop is the move: no WARN0368
  (whose advice, start the link or rejoin, was wrong for it); an error on the moved link brings
  WARN0368 back (`linkMoving`). Test: `TestParentLinkStoppedState`.
- The GUI: the signal turns red and blinks while one of those two holds (`isLinkStopped`), its
  title and the server's card give the text.
- Test: `TestParentLinkStoppedState`.

## Stop and start of a child's link (operator)

The API's stop-slave and start-slave, and the GUI's Stop/Start Replication, act on the native
channel the server really replicates through (`OperatorLinks`, T27: by name, never "all"): the
channel of its cluster's `replication-source-name` when the server has it, else each of its links
from a parent cluster by its own name. A child's master replicates from its parent through the
parent's name (dev3-child 30/11: a stop on its own `child` channel answered 200 and stopped nothing,
the link ran on `bench`). The answer lists the channels acted on; a failure is an error answer and
WARN0373 (the channel, the action, the error) until the next action on it succeeds or 10 minutes
pass; a server with no channel is told so (400).

## Gaps for later

- **A child cannot be seeded from a backup kept only in the archive** (found on dev3, 30/11). The
  plan and the seed take the parent's logical backup from the backup directory
  (`ParentLogicalBackup`: `<backup dir>/mysqldump.sql.gz`, `splitdump` or `mydumper`). A parent whose
  backups are archived with `backup-archive-remove-original` on (restic) keeps only the meta file
  there: the dump itself is removed once it is in the archive, so the plan answers "logical backup
  ... not found" although the backup exists and is registered (`archiveRefs`). Workaround: switch
  `backup-archive-remove-original` off, take a logical backup, create the child, switch it back on.
  The fix: restore the dump from the archive (its snapshot in `archiveRefs`) into a temporary
  directory for the seed, bounded by the backup budget, then remove it.

## Regtests

`testCreateStaging` and `testCreateChild` (`regtest/test_child_cluster_create.go`) create
through the real route and check the plan (domain of the child's name, channel names), the
topology (staging: 1 Master, 1 Slave, 1 StandAlone; child: 1 Master, 1 Slave), the new
master replicating from the parent's master through the parent's channel name with IO and
SQL running, the proxy running; the cluster is deleted at the end and the delete timed.
`testCreateStagingSplitdump` and `testCreateChildSplitdump` do the same from a splitdump parent
backup (#2124).
