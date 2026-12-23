// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017 Signal 18 Cloud SAS
// Authors: Guillaume Lefranc <guillaume@signal18.io>
//          Stephane Varoqui  <svaroqui@gmail.com>
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"fmt"
	"strings"

	"github.com/signal18/replication-manager/config"
)

// ACLRule represents an access control rule for a URL pattern
type ACLRule struct {
	URLPattern     string   // The URL pattern to match (uses strings.Contains)
	RequiredGrants []string // All grants in this list are required (AND logic)
	AllowedGrants  []string // Any grant in this list is sufficient (OR logic)
}

// databaseACLRules defines ACL rules for database endpoints
var databaseACLRules = []ACLRule{
	// Actions requiring single grants
	{"/actions/run-jobs", nil, []string{config.GrantClusterProcess}},
	{"/actions/provision", nil, []string{config.GrantProvDBProvision}},
	{"/actions/update-opensvc-template", nil, []string{config.GrantProvDBProvision}},
	{"/service/", nil, []string{config.GrantProvDBProvision}},
	{"/actions/unprovision", nil, []string{config.GrantProvDBUnprovision}},
	{"/actions/start", nil, []string{config.GrantDBStart}},
	{"/actions/stop", nil, []string{config.GrantDBStop}},
	{"/actions/abort", nil, []string{config.GrantDBStop}},
	{"/actions/clear", nil, []string{config.GrantDBStart}},
	{"/actions/switchover", nil, []string{config.GrantClusterSwitchover}},
	{"/actions/set-prefered", nil, []string{config.GrantClusterFailover}},
	{"/actions/set-unrated", nil, []string{config.GrantClusterFailover}},
	{"/actions/set-ignored", nil, []string{config.GrantClusterFailover}},
	{"/actions/kill", nil, []string{config.GrantDBKill}},

	{"/actions/restart", []string{config.GrantDBStart, config.GrantDBStop}, nil},

	// The host (VM) of a server, on an orchestrator that drives the hosts (api_database_host.go)
	{"/actions/host-stop", nil, []string{config.GrantDBStop}},
	{"/actions/host-start", nil, []string{config.GrantDBStart}},
	{"/actions/host-reboot", []string{config.GrantDBStart, config.GrantDBStop}, nil},
	{"/host-status", nil, []string{config.GrantDBShowStatus}},

	// Actions with multiple allowed grants (OR logic)
	{"/actions/analyze-pfs", nil, []string{config.GrantDBOptimize, config.GrantDBAnalyse}},

	// Analysis actions
	{"/actions/analyze-slowlog", nil, []string{config.GrantDBAnalyse}},
	{"/actions/reset-pfs-queries", nil, []string{config.GrantDBAnalyse}},

	// Replication actions
	{"/all-slaves-status", nil, []string{config.GrantDBReplication}},
	{"/master-status", nil, []string{config.GrantDBReplication}},
	{"actions/start-slave", nil, []string{config.GrantDBReplication}},
	{"actions/stop-slave", nil, []string{config.GrantDBReplication}},
	{"actions/skip-replication-event", nil, []string{config.GrantDBReplication}},
	{"actions/reset-master", nil, []string{config.GrantDBReplication}},
	{"actions/reset-slave-all", nil, []string{config.GrantDBReplication}},
	// one link of a server (srv_link_action.go): stop, start, skip-event, reset-positions
	{"/replication-link-actions/", nil, []string{config.GrantDBReplication}},

	// Backup actions
	{"/actions/backup-logical", nil, []string{config.GrantDBBackup}},
	{"/actions/backup-error-log", nil, []string{config.GrantDBBackup}},
	{"/actions/backup-physical", nil, []string{config.GrantDBBackup}},
	{"/actions/backup-slowquery-log", nil, []string{config.GrantDBBackup}},
	{"/actions/flush-logs", nil, []string{config.GrantDBBackup}},

	// Volume snapshots of a server's data volume (#2443): the list for who sees backups, the
	// take and the delete for who backs up, the snapback (destructive) for who restores AND
	// may put the server in maintenance
	{"/volume-snapshots", nil, []string{config.GrantClusterShowBackups, config.GrantDBBackup}},
	{"/actions/volume-snapshot-take", nil, []string{config.GrantDBBackup}},
	{"/actions/volume-snapshot-delete/", nil, []string{config.GrantDBBackup}},
	{"/actions/volume-snapback/", []string{config.GrantDBRestore, config.GrantDBMaintenance}, nil},

	// Restore actions
	{"/actions/reseed/", nil, []string{config.GrantDBRestore}},
	{"/actions/reseed-restic", nil, []string{config.GrantDBRestore}},
	{"/actions/pitr", nil, []string{config.GrantDBRestore}},
	{"/actions/reseed-cancel", nil, []string{config.GrantDBRestore, config.GrantClusterProcess}},

	// Process actions
	{"/actions/job-cancel/", nil, []string{config.GrantClusterProcess}},

	// Read-only toggle
	{"actions/toggle-read-only", nil, []string{config.GrantDBReadOnly}},

	// Config actions
	{"/config", nil, []string{config.GrantDBConfigFlag}},
	{"/config-gen", nil, []string{config.GrantDBConfigFlag}},

	// Capture actions
	{"/actions/toggle-slow-query-capture", nil, []string{config.GrantDBCapture, config.GrantDBLogs}},

	// Maintenance actions
	{"/actions/optimize", nil, []string{config.GrantDBMaintenance}},
	{"/actions/upgrade-system-tables", nil, []string{config.GrantDBMaintenance}},
	{"/actions/maintenance", nil, []string{config.GrantDBMaintenance}},
	{"/actions/set-maintenance", nil, []string{config.GrantDBMaintenance}},
	{"/actions/del-maintenance", nil, []string{config.GrantDBMaintenance}},
	{"/actions/wait-innodb-purge", nil, []string{config.GrantDBMaintenance}},
	{"/actions/jobs-upgrade", nil, []string{config.GrantDBMaintenance}},
	{"/actions/upgrade", nil, []string{config.GrantDBMaintenance}},

	// Job dispatch actions (dbjobs script API)
	{"/needs/", nil, []string{config.GrantDBJobs}},
	{"/write-log/", nil, []string{config.GrantDBJobs}},
	{"/actions/receive-task/", nil, []string{config.GrantDBJobs}},
	{"/actions/job-state/", nil, []string{config.GrantDBJobs}},
	{"/actions/receive-jobs-check", nil, []string{config.GrantDBJobs}},
	{"/actions/send-jobs-upgrade", nil, []string{config.GrantDBJobs}},
	// the jobs script fetching its own server's config (a jobs token, never db-config-flag);
	// a config editor still reaches them through /config
	{"/config-receiver", nil, []string{config.GrantDBJobs}},
	{"/config-dummy-sender", nil, []string{config.GrantDBJobs}},

	// Show actions
	{"/variables", nil, []string{config.GrantDBShowVariables}},
	{"/tables", nil, []string{config.GrantDBShowSchema}},
	{"/vtables", nil, []string{config.GrantDBShowSchema}},
	{"/schemas", nil, []string{config.GrantDBShowSchema}},
	{"/status", nil, []string{config.GrantDBShowStatus}},
	{"/status-delta", nil, []string{config.GrantDBShowStatus}},

	// the decoded transactions a failover left on the old master (the crash viewer)
	{"/lost-events", nil, []string{config.GrantDBShowLogs, config.GrantClusterFailover}},
	// the usage push of the jobs and sensor tokens (DBU_RESOURCE_SENSOR.md)
	{"/dbu", nil, []string{config.GrantClusterResourceSensor}},
}

