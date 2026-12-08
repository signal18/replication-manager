package regtest

import (
	"bufio"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/signal18/replication-manager/cluster"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/misc"
)

var tests = []string{
	"testSwitchoverNoDivergenceOnOldMaster",
	"testSwitchoverAllSlavesDelayMultimasterNoRplChecksNoSemiSync",
	"testSwitchoverLongTransactionNoRplCheckNoSemiSync",
	"testSwitchoverLongTransactionWaitNoRplCheckNoSemiSync",
	"testSwitchoverLongQueryNoRplCheckNoSemiSync",
	"testSwitchoverLongTrxWithoutCommitNoRplCheckNoSemiSync",
	"testSwitchoverReadOnlyNoRplCheck",
	"testSwitchoverNoReadOnlyNoRplCheck",
	"testSwitchover2TimesReplicationOkNoSemiSyncNoRplCheck",
	"testSwitchover2TimesReplicationOkSemiSyncNoRplCheck",
	"testSwitchoverBackPreferedMasterNoRplCheckSemiSync",
	"testSwitchoverAllSlavesStopRplCheckNoSemiSync",
	"testSwitchoverAllSlavesStopNoSemiSyncNoRplCheck",
	"testSwitchoverAllSlavesDelayRplCheckNoSemiSync",
	"testSwitchoverAllSlavesDelayNoRplChecksNoSemiSync",
	"testFailoverSemisyncAutoRejoinSafeMSMXMS",
	"testFailoverSemisyncAutoRejoinSafeMSXMSM",
	"testFailoverSemisyncAutoRejoinSafeMSMXXXRMXMS",
	"testFailoverSemisyncAutoRejoinSafeMSMXXXRXSMS",
	"testFailoverSemisyncAutoRejoinUnsafeMSMXMS",
	"testFailoverSemisyncAutoRejoinUnsafeMSMXXXMXMS",
	"testFailoverSemisyncAutoRejoinUnsafeMSMXXXXMSM",
	"testFailoverSemisyncAutoRejoinUnsafeMSXMSM",
	"testFailoverSemisyncAutoRejoinUnsafeMSXMXXMXMS",
	"testFailoverSemisyncAutoRejoinUnsafeMSMXMXXXMSM",
	"testFailoverSemisyncAutoRejoinUnsafeMSMXXXRMXMS",
	"testFailoverSemisyncAutoRejoinUnsafeMSMXXXRXMSM",
	"testFailoverAssyncAutoRejoinRelay",
	"testFailoverAssyncAutoRejoinNoGtid",
	"testFailoverAllSlavesDelayNoRplChecksNoSemiSync",
	"testFailoverAllSlavesDelayRplChecksNoSemiSync",
	"testFailoverNoRplChecksNoSemiSync",
	"testFailoverNoRplChecksNoSemiSyncMasterHeartbeat",
	"testFailoverSemisyncOutOfSyncAtSyncOff",
	"testFailoverSemisyncOutOfSyncNoRplChecks",
	"testFailoverSemisyncInSyncAllowed",
	"testFailoverSemisyncDisabledAllowed",
	"testFailoverNumberFailureLimitReach",
	"testFailoverTimeNotReach",
	"testCancelFailoverReplicationHeartbeatDetection",
	"testFailoverAssyncAutoRejoinFlashback",
	"testFailoverSemisyncAutoRejoinFlashback",
	"testFailoverAssyncAutoRejoinNowrites",
	"testFailoverSemisyncAutoRejoinMSSXMSXXMSXMSSM",
	"testFailoverSemisyncAutoRejoinMSSXMSXXMXSMSSM",
	"testFailoverSemisyncSlavekilledAutoRejoin",
	"testElectionGTIDPositionalFailover",
	"testElectionGTIDPositionalRefusal",
	"testElectionGTIDPositionalSwitchover",
	"testElectionGTIDPositionalErrant",
	// testElectionMMSwitchSingleWriter, testElectionMMSwitchConcurrent, testElectionMMFailover, testElectionRingSwitch, testElectionRingFailover and
	// testElectionMultiTier (#2451) are not in this list either: they switch over, stop and rejoin servers of a
	// multi-master pair, a multi-master ring or a multi-tier cluster (the last one deliberately builds a state that can
	// expose an unresolved limit). They check their own applicability (topology-target, servers, engine) and a healthy
	// start, and are SKIP otherwise. Run them by name:
	// /api/clusters/<cluster>/tests/actions/run/<testName>
	"testSlaReplAllSlavesStopNoSemiSync",
	"testSlaReplAllSlavesDelayNoSemiSync",
	"testMasterSuspect",
	"testSetMinorityWithMaster",
	"testSetMinorityWithMasterSysbench",
	"testSetMinorityWithoutMaster",
	"testSetDualActive",
	"testSplitBrainNoWinner",
	"testStandbyNeverFailsOverWithLiveActive",
	"testMasterNil",
	// skipped on a cluster without topology-staging (its config-variable target)
	"testStagingRecoverNoReadOnly",
	// testPhysicalReseedRestore is intentionally not in this list: it needs a
	// jobs container next to each database and a physical backup tool matching
	// the servers, and it reseeds a replica. Run it by
	// name: /api/clusters/<cluster>/tests/actions/run/testPhysicalReseedRestore
	// testBackupArchiveRemoveOriginal is not in this list either: it needs a jobs
	// container next to each database, a physical backup tool and restic, and it
	// reseeds a replica. Run it by name:
	// /api/clusters/<cluster>/tests/actions/run/testBackupArchiveRemoveOriginal
	// testTableChecksum is not in this list either: it writes on a replica on
	// purpose (a divergence the checksum must find, then repair), MariaDB only. Run it
	// by name: /api/clusters/<cluster>/tests/actions/run/testTableChecksum
	// testSchemaEventsDrift is not in this list either: it writes on a replica
	// and switches monitoring-schema-events off and on while it runs. Run it by
	// name: /api/clusters/<cluster>/tests/actions/run/testSchemaEventsDrift
	// testSchemaEventsFailoverIsolation is not in this list either: it
	// switches the master over twice. Run it by name:
	// /api/clusters/<cluster>/tests/actions/run/testSchemaEventsFailoverIsolation
	// testRemoteMysqldump is not in this list either: it needs a jobs container (dbjobs)
	// next to each database. Run it by name, once per scheduler-jobs-mode:
	// /api/clusters/<cluster>/tests/actions/run/testRemoteMysqldump
	// testLogicalReseed is not in this list either, for the same reason: run it by name, once
	// per scheduler-jobs-mode. Only normal operation, fit for any test environment.
	// testBackupDiscovery is not in this list either: it copies backups in the primary's
	// backup folder and reseeds the first replica from them. Run it by name:
	// /api/clusters/<cluster>/tests/actions/run/testBackupDiscovery
	// testFailoverRejoinLogicalBackupMydumper is not in this list either: it fails the primary
	// over and rejoins it from a mydumper backup (MariaDB, #2365). Run it by name:
	// /api/clusters/<cluster>/tests/actions/run/testFailoverRejoinLogicalBackupMydumper
	// testFailoverRejoinLogicalBackupAheadOfFailover is not in this list either: it writes on
	// the primary with the replicas' IO threads stopped, backs it up, fails it over and rejoins
	// it by logical backup (MariaDB, #2365). Run it by name:
	// /api/clusters/<cluster>/tests/actions/run/testFailoverRejoinLogicalBackupAheadOfFailover
	// testFailoverRejoinLogicalBackupOfNewPrimary is not in this list either: the same failover,
	// then the rejoin must restore the new primary's backup taken after it (MariaDB, #2365).
	// Run it by name: /api/clusters/<cluster>/tests/actions/run/testFailoverRejoinLogicalBackupOfNewPrimary
	// testFailoverRejoinTaggedGtidDivergence is not in this list either: it commits transactions under a GTID tag
	// on the primary that no replica has, stops the primary, fails it over and rejoins it (#2498). The former primary
	// comes back holding rows the new primary lacks, which the test never repairs (the rejoin methods that could are
	// disabled for it), on a build with the fix as on one without: the cluster is left diverged. For a dedicated,
	// disposable MySQL or Percona cluster of three servers only. It checks its own applicability (SKIP, before anything
	// is changed) and runs only on a cluster the operator declared: REPMAN_REGTEST_DISPOSABLE_CLUSTERS, in the environment
	// of the replication-manager server process, lists the exact cluster names (comma-separated, no wildcard). The
	// declaration records that an operator said so: the test cannot tell that the cluster is isolated or disposable. Run it by name:
	// /api/clusters/<cluster>/tests/actions/run/testFailoverRejoinTaggedGtidDivergence
	// testBackupRegisterArchive is not in this list either: it registers copies of a backup,
	// archives them to restic, reseeds the first replica and needs backup-restic and
	// backup-verification-host. Run it by name:
	// /api/clusters/<cluster>/tests/actions/run/testBackupRegisterArchive
	// testLogicalReseedEdgeCases and testDumpClientCheck are not in this list either: they
	// break replication, overwrite a backup, change GTID state or raise a warning on purpose,
	// for a dedicated test cluster only. Run them by name.
	// testBackupVerification is not in this list either: it cuts the last backup short on
	// purpose, for a dedicated test cluster only. Run it by name.
	// testCDCFeedPostgres is not in this list either: it needs a PostgreSQL source cluster
	// (REPMAN_REGTEST_CDC_SOURCE_CLUSTER) and the capture plugin. Run it by name on the MariaDB
	// cluster: /api/clusters/<cluster>/tests/actions/run/testCDCFeedPostgres
	// testAnalyticChildPostgres is not in this list either: it provisions a PostgreSQL child (one
	// server, active-passive) fed by repl-mariadb-postgresql-cdc. Run it by name on the MariaDB
	// cluster: /api/clusters/<cluster>/tests/actions/run/testAnalyticChildPostgres
	// testProxySQLPostgresRouting is not in this list either: it needs a
	// PostgreSQL cluster behind a ProxySQL and switches the master over twice.
	// Run it by name: /api/clusters/<cluster>/tests/actions/run/testProxySQLPostgresRouting
	// testK8SSingleWriterLifecycle is not in this list either: it stops, restarts and
	// patches the database of a Kubernetes cluster with ONE server. It needs the namespace to carry
	// the label regtest.replication-manager/disposable=true; without it, with another orchestrator or
	// with more than one server it is SKIP, before anything is changed. Run it by name:
	// /api/clusters/<cluster>/tests/actions/run/testK8SSingleWriterLifecycle
	// testK8SDatabaseConfigParity is not in this list either: it stops and restarts the database of a
	// Kubernetes cluster with ONE server whose data claim has the service-dirs-v1 layout (#2395), and it
	// executes read-only commands in the database and dbjobs containers (RBAC create on pods/exec, for the
	// test only). Same eligibility as above, plus the annotation of the claim; otherwise SKIP, before
	// anything is changed. Run it by name:
	// /api/clusters/<cluster>/tests/actions/run/testK8SDatabaseConfigParity
	// testFailoverSemisyncReplicasOutOfSyncBlocked is not in this list either: it commits rows no
	// replica has and stops the master, and on a build that promotes a replica (the bug it shows, #2438)
	// it leaves a former master holding rows the promoted master lacks, a cluster the test does not
	// repair. For a dedicated test cluster only. It checks its own targets (master-slave from 2 nodes):
	// SKIP, before anything is changed. Run it by name:
	// /api/clusters/<cluster>/tests/actions/run/testFailoverSemisyncReplicasOutOfSyncBlocked
	"testRunSysbenchTPCPerMinuteIncreaseThreads",
	"testConfigPersistBackupOption",
	"testCredentialPersistTagReload",
	"testCredentialVersionsRotation",
	"testAPIUserRotatePassword",
	"testCredentialStoreSaveOnly",
	"testAppSecretVersions",
	"testVolumeSnapshotExternalPlugin",
	"testCredentialConfigRotationScheduled",
	"testConfigCookiePushBasic",
	"testConfigCookiePushLifecycle",
	"testConfigCookiePushMultipleServers",
	"testConfigCookiePushTiming",
	"testConfigCookiePushCookieDir",
	"testConfigCookiePushNoConfigFetchCookie",
	"testRestartCookieBasic",
	"testRestartCookieLifecycle",
	"testRestartCookieMultipleServers",
	"testRestartCookieParameters",
	"testRestartCookieCleanup",
	"testRestartCookieTiming",
	"testRestartCookieConcurrent",
	"testResticReseedRestore",
	"testResticReseedDump",
	"testResticReseedMount",
	"testResticReseedFallback",
	"testResticReseedMysqldump",
	"testResticReseedMydumper",
	"testResticReseedXtrabackup",
	"testResticReseedMariabackup",
	"testOpenSVCUpgradeWarnRecovery",
	"testRejoinStaleCrashKeepsMaster",
	"testMisplacedReplicaNotRelay",
	"testRollingRestart",
	"testRollingUpgrade",
	"testRollingReprovReseed",
	"testGroupReplicationBootstrap",
	"testGroupReplicationSwitchover",
	"testGroupReplicationPrimaryLoss",
	"testGaleraBootstrap",
	"testGaleraSwitchover",
	"testGaleraMasterLoss",
	"testGaleraFullRestartNotLastFirst",
	"testK8SProvisionSchedulerVolumeBinding",
	"testK8SStopStartDatabaseService",
	"testSchemaPlugin",
	"testJobsRoundTrip",
	"testGraphiteMetricsQueueBound",
	"testDirectReseedSystemAllEmptyDestination",
	"testDirectReseedSystemAllPluginAlreadyActive",
	"testDirectReseedSystemAllPreExistingUserAppliedViaAlterUser",
	"testDirectReseedSystemAllRetainsArtifactOnPhaseTwoFailure",
	"testDirectReseedSystemAllSplitUserSingleAuthority",
	"testDirectReseedSystemAllStrictPasswordValidationIdenticalAccountSkipped",
	"testHaproxyRuntimeAPIDynamicServerLifecycle",
	"testProxyReadBackendReconciliation",
	"testProxySQLStaleOfflineRowRecovery",
	"testMaintenancePersistReload",
	"testAppWarningDebounceAndRecovery",
	"testAppMonitorHTTP",
	"testAppMonitorProduct",
	"testAppCheckInterval",
	"testAppConditionalVariablesOpenSVC",
	"testAppConditionalProxiesOpenSVC",
	"testReplicationTLSAutoCertificate",
	"testReplicationTLSStaleCAEmptied",
	"testReplicationTLSVerifyOffWarns",
	"testReplicationTLSSSLTagLifecycle",
	"testRollingUpgradeTransparentSSL",
	"testRejoinRefusesNodeWithData",
	"testCreateStaging",
	"testCreateChild",
	"testCreateStagingSplitdump",
	"testCreateChildSplitdump",
	"testAlterEngine",
	"testColumnstoreChildCDC",
	"testAnalyticChildCDC",
	"testAnalyticChildDenormalize",
	"testAnalyticChildTableMode",
	"testAnalyticChildIndexFollowsMaster",
	"testProvisionReplicationUser",
}

