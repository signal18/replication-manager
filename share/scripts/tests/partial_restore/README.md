# partialRestore test harness

Exercises `partialRestore()` from `share/configurator/overlay/mariadb/generic/init/dbjobs_new` against real
servers in throwaway Docker containers: a real physical backup, a real
`--prepare --export`, then the hot restore, verified by per-table
`CHECKSUM TABLE` against the backup-time values and by checks on views,
triggers, routines, events, foreign keys, sequences and non-InnoDB tables.

The functions under test are extracted from the script on every run (the
block between `pr_log()` and `jobsCheck()`), so the harness always tests the
current code.

## Scenarios

| Scenario | Target state before the restore |
|---|---|
| `keep-schema` | Tables exist with diverged data (normal reseed/flashback) |
| `no-schema` | The restored databases do not exist on the target |
| `leftovers` | Debris of an earlier failed restore (orphan `.ibd`, stub `.frm`) |
| `exportcheck` (MySQL only) | Runs only the definition export and verifies the backup files are unchanged (SHA-256) |

## MariaDB (mariadb-backup)

```bash
# one run
./run_mariadb.sh 10.11 keep-schema
# full matrix: VERSIONS and SCENARIOS are optional
VERSIONS="10.5 10.6 10.11 11.4 11.8" ./matrix_mariadb.sh
```

## MySQL / Percona Server (xtrabackup)

xtrabackup is not shipped in the server images, so the server and a
`percona/percona-xtrabackup` container of the same version share the datadir
volume and network namespace.

```bash
./run_mysql.sh 8.0.35 8.0.35 keep-schema    # <server tag> <xtrabackup tag> <scenario>
```

Per-run working folders go to `.work/` next to these scripts; containers and
volumes are removed at the end of each run.

## Failure paths (Phase 1)

`scenarios.sh` adds seven scenarios where a hot copy cannot be done or goes
wrong. Each run ends with one line, `RESULT <scenario> PASS` or
`RESULT <scenario> FAIL: <reasons>`; the success scenarios above print it too.

| Scenario | What the test does | Expected result (checked automatically) |
|---|---|---|
| `prepare-failed` | Skips `--prepare`; the log has no `completed OK!` | rc≠0, "aborted before any database or table change"; target identical to before (tables, objects, files); no temporary server started |
| `subpart` | Adds a `SUBPARTITION BY HASH` table before the backup | rc≠0, "is subpartitioned", "aborted before any database or table change"; target identical to before |
| `unsafe-name` | Adds a table whose name contains a backtick before the backup | rc≠0, "has a quote, backtick or backslash", "aborted before any database or table change"; target identical to before |
| `bad-cfg` | Overwrites `prt_a/gen.cfg` in the prepared backup with random bytes | rc≠0; `prt_a.gen` absent (rolled back), its files back in the backup, none in the datadir; the 8 other tables identical; "SKIPPED prt_a.gen" and "VERIFY FAILED for prt_a" logged |
| `pw-changed` | Changes root's password after the backup | Temporary server falls back to `--skip-grant-tables`; all tables identical; view, trigger, function restored; the event restored (MySQL 8 shows events in that mode, rc=0) or reported "SKIPPED EVENT prt_a.ev_tick" (MariaDB, rc≠0), never lost silently |
| `replica` | Configures (not starts) a replication source on the target | rc=0; all identical; `ev_tick` status `SLAVESIDE_DISABLED` / `REPLICA_SIDE_DISABLED` |
| `interrupted` | Kills the job (SIGKILL) while the temporary server runs, then runs it again | The rerun logs "left by an earlier restore" and stops that server; rc=0; all identical |

Every scenario also checks that no temporary server is still running, no
`.system/mrm_defs_*` folder is left and no `mrm_pivo*` staging table exists.

```bash
# everything: MariaDB 10.5 10.11 11.8, Percona 8.0.35 and 8.4 (about 25 minutes)
./failure_matrix.sh
# a subset
MARIADB="10.11" MYSQL="" SCENARIOS="bad-cfg interrupted" ./failure_matrix.sh
# one run with its full output
./run_mariadb.sh 11.8 bad-cfg
./run_mysql.sh 8.4 8.4 pw-changed
```

The matrix keeps each run's output in `.work/fail-<server>-<scenario>.log`;
the restore log itself (`reseed.out`) is under the run's `.work/<run>/out/`
folder, whose path the log's last line gives. A FAIL names what did not
match; the log's `--- error summary` and `--- skipped/reported` sections
usually show why.

To test a modified script without touching `dbjobs_new.sh`, pass its path:
`./failure_matrix.sh /path/to/dbjobs_new.sh`.