// proxyACLRules defines ACL rules for proxy endpoints
var proxyACLRules = []ACLRule{
	{"/actions/provision", nil, []string{config.GrantProvProxyProvision}},
	{"/actions/unprovision", nil, []string{config.GrantProvProxyUnprovision}},
	{"/actions/start", nil, []string{config.GrantProxyStart}},
	{"/actions/stop", nil, []string{config.GrantProxyStop}},
	{"/actions/abort", nil, []string{config.GrantProxyStop}},
	{"/actions/clear", nil, []string{config.GrantProxyStart}},
	// the cluster action workflow's restart (stop, refresh, start): both grants, like a server's
	{"/actions/restart", []string{config.GrantProxyStop, config.GrantProxyStart}, nil},
	{"/actions/staging", nil, []string{config.GrantClusterStaging}},
}

// pricingACLRules are EXCLUSIVE rules for the settings that decide how a cluster or an
// app is metered and priced. Sizing (prov-app-*, prov-db-dbu, agents, topology) is the
// owner's right and stays on the ordinary app-config / cluster-settings grants; the
// metering rule is the provider's (Stéphane 2026-09-30: "some cluster owner can not change
// the way it's monitored and priced"). Unlike every other table, a URL matching one of
// these is decided by that rule ALONE (IsURLPassACL): the generic "/settings/actions/"
// rules never grant it, since matchACLRules grants on ANY matching rule.
var pricingACLRules = []ACLRule{
	{"/settings/actions/set/app-stateful", nil, []string{config.GrantSalesPricing}},
	{"/settings/actions/set/app-s3-provider", nil, []string{config.GrantSalesPricing}},
	{"/settings/actions/switch/cloud18-marketplace-bau-client-storage", nil, []string{config.GrantSalesPricing}},
	// SMT gain calibration (#1958): runs sysbench on the replication-manager host and writes a server setting
	{"/settings/actions/calibrate-smt-gain", nil, []string{config.GrantGlobalSettings}},
	// IOPS calibration (ResourceManager page): runs sysbench fileio on the replication-manager
	// host and, with apply, writes resource-manager-infra-iops; without this rule every caller got 403
	{"/settings/actions/calibrate-iops", nil, []string{config.GrantGlobalSettings}},
	// the volume snapshot script (#2443) is a program run on the replication-manager host
	// for every snapshot action: the instance admin's, never a cluster owner's
	{"/settings/actions/set/backup-snapshot-script", nil, []string{config.GrantGlobalSettings}},
	// the settings of an external snapshot plugin (#2456) point a program on the
	// replication-manager host at a storage system and hand it a credential: the same grant
	{"/volume-snapshot-plugin-actions/set/", nil, []string{config.GrantGlobalSettings}},
}