// TestTarget is the setup a test applies to. An empty target means any: a test without
// targets runs on every cluster.
type TestTarget struct {
	// TopologyTarget lists the declared topologies (GetTopologyTarget) the test applies to.
	TopologyTarget []string
	// NumberNodesTarget is the minimum number of database servers.
	NumberNodesTarget int
	// FlavorTarget lists the flavors, lowercase: mariadb, mysql, percona, postgresql.
	FlavorTarget []string
	// OrchestratorTarget lists the orchestrators, only for a test of orchestrator
	// mechanics: a functional test applies to every orchestrator.
	OrchestratorTarget []string
	// DbuTarget is the minimum DBU per database server (the cluster's plan, GetPlanDbu).
	DbuTarget int
	// ConfigVariableMustHave maps 1 to n configuration keys (toml names) to the value the
	// cluster must already have, printed as GetValueByKey prints it (true, 4, opensvc): a
	// setting that describes the architecture (arbitration, staging, orchestrator), which
	// setting it would not build. Checked before the test, never set.
	ConfigVariableMustHave map[string]string
	// ConfigVariableMustSet maps configuration keys to the value the test runs with: a
	// behaviour the test exercises. The runner sets them before the test, as the API does,
	// and restores the configuration after it.
	ConfigVariableMustSet map[string]string
}

