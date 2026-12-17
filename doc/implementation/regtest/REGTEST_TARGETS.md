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