// appACLRules defines ACL rules for application endpoints
var appACLRules = []ACLRule{
	{"/actions/provision", nil, []string{config.GrantProvAppProvision}},
	{"/service-opensvc", nil, []string{config.GrantProvAppProvision}},
	{"/actions/update-routes", nil, []string{config.GrantProvAppProvision}},
	{"/actions/update-opensvc-config", nil, []string{config.GrantProvAppProvision}},
	{"/actions/update-opensvc-template", nil, []string{config.GrantProvAppProvision}},
	{"/actions/unprovision", nil, []string{config.GrantProvAppUnprovision}},
	{"/actions/drop", nil, []string{config.GrantProvAppUnprovision}},
	{"/deployment/", nil, []string{config.GrantAppDeployment}},
	{"/storages/", nil, []string{config.GrantAppDeployment}},
	{"/substitution", nil, []string{config.GrantAppDeployment}},
	// the app's rendered configurator (read): the grant that reads its service definition
	{"/configurator", nil, []string{config.GrantProvAppProvision}},
	{"/resolve-template", nil, []string{config.GrantAppDeployment}},
	{"/settings/actions/reset-from-template", nil, []string{config.GrantAppDeployment}},
	{"/settings/actions/save-to-template", nil, []string{config.GrantAppDeployment}},
	// the app's configuration against its template (APP_CONFIG_SECTION.md): apply = the reset
	// plus the refresh of the service, both grants; an override is a deployment choice
	{"/settings/actions/apply-template", []string{config.GrantAppDeployment, config.GrantProvAppProvision}, nil},
	{"/settings/actions/template-override/", nil, []string{config.GrantAppDeployment}},
	{"/actions/start", nil, []string{config.GrantAppStart}},
	{"/actions/stop", nil, []string{config.GrantAppStop}},
	{"/actions/abort", nil, []string{config.GrantAppStop}},
	{"/actions/clear", nil, []string{config.GrantAppStart}},
	{"/actions/restart", []string{config.GrantAppStop, config.GrantAppStart}, nil},
	// the app reloads its configuration (its template's reload command): its configuration's grant
	{"/actions/reload", nil, []string{config.GrantAppConfig}},
	{"/settings/actions/", nil, []string{config.GrantAppConfig}},
	{"/git/", nil, []string{config.GrantAppGit}},

	// App Template Manager
	{"/templates/apps", nil, []string{config.GrantAppDeployment}},
	{"/content/actions/save", nil, []string{config.GrantAppDeployment}},
	{"/content/actions/delete", nil, []string{config.GrantAppDeployment}},
	{"/content/actions/create-local-copy", nil, []string{config.GrantAppDeployment}},
	{"/content", nil, []string{config.GrantAppDeployment}},

	// Peer import (arbitration peer -> local, manual/per-app). All peer-import
	// endpoints are part of the app-monitor import flow, so they are gated with
	// the same grants as adding/managing app monitors rather than cluster-test.
	{"/peer-import/inventory", nil, []string{config.GrantClusterCreateMonitor, config.GrantAppDeployment}},
	{"/peer-import/export", nil, []string{config.GrantClusterCreateMonitor, config.GrantAppDeployment}},
	{"/peer-import/preview", nil, []string{config.GrantClusterCreateMonitor, config.GrantAppDeployment}},
	{"/peer-import/apply", nil, []string{config.GrantClusterCreateMonitor, config.GrantAppDeployment}},
}