// testTargets declares the targets of a test by its name. A test not listed has none.
// anyCluster is the targets of a test that runs on every cluster.
var anyCluster = []TestTarget{{}}

// arbitrationRequired is the targets of the split-brain tests: arbitration is the architecture
// they test (an arbitrator and a peer replication-manager), which turning it on would not build.
var arbitrationRequired = []TestTarget{{ConfigVariableMustHave: map[string]string{"arbitration-external": "true"}}}

// testTargets holds the targets of every test in tests (TestTargetsDeclared checks it): the test
// runs when the cluster matches at least one of them. anyCluster marks a test not classified yet,
// which runs on every cluster.
var testTargets = map[string][]TestTarget{
	"testSwitchoverNoDivergenceOnOldMaster":                        anyCluster,
	"testSwitchoverAllSlavesDelayMultimasterNoRplChecksNoSemiSync": anyCluster,
	"testSwitchoverLongTransactionNoRplCheckNoSemiSync":            anyCluster,
	"testSwitchoverLongTransactionWaitNoRplCheckNoSemiSync":        anyCluster,
	"testSwitchoverLongQueryNoRplCheckNoSemiSync":                  anyCluster,
	"testSwitchoverLongTrxWithoutCommitNoRplCheckNoSemiSync":       anyCluster,
	"testSwitchoverReadOnlyNoRplCheck":                             anyCluster,
	"testSwitchoverNoReadOnlyNoRplCheck":                           anyCluster,
	"testSwitchover2TimesReplicationOkNoSemiSyncNoRplCheck":        anyCluster,
	"testSwitchover2TimesReplicationOkSemiSyncNoRplCheck":          anyCluster,
	"testSwitchoverBackPreferedMasterNoRplCheckSemiSync":           anyCluster,
	"testSwitchoverAllSlavesStopRplCheckNoSemiSync":                {{TopologyTarget: []string{config.TopoMasterSlave}, NumberNodesTarget: 2, ConfigVariableMustSet: map[string]string{"check-replication-state": "true", "failover-max-slave-delay": "0"}}},
	"testSwitchoverAllSlavesStopNoSemiSyncNoRplCheck":              anyCluster,
	"testSwitchoverAllSlavesDelayRplCheckNoSemiSync":               anyCluster,
	"testSwitchoverAllSlavesDelayNoRplChecksNoSemiSync":            anyCluster,
	"testFailoverSemisyncAutoRejoinSafeMSMXMS":                     anyCluster,
	"testFailoverSemisyncAutoRejoinSafeMSXMSM":                     anyCluster,
	"testFailoverSemisyncAutoRejoinSafeMSMXXXRMXMS":                anyCluster,
	"testFailoverSemisyncAutoRejoinSafeMSMXXXRXSMS":                anyCluster,
	"testFailoverSemisyncAutoRejoinUnsafeMSMXMS":                   anyCluster,
	"testFailoverSemisyncAutoRejoinUnsafeMSMXXXMXMS":               anyCluster,
	"testFailoverSemisyncAutoRejoinUnsafeMSMXXXXMSM":               anyCluster,
	"testFailoverSemisyncAutoRejoinUnsafeMSXMSM":                   anyCluster,
	"testFailoverSemisyncAutoRejoinUnsafeMSXMXXMXMS":               anyCluster,
	"testFailoverSemisyncAutoRejoinUnsafeMSMXMXXXMSM":              anyCluster,
	"testFailoverSemisyncAutoRejoinUnsafeMSMXXXRMXMS":              anyCluster,
	"testFailoverSemisyncAutoRejoinUnsafeMSMXXXRXMSM":              anyCluster,
	"testFailoverAssyncAutoRejoinRelay":                            anyCluster,
	"testFailoverAssyncAutoRejoinNoGtid":                           anyCluster,
	"testFailoverAllSlavesDelayNoRplChecksNoSemiSync":              anyCluster,
	"testFailoverAllSlavesDelayRplChecksNoSemiSync":                anyCluster,
	"testFailoverNoRplChecksNoSemiSync":                            anyCluster,
	"testElectionGTIDPositionalFailover": {{TopologyTarget: []string{config.TopoMasterSlave}, NumberNodesTarget: 3, FlavorTarget: []string{"mysql", "percona"}, ConfigVariableMustSet: map[string]string{"check-replication-state": "true"}}},
	"testElectionGTIDPositionalRefusal": {{TopologyTarget: []string{config.TopoMasterSlave}, NumberNodesTarget: 3, FlavorTarget: []string{"mysql", "percona"}, ConfigVariableMustSet: map[string]string{"check-replication-state": "true"}}},
	"testElectionGTIDPositionalSwitchover": {{TopologyTarget: []string{config.TopoMasterSlave}, NumberNodesTarget: 3, FlavorTarget: []string{"mysql", "percona"}, ConfigVariableMustSet: map[string]string{"check-replication-state": "false"}}},
	"testElectionGTIDPositionalErrant": {{TopologyTarget: []string{config.TopoMasterSlave}, NumberNodesTarget: 3, FlavorTarget: []string{"mysql", "percona"}, ConfigVariableMustHave: map[string]string{"check-replication-errant-trx": "true"}, ConfigVariableMustSet: map[string]string{"check-replication-state": "true"}}},
	"testFailoverNoRplChecksNoSemiSyncMasterHeartbeat":             anyCluster,
	// #2438: master-slave from 2 nodes; each test sets its own semi-sync state and restores it (the fifth, ReplicasOutOfSyncBlocked, is named-only)
	"testFailoverSemisyncOutOfSyncAtSyncOff":                       {{TopologyTarget: []string{config.TopoMasterSlave}, NumberNodesTarget: 2}},
	"testFailoverSemisyncOutOfSyncNoRplChecks":                     {{TopologyTarget: []string{config.TopoMasterSlave}, NumberNodesTarget: 2}},
	"testFailoverSemisyncInSyncAllowed":                            {{TopologyTarget: []string{config.TopoMasterSlave}, NumberNodesTarget: 2}},
	"testFailoverSemisyncDisabledAllowed":                          {{TopologyTarget: []string{config.TopoMasterSlave}, NumberNodesTarget: 2}},
	"testFailoverNumberFailureLimitReach":                          anyCluster,
	"testFailoverTimeNotReach":                                     anyCluster,
	// a direct replica receives from the master: the check reads it on master-slave only
	"testCancelFailoverReplicationHeartbeatDetection": {{TopologyTarget: []string{config.TopoMasterSlave}, NumberNodesTarget: 2, ConfigVariableMustSet: map[string]string{"failover-falsepositive-heartbeat": "true"}}},
	"testFailoverAssyncAutoRejoinFlashback":                        anyCluster,
	"testFailoverSemisyncAutoRejoinFlashback":                      anyCluster,
	"testFailoverAssyncAutoRejoinNowrites":                         anyCluster,
	"testFailoverSemisyncAutoRejoinMSSXMSXXMSXMSSM":                anyCluster,
	"testFailoverSemisyncAutoRejoinMSSXMSXXMXSMSSM":                anyCluster,
	"testFailoverSemisyncSlavekilledAutoRejoin":                    anyCluster,
	"testSlaReplAllSlavesStopNoSemiSync":                           anyCluster,
	"testSlaReplAllSlavesDelayNoSemiSync":                          anyCluster,
	"testMasterSuspect":                                            anyCluster,
	"testSetMinorityWithMaster":                                    arbitrationRequired,
	"testSetMinorityWithMasterSysbench":                            arbitrationRequired,
	"testSetMinorityWithoutMaster":                                 arbitrationRequired,
	"testSetDualActive":                                            arbitrationRequired,
	"testSplitBrainNoWinner":                                       arbitrationRequired,

	// the active detects the master loss later than its standby (higher failcount): #2040
	"testStandbyNeverFailsOverWithLiveActive": {{ConfigVariableMustHave: map[string]string{"arbitration-external": "true"}}},

	"testMasterNil":                                                anyCluster,
	"testStagingRecoverNoReadOnly":                                 {{ConfigVariableMustHave: map[string]string{"topology-staging": "true"}}},
	"testRunSysbenchTPCPerMinuteIncreaseThreads":                   anyCluster,
	"testConfigPersistBackupOption":                                anyCluster,
	"testCredentialPersistTagReload":                               anyCluster,
	"testConfigCookiePushBasic":                                    anyCluster,
	"testConfigCookiePushLifecycle":                                anyCluster,
	"testConfigCookiePushMultipleServers":                          anyCluster,
	"testConfigCookiePushTiming":                                   anyCluster,
	"testConfigCookiePushCookieDir":                                anyCluster,
	"testConfigCookiePushNoConfigFetchCookie":                      anyCluster,
	"testRestartCookieBasic":                                       anyCluster,
	"testRestartCookieLifecycle":                                   anyCluster,
	"testRestartCookieMultipleServers":                             anyCluster,
	"testRestartCookieParameters":                                  anyCluster,
	"testRestartCookieCleanup":                                     anyCluster,
	"testRestartCookieTiming":                                      anyCluster,
	"testRestartCookieConcurrent":                                  anyCluster,
	"testResticReseedRestore":                                      anyCluster,
	"testResticReseedDump":                                         anyCluster,
	"testResticReseedMount":                                        anyCluster,
	"testResticReseedFallback":                                     anyCluster,
	"testResticReseedMysqldump":                                    anyCluster,
	"testResticReseedMydumper":                                     anyCluster,
	"testResticReseedXtrabackup":                                   anyCluster,
	"testResticReseedMariabackup":                                  anyCluster,
	"testOpenSVCUpgradeWarnRecovery":                               {{OrchestratorTarget: []string{config.ConstOrchestratorOpenSVC}, NumberNodesTarget: 2, ConfigVariableMustHave: map[string]string{"prov-db-start-fetch-config": "true"}}},
	"testRejoinStaleCrashKeepsMaster":                              anyCluster,
	"testMisplacedReplicaNotRelay":                                 anyCluster,
	"testRollingRestart":                                           anyCluster,
	"testRollingUpgrade":                                           anyCluster,
	"testRollingReprovReseed":                                      anyCluster,
	"testProvisionReplicationUser":                                 {{TopologyTarget: []string{config.TopoMasterSlave}, NumberNodesTarget: 2, ConfigVariableMustSet: map[string]string{"prov-db-create-replication-user": "true"}}},
	"testGaleraBootstrap":                                          {{TopologyTarget: []string{config.TopoMultiMasterWsrep}, NumberNodesTarget: 2, FlavorTarget: []string{"mariadb"}}},
	"testGaleraSwitchover":                                         {{TopologyTarget: []string{config.TopoMultiMasterWsrep}, NumberNodesTarget: 2, FlavorTarget: []string{"mariadb"}}},
	// the Primary component keeps a majority after losing the write node only from 3 nodes
	"testGaleraMasterLoss":                                         {{TopologyTarget: []string{config.TopoMultiMasterWsrep}, NumberNodesTarget: 3, FlavorTarget: []string{"mariadb"}}},
	"testGaleraFullRestartNotLastFirst":                            {{TopologyTarget: []string{config.TopoMultiMasterWsrep}, NumberNodesTarget: 3, FlavorTarget: []string{"mariadb"}}},
	"testGroupReplicationBootstrap":                                {{TopologyTarget: []string{config.TopoMultiMasterGrouprep}, NumberNodesTarget: 2, FlavorTarget: []string{"mysql", "percona"}}},
	"testGroupReplicationSwitchover":                               {{TopologyTarget: []string{config.TopoMultiMasterGrouprep}, NumberNodesTarget: 2, FlavorTarget: []string{"mysql", "percona"}}},
	// the group keeps a majority after losing its PRIMARY only from 3 members
	"testGroupReplicationPrimaryLoss":                                          {{TopologyTarget: []string{config.TopoMultiMasterGrouprep}, NumberNodesTarget: 3, FlavorTarget: []string{"mysql", "percona"}}},
	"testK8SProvisionSchedulerVolumeBinding":                                   {{OrchestratorTarget: []string{config.ConstOrchestratorKubernetes}}},
	"testK8SStopStartDatabaseService":                                          {{OrchestratorTarget: []string{config.ConstOrchestratorKubernetes}}},
	"testSchemaPlugin":                                                         anyCluster,
	// a fake external snapshot plugin on a replica (#2456): a master and a replica
	"testVolumeSnapshotExternalPlugin": {{TopologyTarget: []string{config.TopoMasterSlave}, NumberNodesTarget: 2}},
	"testJobsRoundTrip":                                                        {{OrchestratorTarget: []string{config.ConstOrchestratorOpenSVC, config.ConstOrchestratorKubernetes}}},
	// its own local web service: any cluster
	"testAppMonitorHTTP": anyCluster,
	"testAppMonitorProduct": anyCluster,
	"testAppCheckInterval": anyCluster,
	// #2282: provision a two-agent app (OpenSVC v3); the proxies one also needs two proxies on two app agents
	"testAppConditionalVariablesOpenSVC":                                       {{OrchestratorTarget: []string{config.ConstOrchestratorOpenSVC}}},
	"testAppConditionalProxiesOpenSVC":                                         {{OrchestratorTarget: []string{config.ConstOrchestratorOpenSVC}}},
	"testGraphiteMetricsQueueBound":                                            anyCluster,
	"testDirectReseedSystemAllEmptyDestination":                                anyCluster,
	"testDirectReseedSystemAllPluginAlreadyActive":                             anyCluster,
	"testDirectReseedSystemAllPreExistingUserAppliedViaAlterUser":              anyCluster,
	"testDirectReseedSystemAllRetainsArtifactOnPhaseTwoFailure":                anyCluster,
	"testDirectReseedSystemAllSplitUserSingleAuthority":                        anyCluster,
	"testDirectReseedSystemAllStrictPasswordValidationIdenticalAccountSkipped": anyCluster,
	"testHaproxyRuntimeAPIDynamicServerLifecycle":                              anyCluster,
	"testProxyReadBackendReconciliation":                                       anyCluster,
	"testMaintenancePersistReload":                                             anyCluster,
	"testAppWarningDebounceAndRecovery":                                        anyCluster,
	"testReplicationTLSAutoCertificate":                                        anyCluster,
	"testReplicationTLSStaleCAEmptied":                                         anyCluster,
	"testReplicationTLSVerifyOffWarns":                                         anyCluster,
	"testReplicationTLSSSLTagLifecycle":                                        anyCluster,
	"testRollingUpgradeTransparentSSL":                                         anyCluster,
	"testRejoinRefusesNodeWithData":                                            anyCluster,
	"testCreateStaging":                                                        anyCluster,
	"testCreateChild":                                                          anyCluster,
	"testCreateStagingSplitdump":                                               anyCluster,
	"testCreateChildSplitdump":                                                 anyCluster,
	"testAlterEngine":                                                          anyCluster,
	"testColumnstoreChildCDC":                                                  anyCluster,
	"testAnalyticChildCDC":                                                     anyCluster,
	"testAnalyticChildDenormalize":                                             anyCluster,
	"testAnalyticChildTableMode":                                               anyCluster,
	"testAnalyticChildIndexFollowsMaster":                                      anyCluster,

	// #2227: a real rotation on MariaDB and MySQL, the versioned file on. Its variant with a vault
	// entry, testCredentialVersionsRotationVault, is run by name on a cluster whose config enables
	// a [[<cluster>.secret-kv]] on a Vault or OpenBao dev container.
	"testCredentialVersionsRotation": {{FlavorTarget: []string{"mariadb", "mysql"}, ConfigVariableMustHave: map[string]string{"monitoring-secret-versioning": "true"}}},
	// a user's password rotation (the ban of a compromised user), on a cluster user
	"testAPIUserRotatePassword": {{FlavorTarget: []string{"mariadb", "mysql"}, ConfigVariableMustHave: map[string]string{"monitoring-secret-versioning": "true"}}},
	// #2041: secret_store.json written by the config save only (the settings API, a backup)
	"testCredentialStoreSaveOnly": {{FlavorTarget: []string{"mariadb", "mysql"}, ConfigVariableMustHave: map[string]string{"monitoring-secret-versioning": "true"}}},
	// #2306: the app secrets as versions, the versioned file on. Its variant with a vault entry,
	// testAppSecretVersionsVault, is run by name on a cluster whose config enables a
	// [[<cluster>.secret-kv]] on a Vault or OpenBao dev container.
	"testAppSecretVersions": {{ConfigVariableMustHave: map[string]string{"monitoring-secret-versioning": "true"}}},
	// #2269: the config is the store (versioning off), the rotation run by the scheduler
	"testCredentialConfigRotationScheduled": {{FlavorTarget: []string{"mariadb", "mysql"}, ConfigVariableMustSet: map[string]string{"monitoring-secret-versioning": "false", "monitoring-scheduler": "true"}}},
	// #2295: replication-manager owns the ProxySQL rows only with bootstrap on
	"testProxySQLStaleOfflineRowRecovery": {{ConfigVariableMustHave: map[string]string{"proxysql": "true", "proxysql-bootstrap": "true"}}},
}