## The whole local matrix (50 runs)

`./unit_checks.sh` (no Docker) checks the small decision functions on their
own: the free-space floor between phases, the retry of a dead job's report,
the object-name guard and the filter applied to the backup's configuration.

```bash
./all_matrix.sh                       # or: ./all_matrix.sh /path/to/dbjobs_new.sh
```

It runs `unit_checks.sh`, then `matrix_mariadb.sh` (15 success runs: MariaDB 10.5, 10.6, 10.11, 11.4,
11.8 x `keep-schema`, `no-schema`, `leftovers`) then `failure_matrix.sh` (35
failure runs: MariaDB 10.5, 10.11, 11.8 and Percona 8.0.35, 8.4 x seven
scenarios) and ends with one total; the exit status is 0 only when all 50
pass. Percona has no success run in this matrix (`run_mysql.sh` runs them one
at a time).

## OpenSVC lab (real reseed through repman)

The local runs use the same functions against real servers; the lab adds
repman, the jobs container and the transfer. It needs a cluster with db1
(master) on one node and db2 (replica) on another. Nothing of a real lab is
written in these scripts: set the environment first (names as in the
OpenSVC service naming, `<db>.<cluster>.svc.<domain>`):

```bash
export NODE1=<ssh target of the db1 node> NODE2=<ssh target of the db2 node>
export CLUSTER=<cluster name> SVC_DOMAIN=<service DNS domain>
export DB1_ID=<repman server id of db1> DB2_ID=<repman server id of db2>
```

1. Build and deploy repman (the dbjobs script is embedded in it):
   ```bash
   make pro
   scp build/binaries/replication-manager-pro $NODE1:/tmp/replication-manager.new
   ssh $NODE1 "C=$CLUSTER..repman.container.repman
     sudo docker cp /tmp/replication-manager.new \$C:/usr/bin/replication-manager
     sudo docker exec -u root \$C chown repman:repman /usr/bin/replication-manager
     rm -f /tmp/replication-manager.new; sudo docker restart \$C"
   ```
   Do not copy the running binary over
   `/usr/bin/replication-manager.local-backup-enc`: that is the saved
   backup-encryption build.
2. Wait until both jobs containers have the new script (repman pushes it):
   `ssh $NODE2 "sudo docker exec $CLUSTER..db2.container.jobs grep -c pr_stop_stale_definition_server /docker-entrypoint-initdb.d/dbjobs_new"`
   must print 1 (same on the db1 node with db1).
3. Success cycle: `./lab_reseed_cycle.sh`. It needs two helpers on
   the db1 node, copied from this folder (a node reboot wipes `/tmp`):
   `scp lab_rmapi.sh $NODE1:/tmp/rmapi.sh; scp lab_dbstate.sh $NODE1:/tmp/dbstate.sh`. Pass: "Partial restore completed successfully", db2 back to
   `Slave`, every table identical except `prt_lab.e_memory` (MEMORY, empty
   by nature), object counts and GTID equal.
4. Interrupted run (scenario `interrupted`, by hand): start a reseed of db2
   (step 3 of the cycle script, or the GUI), then on the db2 node wait for
   the temporary server and kill the process that owns the job (the PID in
   the job's `.run` folder), not the server:
   ```bash
   sudo docker exec $CLUSTER..db2.container.jobs sh -c 'ls /var/lib/mysql/.system/mrm_defs_run/mariadbd.sock'
   sudo docker exec $CLUSTER..db2.container.jobs sh -c 'kill -9 $(cat /var/lib/mysql/.system/jobs/reseed*.run/pid)'
   ```
   (`lab_kill_during_defs.sh`, copied to the db2 node, does both steps:
   `scp lab_kill_during_defs.sh $NODE2:/tmp/ && ssh $NODE2 CLUSTER=$CLUSTER /tmp/lab_kill_during_defs.sh`.)
   db2 stays out of replication (`SlaveErr`) with its data untouched. Within
   about two minutes the next dbjobs run finds the job's `.run` lock whose
   owner PID is gone and ends the job as failed; repman logs "Job
   reseedmariabackup ended with ERROR: Job reseedmariabackup was
   interrupted ..." and the jobs row reads `done=1, state=5`. The same run
   logs "Stopping 1 temporary server(s) left by an earlier restore" in
   `reseedmariabackup.out` and removes the server's `mrm_defs_ro` and
   `mrm_defs_run` folders. No cancel is needed: run `./lab_reseed_cycle.sh`
   again; it must pass
   as in step 3. Afterwards `ps -eo args | grep -c '[m]rm_defs_ro'` in the
   jobs container must print 0.