// clusterACLRules defines ACL rules for general cluster-level endpoints
var clusterACLRules = []ACLRule{
	// the named orchestrators, a server-scope setting (ORCHESTRATOR_INTERFACE.md 3.1)
	{"/api/orchestrators", nil, []string{config.GrantGlobalSettings, config.GrantGlobalAdminConf}},
	// the snapshot plugins of the cluster and their settings, never a secret (#2456): read
	// as the volume snapshots are
	{"/volume-snapshot-plugins", nil, []string{config.GrantClusterShowBackups, config.GrantDBBackup, config.GrantGlobalSettings}},
	// Sharding
	{"/actions/monitor-schemas", nil, []string{config.GrantClusterSharding}},
	{"/schema", nil, []string{config.GrantClusterSharding}},
	// Scheduled database event consistency (monitoring-schema-events): read-only
	// schema metadata, so db-show-schema as /tables and /schemas. Not an exclusive
	// override: matchACLRules falls back to the shorter /schema rule above when
	// this one denies, so cluster-sharding also reads it.
	{"/schema/events", nil, []string{config.GrantDBShowSchema}},
	{"/shardclusters", nil, []string{config.GrantClusterSharding}},

	// Process and Jobs
	{"/jobs", nil, []string{config.GrantClusterProcess, config.GrantClusterShowJobs}},
	{"/top", nil, []string{config.GrantClusterProcess}},
	{"/actions/restic-mount-toggle", nil, []string{config.GrantClusterSettings}},
	{"/restic", nil, []string{config.GrantClusterProcess}},
	{"/plugins", nil, []string{config.GrantClusterSettings}},

	// Backups — ordered longest-match-first so specific rules win
	{"/backups/stats", nil, []string{config.GrantClusterShowBackups}},                                     // read-only stats
	{"/backups/candidates", nil, []string{config.GrantClusterShowBackups}},                                // read-only: the backup discovery's candidates
	{"/backups/binlog-copies", nil, []string{config.GrantClusterShowBackups}},                             // read-only: the log copies of the backup directories
	{"/backups/verification-server/mark", nil, []string{config.GrantDBBackup}},                            // write: mark the verification server
	{"/backups/verification-server", nil, []string{config.GrantClusterShowBackups, config.GrantDBBackup}}, // read-only: which server verifies the backups
	{"/backups/", nil, []string{config.GrantDBBackup}},                                                    // write sub-paths: delete, reconcile, verify, register, unregister, archive
	{"/backups", nil, []string{config.GrantClusterShowBackups}},                                           // list (bare path, no slash)
	{"/restic/purge", nil, []string{config.GrantDBBackup}},                                                // delete a snapshot
	{"/restic/wipe", nil, []string{config.GrantDBBackup}},                                                 // destructive wipe
	{"/restic/create-bucket", nil, []string{config.GrantDBBackup}},                                        // remote storage mutation
	{"/restic/check-config", nil, []string{config.GrantClusterProcess, config.GrantDBBackup}},             // preview also required by wipe workflow
	{"/restic/snapshots", nil, []string{config.GrantClusterShowBackups}},
	{"/restic/stats", nil, []string{config.GrantClusterShowBackups}},

	// Archive list (#2091): one pattern per action and none covering another, so a weaker
	// grant never reaches a stronger action through the less specific fallback
	// the vault entries (#2227): an operator adds, edits and removes them; the cluster's
	// sponsor (db-config-flag) also sees them and turns them on or off
	{"/replication-plugin-index-list", nil, []string{config.GrantClusterSettings}},
	{"/replication-plugin-settings", nil, []string{config.GrantClusterSettings}},
	{"/replication-plugin-actions/set-settings/", nil, []string{config.GrantClusterSettings}},
	{"/replication-plugin-stream", nil, []string{config.GrantClusterSettings}},
	{"/replication-plugin-index-actions/put", nil, []string{config.GrantClusterSettings}},
	{"/replication-plugin-index-actions/remove/", nil, []string{config.GrantClusterSettings}},
	{"/replication-plugin-index-actions/reload/", nil, []string{config.GrantClusterReplication}},
	{"/replication-plugin-actions/reinit/", nil, []string{config.GrantClusterReplication}},
	{"/replication-plugin-actions/drop-source-objects/", nil, []string{config.GrantClusterReplication}},
	{"/replication-plugin-actions/reset-stream/", nil, []string{config.GrantClusterReplication}},
	{"/replication-plugin-actions/rotate-spider-links", nil, []string{config.GrantClusterReplication}},
	{"/cdc-links/", nil, []string{config.GrantClusterReplication}},
	{"/secret-kv-list", nil, []string{config.GrantClusterSettings, config.GrantDBConfigFlag}},
	{"/secret-kv-actions/add", nil, []string{config.GrantClusterSettings}},
	{"/secret-kv-actions/edit/", nil, []string{config.GrantClusterSettings}},
	{"/secret-kv-actions/remove/", nil, []string{config.GrantClusterSettings}},
	{"/secret-kv-actions/enable/", nil, []string{config.GrantClusterSettings, config.GrantDBConfigFlag}},
	{"/secret-kv-actions/disable/", nil, []string{config.GrantClusterSettings, config.GrantDBConfigFlag}},
	// the past versions of a secret (a leaked value): the instance's sysops only
	{"/secret-kv-actions/prune-history/", nil, []string{config.GrantClusterServerCredentials}},
	{"/archive-list", nil, []string{config.GrantClusterShowBackups}},
	{"/archive-offers", nil, []string{config.GrantClusterShowBackups}},
	{"/archive-actions/add", nil, []string{config.GrantClusterSettings}},
	{"/archive-actions/edit/", nil, []string{config.GrantClusterSettings}},
	{"/archive-actions/rename/", nil, []string{config.GrantClusterSettings}},
	{"/archive-actions/attach/", nil, []string{config.GrantClusterSettings}},
	{"/archive-actions/detach", nil, []string{config.GrantClusterSettings}},
	{"/archive-actions/remove/", nil, []string{config.GrantDBBackup}},    // deletes the content
	{"/archive-actions/forget/", nil, []string{config.GrantDBBackup}},    // deletes a snapshot, as /restic/purge
	{"/archive-actions/snapback/", nil, []string{config.GrantDBRestore}}, // puts a backup directory back from a snapshot
	{"/archive-actions/snapback-release/", nil, []string{config.GrantDBRestore}},
	{"/archive-actions/size/", nil, []string{config.GrantClusterShowBackups}}, // reads only
	{"/archive-actions/rebuild-catalogue", nil, []string{config.GrantDBBackup}},
	{"/archive-actions/drop-missing-snapshots/", nil, []string{config.GrantDBBackup}}, // reads the archives into the backup catalogue
	{"/archive-snapshots/", nil, []string{config.GrantClusterShowBackups}},            // reads only, as /restic/snapshots

	// Routes and Certificates
	{"/queryrules", nil, []string{config.GrantClusterShowRoutes}},
	{"/certificates", nil, []string{config.GrantClusterShowCertificates}},
	{"/tools", nil, []string{config.GrantClusterShowAgents}}, // local tools versions: what runs on the monitor host, like the agents view
	{"/actions/certificates-reload", nil, []string{config.GrantClusterCertificatesReload}},
	{"/actions/certificates-rotate", nil, []string{config.GrantClusterCertificatesRotate}},

	// SLA and Monitoring
	{"/actions/reset-sla", nil, []string{config.GrantClusterResetSLA}},
	{"/actions/addserver", nil, []string{config.GrantClusterCreateMonitor, config.GrantAppDeployment}},
	{"/actions/dropserver", nil, []string{config.GrantClusterDropMonitor}},

	// Cluster Actions
	{"/actions/switchover", nil, []string{config.GrantClusterSwitchover}},
	{"/actions/failover", nil, []string{config.GrantClusterFailover}},
	// Operator manual rejoin (cluster action): safe verb needs cluster-failover; the unsafe
	// verb needs cluster-failover AND cluster-rejoin-unsafe (RequiredGrants, like /actions/restart).
	{"/actions/rejoin", nil, []string{config.GrantClusterFailover}},
	{"/actions/unsafe-rejoin", []string{config.GrantClusterFailover, config.GrantClusterRejoinUnsafe}, nil},
	{"/actions/send-email", nil, []string{config.GrantClusterAlert}},
	{"/actions/send-alert", nil, []string{config.GrantClusterAlert}},
	{"/actions/stop-traffic", nil, []string{config.GrantClusterTraffic}},
	{"/actions/start-traffic", nil, []string{config.GrantClusterTraffic}},

	// Backup (master)
	{"/actions/master-logical-backup", nil, []string{config.GrantDBBackup}},
	{"/actions/master-physical-backup", nil, []string{config.GrantDBBackup}},

	// Testing and Benchmarking
	{"/actions/sysbench", nil, []string{config.GrantClusterBench, config.GrantClusterTest}},
	{"/actions/sysbench-stop", nil, []string{config.GrantClusterBench, config.GrantClusterTest}},
	{"/tests/", nil, []string{config.GrantClusterTest}},
	// Split-brain simulator endpoints (/test/split-brain-simulator/{simulate-*-failure,restore}).
	// Note the singular "/test/" — the "/tests/" rule above does not cover these.
	{"/test/split-brain-simulator/", nil, []string{config.GrantClusterTest}},

	// Replication
	{"/actions/replication/bootstrap", nil, []string{config.GrantClusterReplication}},
	{"/actions/replication/cleanup", nil, []string{config.GrantClusterReplication}},

	// Rolling Operations
	{"/actions/optimize", nil, []string{config.GrantClusterRolling}},
	// Intervention
	{"/actions/intervention-start", nil, []string{config.GrantDBMaintenance}},
	{"/actions/intervention-end", nil, []string{config.GrantDBMaintenance}},
	{"/actions/set-active-status", nil, []string{config.GrantClusterSettings}},

	{"/actions/rolling", nil, []string{config.GrantClusterRolling}},
	{"/actions/cancel-rolling-restart", nil, []string{config.GrantClusterRolling}},
	{"/actions/cancel-rolling-reprov", nil, []string{config.GrantClusterRolling}},

	// Security
	{"/actions/rotate-passwords", nil, []string{config.GrantClusterRotatePasswords}},
	// the security remediations: the plan is read with the variables, a fix changes the
	// configuration tags (as add-tag), a state fix acts on the servers (accounts, tags, a
	// rolling restart): the cluster settings grant
	{"/security/remediation-plan", nil, []string{config.GrantDBShowVariables, config.GrantClusterSettings}},
	{"/security/apply-fix", nil, []string{config.GrantDBConfigFlag}},
	{"/security/fix-state/", nil, []string{config.GrantClusterSettings}},

	// Configuration
	// the tags of every configurator type: the db grant, the proxy grant for the proxy type
	// (the longest pattern matching wins)
	{"/settings/actions/drop-tag/", nil, []string{config.GrantDBConfigFlag}},
	{"/settings/actions/add-tag/", nil, []string{config.GrantDBConfigFlag}},
	{"/settings/actions/apply-dynamic-config", nil, []string{config.GrantDBConfigFlag}},
	{"/settings/actions/drop-tag/proxy/", nil, []string{config.GrantProxyConfigFlag}},
	{"/settings/actions/add-tag/proxy/", nil, []string{config.GrantProxyConfigFlag}},
	{"/settings/actions/generate-configs", nil, []string{config.GrantProxyConfigFlag}},
	{"/settings/actions/preserve-variable", nil, []string{config.GrantProxyConfigFlag}},

	// Cluster Settings
	{"/settings/actions/reload", nil, []string{config.GrantClusterSettings}},
	// the S3 engine backed by a bucket of the registered account on the Cloud18 storage: a key made and kept
	{"/settings/actions/cloud18-s3-engine", nil, []string{config.GrantClusterSettings}},
	{"/settings/actions/reload-plan-info", nil, []string{config.GrantClusterSettings}},
	{"/settings/actions/git-push", nil, []string{config.GrantClusterSettings}},
	{"/settings/actions/git-repair", nil, []string{config.GrantClusterSettings}},
	{"/settings/actions/accept-compliance", nil, []string{config.GrantDBConfigAcceptCompliance, config.GrantProxyConfigAcceptCompliance}},
	{"/configurator/compliance-diff", nil, []string{config.GrantDBConfigGet}},
	{"/settings/actions/switch", nil, []string{config.GrantClusterSettings, config.GrantGlobalSettings}},
	{"/settings/actions/set", nil, []string{config.GrantClusterSettings, config.GrantGlobalSettings}},
	// which orchestrator (block or type) the cluster deploys on (#2657): also the provisioning
	// settings grant. The blocks themselves are the instance admin's (/api/orchestrators); the
	// trailing slash keeps prov-orchestrator-cluster and prov-orchestrator-script out of the rule
	{"/settings/actions/set/prov-orchestrator/", nil, []string{config.GrantProvSettings}},
	{"/settings/actions/change-plan-units", nil, []string{config.GrantClusterSettings, config.GrantGlobalSettings}},
	{"/settings/actions/clear", nil, []string{config.GrantClusterSettings, config.GrantGlobalSettings}},
	{"/settings/actions/discover", nil, []string{config.GrantClusterSettings}},
	{"/actions/reset-failover-control", nil, []string{config.GrantClusterSettings}},

	// S3 Provider Library (read: list + references; write: add/modify/drop)
	{"/s3providers", nil, []string{config.GrantClusterSettings}},

	// Config Management - MySQL Defaults and Preserved Variables (from origin/develop)
	{"/settings/mysql-defaults-cnf", nil, []string{config.GrantClusterSettings}},
	{"/settings/actions/save-mysql-defaults-cnf", nil, []string{config.GrantClusterSettings}},
	{"/settings/preserved-variables-cnf", nil, []string{config.GrantClusterSettings}},
	{"/settings/actions/save-preserved-variables-cnf", nil, []string{config.GrantClusterSettings}},

	// Maintenance
	{"/actions/checksum-all-tables", nil, []string{config.GrantClusterChecksum}},
	{"/actions/checksum-cancel", nil, []string{config.GrantClusterChecksum}}, // cancel the running table checksums (#2465)
	{"/actions/checksum-repair-all-tables", nil, []string{config.GrantClusterChecksumRepair}},
	{"/actions/analyze-all-tables", nil, []string{config.GrantClusterAnalyze}},
	// Vigie, the assistant (api_assistant.go): an analysis, no change, heavy on CPU; a request is
	// read and cancelled by the user who asked only (the handler checks it)
	{"/assistant/actions/ask", nil, []string{config.GrantClusterAnalyze}},
	{"/assistant/requests/", nil, []string{config.GrantClusterAnalyze}},

	// Provisioning
	{"/services/actions/provision", nil, []string{config.GrantProvCluster}},
	// the start of the cluster's services: any of the services' own start grants; each service is
	// started only with its own (cluster_services_start.go), the others are skipped
	{"/services/actions/start", nil, []string{config.GrantDBStart, config.GrantProxyStart, config.GrantAppStart}},
	// the stop of the cluster's services: any of the services' own stop grants; a running service
	// the caller may not stop refuses the whole stop (cluster_services_stop.go)
	{"/services/actions/stop", nil, []string{config.GrantDBStop, config.GrantProxyStop, config.GrantAppStop}},
	{"/services/actions/unprovision", nil, []string{config.GrantProvClusterUnprovision}},
	{"/api/clusters/actions/add", nil, []string{config.GrantProvCluster, config.GrantClusterCreate}},
	{"/opensvc-gateway", nil, []string{config.GrantProvCluster}},
	{"/opensvc-pools", nil, []string{config.GrantAppDeployment, config.GrantProvCluster}},

	// Staging
	{"/actions/staging-refresh", nil, []string{config.GrantClusterStaging}},
	{"/actions/staging-reload-script", nil, []string{config.GrantClusterStaging}},
	{"/actions/staging-reseed-from-parent", nil, []string{config.GrantClusterStaging}},
	{"/actions/create-staging", nil, []string{config.GrantClusterStaging}},    // on the parent; the creation is authorised as a cluster add (#1988)
	{"/actions/create-child", nil, []string{config.GrantClusterReplication}},  // on the parent: a new replication from its master (#1997)
	{"/actions/alter-engine", nil, []string{config.GrantDBOptimize}},          // ALTER TABLE ... ENGINE, a table rebuild like OPTIMIZE, cluster or one table (#1999)
	{"/actions/columnstore-rebalance", nil, []string{config.GrantDBOptimize}}, // a ColumnStore table rebuilt over every dbroot, cluster or one table (#2008)

	// Cluster Management
	{"/api/clusters/actions/delete", nil, []string{config.GrantClusterDelete}},
	{"/api/clusters/actions/rename", nil, []string{config.GrantClusterDelete}},

	// Graphite/Graphs
	{"/settings/actions/set-graphite-filterlist", nil, []string{config.GrantClusterConfigGraphs}},
	{"/settings/actions/reload-graphite-filterlist", nil, []string{config.GrantClusterConfigGraphs}},
	{"/settings/actions/reset-graphite-filterlist", nil, []string{config.GrantClusterConfigGraphs}},

	// User Management
	{"/users/send-credentials", nil, []string{config.GrantGrantShow}},
	// the emails of the users holding cluster-show-routes (the status app's SSO, #2158)
	{"/users/route-viewers", nil, []string{config.GrantClusterShowRoutes}},
	// User-issued API tokens covering the cluster (issue #1835): listing needs token-manage.
	{"/tokens", nil, []string{config.GrantTokenManage}},
	{"/api/monitor/actions/adduser/", nil, []string{config.GrantGrantAdd}},
	{"/users/add", nil, []string{config.GrantGrantAdd}},
	{"/users/update", nil, []string{config.GrantGrantModify}},
	{"/users/drop", nil, []string{config.GrantGrantDrop}},
	// a user's password: the owners (sysops, extsysops) through the rotation grant
	{"/users/rotate-password", nil, []string{config.GrantClusterRotatePasswords}},

	// External Roles
	{"/ext-role/subscribe", nil, []string{config.GrantExternalRole}},
	{"/ext-role/accept", nil, []string{config.GrantExternalRole}},
	{"/ext-role/quote", nil, []string{config.GrantSalesValidate}},
	{"/ext-role/refuse", nil, []string{config.GrantSalesRefuse}},
	{"/ext-role/end", nil, []string{config.GrantSalesUnsubscribe}},

	// Sales
	{"/sales/accept-subscription", nil, []string{config.GrantSalesValidate}},
	{"/sales/refuse-subscription", nil, []string{config.GrantSalesRefuse}},
	{"/sales/end-subscription", nil, []string{config.GrantSalesUnsubscribe}},
	{"/unsubscribe", nil, []string{config.GrantSalesRefuse}},

	// Docker
	{"/docker", nil, []string{config.GrantClusterDocker, config.GrantAppDocker}},

	// the usage push of the proxy and app sensors (DBU_RESOURCE_SENSOR.md)
	{"/apu/", nil, []string{config.GrantClusterResourceSensor}},
}