// TestResultSkip is the result of a test whose targets the cluster does not match: it did
// not run, so it is neither a PASS nor a FAIL of the setup.
const TestResultSkip = "SKIP"

// MatchTarget returns the first target of a test the cluster matches, or, when it matches
// none, why: the miss of each target joined by "; ". A test that declares no targets matches
// with an empty target. An unknown flavor (no database version read yet) or DBU (no plan)
// does not miss: the test runs and its result says what it found.
// ConfigVariablesMustSet lists every must-set variable of every test, by test: the server
// checks that the API can set each one (a key it refuses leaves its test unrun, ERR).
func ConfigVariablesMustSet() map[string][]map[string]string {
	all := make(map[string][]map[string]string)
	for name, targets := range testTargets {
		for _, target := range targets {
			if len(target.ConfigVariableMustSet) > 0 {
				all[name] = append(all[name], target.ConfigVariableMustSet)
			}
		}
	}
	return all
}

func (regtest *RegTest) MatchTarget(cl *cluster.Cluster, name string) (TestTarget, string) {
	if miss := mysqlGTIDMiss(cl); miss != "" {
		return TestTarget{}, miss
	}
	targets := testTargets[name]
	if len(targets) == 0 {
		return TestTarget{}, ""
	}
	misses := make([]string, 0, len(targets))
	for _, target := range targets {
		miss := target.missReason(cl)
		if miss == "" {
			return target, ""
		}
		misses = append(misses, miss)
	}
	return TestTarget{}, strings.Join(misses, "; ")
}

