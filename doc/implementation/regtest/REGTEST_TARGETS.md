# Regtest targets

Issue #2198.

## Why

A regtest result was PASS or FAIL only. A test that did not apply to the cluster had to pick one, and the tests
disagreed: some returned PASS after logging "Skipping", the group replication gate returned FAIL on every
master-slave cluster. Since the results are reported per setup to the Cloud18 CRM (tested setups, #2165), a
skipped PASS marked a setup tested when nothing ran, and a skipped FAIL marked a healthy setup failing.

## Design

`regtest/regtest.go`:

- `TestTarget` holds one set of conditions, all required (AND). An empty field (0 for a number, nil for
  a map) means any.

  | Field | Name in logs and docs | Read from |
  |---|---|---|
  | `TopologyTarget []string` | topology-target | `cl.GetTopologyTarget()`: the declared topology, known before discovery and stable while a test breaks the cluster |
  | `NumberNodesTarget int` | number-nodes-target | `len(cl.GetServers())`, a minimum |
  | `FlavorTarget []string` | flavor-target | the version of `SetupServer(cl)`, lowercased, as `regtestSetupOf` reports it |
  | `OrchestratorTarget []string` | orchestrator-target | `cl.GetOrchestrator()` |
  | `DbuTarget int` | dbu-target | `cl.GetPlanDbu() / nodes`, a minimum per node |
  | `ConfigVariableMustHave map[string]string` | config-variable-must-have | `cl.Conf.GetValueByKey(key)`, compared case-insensitively: checked, never set |
  | `ConfigVariableMustSet map[string]string` | config-variable-must-set | set by the runner before the test, not a condition |

- `testTargets` maps a test name to a list of `TestTarget`: the test runs when the cluster matches at
  least one of them (OR). One list per test, not one target, because the other conditions depend on
  the topology: a switchover can apply to master-slave from 2 nodes and to Galera from 3 nodes on
  MariaDB only.
- Every test of the `tests` list declares its targets, and every key of `testTargets` is a test of the
  list (`TestTargetsDeclared`): a test added or renamed without them fails the unit tests. `anyCluster`
  (one empty target) marks a test that runs on every cluster; the tests not classified yet carry it, and
  get real targets as they are worked on.
- `SkipReason(cl, name)` returns empty when one target matches, otherwise the miss of each target
  (`missReason`, the first condition it misses) joined by `; `. The configuration variables are checked
  in key order, so the reason is the same at every run.
  An unknown flavor (no version read) or DBU (no plan) does not skip: the test runs and its own result says what
  it found, so a down cluster is a FAIL, not a SKIP that would hide it.
- `TestResultSkip = "SKIP"`, returned by `GetTestSkipLabel()` (the runner shadows the package name with its
  `regtest` variable, as for `GetTestResultLabel`).

`server/regtest.go` `RunAllTests` calls `MatchTarget` once the cluster is ready (after the suite's
`InitTestCluster`, after `SaveTestConf` on a live cluster), before the dispatch. A skipped test is logged
`Skip <test>: <reason>`, kept in `tests.json` with `SKIP` and the reason in `skip-reason`
(`cluster.Test.SkipReason`), its cluster closed or its configuration restored as for
a test that ran, and it is not appended to the CRM report.

`config.(*Config).GetValueByKey` reads a key through `configField`, the key-to-field index the configuration
archive already builds (T2), and prints it as the archive stores it (`true`, `4`, `opensvc`).

## Must have, must set

Two kinds of configuration variables, both declared per target:

- **Must have**: a setting that describes the architecture (`arbitration-external`, `topology-staging`,
  `prov-db-start-fetch-config`). Turning it on would not build what it describes (an arbitrator and a
  peer replication-manager, a staging cluster), so the runner only checks it: a cluster without it
  gives SKIP. A cluster that declares it but whose architecture does not work (the arbitrator does not
  answer) runs the test and FAILs: a broken cluster is reported, not hidden.
- **Must set**: a behaviour the test exercises (`check-replication-state`, `failover-max-slave-delay`,
  the rejoin modes). After the match, `setTestVariables` sets them in key order through
  `setClusterSetting`, the path of the API and the GUI, so the test runs with what an operator would
  set; `closeTest` restores them (`RestoreConf`, which also saves over a TOML the saver may have
  written, or the suite's cluster close). A key setClusterSetting refuses leaves the test unrun: ERR.

The order for each test: check the must-have (SKIP) → set the must-set (ERR) → run → restore. The
check reads the configuration before the test's own code runs, so a must-have never names a value the
test sets itself.

What stays in a test's code: runtime state that is no configuration key (`SetFailoverCtr`, the
failover counter; `SetBenchMethod`, an internal field), and a value changed in the middle of the
scenario (`TestBackupArchiveRemoveOriginal` picks `backup-physical-type` from the master's flavor).
A scan of the tests found no other change after the first action. 48 tests set configuration values at
their start; they move to must-set as they are worked on.

## Who reads SKIP

- The CRM report: a skipped test is not sent (not a tested setup).
- The CLI `--convert` HTML report: SKIP is grey with its reason; FAIL and ERR red, PASS green.
- The dashboard (Run a regression test): the API answers 200 whatever the result, and the banner said
  "ran successfuly" even for a FAIL. It now follows the result: PASS success, SKIP warning with the
  reason, anything else error.

## Targets vs runtime preconditions

A target is a fact of the setup: topology, size, flavor, orchestrator, plan, configuration. A test still checks
the live state it needs (a master discovered, a replica running, a proxy attached) and FAILs when it is missing:
on a cluster of the right setup, a missing replica is a broken cluster, not a test that does not apply.

## Gates moved to targets

- the group replication gate (topology `multi-master-grprep`, flavors mysql/percona, 3 nodes for the primary loss)
- the Kubernetes tests (orchestrator `kubernetes`) and `testOpenSVCUpgradeWarnRecovery` (orchestrator `opensvc`,
  2 nodes, `prov-db-start-fetch-config = true`); its "no slaves available" PASS is now a FAIL: a 2-node
  cluster without a replica is broken
- `testStagingRecoverNoReadOnly` (config `topology-staging = true`), now in the `ALL` list
- `testSwitchoverAllSlavesStopRplCheckNoSemiSync` (topology `master-slave`, 2 nodes; must set
  `check-replication-state = true`, `failover-max-slave-delay = 0`, which its code no longer sets)
- the split-brain tests (`testSetMinorityWithMaster`, `testSetMinorityWithMasterSysbench`,
  `testSetMinorityWithoutMaster`, `testSetDualActive`, `testSplitBrainNoWinner`): must have
  `arbitration-external = true` (`arbitrationRequired`). Their "arbitration not enabled → PASS" gate is
  gone: a cluster without arbitration gave a PASS where nothing ran
- `testStandbyNeverFailsOverWithLiveActive` (#2040, #2397): must have `arbitration-external = true`.
  It runs with the cluster's own `failover-falsepositive-ping-counter` on both replication-managers:
  the standby races the active to detect the master loss, as in production. (A higher counter on the
  active cannot be set by the runner: the settings API has no case for that key.) The master is really stopped with
  both replication-managers connected: the standby must stay standby, the active fails over, keeps
  the crash record and rejoins the old master. Red before the #2040 fix. The peer runs in automatic
  failover for the run: the test sets it through the peer API and restores its mode at the end (three
  attempts, then an ERR line). If the repman process running the test dies between the set and the
  restore, nothing restores the peer: check its failover mode after an aborted run

The other tests declare `anyCluster` for now; they get real targets as they are worked on.

## MySQL runs on GTID (#2226)

Before any target, `MatchTarget` skips every test on a MySQL or Percona cluster that does not declare the
`mysqlgtid` tag (`prov-db-tags`), group replication excepted (GTID comes from its own tag). The
provisioning adds the tag to every MySQL/Percona cluster it builds (`Cluster.addMySQLGTIDTag`), so a
cluster without it is not what a client runs: there a failover is positional, the replicas wait in
maintenance on the dead master, and a run on it reported failures of a setup nobody provisions.

## The table a consistency check reads (#2228)

The tests that end with `CheckTableConsistency` checked `test.sbtest`, a table nothing writes, while
sysbench writes `replication_manager_schema.sbtest1` (`--mysql-db`). Two NULL checksums used to compare
equal, so those tests passed without checking anything. Since a78c2f0a9, a table that cannot be
checksummed fails, so they all failed, whatever the failover did. They now read `Cluster.BenchTable()`:
`replication_manager_schema.sbtest1` for sysbench, `replication_manager_schema.bench` for the table
benchmark.

sysbench does not create its database. `PrepareBench` now creates `replication_manager_schema` on the
master first (`dbhelper.CreateReplicationManagerSchema`), with the binary log on so the replicas get it.
On a MySQL cluster nothing else had created it, and every prepare failed with error 1049.

`CheckTableConsistency` lists its replicas once from the cluster's servers (`consistencyReplicas`), not
from `cluster.slaves`, which every topology pass rebuilds from empty: an old master just rejoined was
missing at the wait and back at the checksum. It first waits for every replica of that list taking part (`replicaTakesPart`: not stopped,
broken or delayed) to reach the master's position, read once
(`waitReplicaReachTarget`: `WaitSyncToTarget` turns, ended by an SQL error or no progress for
`replicaNoProgressFor`, the loop the restore gate uses too). Compared at once, a replica still applying
the 1,000,000-row prepare differed (MariaDB 11.8: 693,504 rows applied). A replica it does not wait for (stopped, broken, delayed) is
still compared, so a replica lagging that way fails the check. The rejoin's end (`WaitRejoin`) comes before
the next monitoring pass makes the old master a replica: the flashback and mysqldump failover tests wait
for it (`WaitDatabaseReplica`), otherwise the check ran without the old master, the one server the test
is about. The flashback and mysqldump
failover tests prepare through `ResetBench` (cleanup, then prepare) and run `RunBench` on the table they prepared, as the other failover tests do: `RunSysbench`
cleans up and prepares again, which raced the first prepare (error 1050).

## A test that finds nothing to exercise SKIPs (#2228)

A test may set `test.SkipReason` and return: the runner then records SKIP with that reason, like a missed
target, and does not report it to the tested setups. `testRollingUpgrade` does so when the declared image
resolves to the release the nodes already run (an exact release declares itself; a line, such as
`mysql:8.0`, resolves to its newest release): it had reported PASS for 8.0.41 -> 8.0.41 and 8.0.46 -> 8.0.46
without upgrading anything.

## A test run by name only (`testK8SSingleWriterLifecycle`)

A test that stops, restarts and patches its database is not added to the ALL list and declares no
targets (`TestTargetsDeclared` ties targets to ALL). It is dispatched in `server/regtest.go` and run through
`POST /api/clusters/<cluster>/tests/actions/run/<testName>`. It checks its own preconditions before any
change (Kubernetes orchestrator, one server, namespace labelled
`regtest.replication-manager/disposable=true`) and sets `test.SkipReason` otherwise. The global MySQL GTID-tag
gate of `MatchTarget` still applies first, so on MySQL and Percona the cluster must declare the `mysqlgtid` tag
(a SKIP is never a PASS). See
`doc/implementation/cluster/KUBERNETES_PROVISIONING.md`, "Kubernetes regtests".

## A job must run through the jobs container (`testJobsRoundTrip`)

The database runs whether its jobs container reaches replication-manager or not, so the lifecycle and
configuration tests pass even when it cannot (a stock MySQL or Percona image without `socat` and without
`prov-db-docker-xtrabackup-img`). A test on MySQL or Percona counts as passing only if a job ran through
the jobs container. `testJobsRoundTrip` asks one server (a replica when there is one) for the error log
collection, the lightest job, and expects its state to end done within 5 minutes; an error state or no state
is a FAIL. Targets: OpenSVC and Kubernetes, the orchestrators that run a jobs container. It changes nothing
on the database. Outside a regtest, the same failure is the state WARN0324 (a server whose
jobs have not reached replication-manager for 10 minutes, `CheckJobsSilent`).

## The Galera bootstrap option tests (#2636)

Three tests of the ALL list, in this order, each on a Galera cluster (topology `multi-master-wsrep`, MariaDB,
3 nodes): `testGaleraProvisionEndsBootstrap` unprovisions and provisions the cluster (Bootstrap) and checks
that no OpenSVC service holds `--wsrep_new_cluster` once the cluster is Synced, nothing restarted;
`testGaleraBootstrapNodeRestartOutside` restarts the node that provision bootstrapped through the orchestrator
alone (an instance restart, as `om <service> instance restart` does) and checks it joins the running cluster;
`testGaleraFullRestartOneBootstrap` stops and starts the whole cluster through replication-manager and checks
one node bootstraps (#2191). The first two read OpenSVC v3 service definitions and use its restart: target
orchestrator `opensvc`, and a SKIP on OpenSVC v2. The third is functional: any orchestrator. The second finds the
bootstrapped node by its runtime `wsrep_cluster_address` (`gcomm://`): run alone on a cluster whose bootstrap
node restarted since its provision, it is a SKIP with that reason. Design: `doc/implementation/cluster/GALERA_BOOTSTRAP.md`.

`testGaleraProvisionAfterUnprovision` (#2643), after them in the ALL list, same targets as the third (functional;
a SKIP on an orchestrator that does not provision): it unprovisions the cluster, waits until the orchestrator no
longer knows its services, restarts each node's failure count as the unprovision does, so that every node is
Suspect when the provision starts (the window of #2643, whatever the purge took), then provisions it: the
provision must succeed, the cluster be whole within 300 s, exactly one node run with the empty member list, and
no node be in a Primary component of another cluster.

## Tests

`regtest/regtest_targets_test.go`: `TestSkipReason` covers each condition, matched and missed, the unknown
DBU, and a test with two targets (either matches; both missed gives both reasons); `TestTargetsDeclared`
checks every test declares targets and every declaration names a test; `server/regtest_must_set_test.go`
checks the must-set goes through setClusterSetting and an unknown key stops the test;
`TestConfigVariableKeys` checks every must-have and must-set key exists, since a typo would skip its test
on every cluster. `TestMySQLClusterDeclaresGTIDTag` covers the MySQL GTID tag gate.
`TestConsistencyChecksUseBenchTable` refuses a regtest that checks a literal table instead of
`BenchTable()`.
`regtest/test_k8s_single_writer_lifecycle_helper_test.go` covers the named-only Kubernetes test without a
cluster or a workload: eligibility and SKIP before any change; the permission review; the data-claim resolution
the baseline Pod ownership chain and data-claim mount, the shared replacement ownership check; the ordering analysis (zero or one replacement expected, a required
observation missing is INCONCLUSIVE, old-Pod evidence, timestamps and nodes); the synchronisation of the watch
with a List; the held-PVC observer (initial observation, recorded poll failures, coverage) and the decision on
a Start made while a Pod holds the PVC (S2 and S2c); the classification of Start and SQL errors; the exact
lifecycle JSON Patch, the strategy interlock and the restoration (ambiguous API responses, uncertain Pod state,
no wait without a template change); the zero-replica interlock of S3; the effect of the cleanup on the result; the gates; the PVC-retention precondition and the SKIP of the reprovision test;
registration (not in ALL, no targets, dispatched) and the absence of forced deletion, in both files of the test.

## A second Kubernetes test run by name (`testK8SDatabaseConfigParity`)

Same rules as `testK8SSingleWriterLifecycle`: not in ALL, no targets, dispatched in `server/regtest.go`, SKIP
(with a reason, before any change) when the orchestrator is not Kubernetes, the cluster has not exactly one
server, the namespace is not labelled `regtest.replication-manager/disposable=true`, or the data claim has no
`replication-manager.signal18.io/pvc-layout=service-dirs-v1` annotation. A required check that did not run is not
a PASS. It needs create on `pods/exec` in the cluster namespace (test only, not in the product's Role). See
`doc/implementation/cluster/KUBERNETES_PROVISIONING.md`, "`testK8SDatabaseConfigParity` (#2395)".

`regtest/test_k8s_database_config_parity_helper_test.go` covers it without a cluster: the layout verdict (an
unannotated claim is a SKIP; an empty or unknown value is a FAIL, like the product's own refusal), the mount contract of the three containers (legacy mounts,
missing dbjobs `/etc/mysql`, wrong subPath or claim), the archive reader (links, bounds), the option-file parser
and the groups each engine reads, the comparison of the generated configuration with the server (value, origin,
runtime change, required option missing, GTID only with the tag, MariaDB without the MySQL GTID options), the
GTID continuity checks, the observation script run for real on a fixture tree and its parser (an output without
END is not complete), the mount and tree checks with their coverage (hash-compared, presence-only, a file over the hash limit or out of the observed depth is INCONCLUSIVE, never PASS and never PRODUCT), the gating of PASS on the required checks, registration
(not in ALL, no targets, dispatched) and the absence of any delete, patch or update in the test's own code.

## A MySQL/Percona rejoin test run by name (`testFailoverRejoinTaggedGtidDivergence`)

Issue #2498. Not in ALL, no targets, dispatched in `server/regtest.go`, and it runs only on a cluster the operator declared: the exact cluster
name (no wildcard) must be listed in `REPMAN_REGTEST_DISPOSABLE_CLUSTERS` (comma-separated), set in the environment of the replication-manager
**server** process; the client that calls the API is not read. The declaration records that an operator said so, the test cannot tell that the
cluster is isolated or disposable. It is a SKIP (with a reason, before any change) without the declaration, and when the cluster is not a healthy
three-server MySQL or Percona master-slave cluster with GTID auto-position, a lifecycle to restart the primary through, no pending crash record
and a readable general log.

It commits five transactions under an existing GTID tag on the primary only (the server confirms with `GTID_SUBTRACT` that they are the whole
difference), stops the primary, lets the product fail it over and rejoin it, and reads from the general log which branch the rejoin took: the
synchronous rejoin (FAIL: the tail was missed) or the divergent path (PASS). It asserts the recovery-path selection, not a repair: no repair
method is enabled, the former primary stays diverged whichever build runs, and the cluster must be disposed of or recovered by an operator.
Anything it cannot establish is a SKIP, never a PASS: a cleanup that did not run or a restart still running ends in a SKIP, and an established
FAIL stays a FAIL. The branch is read from the general-log ring, which can lose lines.

`regtest/test_failover_rejoin_tagged_gtid_divergence_test.go` covers it without a cluster: the registration (not in ALL, no targets, dispatched),
the branch classification, the boundary and tail checks, the GTID intervals, the declaration (exact names, no wildcard), the log capture, the
verdict of an unfinished run and the cleanup refusal.

## A provisioning whose database never answers (`testProvisionNodeNeverAnswers`, #2642)

In the ALL list; targets: a MariaDB or MySQL master and a replica (`masterSlaveMySQL`: the end checks they replicate). It
runs on the orchestrators that provision (OpenSVC, Kubernetes, localhost) and is a SKIP on the others. It unprovisions
the cluster, then provisions it with its last server unreachable for replication-manager: the split-brain simulator's
per-server cut (`SimulateServerFailure`: its checks fail, its service is provisioned and runs) and no monitoring pool to
it, as for a server that never answered since the monitor started (`WaitDatabaseCanConn` waits for that pool; an
unprovision keeps the pool of the previous life, so the test drops it). The provisioning must fail with an error naming
the server, leave no failover state, and within a few ticks the cluster must be monitored again (ERR00001 closed,
WARN0391 open naming the server). It then unprovisions the cluster while the cut holds, lifts the cut and provisions it
again: the provisioning reaches its end, WARN0391 closes, the replica replicates. Design:
`doc/implementation/cluster/PROVISION_FAILOVER_STATE.md`.

## Former primary refused a restore, run by name (`testRejoinOldMasterWithDataRefusedAutoseedOn` / `...Off`)

Issue #2579. Two tests, the same scenario with `autoseed` on and off. Not in ALL, no targets, dispatched in `server/regtest.go`: they check their own
applicability, because on a build without the guard they can dispatch a restore that **overwrites the former primary** of the cluster (whether the
dump then completes depends on the run). Run them on a disposable cluster only. A cluster that does not fit is a SKIP with the reason in
`skip-reason`, before the test changes any scenario setting, any data or the topology.

### Run it

1. Declare the cluster disposable in the environment of the replication-manager **server** process, with its exact name:
   `REPMAN_REGTEST_DISPOSABLE_CLUSTERS=<cluster>` (comma-separated for several, no wildcard). It belongs to the server process, not to the client:
   it is read from that process's environment when the test runs, so a running server cannot be given a new name. Add the cluster to the variable in
   the service's own configuration (a systemd `Environment=` line or drop-in, the container's `-e`, the launcher's environment) and **restart the
   replication-manager service**; that restarts the monitoring of every cluster the process manages. The declaration records that an operator said
   the cluster is disposable, the test cannot verify it, and there is no per-request override: that is the safeguard.
2. Run one test, then the other, never both at once and not alongside other work on the cluster:

```
replication-manager-cli test --cluster=<cluster> --run-tests=testRejoinOldMasterWithDataRefusedAutoseedOn \
    --test-provision-cluster=false --test-unprovision-cluster=false
curl -sk -X POST -H "Authorization: Bearer $TOKEN" https://<host>:<api-port>/api/clusters/<cluster>/tests/actions/run/testRejoinOldMasterWithDataRefusedAutoseedOff
```

The CLI's two flags default to true. A single named test on a live cluster does not read them (only the SUITE path does); they are set to false here
so that nothing depends on that. The request is synchronous: about 75 seconds in the OpenSVC runs, and every wait is bounded (the longest is 4
minutes), so a failing run can take on the order of ten minutes.

3. Read the result (below): `result` PASS, FAIL or SKIP in the answer, the reason of a FAIL in the server log.

### Prerequisites (each one missed is a SKIP)

- the declaration above;
- orchestrator OpenSVC or Kubernetes (the test stops and starts a database service; the On-Premise and Localhost orchestrators start a database
  through a script the test does not configure);
- a healthy master-slave cluster of exactly three MariaDB servers: a master with no replication channel, two replicas each with the one managed
  channel and no other, nothing failing over, no pending crash record, no server marked preferred backup (the elected master must be the dump donor),
  no relay (`maxscale-binlog`, `replication-multi-tier-slave`), no `arbitration-external`, no `replication-active-passive`;
- the dump and SQL client programs of the direct restore, on the replication-manager host: the paths the rejoin itself uses (`backup-mysqldump-path`
  and `backup-mysqlclient-path`, or, when empty, the installed `mariadb-dump`/`mysqldump` and `mariadb`/`mysql`, else the ones embedded under the
  share directory). The test applies the rejoin's own first test to the same string (a stat relative to the server's working directory, so a bare
  name that is only on `PATH` is refused, as the rejoin refuses it), then requires a regular file (a directory is refused) that the server process
  may execute (resolved as `exec` resolves it). The SKIP names the setting and the path. This establishes that the paths are usable as programs
  by this process now; it does not establish that they are the right programs, compatible with the servers, that their libraries load, that no
  `noexec` mount or security policy blocks them, or that they are still there when a restore would run;
- the monitoring account (`db-servers-credential`) of the other regtests: it creates and drops a schema, changes `sql_log_bin` for its own session,
  reads `SHOW GLOBAL STATUS` and the replication state, and removes and re-creates a replication channel. Its global `SELECT` is checked: a refusal
  that the account could not attribute to data is a setup failure, not a PASS.

MariaDB only: the restart counters the test reads are MariaDB's; MySQL and Percona count them differently and need their own validation.

### What is written

A SKIP changes no scenario setting, no data and no topology of the cluster. The runner around the test is not write-free, for a SKIP or a run:
`SaveTestConf` takes an in-memory copy of the configuration; when the test returns, whatever the outcome, `RestoreConf` puts that copy back in memory
and calls `Save()`, which only requests a save: the config-sync gate writes the cluster's saved configuration and its runtime JSON files in the
working directory when it next runs (what is written depends on `monitoring-save-config`), so the saved file can lag behind the restored memory; and `<working directory>/<cluster>/tests.json` is rewritten with the result of the request
(for a named run on a live cluster its `config-init` and `config-test` are empty structures). The result is sent to the Cloud18 CRM only when the
cluster is in `test` mode on a registered instance, and never for a SKIP.

### What the test does itself

It sets `autorejoin`, `autorejoin-mysqldump` and `autoseed` in memory only (it never saves them; the runner's `RestoreConf` puts the copy back),
creates a uniquely named probe schema (`regtest_old_master_refuse_<suffix>`) with a row common to the servers, makes the former primary by a real
switchover, removes its replication channel and gives it and the donor different data, stops it through the orchestrator, waits until the monitor has
declared it failed, starts it again and reads what the rejoin did. On a build with the guard the rejoin records `restore-refused` and sends the node
no restore. It asserts, on the node after the rejoin:

- the history record says `restore-refused`, names the donor as the elected master, and no working crash record of the node exists;
- the freshness read of the node says not fresh because of user tables;
- the counters `Com_reset`, `Com_drop_table`, `Com_drop_db`, `Com_change_master`, `Com_start_slave` and `Com_start_all_slaves` are all 0, and the
  server's `Uptime` is consistent with the restart this test made (so the counters are those of that restart);
- no replication channel; its own shared row and its own table keep their contents; the donor is unchanged;
- `@@global.gtid_binlog_pos` is the value it had before the stop, and the newest binary log that existed before the stop is still listed and no
  smaller. A restart can rotate to a new binary log file, which these two checks allow; they detect a `RESET MASTER` or a purge, not a rotation;
- at least three completed monitor collections of the node after the result show no sign of a restore job.

Then it attaches the node again and drops the probe schema (cleanup below).

### Reading the result

The API returns `result` PASS, FAIL or SKIP (and `skip-reason` for a SKIP). The reason for a FAIL is not in the API answer (`cluster.Test` has no
field for it): it is in the replication-manager log, module `general`, type `test`, on the lines that begin
`RejoinOldMasterWithDataRefused(autoseed=true|false):`. The last of them is `CLASS <class> | <stages>`, and a FAIL adds `FAIL ...: <reasons>`:

| Class | Meaning |
|---|---|
| `PASS` | refused, nothing dispatched, data kept, cleanup done |
| `SETUP_INVALID` | the scenario could not be established or was lost before the trigger (a switchover that did not move the master, a premise lost, too few monitor collections observed): not a finding |
| `ASSERTION_FAILED` | the scenario ran and the node is not as a refusal leaves it |
| `UNSAFE_RESTORE_DISPATCHED` | a restore step reached a server: a finding, permanent whatever follows; the stages say what it did, read only |
| `CLEANUP_FAILED` | the cleanup did not finish; the result is FAIL even when the assertions held |

### Cleanup and recovery

Cleanup is automatic and decided by what was proven. Before the former primary was changed, only the probe schema is dropped. After it, the node is
attached again and the probe dropped only when the refusal, the absence of any restore step and the data were all proven and no restore is active on
any server; otherwise nothing is written and the log lists what is retained (`NOT RUN: ... Retained ...`, with the state of the three members).
Manual recovery is needed then, or when the server process dies during the run:

- a probe schema left behind: `DROP DATABASE IF EXISTS` on the master, by the name in the log (never a schema this run did not create);
- the former primary left stopped (the process died between the stop and the start): start its database service through the orchestrator;
- the former primary left detached (no channel, rows of its own) or restored by an unguarded build: reattach it with the product's own reseed or
  rejoin, or rebuild it; on a disposable cluster, unprovision and provision again;
- the three settings of the test are set in memory only. At the end of a run the runner's `RestoreConf` restores them in memory and requests a
  configuration save; the saved file is written when the config-sync gate completes, so until then it can still show the test's settings, and after a
  process death mid-run it may keep them. Check `autorejoin`, `autorejoin-mysqldump` and `autoseed` in the cluster's saved configuration.

### Where it has run

On OpenSVC with MariaDB 11.8, on a build without the guard (`UNSAFE_RESTORE_DISPATCHED`) and on the build with it (`PASS`). The Kubernetes path (a
scale-to-zero stop and start of the database Deployment) has not been run.

`regtest/test_rejoin_old_master_refused_test.go` covers it without a cluster: the registration (named-only, dispatched, no target), the SKIP reasons
(declaration first, orchestrator, shape, topology, relay, arbitration, MariaDB, the dump and client programs: missing, directory, not executable,
symlinks, device, bare name) and that a SKIP touches no setting, the cleanup mode and the verdict (a failed cleanup fails the test), the history-record
and fail-threshold checks, the session `sql_log_bin` restore, the bounded SQL operations, and the classification, lifecycle and data-stage readers.