// globalSettingsACLRules defines ACL rules for global (cross-cluster) settings
// These are checked BEFORE cluster-level rules to prevent /settings/actions/switch
// from granting access to /api/clusters/settings/actions/switch
var globalSettingsACLRules = []ACLRule{
	{"/api/clusters/settings/actions/switch", nil, []string{config.GrantGlobalSettings, config.GrantGlobalAdminConf}},
	{"/api/clusters/settings/actions/set", nil, []string{config.GrantGlobalSettings, config.GrantGlobalAdminConf}},
	{"/api/clusters/settings/actions/clear", nil, []string{config.GrantGlobalSettings, config.GrantGlobalAdminConf}},
	{"/api/clusters/settings/actions/reload-clusters-plans", nil, []string{config.GrantGlobalSettings, config.GrantGlobalAdminConf}},
	{"/api/clusters/settings/actions/reload-clusters-plan-info", nil, []string{config.GrantGlobalSettings, config.GrantGlobalAdminConf}},
	// the Cloud18 login of the instance (#2159): status, connect, disconnect
	{"/api/clusters/settings/actions/cloud18-identity", nil, []string{config.GrantGlobalSettings, config.GrantGlobalAdminConf}},
	// load a -pull package from a file (#2309)
	{"/api/clusters/settings/actions/license-pull", nil, []string{config.GrantGlobalSettings, config.GrantGlobalAdminConf}},
	// the server credential stores, which hold the server secrets: sysops and extsysops only
	{"/api/clusters/settings/actions/server-secret-kv", nil, []string{config.GrantClusterServerCredentials}},
	// the admin login by one-time link (ADMIN_LOGIN_REVEAL.md): sysops and extsysops only
	{"/api/clusters/settings/actions/admin-login-reveal", nil, []string{config.GrantClusterServerCredentials}},
}