// missReason says which condition of the target the cluster misses, empty when it matches.
func (target TestTarget) missReason(cl *cluster.Cluster) string {
	if topology := cl.GetTopologyTarget(); len(target.TopologyTarget) > 0 && !misc.Contains(target.TopologyTarget, topology) {
		return fmt.Sprintf("topology-target %s, cluster is %s", strings.Join(target.TopologyTarget, ","), topology)
	}
	if nodes := len(cl.GetServers()); nodes < target.NumberNodesTarget {
		return fmt.Sprintf("number-nodes-target %d, cluster has %d", target.NumberNodesTarget, nodes)
	}
	if len(target.FlavorTarget) > 0 {
		if server := SetupServer(cl); server != nil {
			if v := server.GetVersion(); v != nil && !misc.Contains(target.FlavorTarget, strings.ToLower(v.Flavor)) {
				return fmt.Sprintf("flavor-target %s, cluster is %s", strings.Join(target.FlavorTarget, ","), strings.ToLower(v.Flavor))
			}
		}
	}
	if orchestrator := cl.GetOrchestrator(); len(target.OrchestratorTarget) > 0 && !misc.Contains(target.OrchestratorTarget, orchestrator) {
		return fmt.Sprintf("orchestrator-target %s, cluster is %s", strings.Join(target.OrchestratorTarget, ","), orchestrator)
	}
	if nodes := len(cl.GetServers()); target.DbuTarget > 0 && nodes > 0 {
		if dbu := cl.GetPlanDbu() / nodes; dbu > 0 && dbu < target.DbuTarget {
			return fmt.Sprintf("dbu-target %d per node, cluster has %d", target.DbuTarget, dbu)
		}
	}
	// sorted, so the reason names the same key at every run
	for _, key := range slices.Sorted(maps.Keys(target.ConfigVariableMustHave)) {
		want := target.ConfigVariableMustHave[key]
		if value, ok := cl.Conf.GetValueByKey(key); !ok || !strings.EqualFold(value, want) {
			return fmt.Sprintf("config-variable-must-have %s=%s, cluster has %s", key, want, value)
		}
	}
	return ""
}

