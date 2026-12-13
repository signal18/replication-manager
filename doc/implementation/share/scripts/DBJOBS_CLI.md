# The jobs script talks to replication-manager through replication-manager-cli

`share/scripts/dbjobs_new.sh` makes every call and every stream to replication-manager through
one binary, `replication-manager-cli` (#2405). The script no longer implements the jobs protocol:
no `openssl`, no `socat`, no HTTP written by hand, no crypto in bash.

## Why

The script used to implement the protocol itself: AES-256-CBC job bodies and HMAC stream headers
with `openssl`, HTTP requests written to `socat`, TLS with `verify=0`. The same protocol exists in
Go (`utils/jobapi`), used by the CLI and checked by the server. Two implementations of one security
protocol drift apart (T2). The bash one also needs `openssl` and `socat` in the database image,
which stock MySQL and Percona Server images do not ship.

## Where the CLI comes from

- **OpenSVC:** the bootstrap downloads it from `/static/configurator/bin/replication-manager-cli`
  into the init directory, beside the script.
- **Kubernetes:** the init container copies it into `/docker-entrypoint-initdb.d` (with the jobs key
  it downloads it before the config fetch, see `doc/implementation/security/JOB_LOGIN.md`).
- **On-premise (SSH):** replication-manager copies it into the server's jobs directory before
  each run that needs it (see below).
- **The script:** it looks beside itself first (`$SCRIPT_DIR/replication-manager-cli`), then in
  the jobs directory (`$TMP_DIR`), then on the `PATH` (a CLI installed by hand), and takes the
  first that can run it (`repman_client_usable`, below).
- **The script's own download (#2558):** when no candidate can run it, the script downloads the
  CLI itself (`fetch_repman_client`), see "The script downloads its CLI" below.
- **Without the CLI:** `require_repman_client` writes one error on stderr and
  `<unix time> failed <why>` in `$TMP_DIR/jobs-status`, and the run stops. With only a CLI too
  old, the run goes on with it, as before, and jobs-status says so. There is no fallback to
  another implementation.
- **How replication-manager sees it:** jobs that never reach it open **WARN0324** (the jobs of a
  server silent for 10 minutes); after a live upgrade of an older script, **ERR00155** (below).

## On-premise jobs over SSH: the CLI copied to the host

replication-manager pipes the script into a shell on the database host (`JobRunViaSSH`), so the
script has no directory of its own (`BASH_SOURCE` is empty). Before each run,
`ensureJobsCliViaSSH` (`cluster/srv_job_ssh_cli.go`) puts the monitor's CLI in the server's jobs
directory (`GetJobDatadir`, the script's `TMP_DIR`), over the same SSH connection:

1. **Check, one command** (`jobsCliProbe`, it always exits 0: no CLI yet is the first copy, not an
   error): `uname -sm` and the marker
   `<jobs dir>/replication-manager-cli.sha256`, which holds `<sha256> <CLI version>` of the copy.
   The CLI is never hashed on the host at each run: jobs run every minute on a production host.
2. **Platform:** the copy is the monitor's binary, so only a host of the monitor's own OS and
   architecture gets it. On a mismatch nothing is copied, and the run fails with an error naming
   both platforms. The error says the CLI can be installed by hand on the jobs user's `PATH`,
   which the script also looks at. Multi-architecture CLIs are a follow-up.
3. **Copy:** when the marker is missing or names another hash. The copy streams the file into one
   SSH session:
   - written to a temporary name in the jobs directory;
   - its sha256 checked against the monitor's (catches a full disk);
   - run once (`version`; catches a `noexec` mount);
   - made 755, then renamed over `replication-manager-cli`;
   - then the marker is written.

   A running job never sees a half-written CLI. The monitor's hash and version are computed once
   per file (path, size, modification time).
4. **Failure:** permissions, space, `noexec`, a checksum mismatch or another platform skip the
   run. The cause is logged once (task module, error) and kept in the server's `jobsCliError`
   (API). A failed copy is retried at most every 10 minutes per server, not at every run, and
   one copy is given 15 minutes at most (the session is closed then): a stalled link never holds
   the server's job runner. Each copy first removes a temporary file an earlier copy cut by that
   timeout may have left. Two monitors copying to the same host at the same moment (an HA pair)
   can remove each other's temporary file: the losing copy fails its checksum and is retried.
5. **The marker counts only next to an executable CLI:** a CLI removed or broken on the host is
   copied again even when its marker is still there.

**The version in use:** every CLI call names its version in the User-Agent
(`replication-manager-cli/<version>`, `jobapi.Client.Version`). The jobs check and jobs upgrade
handlers record it, and the tick (`CheckJobsCli`) publishes it in the server's `jobsCliVersion`
(the version and the copy error are written by handlers and the job runner as atomics; only the
tick writes the fields the API reads), so a host running an older CLI shows.

## Identity

Every call passes `--url --cluster --server --port` (`JOBS_IDENTITY`):

- **URL:** `https://` on 443 and 10005, `http://` otherwise, as before.
- **Signing key:** the CLI signs with the cluster's jobs key, `$JOBS_API_KEY`, else
  `/credentials/JOBS_API_KEY` (OpenSVC: the jobs shm volume; Kubernetes: a read-only Secret volume).
- **Without a jobs key:** it falls back to the database password from `$MYSQL_ROOT_PASSWORD`. The
  password stays in the environment, never in an argument (`ps`).

## Calls

| Script | CLI | Route |
|---|---|---|
| `send_lines_to_api` | `job log TASK LEVEL` (text on stdin) | `jobs-log-level`, then `write-log` |
| `check_task_needs` | `job needs TASK` | `needs` |
| `get_task_receiver` | `job receiver TASK` | `receive-task`: `host:port`, then `DUMP_ARGS=` and `LOCK_DDL=` for mysqldump |
| `report_job_state` | `job state TASK STATE [--restore JSON]` | `job-state`, the restore metadata in the body |
| `collect_dbu` | `job usage` (JSON on stdin) | `secret-login`, then `dbu` |
| `need_refresh_config` | `job config-refresh` | `need-config-refresh` |
| `fetch_config_receiver` | `job config-receiver` | `secret-login`, then `config-receiver` |
| `fetch_and_extract_config` | `job config-dummy FILE --listen :PORT` | `secret-login`, then `config-dummy-sender`, then the signed stream |
| `jobsCheck` | `job check FILE` | `receive-jobs-check`, then the signed stream |
| `jobsUpgrade` | `job upgrade FILE --listen ADDR` | `send-jobs-upgrade`, then the signed stream |

How the calls behave:

- **Exit codes:** 0 done (or yes), 1 no, 2 error, 3 a stream refused.
- **Retries:** `--retries N` repeats a state or log call 2 seconds apart, each time with a new
  one-time body. A state report gets 3 attempts, or 5 for `done` and `error`, as before.
- **CLI errors:** they go to `$LOG_DIR/api_calls.log`, which is rotated at 1 MB.
- **`job config-refresh`:** exit 0 on a 200 (refresh), 1 on a 204 (nothing to do, after
  v3.1.52) or on the 500 "No config refresh needed!" of an older replication-manager, 2 on
  any other answer. Every caller takes only a 200 as "refresh": the script's
  `if need_refresh_config`, the legacy CLI's `needRefreshConfig` (any non-200 is "no") and the
  OpenSVC moduleset's `[[ "$http_code" == "200" ]]`. A v3.1.52 CLI talking to a newer
  replication-manager reads the 204 as an error: exit 2, still "no refresh" for the script,
  one line in `api_calls.log` per run until the CLI is upgraded with the service.
- **Log text:** `job log` encodes it as JSON itself, so the script no longer escapes lines. A
  quote in a log line used to break the body.
- **Listeners opened first:** `job upgrade` and `job config-dummy` open the listener before they
  ask replication-manager to send, so the sender never finds the port closed.
- **Port check:** `job config-dummy` refuses to wait when replication-manager names another port
  than the one it listens on.

## Upgrading a running container

A jobs upgrade sends the script only, never the CLI. The CLI of a container is the one its init
brought at the last service start (none before v3.1.50; v3.1.50 and v3.1.51 brought one with
`job needs`, `receiver`, `state`, `usage` and `config` only). The current script fails next to
such a CLI. Restarting the jobs container alone changes nothing: only the init container
(OpenSVC `container#02`, the bootstrap) downloads the CLI and extracts the script. So the upgrade
depends on what the older script posts.

### An older script that posts one-time bodies: deferred until the service restarts

- **The gate:** every CLI call names its version in the User-Agent, and the older script (bash
  over socat) names none. When `needs jobs-upgrade` comes without a CLI version
  (`handlerMuxServerNeeds`), replication-manager answers `false` and calls `DeferJobsUpgrade`
  (through `DeferJobsUpgradeWithoutCli`, which tells this script from the legacy one below).
  PostgreSQL servers are not gated: their script needs nothing new from the CLI.
- **Why it waits:** its jobs go on with their current script, through socat (this is why socat
  stays in the xtrabackup bundle for this release); a live upgrade whose CLI download failed would
  stop them.
- **Rolling upgrade:** the upgrade and rolling cookies are dropped, so the rolling jobs upgrade
  does not wait 5 minutes on that server.
- **WARN0325 (config domain, per server):** it names the server and the CLI version it saw
  ("none" for an older script or CLI). `CheckJobsCli` re-opens it every tick.
- **When it closes:** at the service restart, the init brings the new CLI and the new script
  together. The first call that names a CLI version (`JobsCliCalled`) closes WARN0325, and so does
  a delivered upgrade (`UpgradeJobsScript`).
- **After a monitor-only deploy:** every database server whose service has not restarted since
  the deploy shows WARN0325. On-premise SSH servers do not: their CLI is copied before each run.

### An older script that posts the legacy job body: upgraded live (#2558)

A script older than the one-time format (v3.1.46 and before) posts the legacy job body, which
replication-manager refuses everywhere but on the jobs check and upgrade endpoints
(`doc/implementation/security/JOB_LOGIN.md`). Its backups, log collection and job states are all
refused, so deferring its upgrade took away its only way out: the physical backups of such
servers came out empty, and nothing said why.

- **The gate:** `needs jobs-upgrade` reads the body (64 KiB at most) when the request names no CLI
  version. `LegacyJobsUpgradeBody` is true when it is a legacy body (no `iv`) that this server's
  password opens and whose secret is the database password: the jobs upgrade endpoints' own check
  (`openJobRequest`, shared with `secretLoginCheck`), noted for WARN0276. A one-time body is not
  opened there, its nonce stays unused.
- **Not deferred:** with such a body (and `scheduler-jobs-cli-fetch` on), the answer is the task's
  (`true` while the upgrade cookie is set), and the old script's usual path follows:
  `send-jobs-upgrade`, the new script received on its socat listener, installed, run. A replay of
  the body can only make replication-manager send that server the current script.
- **The CLI:** the new script, run in the old container, downloads its CLI (next section).
- **ERR00155 (config domain, per server, ERROR):** `UpgradeJobsScript` records when it sent the
  script to a server whose script posts legacy bodies (`jobsLegacyUpgradeAt`, nothing kept on
  disk). When 10 minutes pass without a call through the CLI, `CheckJobsCli` opens ERR00155: the
  jobs of that server do not run. It names the action: on OpenSVC, run the init container again
  then restart the jobs container (`om <namespace>/svc/<service> restart --rid container#02`,
  then `--rid container#jobs`), the database container keeps running; on Kubernetes, restart the
  pod; elsewhere, restart the database service. The first CLI call closes it (`JobsCliCalled`). A
  legacy body more than 5 minutes after the send means it did not take (it reached another
  listener): the wait is dropped, the next upgrade sends the script again.
- **Why not restart the containers from replication-manager:** it is OpenSVC only (T7), OpenSVC v3
  restarts the whole service when asked for one resource (the database with it, F1), and the
  bootstrap would also fetch and extract the database configuration. The script's own download
  works under every orchestrator and touches only the jobs container's files.
- **Off:** `scheduler-jobs-cli-fetch` off defers this script too, as before (WARN0325).

### The script downloads its CLI

`require_repman_client` takes the first candidate that can run the script. `repman_client_usable`
runs `<cli> job --help` and looks for every job subcommand the script calls
(`JOBS_CLI_SUBCOMMANDS`, kept in step with the `job_cli` callers; a unit test checks each is in
the CLI and called by the script). When none can, `fetch_repman_client` downloads the CLI as the
bootstrap does:

- **Source:** `$JOBS_API_URL/static/configurator/bin/replication-manager-cli`, the public route the
  OpenSVC bootstrap and the Kubernetes init container use, on the address the jobs already reach.
- **Client:** curl, else wget, else socat, which every older script used, so a container that ran
  one has it (a MariaDB image has socat and openssl, no curl, no wget). With socat:
  - an HTTP/1.0 GET over `OPENSSL:host:port,verify=0` on the API ports (443, 10005), else `TCP:`;
  - `shut-none`, so the end of the request does not close the session under the answer, and `-t`
    the whole timeout for the answer;
  - `http_body_to` reads the status and header lines off the stream (bash reads them a byte at a
    time from a pipe) and copies the binary body as it is;
  - the body must match its `Content-Length`.
  TLS is not verified, as in the bootstrap: without `monitoring-ssl-cert` the certificate is
  self-signed.
- **Integrity:** the TLS proves nothing about the source, so the download is installed and run
  only when its SHA-256 (`repman_client_sha256`: sha256sum, else openssl, else shasum) is the one
  replication-manager wrote in the script when it rendered it (`JOBS_CLI_SHA256`,
  `SVC_CONF_ENV_JOBS_CLI_SHA256`: `jobsCliServedSHA256`, the hash of the CLI it serves, computed
  once per file by `localJobsCli`, as for the SSH copy). The digest is as trustworthy as the
  script's own delivery, no more: it removes the download as an exposure of its own, and whoever
  could change the script on its way could change the digest with it (the script already runs in
  the container); it is no end-to-end authentication. No digest (no CLI
  on replication-manager's host), no hash tool, or another digest: nothing is installed, the
  reason is in `jobs-status`. A CLI replaced on replication-manager's host changes the script,
  which the jobs upgrade then brings, with the new digest. The static route serves the monitor's
  own binary, of its own architecture: a jobs container of another architecture gets it, its
  digest matches and it does not run (`version`): the reason says so, the CLI is then installed
  in the container by hand (the SSH copy refuses another architecture for the same reason).
- **The digest's source:** `localJobsCli` hashes the CLI once per file and runs it once
  (`version`, bounded to 10 seconds, `jobsCliVersionTimeout`): the script's rendering waits on
  that cache, never on a CLI that hangs.
- **Where:** beside the script (where the init puts it), else in the jobs directory, as
  `replication-manager-cli.download`: checked against the digest, made executable, run
  (`version`), checked (`repman_client_usable`), then renamed over `replication-manager-cli`. A run
  never takes a half-written CLI; a download cut short, another file, one that does not run (a
  `noexec` mount, another architecture) or one too old is removed.
- **Bounds (F3, F2):**
  - only where 1 GiB is free (the CLI is about 150 MB, and the directory is on the database
    volume);
  - 300 seconds per attempt;
  - one attempt every 10 minutes: the time and the reason of the last failed one are in
    `$TMP_DIR/.cli_fetch_failed`;
  - one temporary file, removed on failure and before each attempt.
- **Traces:** a downloaded CLI is said in the job log (task `main`, INFO: source, path, why). A
  failure is one line in `jobs-status` and on stderr.
- **Never:** over SSH (the script has no file of its own there: replication-manager copies the
  CLI before each run), or with `scheduler-jobs-cli-fetch` off (rendered into the script as
  `SVC_CONF_ENV_JOBS_CLI_FETCH`).

## The jobs mode (scheduler-jobs-mode)

The mode is read live by replication-manager and rendered into each script (`SVC_CONF_ENV_JOBS_MODE`),
where it stays until the script is upgraded. Both sides take any value but `api` as `sql`. A
cluster saved `undefined` (sent by a dashboard select without a value) and rendered it: the
reseed waited for its listener in the jobs table while the running scripts reported through the
API.

- **The settings API** takes `api` or `sql` only (`config.ValidateSchedulerJobsMode`) and keeps the
  mode on any other value.
- **The dashboard select** sends nothing but these two values.
- **WARN0405 (config domain):** a value already saved, or set in a configuration file, is named
  every tick (`CheckSchedulerJobsMode`) until it is set to `api` or `sql`.

## Streams

| Script | CLI |
|---|---|
| backups (mariabackup, xtrabackup), the dump, logs, print-defaults | `stream --job --to host:port` (stdin) |
| `receiveBackup` (reseed, flashback) | `stream --job --listen ADDR --accept-timeout 600` (stdout) |

- **Header and refusals:** `utils/jobapi/stream.go` writes and checks the header. A listener
  takes only the stream replication-manager signed for this server, once (`Client.CheckStream`).
  A refused connection is closed and the listener waits for the next one. When none is taken,
  the exit code is 3.
  - `receiveBackup` records the listener's exit code in `$LOG_DIR/stream.rc` and its stderr in
    `stream.err`.
  - It records the listener's PID in `stream.pid`, so a disk-floor stop can kill it.
- **Two-way:** `stream --to` reads the connection as well, as the old `socat stdio` did.
  - When replication-manager closes the stream first (a backup cancelled or failed), the CLI
    exits 3 at once, even while stdin sends nothing.
  - For a dump: `stream_dump` sees the stream end, waits 10 seconds for the dump client, then
    stops it. This ends the client's session and the DDL lock `lock_ddl_start` holds
    (`netstream.Send`, `ErrReceiverClosed`).
- **Stale listeners:** `listenerCleaner`, formerly `socatCleaner`, still frees the jobs port when
  `lsof` exists. Without it, a stale listener ends at its accept timeout.

## The xtrabackup bundle

The bundle (`prov-db-docker-xtrabackup-img`) still copies `socat` for one release.

- A container whose config fetch fails keeps the script it had. That older script talks through
  `socat`, and it can receive its upgrade only through `socat`.
- The new script needs only `xtrabackup` and `xbstream` from the bundle.
- `socat` leaves the bundle in a later release, once every running script is the CLI one.

## What is left as is

- **The `start` task:** it calls `curl` on `need-start`. The branch compares a literal string with
  200 and is never taken.
- **The SQL jobs mode:** it reads the jobs table with the database client. Its log lines and
  streams go through the CLI like the API mode's.

## Tests

- **Unit tests:**
  - `utils/netstream` tests the two-way send (a receiver that closes first while the input is
    silent, with and without gzip) and the checked accept (a refused stream, then the signed one;
    `ErrRefused` when none is taken).
  - `utils/jobapi` tests each new call, decrypting the body as the server does.
- **Cluster and server tests:**
  - They built job bodies and streams with the script's bash functions; they now build them with
    `jobapi`: `SealBody`, `StreamHeader`, `CheckStream`.
  - The producer-tail tests send through `netstream.Send`.
- **Shell checks:** `onpremise_jobs_paths`, `mariabackup_target_dir` and `mariabackup_undo_dir`
  now stub or cut `stream_cli` and `listenerCleaner`.
- **The live upgrade of an older script (#2558):**
  - `cluster/srv_job_cli_fetch_test.go` runs the script's download functions (taken with sed)
    in bash against a local server: a usable CLI is taken as it is; a missing or too old one is
    downloaded with curl, wget and socat, over HTTP and TLS, renamed into place, logged; a 404
    keeps a too old CLI and then waits 10 minutes, and stops a run without any; a download cut
    short, another file than the digest names, no digest, one that does not run, too little
    space, the setting off and SSH write no CLI. The
    subcommand list is checked against the CLI's and the script's calls. Cases whose tool the
    host lacks are skipped.
  - `server/api_database_needs_upgrade_test.go`: the legacy body of the server's own script is
    not deferred; a one-time body, a legacy body of another password or secret, and the setting
    off are; write-log refusals are a stable WARN0158 in the security domain.
  - `cluster/cluster_sec_job_login_test.go`: `LegacyJobsUpgradeBody`, ERR00155 (its delay, its
    action per orchestrator, closed by a CLI call, dropped when the send did not take), WARN0158
    and WARN0405.
  - T13: `testJobsRoundTrip` covers the error log collection of a running script only, not an
    upgrade, and no regtest installs an older script. Covering one needs a regtest that sends a
    v3.1.46 script (a fixture rendered with the server's environment) through the jobs upgrade,
    removes the CLI beside it, then lets the current script come back through the legacy path
    and checks a job round trip.
- **T13:** `testJobsRoundTrip` runs on a MariaDB cluster and on a stock `mysql:8.4` cluster with
  the bundle off (no socat, no openssl in the jobs container). Each covers a logical and a
  physical backup, a reseed, the error-log collection, the script upgrade, and a cancelled dump
  that ends within the grace period. The results are in the PR.