// terminalACLRules defines ACL rules for terminal access
var terminalACLRules = []ACLRule{
	{"/api/terminal/connect", nil, []string{config.GrantTerminalGlobal}},
	{"/api/terminal/list", nil, []string{config.GrantTerminalGlobal}},
	{"/servers", nil, []string{config.GrantTerminalDatabase}},
	{"/proxies", nil, []string{config.GrantTerminalProxy}},
	{"/apps", nil, []string{config.GrantTerminalApp}},
}

// checkACLRule checks if a user has the required grants for a specific rule
// Returns true if access granted, false otherwise
// Logs detailed information about missing grants when access is denied
func (cluster *Cluster) checkACLRule(strUser string, rule ACLRule, URL string) (bool, string) {
	user, ok := cluster.GetACLUser(strUser)
	if !ok {
		return false, "user not found"
	}

	// Check required grants (AND logic) - all must be present
	if len(rule.RequiredGrants) > 0 {
		var missingGrants []string
		var hasGrants []string

		for _, grant := range rule.RequiredGrants {
			if !user.Grants[grant] {
				missingGrants = append(missingGrants, grant)
			} else {
				hasGrants = append(hasGrants, grant)
			}
		}

		if len(missingGrants) > 0 {
			reason := fmt.Sprintf("missing required grant(s): %v (has: %v, needs all: %v)",
				missingGrants, hasGrants, rule.RequiredGrants)
			return false, reason
		}
		return true, ""
	}

	// Check allowed grants (OR logic) - any one is sufficient
	if len(rule.AllowedGrants) > 0 {
		for _, grant := range rule.AllowedGrants {
			if user.Grants[grant] {
				return true, ""
			}
		}
		reason := fmt.Sprintf("missing any required grant from: %v", rule.AllowedGrants)
		return false, reason
	}

	return false, "no grants defined for rule"
}