// mysqlGTIDMiss: every test runs a MySQL or Percona cluster on GTID, as the provisioning
// builds it (#2226): the cluster declares the mysqlgtid tag. Without it a failover is
// positional and the tests do not exercise what a client runs. Group replication has GTID
// from its own tag.
func mysqlGTIDMiss(cl *cluster.Cluster) string {
	if cl.GetTopologyTarget() == config.TopoMultiMasterGrouprep {
		return ""
	}
	server := SetupServer(cl)
	if server == nil {
		return ""
	}
	if v := server.GetVersion(); v == nil || !v.IsMySQLOrPercona() {
		return ""
	}
	if !cl.Configurator.HaveDBTag(cluster.ProvisionMySQLGTIDTag) {
		return fmt.Sprintf("a MySQL cluster declares the %s tag (prov-db-tags), cluster has %s", cluster.ProvisionMySQLGTIDTag, cl.Conf.ProvTags)
	}
	return ""
}

const recoverTime = 8

type RegTest struct {
}

func (regtest *RegTest) GetTests() []string {
	return tests
}

func (regtest *RegTest) SaveTestsFromResult(cl *cluster.Cluster, result map[string]cluster.Test) error {
	saveJson, _ := json.MarshalIndent(result, "", "\t")
	errmarshall := os.WriteFile(cl.Conf.WorkingDir+"/"+cl.Name+"/tests.json", saveJson, 0644)
	if errmarshall != nil {
		return errmarshall
	}
	return nil
}

