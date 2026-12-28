# Changelog

All notable changes to replication-manager will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.0.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [3.1.58] - 2026-12-28

A maintenance release of the 3.1 line: a renewed Cloud18 git token is no longer lost at the next restart, a standby
that registers again by itself never pushes the configuration, a dependency update and configuration save
hardening, and the plugin signer built for the build machine. Topology, monitoring and failover are unchanged.

### Changed (dependencies and hardening)
- `github.com/klauspost/compress` 1.18.7 to 1.20.2 in every Go module (#2652, backport of #2650). The peer
  forwarder decodes an answer in the request goroutine and reads at most 64 MiB of it; the MCP handlers run under
  the recovery of mcp-go. No new setting.
- Configuration save: a secret setting that the local key cannot encrypt is left out of the saved file and of
  the config event log, and named (#2655, backport of #2653); a credential change that cannot be stored encrypted
  is refused (409); a key file that gives no key is an error line at start.

### Fixed
- Cloud18 git: an instance that renews its personal git token keeps the renewed token after a restart. The renewal
  wrote the new token beside the server's credential store, which is read first: on an instance whose store
  already held the token (or whose token is set in the configuration file under `/etc`), the first restart after a
  renewal brought back the token GitLab had just revoked, and every pull and push was refused from then on. The
  renewed token is now written through the credential store, like the project tokens.
- Cloud18 registration: a standby never pushes the configuration. An instance whose token GitLab refuses registers
  again by itself through Cloud18 (its daily token check); that registration pushed the configuration on any
  instance, the standby of a pair included. Only the active instance pushes now; the standby keeps its new tokens
  and pulls the active's configuration.
- Packages: the plugin signer is built for the build machine, not the package target (#2621, #2623).

## [3.1.57] - 2026-12-16

A fix release of the 3.1 line for active/passive pairs: the standby sees the master the active sees, the active restarted after its peer failed over alone monitors the elected master, the arbitrator's SQLite store keeps answering under load, and the switchover releases its read lock on its own session. Also two monitor stops fixed (a checksum of a table not in the dictionary, the cluster list) and plugin delivery to running plugins.

### Fixed
- Active/passive: the active that starts again after its standby failed over alone monitors the master the
  standby elected (#2538). When the active instance stopped together with its master, the standby, alone, won the
  arbitration and failed over; the old active, started again while its old master was still down, took Active
  back (the main instance does, as designed) but found no master: the elected server had no replica to prove it,
  its only replica being the old master. The cluster stayed without a master (ERR00012, ERR00021), not monitored,
  until the old master came back. An active that knows no master now asks its peer, at most every 30 s, for its
  last failover or switchover, and takes the elected master when the servers agree: it answers, it replicates
  from no server, no other server answers, and no replica proves another master. Nothing is written on a server
  and no replication link changes; the old master rejoins under the elected master when it comes back, as before.
- Active/passive: on the standby, a master whose check failed for a moment is Master again when it answers
  (#2544, a regression of 3.1.43). A failed check of the master (a name lookup timeout, a refused connection)
  moves it to Suspect until it answers again or `failover-falsepositive-ping-counter` checks have failed. Since
  3.1.43 the standby of an arbitrated pair kept it Suspect for good with its failure count, while the active
  showed it Master: the master looked down there while it served, and every later blip added to the count
  kept. The standby now runs the same topology designation as the active (the master it knows set master
  again at every pass, an extra master re-designated from what the arbitration peer names), as every
  replication-manager did up to 3.1.42; outside split brain the two monitors see the same topology. What
  stays the active's is every write: a standby never opens a master to writes (`read_only`) and never
  rejoins a server.
- Active/passive: outside split brain the standby writes nothing on a server and nothing in ProxySQL (#2544). The
  monitoring path still made a few writes on both monitors: opening a group replication master or a master
  outside master-slave to writes, setting read_only on a server back from Failed (the standby's own branch is
  removed: when a network problem on the standby's side alone, 10 s with the defaults, made it declare the live
  master Failed, it set read_only on that master as soon as it answered again, and writes were refused until the
  active reopened it) or on a server that becomes unconnected (outside split brain; in split brain the minority still
  protects the master it reaches), every ProxySQL write (bootstrap, writers and readers, users, multiplexing; with
  arbitration the bootstrap waits for the arbitration's decision at start: the instance made active creates the
  hostgroups, the standby never does, a later promotion bootstraps again; without arbitration the instance is active
  from the start and bootstraps at once, as before) and the staging switch
  (the post-detach script, read_only / read_write of the staging servers). They are the active's; the states
  those paths compute are kept on both.
- Arbitrator, SQLite store: a busy store is no longer taken for a lost one (#2561). The check of the store,
  run on every request, waited behind the requests using its single connection; past its 3 s deadline the store
  was closed under them and opened again next to the old connection, and the arbitrator answered HTTP 500
  (`database is closed`, `SQLITE_BUSY`) for about 30 s while the standby needed it to fail over. A busy SQLite
  store is kept as it is, and it is opened in WAL mode with a busy timeout: `arbitrator.db-wal` and
  `arbitrator.db-shm` now sit next to `arbitrator.db` in the arbitrator's working directory.
- Peer heartbeat: the arbitration unlock is taken with a proof; arbitrator request logging reduced.
- Rejoin: a crash record without an election GTID no longer stops replication-manager (backport from 4.0.x). An
  active started again after its peer failed over alone keeps the peer's crash record (#2538); when the old master
  came back, the log line of its synchronous rejoin read the missing GTID and the process stopped. The line reads
  it safely, and a panic in a rejoin is now that rejoin's failure, logged with its stack.
- Switchover: the old master's read lock is taken and released on one pinned connection (#2553). The switchover
  froze the old master with `FLUSH TABLES WITH READ LOCK` and released it with `UNLOCK TABLES` through the
  connection pool; the lock belongs to its session, and when the pool gave `UNLOCK TABLES` another session (the
  binary log check that the switchover's refresh starts on the same pool, since 2.3.37), the lock was released
  only if a kill happened to end its session, else it stayed on an idle session of replication-manager: nothing
  written passed on the old master, and the next switchover promoting it back waited behind it. The switchover
  now pins one session of the old master's pool from its kills to the release: both kills, the read lock and the
  binary log rotation run on it, `UNLOCK TABLES` too. No new timeout, state or parameter.
- Checksum: a table missing from the master's dictionary, or a checksum asked while no master is known, no
  longer stops the monitor (#2465). The checksum API answers 404 (the table is not in the dictionary yet: a schema
  refresh is requested, retry) or 503 (no master discovered) instead of starting the checksum, and the checksum,
  repair and divergence paths skip a table missing from a dictionary.
- Monitoring: a cluster list request (`GET /api/clusters`) that met a monitoring tick updating the cluster no
  longer stops the monitor (#2598): the JSON of the cluster walked maps the tick rewrote (`fatal error: concurrent
  map iteration and map write`, which nothing recovers). Every map that JSON reaches is now published whole,
  marshaled under its owner's lock, or left out of it, and the cluster list no longer walks the live servers,
  proxies, apps and configuration. Two SST jobs at once no longer stop it either (`concurrent map writes`).
- Plugins: a delivered build replaces a running plugin (#2602). The pull sync rewrote the installed file in
  place, which Linux refuses for a binary a process runs (`text file busy`): every plugin running at the pull
  stayed on its old build, with one warning per file and per pull. The new build is written next to it and
  renamed over it, keeping its mode: a running process keeps the old file, its next start runs the new one.
- Plugins: the plugin signer is built again at every build (#2592): a signer left by an older checkout failed to
  sign after the plugins were rebuilt, every public plugin was left unsigned and no enterprise plugin was built.
  A pulled copy of a plugin that is now built in (`plugin-enterprise-replication`, `-security`, `-workload`) is
  skipped, never refused: it no longer opens WARN0206 on every cluster.
- Log plugins: a binary whose manifest (`<binary>.manifest.json`) names another kind than a log plugin, an action
  tool a job runs, is never run as a log plugin, and a manifest that cannot be read rejects its binary (WARN0206).
  A log plugin of the enterprise tier runs only while the instance holds a licence, checked at each run: a licence
  installed later starts it without a reload. The licence plugin always runs.
- Capture files: the server texts they keep (replication status, processlist, InnoDB status) are masked before
  they are written.
- Archives (restic): the snapshot list is decoded while restic prints it and restic's error output keeps its
  last 64 KiB, so neither grows with the archive (#2542). The error messages are unchanged.
- Monitoring: during a network cut, the server check and the candidate election wait no longer than
  `db-servers-connect-timeout` (5 s by default) (#2616). The replica check of the candidate election had no
  deadline of its own and waited up to `db-servers-read-timeout` (3600 s by default) on a server cut off by the
  network: the tick stopped, and with it the minority side's protection of the master in split brain. The election
  now skips a replica the last check could not connect to (ERR00040) instead of trying it again. The other calls of
  the tick that can still wait on a cut server (ProxySQL administration, post-check calls) are left for a later
  release (#2619).

## [3.1.56] - 2026-12-14

A fix release of the 3.1 line: the monitor no longer stops on a nil master during a split brain, a physical
backup is completed only when its tool reports success, plugin delivery and Cloud18 registration. The failover,
switchover and rejoin decisions are unchanged.

### Fixed
- Backups: a physical backup is completed only when the backup tool reports success, as before 3.1.30.
- Monitoring: the monitor no longer stops on a nil master during a split brain (#2560). In a split where it
  cannot confirm authority, the minority fail-safe detaches the master while the monitoring tick reads it in
  parallel: the variables comparison of the servers (every 30 ticks) read the master again as nil during its scan
  and the whole process stopped, the standby of a pair in its peer's failover window included, so no failover
  happened. The tick now drops the detached master between its phases, when none of its parallel readers runs,
  and the readers read the master once.
- Every plugin built is published (#2549). The replication plugins (`replplugin-*`) and the archive plugins
  (`archiveplugin-pbs`, `archiveplugin-plakar`) were built and signed but left out of the published set of 3.1.55.
  The publish step now copies every signed family and fails the build when a built plugin is missing from the
  set or differs from it, so a release can no longer ship a partial set.
- A licence plugin delivered through the `-pull` git repository is accepted again (#2563). Its detached `.sig`
  is read where the back office delivers it; since 3.1.55 such a licence plugin was refused as unsigned and
  WARN0206 stayed open. The signature is still verified with the key built into the release.
- A fresh package starts without a cluster section (#2563): the `[Default]` section is the cluster `default`
  again, as the one-cluster configuration of the documentation expects, instead of a fatal error and a restart
  loop. It serves the GUI and the API and can be registered before the first database is declared.
- Cloud18 registration under a domain that belongs to someone else says that the URI is not available, instead
  of GitLab's raw error (#2563).
- No more one warning per unset credential at every start; an empty credential is a debug line (#2563).
- Cloud18 login: an account whose realm token carries no subject takes it from the ID token of the same sign-in
  (#2563); the in-app chat of a registered instance signs in through the realm, and GitLab's refusal of the chat
  application is held once (GWARN028) instead of being asked again at each login.
- Configuration: legacy key names are migrated to their current name on save.

### Added
- GWARN032: the plugin signing public key in use is not the official Signal18 key (#2549). A build that
  publishes plugins fails with such a key; a development build prints a banner.
- GWARN033: a plugin file delivered by `-pull` was refused while its installed copy still verifies and keeps
  running; one instance-level warning naming the file replaces a WARN0206 on every cluster (#2549).

## [3.1.55] - 2026-12-13

A plugin delivery and Cloud18 registration release of the 3.1 line. Topology, monitoring and failover are
unchanged, except that the end of a licence no longer turns arbitration off and that the on-premise SSH
checks of the monitor are bounded (below).

### Fixed
- The on-premise orchestrator no longer leaves a monitor goroutine blocked, nor the monitoring tick (#2532).
  The read of the database hosts' capacity over SSH (every 30 ticks) sent its connection error on a channel
  that only the provisioning operations read: with `onpremise-ssh` off, the default, or a host out of SSH
  reach, every on-premise instance kept a goroutine blocked from its first tick, the host list was never read
  again, each configuration reload waited 10 s for it, and a later provisioning could take that error as its
  own result. The error is now returned and the host left out of the list. The SSH reachability check
  (WARN0178), which runs in the monitoring tick, waited without limit for a host that accepts the connection
  and never answers: the tick stopped and nothing was monitored any more. Every SSH connection the monitor
  opens is now bounded, the connect, the handshake and the authentication by `db-servers-connect-timeout`, each
  command by `db-servers-exec-timeout` and its output to 64 KiB, and the hosts are checked and read together,
  so the tick waits at most one connect timeout. A host without a `cpu MHz` line in `/proc/cpuinfo` (arm64) no
  longer makes the read panic.
- The archive (restic) task queue of a cluster no longer freezes for good once its snapshot list exceeds 64 KB
  (#2537). `restic snapshots --json` prints the list as one line; the reader stopped at 64 KB, restic blocked on
  its full output pipe and every later archive task (fetch, purge, archive push, check) and the backups waiting
  on them stayed stuck. restic's output is now read to its end whatever the line length, and every restic
  command, the archive push included, runs under `backup-restic-timeout` (default 2 h): at the deadline restic
  gets SIGINT (it removes its lock), is killed 30 s later if still running, and the task fails with its archive
  state (WARN0093 for a fetch) instead of hanging. The same unbounded-line reader now copies the output of the
  backup and reseed tools to the log: a line over 64 KB no longer blocks the tool.
- Arbitration once unlocked on an instance stays unlocked on its release line (#2529). An instance that switched
  arbitration on with a support or partner plan keeps it whatever happens next on the 3.1 line: the end of the
  licence, the plan answered by the back office, a re-registration or an unregistration, a restart, an upgrade
  within the line. The end of the licence (ERR00122) used to make the failover ignore the arbitrator and to pause
  the standby's monitoring: neither happens any more. The unlock is recorded in the file `arbitration-unlocked`
  of the working directory; an instance that never unlocked arbitration keeps the plan's rule. The two instances of
  a pair are unlocked together: a standby that lost its registration (below) takes the unlock of its active.
- On an active/passive pair the standby keeps its Cloud18 registration after a restart (#2528). The config is
  saved by the active only, so the registration of the standby was never written: after a restart it was no
  longer registered (GWARN014) and stopped renewing its git token, losing GitLab access when the token ended.
  The registration, a token renewal and an unregistration are now saved at once on both instances.
- Each instance of a pair renews only its own personal git token (#2528): the token is looked up by the
  instance's own name, never by the URI both peers share.
- An instance on an older release keeps receiving the plugins it can verify. The plugins that carry their
  signature (below) are published in their own directory (`3.1/embedded/...`), and the back office delivers
  them only to a build that reads them; every older build keeps the set of its own build.
- Plugin builds are reproducible (#2519): no build path, VCS stamp or build id in a plugin, and go.mod's exact
  toolchain. The rootless images build with the official signing key, like the other images.
- A release's package build is no longer cancelled by a nightly build queued at the same time, and a plugin
  set that fails to publish fails the build instead of shipping unpublished.

### Changed
- A plugin carries its own signature (#2526). Every plugin binary is signed at build with the official key,
  and the signature, with the plugin's name and wire version, is embedded in the binary: it is the only proof
  the plugin was built by Signal18. replication-manager runs a plugin of any official build as long as it is
  delivered and speaks the wire version of its family; a plugin unsigned, tampered with, signed for another
  plugin or built for another wire is refused with WARN0206 naming the reason, for every plugin family (log,
  replication, archive) and for a plugin of the pull not installed. No `.sig` file is written or published any
  more. The licence file (`license.json` + `license.sig`) keeps its own signature.
- The plugin signature carries the plugin's build version; replication-manager refuses a plugin older than
  the minimum it ships for its family (every minimum empty in this release: every build accepted).
- A commercial plugin starts only when the instance holds a Cloud18 licence of its own identity: a paid
  licence, valid or expired (what was paid is kept for life), or a test licence still running. Commercial on
  the 3.1 line: the built-in `enterprise-*` log plugins (compliance, security, replication, workload) and the
  enterprise-tier archive and replication plugins. No licence, a licence of another identity or an ended
  test licence: they are not run, nothing is deleted, and GWARN031 says why on an instance that declares a
  support or partner plan. Free plugins never depend on a licence. replication-manager reads the licence
  file (`license.json` + `license.sig`) of its `-pull` repository by itself at each pull (no setting;
  `cloud18-license-file` stays an override) and the licence plugin.

### Fixed (apps)
- A monitor-only app (`app-monitor-only`, no image) is no longer marked Failed with APPERR012 while its check
  passes: it has no service definition to render (backport from 4.0).

### Fixed (air-gapped seats)
- An air-gapped seat keeps its plugins across a package upgrade. license-pull wrote the detached `.sig` of a
  licence package into the package's own plugin directory, which the upgrade replaces: every seat plugin built
  before the embedded signature was refused after it. The `.sig` are now kept in the datadir
  (`licence-sigs`), read by every plugin check; the package's pre-install step moves the ones an earlier
  release wrote there, so a seat upgraded from an earlier release loads its plugins with no new license-pull.
- The licence builder gives every plugin it signs a detached `.sig` over the signed binary too, so a seat
  built today loads on a release before the embedded signature as on this one.

### Changed (licence end)
- A commercial plugin running under a test licence stops by itself when that licence ends (or when no licence
  is held any more), within a minute, without a restart: a replication plugin is stopped with ERR00132 saying
  why, its link, state and position kept; the built-in `enterprise-*` log plugins are no longer run; they start
  again by themselves when a licence is delivered. A paid licence, valid or expired, never stops anything.

### Upgrade notes
- A standby restarted before 3.1.55 may have lost its registration: register it again once under the same URI
  (a reconnect), it keeps it from then on.
- Arbitration is recorded as unlocked at the first heartbeat of 3.1.55 when it is on with a support or partner
  plan; the unlock holds for every later 3.1 release. Moving to 4.0 follows the 4.0 licence.
- **Commercial plugins need a licence of the instance.** An instance without a Cloud18 licence file in its
  `-pull` repository (or whose test licence ended) no longer runs the built-in `enterprise-*` log plugins
  nor its enterprise-tier plugins after the upgrade, whatever its plan. Ask Signal18 for the licence of the
  instance.
- From 3.1.55 on, a plugin built before the embedded signature is still accepted when the `.sig` its release
  shipped verifies it; nothing else. Releases before 3.1.55 cannot read an embedded signature: they keep
  verifying against their own `.sig`.

## [3.1.54] - 2026-12-12

A security and fix release of the 3.1 line.

### Security
- API: authorization checks on cluster routes. The topology, server, proxy and app reads, the tag and graphite
  filter list reads, the lost events route and the usage pushes of a cluster check the cluster's ACL as their
  sibling routes do. The reads every user of the cluster sees need no extra grant; the lost events need
  `db-show-logs` or `cluster-failover`; the usage pushes need `cluster-resource-sensor`, which the jobs and
  sensor tokens carry.
- API: authorization checks on the certificates, tools and settings reload routes of a cluster
  (`cluster-show-certificates`, `cluster-show-agents`, `cluster-settings`).
- API: authorization checks on the security remediation routes: the plan needs `db-show-variables` or
  `cluster-settings`, a tag fix `db-config-flag`, a state fix `cluster-settings`.
- Swagger lists the 403 answer of these routes.

### Fixed
- Backup encryption: a split dump backup is taken again with `backup-encryption` on; staging and child clusters
  seed from a parent whose logical backups are encrypted (decrypted into owner-only temporary copies, removed
  after use); a restore takes the newer of a plaintext backup left from before encryption and its encrypted
  form, never the stale plaintext one.
- Child and staging seed: a parent logical backup that failed or still runs is never restored; the seed is
  refused with the reason.
- Dynamic configuration of a database server: a line of a configuration file that only mentions a command is
  skipped with a warning; it ended the parse and lost the commands of the tags read after it.
- Server variables are refilled in place and the last complete read is kept when a read fails: a CDC link no
  longer sees `log_bin` missing during a refresh and raises a false error.
- Login: a session is again the account's on every cluster where the account has one, as before 3.1.52; the
  login path follows the account's stored password, never a grant; the instance-wide admin pages take the
  instance's own admin only.
- Switching a server read-only or read-write without a connection returns an error instead of stopping
  replication-manager.
- Database servers added or removed through the API are kept in the dynamic configuration and reach the peers;
  a server of the system configuration cannot be removed (HTTP 409); an add takes one more node of the
  cluster's per-node plan and is refused with HTTP 409 when the plan cannot grow. The drop routes return their
  errors (404, 409) instead of 200.
- Clusters added through the API get their own copy of the default settings maps: a setting changed on one of
  them no longer reaches the others.
- The embedded Carbon no longer limits replication-manager to one CPU core; a physical backup compresses in
  parallel.
- MySQL 8.0 and 8.4 semi-synchronous replication loads the source and replica plugins.
- Support chat: a held support login is logged once, not retried for 10 minutes by the instance's own logins.
- Login page: Tab from the username reaches the password field.
- Regression tests: a panicking test is a FAIL of that test with its configuration restored; a bench panic no
  longer stops replication-manager.

### Upgrade notes
- **Users without a grant on a cluster now get HTTP 403** on these routes where they could read them before.
  A user of another cluster, or a token of another instance, needs a grant on the cluster it reads.
- **Crash viewer (lost events)**: needs `db-show-logs` or `cluster-failover` on the cluster.
- **Status codes**: the server and slave object reads answered a refused caller with HTTP 500; they answer 403
  now. An API token scoped to other clusters gets the generic ACL refusal message on these routes.
- **Usage pushes**: the jobs and sensor tokens keep working without being reissued: their grants are read from the
  `system` account at each push, and replication-manager sets that account's grants itself. When `system` is
  defined in `api-credentials-acl-allow` in the system configuration, its grants there must include
  `cluster-resource-sensor`.

## [3.1.23] - 2026-03-24

### Added
- Data divergence detection: `IsDivergeData` state on servers with new ERR00103 error to skip diverged slaves during switchover candidate election (#1412)
- Table checksum repair: foreign key checks disabled during repair, progress reporting, and metadata caching on disk with reload support (#1412)
- Sysbench version auto-detection with noise control and version-specific syntax selection (#1409)
- Custom build tag support for GitHub Actions release workflow
- Graph view in dashboard front-end for topology visualization

### Fixed
- Checksum cleanup on full-table checksum runs (#1412)
- IsInChecksumIgnoreTables logic corrected (#1412)
- SetDataDiverge and IsDataDiverge state management after single-table repair (#1412)
- Error state preservation across checksum operations (#1412)
- Checksum scheduler activation typo in front-end settings (#1412)
- Wrong ERR reporting corrected when state is OK
- Dashboard SchedulerSettings copy-paste issue (#1412)

### Changed
- Dependency upgrade: `google.golang.org/grpc` bumped from 1.76.0 to 1.79.3
- GitHub Actions: nfpm install path and publish package paths corrected; job timeout increased

## [3.1.22] - 2026-03-12

### Added
- Table checksum repair operations: per-chunk repair from default schema using a temp table, ACL support for repair-all, and alerts on completion (#1408)
- Restic S3 backend: AWS endpoint and prefix configuration, force-init support, and per-repo append mode control (#1402, #1406, #1407)
- Restic progress bar display in task tracking and API progress exposure (#1404, #1405)
- Legacy restic snapshots API format support via `?format=legacy` query parameter (#1404)

### Fixed
- Checksum range condition corrected for multi-column primary key scenarios (#1408)
- Restic task state and API response consistency (#1404)
- Restic S3 prefix persistence and empty-prefix guards after init (#1402)
- Restic append mode correctly bypassed for AWS S3 backends (#1406, #1407)
- MyDumper default source-data warning silenced (#1403)

### Changed
- Restic swagger output normalized to consistent formatting (#1404)
- Unused AWS signin dependency removed (#1402)

## [3.1.21] - 2026-03-11

### Added
- Concurrent app refresh with configurable concurrency (#1393)
- Configurable schema metadata scan timeout (#1391)
- Cross-platform Restic unmount support with admin-selectable mount directories under strict path checks (#1395, #1399)
- Human-readable size display in backup listings and GUI table views
- TPCC sysbench runtime override support

### Fixed
- Password leakage in schema scan logs (#1391)
- Missing `rows.Err()` checks after scan loops in schema.go (#1391)
- gRPC protobuf field number collision in Index struct (#1394)
- TLS config registration using correct name in `mysql.RegisterTLSConfig`
- Checksum multi-column handling and chunk min/max key validity (#1398)
- Deterministic shard table sorting by size
- Table size percentage sanitization when totals are missing

### Changed
- gRPC v3 responses refactored around generic protobuf containers (#1394)
- Schema scans refactored to bulk-load metadata with structured CRCs, reducing lock pressure (#1391)
- Checksum efficiency improved with prepared statements and forced Primary Key scan (#1398)

## [3.1.20] - 2026-03-07

### Fixed
- Arbitrator startup failures: SQLite driver registration and key path resolution corrected
- Table checksum shard column ordering fixed for multi-column primary keys

### Changed
- Docker image layer caching improved by moving apt-get install before COPY instructions

## [3.1.19] - 2026-03-05

### Added
- Restic additional environment variable overrides for S3 and custom backend configuration (#1383)

### Fixed
- Schema refresh made lightweight to avoid overhead when shardproxy is not in use (#1387)
- Master schema refresh triggered when dictionary tables are empty to avoid stale state (#1387)
- Schema query scan field alignment corrected to prevent silent misreads (#1386)
- Missing tables restored to schema results (#1388, #1389)
- MariaDB persistent analyze syntax enforced; multi-dot table identifiers rejected; qualified names quoted (#1384)
- Analyze table identifier validation hardened to prevent SQL injection in persistent analyze statements (#1384)
- Restic S3 force-init cleanup path corrected; insecure TLS configuration removed (#1380)
- Restic environment variable parsing hardened; AWS credential gating clarified (#1380, #1383)
- Config error message wording and spelling corrected

### Changed
- Dependency upgrades: docker/cli, cloudflare/circl, rollup, minimatch, react-gauge-component, ajv, immutable

## [3.1.18] - 2026-03-04

### Added
- Splitdump backup/restore pipeline integrated into cluster backup workflows (#1358)
- Configurable splitdump shard size with UI control and per-cluster defaults (#1366, #1367)
- Splitdump restore: GTID handling, missing table resilience, and binlog suppression (#1363, #1364)
- Splitdump preamble helpers and schema file identification (#1363)
- Logical reseed async flow with hardened restore workflows (#1370)
- pgzip tuning exposure and improved setting logs (#1370)
- Functions to retrieve absolute path of replication-manager executable and CLI script (#1369)
- Table checksum scheduling with schema cache requirement and bounded polling (#1371, #1372)
- Local backup deletion to reclaim disk space (#1373)
- Backup GUI: display columns for action cells and improved delete guards (#1373)

### Fixed
- Restic purge handler deadlock (#1374)
- Backup delete guards hardened to block deletion during active jobs (#1373)
- Orphaned backup metadata warnings suppressed per-file (#1372)
- Checksum race condition resolved; explicit HTTP 202 on deferral; reduced log noise (#1371, #1372)
- Splitdump line parser: statement ending handling, empty USE statement prevention (#1367)
- Splitdump shard naming stabilized (#1366)
- Splitdump stream size option validation (#1366)
- Splitdump CLI path test aligned with lookup fallbacks (#1370)
- Change log decoding and backup logging limited to avoid noise (#1370)
- Logical reseed workflows hardened for safer restores (#1370)
- macOS builds disabled due to syslog dependency (#1358)

## [3.1.17] - 2026-02-24

### Added
- Schema monitoring for table/column/index differences between master and slaves with shardproxy integration (#1305, #1306)
- Manual database variable override and preservation system with three-tier preserved variables and UI indicators
- Config drift detection with HasConfigDiff field and visual indicators navigating to Variables tab
- Restic FUSE mount operations with strict path resolution and auto-disable on unavailability (#1343)
- Restic reseed with metadata cache, safer API defaults, and UI updates (#1342)
- Restic SFTP backend support via backup-restic-local-repository configuration
- Restic backup-restic-host configuration and new configurable options (#1338)
- Restic keep-tag handling with strict validation and improved error reporting (#1338)
- Restic permission validation with unit tests (#1332, #1333)
- Configurable compression level and parallel blocks for backup and SST/restore operations (#1336)
- `splitdump` CLI command: pipe dump.sql to replication-manager-cli with safe filename sanitization (#1339, #1340, #1341)
- Docker rootless image variants with fixed UID/GID 10001:10001 for production deployments (#1334)
- App provision and unprovision grants with enhanced error handling and monitoring status updates (#1348, #1349)
- Service plan reload for clusters (#1349)
- Replication master retry count configuration and UI (#1282)
- `HasRunningDBJobs` method to defer restart container cookies when jobs are active
- Config fetch cookie checks on server init and on prov-db-start-fetch-config change (#1307)
- OpenSVC overwrite support for existing config and secret objects
- OpenSVC certificate loading failure handling
- ClearOldCookies method to clean up stale cookies during cluster initialization
- Pushover integration in shared logging mechanism
- Error 2002 handling in log parsing with level-based error log control (#1290, #1291)
- Provision check in ResticPurgeRepo to prevent operation on unprovisioned clusters
- Sample deployment configuration for environment variables
- GitHub Actions workflow for release binary builds
- One-liner installation script for embedded binary
- SQL error log level configuration method for cluster settings

### Fixed
- MyDumper version-aware flag handling: restore legacy flags for older versions, use --trx-tables for newer (#1351, #1356, #1357)
- Smart/curly quote replacement in VariablesMap loadFromSection and LoadFromTempConfigFile
- Restic mount directory uses working-dir/cluster/mount to prevent permission issues (#1343)
- Restic critical security and reliability issues in core (#1332)
- Restic worker processing when task queue is empty
- Restic nil pointer check before accessing paused state
- OpenSVC config/secret object creation using new KeysExists method (#1346)
- Proxy tracking in query rules monitoring (#1326)
- Backup validation and state warning logic (#1324)
- Schema string delimiter in columnDefQuery function
- Job version check skipped for non-OpenSVC orchestrators
- Job scheduler table check includes error details in warning state
- Job run: script existence check and error propagation in CheckJobsVersion
- Job run: job check cookie setting for outdated job files
- JobsCheckFinished extended to include sqlerrorlog and auditlog tasks
- JobsCreateTable column type check for MEDIUMTEXT
- User populated from Username (login) field, not Name (display name)
- MasterSlaveTimeDiff JSON tag casing
- StaticCheck linting issues: ST1013, S1002, QF1011, and context leaks (#1327)
- Arbitrator startup failure with missing config backup directory (#1309, #1313)
- Docker verbosity set to normal for images
- Docker maxscale repo skip
- Replication event time display in DBServerGrid

### Changed
- dbhelper package split from monolithic 4406-line file into organized modules (#1314)
- dbhelper SQL injection vulnerabilities eliminated via parameterized queries
- dbhelper database vendor abstraction layer introduced
- Preserved variables config streamlined with server exclusions and file copying refactor
- VariablesMap deployed values tracking with mutex protection
- MasterRetryCount renamed from ReplicationMasterRetryCount for consistency
- ChangeMaster options streamlined with helper functions
- Mattermost client upgraded to public model (#1308)
- Environment config handling and runtime defaults improved (#1316)
- OpenSVC API response logging changed from Info to Debug level
- Global clusters slice refactored to use guarded async thunks
- Ignored server handling improved across Variables and ClusterDBTabContent UI components
- Version extraction improved: extractVersionFromOutput handles multi-line output and moved to version package
- Restart cookie management refactored with new naming and state-based logic
- Bootstrap script cleanup refined to preserve custom configurations
- Go builders upgraded from 1.23 to 1.24 in Docker images

### Security
- Backup repository value encoded to base64 in BackupSettings to prevent unsafe values
- SQL injection prevention in dbhelper parameterized queries
- File path injection prevented in splitdump using sanitizefilename library
- Mattermost CVE-2025-12421 account takeover vulnerability fix (#1308)

## [3.1.16] - 2025-12-03

### Added
- Restic task queue management with cancel, pause, and resume operations (#1283)
- Active-passive topology support for failover and replication processes
- Audit log fetch level configuration and tailer support (#1273)
- API endpoints for Restic task management and queue modifications
- FetchTask invocation in backup operations for improved task tracking

### Fixed
- Improve backup server retrieval and add nil checks (#1281)
- Update optimizer configuration for MariaDB and MySQL (#1271)
- Change terminal session default to disabled for non-OpenSVC orchestrators
- Add 'terminal' grant to API user ACL configuration

### Changed
- Refactor ResticRepo to ResticManager for better naming consistency (#1279)
- Rename log archive references to log restic throughout codebase
- Add deprecated configuration key detection and logging standardization (#1275)
- Rename SendStats to FetchStats for improved metrics handling

## [3.1.15] - 2025-11-14

### Fixed
- MySQL 8.4 compatibility: mysqlbinlog option issue after rejoin (#1267, #1259)
- Update regex to correctly capture numeric version format in version parsing
- Update SSL mode checks to reflect MySQL 8.0 changes and remove deprecated checks
- Simplify SSL mode handling for client-dump and client-binlog tools

## [3.1.14] - 2025-11-14

### Added
- Post-backup script support for automated backup management (#1261)
- Web log retrieval endpoints with Redux integration
- SBOM (Software Bill of Materials) generation for GitHub
- Customizable post-backup scripts with configurable execution
- GetCompactJson method for improved cluster JSON responses

### Fixed
- Ensure backup server is set and handle missing server cases
- Handle nil disk usage in backup free space checks
- Disable free space check before backup processing
- Fix flooding when decrypt fails due to credentials change (#1255)
- Handle path resolve on storage update (#1250)
- Update variable indexing and mask S3 secret keys in JSON responses
- Adjust MySQL version compatibility in backupBinlog function

### Changed
- Comment out failover check for provisioning in OnPremiseConnect (#1264)
- Refactor MySQL version handling functions for consistency
- Simplify Docker command handling by removing variable parsing
- Enhanced password rotation logic to handle immutable credentials
- Jobs script check and upgrade improvements (#1248)

### Security
- Add immutability checks for ProxySQL and MDBS Proxy password rotation
- Enhanced credential management with immutability validation

## [3.1.13] - 2025-10-07

### Added
- OpenSVC workload component integration (#1244)
- OpenSVC stats retrieval in Home, Top, and cluster views
- ACL check for OpenSVC stats API endpoint
- Conditional authentication for GetDaemonNodeStats based on UseAPI flag

### Fixed
- Change warning to error level for duplicate ServerID check
- Update Ping function to clarify read-only and staging server conditions
- Add DB credentials check to prevent invalid configuration
- Add OpenSVC thresholds checks and enhance error handling
- Fix CPU load color calculation in OpenSVCNodeCard

### Changed
- Refactor staging server management and configuration retrieval
- Enhance Ping function to handle staging servers in read-only and rejoin logic
- Optimize OpenSVC stats reload frequency for improved performance

## [3.1.12] - 2025-10-02

### Added
- Log optimize level configuration and UI support
- API endpoints to check task necessity and cluster log access (#1234)
- API endpoint to check if a task needs to be performed on a server
- API endpoint to check if a cluster can fetch logs

### Fixed
- Fix admin check in global tabs to use optional chaining (#1233)
- Update log fetch response to return boolean values
- Improve error messages in GetSlowLogTable for better debugging

### Changed
- Refactor job entry handling with new API endpoints for server tasks
- Refactor CheckTaskNeeded to use constants for task names
- Remove redundant 'can-run-jobs' endpoint
- Update useEffect dependency to include loggedUser for admin tab visibility

## [3.1.11] - 2025-10-01

### Added
- Restic password management functionality with API endpoints (#1230)
- Support for backing up and restoring Restic config files
- Benchmark regression tests (#1213)

### Fixed
- Fix incorrect variable name for relay log file in SlaveStatus import (#1229)
- Fix typo in error log filename
- Fix warning message in ResticFetchRepo for repo initialization error
- Fix table creation queries to ensure they only create if not exists

### Changed
- Switch to Viper-based solution for environment-based settings (#1213)
- Implement environment variable check for username and password in CLI
- Refactor login error handling to improve credential validation
- Fix camel case number of proxies in JSON cluster response

## [3.1.10] - 2025-09-25

### Added
- Cookie management for wait error log and slow query log (#1222)
- Fetch error log and slow query log level settings to configuration and API
- Logging levels in dbjobs_new.sh script
- API endpoints for app service management: start, stop, and restart actions

### Fixed
- Fix nil pointer dereference in Refresh function (#1219)
- Fix log task type in handlerMuxServersWriteLog
- Handle API call errors gracefully in needRefreshConfig function
- Add configuration handling for rolling restart in StartDatabaseWaitRejoin
- Fix hostname not found due to missing variable
- Fix redirect URL in GetMeetToken function

### Changed
- Refactor HAProxy logging to use consistent logging module (#1222)
- Refactor HAProxy logging levels from Info to Debug to reduce noise
- Add Svname field to Backend struct and update Refresh method
- Refactor SetMaster and SetMasterFQDN functions to use pool parameter
- Enhanced logging for FetchErrorlog and FetchSlowquery modules
- Refactor measurement configuration and disable for OSC

## [3.1.9] - 2025-09-11

### Changed
- Refactor error logging in arbitrator handlers to use LogModulePrintf method

## [3.1.8] - 2025-09-11

### Added
- Sponsor user creation in Bootstrap process when sponsor email provided (#1200)
- User data assignment in authSlice login action
- Enhanced Slack integration and alert logging levels

### Fixed
- Remove redundant dispatch of whoami in PageContainer
- Remove redundant user object assignment in authSlice login action
- Remove redundant retrieval of logged user from localStorage

### Changed
- Refactor user credential management: consolidate creation and grant handling
- Enhance cookie management for database users
- Add execution timeout configuration for user operations

## [3.1.7] - 2025-09-09

### Added
- /api/whoami endpoint to retrieve user information from JWT token (#1198)
- Application provisioning framework with template support
- Drop app functionality in cluster management API and UI
- S3 mount support and storage path configuration
- Application template repository management
- Provisioning app HA topology setting with credit adjustments
- Application credit management features
- Reset from template functionality for apps
- Save as template functionality for apps
- Git Clone functionality with volume and subpath support
- Docker command support in app configuration and UI
- Script for managing database jobs with encryption and API integration

### Fixed
- Fix API route for app drop action to use plural 'clusters'
- Fix app monitor removal handler to use correct appId
- Fix cluster list handling and improve error management
- Multiple UI/form rendering fixes across app components

### Changed
- Refactor authentication flow with Redux state management
- Refactor user authentication to use Redux instead of localStorage
- Enhanced error handling and logging throughout application
- Add base64 encoding for alert and backup script settings

## [3.1.6] - 2025-06-24

### Security
- Fix masking of script credentials

### Added
- Enhanced cluster subscription logic using JWT instead of username

### Fixed
- Specify version for gopls installation in Dockerfile
- Add file existence check before sed operation in scripts

## [3.1.5] - 2025-06-12

### Fixed
- Remove unused log import and comment out logging in ParseLine function
- Ensure proper timestamp extraction in ErrorLogWatcher

### Changed
- Extract token rotation logic into separate function for clarity

## [3.1.4] - 2025-06-04

### Added
- Epoch field to YAML configuration files (#1149)
- RunTaskV2 to OpenSVC API

### Fixed
- Remove 'epoch' key from YAML configuration files for packaging compatibility
- Correct 'dependencies' key to 'depends' in YAML configuration files (#1149)
- Add dependencies section for replication-manager-client in OSC and provisioning YAML
- Increase context timeout for heartbeat check to reduce false positives
- Fix log level for file by reloading hooks after log file level change

### Changed
- Refactor heartbeat check for slaves using goroutines and context timeout
- Improve auto failover false positive state detection

## [3.1.3] - 2025-05-30

### Added
- 'cluster-analyze' grant and ACL checks integration
- DataTable component with unique keys and grouping/expanding features
- Persistent analysis option and related cluster settings
- analyzeUsePersistent field to Swagger documentation

### Fixed
- Process monitoring regression using IS on MySQL <8 (#1143, #1141)
- Execute bash script when server set to maintenance mode (#1139)
- Update isDownList and isFailableList for non-200 response status
- Update searchData function to handle undefined data
- Update fetching conditions in clusterSlice to use correct state structure
- Increase timeout in CreateMeetUserClient for better reliability

### Changed
- Improved filtering and sorting in cluster sharing

## [3.1.2] - 2025-05-20

### Fixed
- Update mailer JSON field names to camelCase for consistency

## [3.1.1] - 2025-05-20

### Fixed
- Mailer TLS handling improvements

---

## [3.0.32] - 2025-12-18

### Fixed
- Improve error handling in CheckBackupFreeSpace function for missing backup server and disk usage
- Add table creation for replication_manager_schema in MoveLogsToDailyTable

## [3.0.31] - 2025-10-07

### Changed
- Refactor staging server management with improved configuration retrieval
- Enhance Ping function to handle staging servers in read-only and rejoin logic
- Change warning level to error for duplicate ServerID check in CheckSameServerID

## [3.0.30] - 2025-07-05

### Security
- Add base64 encoding for alert and backup script settings

### Fixed
- TLS handling in mailer (#1064, #1061)
- Add error handling for file opening in whitelist regexp operations

## [3.0.29] - 2025-04-28

### Added
- Email notification enhancements with expanded recipient handling (#1127)
- Mattermost/Meet integration for alerts
- Use of global mailer config for all clusters

### Changed
- Refactor cloud18 fields for better alert configuration flexibility
- Improved error handling in EmailMessage function

## [3.0.28] - 2025-04-24

### Added
- Comprehensive GTID handling enhancements for MariaDB replication (#1124, #1123)
- Reseed from parent cluster functionality with GTID merging logic
- Backup on successful reseed implementation
- Support for replication multisource head clusters

### Changed
- Improved GTID parsing and metadata management for mydumper jobs
- Enhanced logging for slave startup with detailed GTID information

### Fixed
- Fix GTID position setting for MariaDB

## [3.0.27] - 2025-04-18

### Changed
- Simplify conditional rendering of proxy start/stop options
- Enhanced logging throughout proxy management

## [3.0.26] - 2025-04-18

### Added
- Process kill/query thread functionality (#1113)
- Web terminal functionality (initial implementation)
- Support for SSL client parameter handling for MySQL versions

### Fixed
- GTID binlog state reset on reseed for strict GTID compliance (#1112, #1111)

### Changed
- Increase gzip buffer size for improved performance (#1115)
- Enhanced reset slave operations with extended timeouts
- Refactor mysqldump user backup handling

## [3.0.25] - 2025-04-11

### Added
- Disk space validation before logical/physical backups (#1097, fixes #1095)
- DiskStatManager for real-time disk statistics
- Backup size estimation with free space checks
- Add backup-mysqlclient-options configuration
- Docker image handling for provisioning

### Changed
- Improved error logging throughout backup operations
- Reduce backup growth percentage threshold for reliability

## [3.0.24] - 2025-04-03

### Added
- Web terminal access to servers and proxies (#1089)
- Terminal session management via WebSocket
- JWT parsing for WebSocket authentication
- Terminal access control via ACL grants
- SSL mode configuration for MySQL client connections

### Fixed
- Fix myloader table index issue causing unusable nodes (#1088)

## [3.0.23] - 2025-03-31

### Changed
- Improve failover determination logic (false positive fixes)
- Disable errant transaction checking when master state is failed
- Better reporting of auto-failover events
- Add status checks for slave error, late, and standalone states

## [3.0.22] - 2025-03-27

### Added
- Git user login support for authentication (#1077)
- Mattermost/Meet integration for chat and support (#1074)
- Cloud18 alert configuration and Slack integration

### Changed
- Staging refresh script refinements
- Improved replica selection for standalone configuration
- Add super-read-only in workload freezing (#1076)
- Lock users during backup workload freeze

## [3.0.21] - 2025-03-22

### Added
- Health check endpoints for cluster status monitoring (#1070)
- Peer cluster health status retrieval with interval-based updates
- Cloud18 alert configuration for Slack/Mattermost
- API documentation with Swagger UI
- Support log level configuration

### Changed
- Email recipient filtering improvements

## [3.0.20] - 2025-03-21

### Added
- Mattermost alert posting support with advanced messaging (#1068)
- Cloud18 SSH integration for support chat
- Git token refresh mechanism
- Mailer pool management with ReinitPool method

### Changed
- TLS handling and secure mode support in mailer (#1067, #1066)
- Rate limiting for health status updates

## [3.0.19] - 2025-03-07

### Added
- Complete web terminal implementation with SSH/MySQL sessions (#1055, #1054, #1053)
- Client TLS certificate support with extended validity (100 years)
- Docker run arguments for database and proxy configurations
- Password handling for mysql/mytop commands
- Dark mode support for terminal UI

### Fixed
- HAProxy backend recovery fixes

## [3.0.18] - 2025-02-28

### Added
- Full terminal access to databases and proxies
- Session management with credentials based on user role
- Terminal UI with improved layout and navigation
- File download from terminal sessions
- Web terminal routing and endpoint management

## [3.0.16] - 2025-02-06

### Added
- MySQL 8.4+ version support with Executed_Gtid_Set field (#1038, #1036)
- Measurement parsing and unit handling for configuration values
- Partner info addition to cluster management
- Restic backup system enhancements

## [3.0.15] - 2025-01-21

### Added
- Staging refresh script improvements (#1035, #1034, #1033, #1032, #1031)
- Restic repository initialization and validation
- Automatic repository initialization if missing
- Restic purge strategy configuration
- Restic task queue management with unlock functionality
- Backup retention options for Restic

## [3.0.14] - 2025-01-17

### Added
- HTTP error suppression with custom log adapters (#1030, #1029, #1025)
- Tmpfs volume configuration for database containers
- Restic job queue processing
- Archive-level log settings

### Changed
- Improved backup stats retrieval

## [3.0.13] - 2025-01-14

### Added
- External role subscription management (extdbops, extsysops) (#1024, #1022, #1020)
- Cloud18 configuration enhancements
- Discovered state management when topology known
- Autoseed and autorejoin action toggles

## [3.0.12] - 2025-01-09

### Added
- Cluster rename functionality with unprovision validation (#1018, #1016, #1015, #1014)
- Staging configuration options and refresh endpoints
- ACL switch settings with on/off states
- Git user configuration for Cloud18

### Changed
- Provisioned cluster rename prevention

## [3.0.11] - 2025-01-07

### Added
- Cloud18 DBA and sponsor user credentials support (#1010)
- User creation for (ext)sysops and (ext)dbops roles
- Role-based credential management
- Sponsor credential revocation on subscription end
- Sales subscription scripts

## [3.0.10] - 2025-01-06

### Added
- Swagger documentation enabled by default (#977, #971)
- MyDumper regex configuration for schema exclusion

### Changed
- Improved backup script functionality
- Better server state management

## [3.0.9] - 2025-01-03

### Fixed
- Fix credential management in cluster operations
- Improve email handling for Cloud18 extops

## [3.0.8] - 2025-01-03

### Added
- Galera support enhancements (#1000, #998)
- Switchover/failover behavior for extra slaves
- Virtual master handling
- WSREP UUID comparison improvements

## [3.0.7] - 2024-12-21

### Added
- Multi-master concurrent write support (#994, #993, #992)
- ProxySQL read-on-writer configuration
- Multi-master failover handling
- Errant transaction detection improvements

## [3.0.6] - 2024-12-20

### Added
- Cloud18 peer-to-peer cluster support (#964)
- GitLab-based cluster registration
- Cloud18 DBA/sponsor credentials
- Service plan application
- HAProxy IPv6 support
- Cloud18 cost tracking fields

## [3.0.5-rc] - 2024-12-13

### Added
- Role-based user GUI and user management (#964, #948, #942)
- Full Restic AWS S3 integration for backups
- User credential management with role separation
- Angular UI improvements for user management and backup options

## [3.0.4-rc] - 2024-11-15

### Fixed
- ProxySQL multimaster setup samples
- Topology state handling improvements
- Read-only state management on master

## [3.0.3-rc] - 2024-11-15

### Added
- User GUI implementation in React
- OS user scoping improvements
- Certificate validity period extended (100 years)
- Angular backup options integration

## [3.0.2-rc] - 2024-10-25

### Added
- Restore dump functionality with crash trace logging (#956, #955, #954, #953, #951, #949)
- OpenSVC proxy service auto-start on server restart
- ProxySQL multi-master group replication support
- Multi-master read-on-writer toggle functionality
- OS user scoping with proper file permissions

## [3.0.1-rc] - 2024-10-23

### Added
- React dashboard UI enhancements
- Topology target setting with multi-master support
- Backup configuration UI improvements
- Read-only prevention on master in multi-master

## [3.0.0-rc] - 2024-10-22

### Added
- Core replication monitoring and orchestration framework
- Failover/switchover logic with state machine
- Proxy integration (MaxScale, ProxySQL, HAProxy)
- gRPC API implementation (v3 protocol)
- REST API with HTTP server
- Configuration management with TOML support
- Backup orchestration (logical/physical)
- Alert system with multiple notification channels
- Multi-cluster support with peer-to-peer capabilities
- Staging topology support
- Cloud18 integration for SaaS deployments
- Replace obsolete fpm by nfpm packager (#924)

---

## Release Summary

### 3.1.x Series
The 3.1.x series represents significant evolution of replication-manager with major improvements across:

- **Backup & Restore**: Restic task queue, FUSE mount, SFTP/S3 backend with AWS endpoint/prefix configuration and append-mode control, reseed with metadata cache, configurable compression, post-backup scripts, disk reclaim, progress visibility, and splitdump streaming pipeline with configurable shard sizing and GTID-aware restore
- **Schema & Data Integrity**: Master-replica table/column/index comparison, lightweight schema refresh with empty-dict-table recovery, table checksum scheduling with schema cache, per-chunk checksum repair with ACL support, data divergence detection with automatic slave election exclusion, and shardproxy integration
- **Configuration Management**: Manual variable override and preservation, config drift detection with UI indicators, and three-tier preserved variables
- **Application Management**: Provisioning framework with template support, S3 integration, credit management, and provision/unprovision grants
- **Database Compatibility**: MySQL 8.4 support, dbhelper refactor with vendor abstraction, parameterized queries, and improved version handling
- **Monitoring & Logging**: Modular logging system, OpenSVC integration, audit log support, Pushover integration
- **Security**: Credential masking, JWT authentication, password rotation with immutability checks, SQL injection prevention, and hardened identifier validation for analyze table operations
- **Topology**: Active-passive topology support, staging server improvements, replication master retry count configuration
- **Proxy Integration**: HAProxy logging improvements, enhanced backend management
- **Docker**: Rootless image variants with fixed UID/GID for production deployments

### 3.0.x Series
The 3.0.x series established the foundation for modern replication-manager with enterprise-grade features:

- **Cloud18 SaaS Platform**: Complete peer-to-peer cluster support, GitLab-based registration, subscription management, and external operator roles
- **Web Terminal**: Full terminal access to databases and proxies with WebSocket-based sessions, JWT authentication, and dark mode support
- **Staging Topology**: Comprehensive staging server support with refresh scripts, GTID handling, and configuration management
- **Restic Backup System**: Full S3 integration, repository initialization, task queue management, and retention policies
- **Reseeding & GTID**: Advanced GTID merging logic, parent cluster reseeding, and MariaDB multisource replication support
- **Communication Integration**: Mattermost/Meet integration for alerts, chat support, and team collaboration
- **Multi-Master Support**: ProxySQL multi-master configuration, Galera enhancements, and concurrent write handling
- **MySQL 8 & MariaDB**: Comprehensive version support including MySQL 8.4+, improved SSL/TLS handling, and version-specific features
- **User Management**: Role-based access control with GUI, external operator support, and credential management
- **Disk Monitoring**: Real-time disk statistics, backup size estimation, and free space validation

[3.1.23]: https://github.com/signal18/replication-manager/releases/tag/v3.1.23
[3.1.22]: https://github.com/signal18/replication-manager/releases/tag/v3.1.22
[3.1.21]: https://github.com/signal18/replication-manager/releases/tag/v3.1.21
[3.1.20]: https://github.com/signal18/replication-manager/releases/tag/v3.1.20
[3.1.19]: https://github.com/signal18/replication-manager/releases/tag/v3.1.19
[3.1.18]: https://github.com/signal18/replication-manager/releases/tag/v3.1.18
[3.1.17]: https://github.com/signal18/replication-manager/releases/tag/v3.1.17
[3.1.16]: https://github.com/signal18/replication-manager/releases/tag/v3.1.16
[3.1.15]: https://github.com/signal18/replication-manager/releases/tag/v3.1.15
[3.1.14]: https://github.com/signal18/replication-manager/releases/tag/v3.1.14
[3.1.13]: https://github.com/signal18/replication-manager/releases/tag/v3.1.13
[3.1.12]: https://github.com/signal18/replication-manager/releases/tag/v3.1.12
[3.1.11]: https://github.com/signal18/replication-manager/releases/tag/v3.1.11
[3.1.10]: https://github.com/signal18/replication-manager/releases/tag/v3.1.10
[3.1.9]: https://github.com/signal18/replication-manager/releases/tag/v3.1.9
[3.1.8]: https://github.com/signal18/replication-manager/releases/tag/v3.1.8
[3.1.7]: https://github.com/signal18/replication-manager/releases/tag/v3.1.7
[3.1.6]: https://github.com/signal18/replication-manager/releases/tag/v3.1.6
[3.1.5]: https://github.com/signal18/replication-manager/releases/tag/v3.1.5
[3.1.4]: https://github.com/signal18/replication-manager/releases/tag/v3.1.4
[3.1.3]: https://github.com/signal18/replication-manager/releases/tag/v3.1.3
[3.1.2]: https://github.com/signal18/replication-manager/releases/tag/v3.1.2
[3.1.1]: https://github.com/signal18/replication-manager/releases/tag/v3.1.1
[3.0.32]: https://github.com/signal18/replication-manager/releases/tag/v3.0.32
[3.0.31]: https://github.com/signal18/replication-manager/releases/tag/v3.0.31
[3.0.30]: https://github.com/signal18/replication-manager/releases/tag/v3.0.30
[3.0.29]: https://github.com/signal18/replication-manager/releases/tag/v3.0.29
[3.0.28]: https://github.com/signal18/replication-manager/releases/tag/v3.0.28
[3.0.27]: https://github.com/signal18/replication-manager/releases/tag/v3.0.27
[3.0.26]: https://github.com/signal18/replication-manager/releases/tag/v3.0.26
[3.0.25]: https://github.com/signal18/replication-manager/releases/tag/v3.0.25
[3.0.24]: https://github.com/signal18/replication-manager/releases/tag/v3.0.24
[3.0.23]: https://github.com/signal18/replication-manager/releases/tag/v3.0.23
[3.0.22]: https://github.com/signal18/replication-manager/releases/tag/v3.0.22
[3.0.21]: https://github.com/signal18/replication-manager/releases/tag/v3.0.21
[3.0.20]: https://github.com/signal18/replication-manager/releases/tag/v3.0.20
[3.0.19]: https://github.com/signal18/replication-manager/releases/tag/v3.0.19
[3.0.18]: https://github.com/signal18/replication-manager/releases/tag/v3.0.18
[3.0.16]: https://github.com/signal18/replication-manager/releases/tag/v3.0.16
[3.0.15]: https://github.com/signal18/replication-manager/releases/tag/v3.0.15
[3.0.14]: https://github.com/signal18/replication-manager/releases/tag/v3.0.14
[3.0.13]: https://github.com/signal18/replication-manager/releases/tag/v3.0.13
[3.0.12]: https://github.com/signal18/replication-manager/releases/tag/v3.0.12
[3.0.11]: https://github.com/signal18/replication-manager/releases/tag/v3.0.11
[3.0.10]: https://github.com/signal18/replication-manager/releases/tag/v3.0.10
[3.0.9]: https://github.com/signal18/replication-manager/releases/tag/v3.0.9
[3.0.8]: https://github.com/signal18/replication-manager/releases/tag/v3.0.8
[3.0.7]: https://github.com/signal18/replication-manager/releases/tag/v3.0.7
[3.0.6]: https://github.com/signal18/replication-manager/releases/tag/v3.0.6
[3.0.5-rc]: https://github.com/signal18/replication-manager/releases/tag/v3.0.5-rc
[3.0.4-rc]: https://github.com/signal18/replication-manager/releases/tag/v3.0.4-rc
[3.0.3-rc]: https://github.com/signal18/replication-manager/releases/tag/v3.0.3-rc
[3.0.2-rc]: https://github.com/signal18/replication-manager/releases/tag/v3.0.2-rc
[3.0.1-rc]: https://github.com/signal18/replication-manager/releases/tag/v3.0.1-rc
[3.0.0-rc]: https://github.com/signal18/replication-manager/releases/tag/v3.0.0-rc