// matchACLRules checks if a URL matches any of the provided ACL rules
// Logs detailed information about permission denials
// Matches are checked in order of specificity (longer patterns first) to ensure
// more specific rules take precedence, but all matching patterns are tried (hierarchical fallback)
// URL patterns are literal substrings; this matcher does not implement wildcards.
// aclNoFallback: patterns whose denial is final. The fallback to a shorter matching pattern lets a
// read grant through where it is meant (/schema/events falls back to /schema); for the write
// sub-paths of the backups (delete, reconcile, verify, register, unregister, archive) it let the
// read-only /backups list rule grant them.
// Keyed by the exact rule pattern.
var aclNoFallback = map[string]bool{
	"/backups/":                         true,
	"/backups/verification-server/mark": true,
}

func (cluster *Cluster) matchACLRules(strUser string, URL string, rules []ACLRule) bool {
	// First pass: collect all matching rules with their pattern lengths
	type matchedRule struct {
		rule          ACLRule
		patternLength int
	}
	var matches []matchedRule

	for _, rule := range rules {
		if strings.Contains(URL, rule.URLPattern) {
			matches = append(matches, matchedRule{
				rule:          rule,
				patternLength: len(rule.URLPattern),
			})
		}
	}

	// If no matches, deny access
	if len(matches) == 0 {
		return false
	}

	// Sort by pattern length (longer/more specific first)
	// This ensures /api/clusters/settings/actions/switch is checked before /settings/actions/switch
	for i := 0; i < len(matches); i++ {
		for j := i + 1; j < len(matches); j++ {
			if matches[j].patternLength > matches[i].patternLength {
				matches[i], matches[j] = matches[j], matches[i]
			}
		}
	}

	// Check rules in order of specificity (hierarchical fallback)
	// If a more specific pattern denies access, try less specific patterns
	var matchedRules []string
	var deniedReasons []string

	for _, match := range matches {
		matchedRules = append(matchedRules, match.rule.URLPattern)

		granted, reason := cluster.checkACLRule(strUser, match.rule, URL)
		if granted {
			return true
		}
		if aclNoFallback[match.rule.URLPattern] {
			// a write sub-path denied here is never granted by the shorter read rule
			deniedReasons = append(deniedReasons, fmt.Sprintf("[%s: %s]", match.rule.URLPattern, reason))
			break
		}

		if reason != "" {
			deniedReasons = append(deniedReasons, fmt.Sprintf("[%s: %s]", match.rule.URLPattern, reason))
		}
	}

	// Log detailed information about why access was denied
	if len(matchedRules) > 0 {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn,
			"ACL denied for user %s on URL %s - matched patterns but insufficient grants: %v",
			strUser, URL, deniedReasons)
	}

	return false
}