func (regtest *RegTest) CreateTestsFromShare(cl *cluster.Cluster) map[string]cluster.Test {
	Path := cl.GetShareDir() + "/tests/"
	var allTests = map[string]cluster.Test{}
	err := filepath.Walk(Path, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			cl.LogModulePrintf(cl.Conf.Verbose, config.ConstLogModGeneral, config.LvlErr, "TEST : %s", err)
			return err
		}
		if !info.IsDir() {
			if strings.Contains(path, ".todo") {
				file, err := os.Open(path)
				if err != nil {
					return err
				}
				scanner := bufio.NewScanner(file)
				tests := []string{}
				for scanner.Scan() {
					var test cluster.Test
					scenario := scanner.Text()
					test.Name = scenario
					test.ConfigFile = filepath.Dir(path) + "/config.toml"
					allTests[path+"/"+scenario] = test
					tests = append(tests, scenario)
				}
				file.Close()

				if err := scanner.Err(); err != nil {
					return err
				}

				//	fmt.Printf("dir: %s name: %s\n", strings.Join(tests, ","), path)
			}
		}

		return err
	})
	if err != nil {
		return allTests
	}
	saveJson, _ := json.MarshalIndent(allTests, "", "\t")
	errmarshall := os.WriteFile(cl.Conf.WorkingDir+"/"+cl.Name+"/tests.json", saveJson, 0644)
	if errmarshall != nil {
		return allTests
	}
	return allTests
}

func (regtest *RegTest) CopyConfig(cl *cluster.Cluster, test cluster.Test) error {
	srcFile := test.ConfigFile
	// The scenario run on the local cluster and does need a special config
	if srcFile == "" {
		return nil
	}
	dstFile := cl.GetIncludeDir() + "/" + filepath.Base(srcFile)
	cl.LogModulePrintf(cl.Conf.Verbose, config.ConstLogModGeneral, "INFO", "Copy from %s to %s", srcFile, dstFile)
	os.Remove(dstFile)
	misc.CopyFile(srcFile, dstFile)
	return nil
}

// GetTestsFromScenarios
// - reveive a list of regtest scenario
// Returns
// -  A list of tests with no path to run on monitored cluster
func (regtest *RegTest) GetTestsFromScenarios(cl *cluster.Cluster, scenarios []string) map[string]cluster.Test {
	var allTests = map[string]cluster.Test{}
	for _, scenario := range scenarios {
		var test cluster.Test
		test.Name = scenario
		allTests[cl.Name+"/"+scenario] = test
	}
	return allTests
}

func (regtest *RegTest) GetTestsFromPath(cl *cluster.Cluster, tests map[string]cluster.Test, path string) map[string]cluster.Test {
	var allTests = map[string]cluster.Test{}
	for key, thisTest := range tests {
		var test cluster.Test
		cl.LogModulePrintf(cl.Conf.Verbose, config.ConstLogModGeneral, "TEST", "filter %s %s", key, path)

		if strings.Contains(key, path) {

			test = thisTest
			allTests[key] = test
		}
	}
	return allTests
}

// GetTestSkipLabel is the result of a test MatchTarget kept from running.
func (regtest *RegTest) GetTestSkipLabel() string {
	return TestResultSkip
}

func (regtest *RegTest) GetTestResultLabel(res bool) string {
	if res == false {
		return "FAIL"
	} else {
		return "PASS"
	}
}