// dbLogPaths defines log-related paths for database endpoints
var dbLogPaths = []string{
	"/processlist",
	"/status-innodb",
	"/auditlog",
	"/errorlog",
	"/sqlerrorlog",
	"/slow-queries",
	"/query-response-time",
	"/meta-data-locks",
	"/digest-statements-pfs",
	"/digest-statements-slow",
	"/actions/toggle-sql-error-log",
	"/actions/toggle-server-audit-log",
	"/actions/toggle-query-response-time",
	"/actions/toggle-meta-data-locks",
	"/actions/toggle-slow-query-table",
	"/actions/toggle-slow-query-capture",
	"/actions/toggle-slow-query",
	"/actions/set-long-query-time",
	"/actions/toggle-pfs-slow-query",
	"/actions/toggle-innodb-monitor",
	"/actions/explain-pfs",
	"/actions/explain-slowlog",
}

// checkDBLogAccess checks if user has access to database log paths
func (cluster *Cluster) checkDBLogAccess(strUser string, URL string) bool {
	if u, ok := cluster.GetACLUser(strUser); !ok || !u.Grants[config.GrantDBLogs] {
		return false
	}

	for _, path := range dbLogPaths {
		if strings.Contains(URL, path) {
			return true
		}
	}
	return false
}

// the pre and post scripts of the orchestrator actions (prov-<type>-<action>-pre-script, ...) are
// programs run on the replication-manager host around each action: the instance admin's, never a
// cluster owner's, set or cleared, as backup-snapshot-script (exclusive rules)
func init() {
	for _, key := range config.ProvActionScriptKeys() {
		pricingACLRules = append(pricingACLRules,
			ACLRule{"/settings/actions/set/" + key, nil, []string{config.GrantGlobalSettings}},
			ACLRule{"/settings/actions/clear/" + key, nil, []string{config.GrantGlobalSettings}})
	}
}
