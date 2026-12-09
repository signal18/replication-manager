# Flashback rejoin: the old master's binary log

How the flashback rejoin (`rejoinMasterFlashBack`, `cluster/srv_rejoin.go`) rewinds a failed
MariaDB master and positions it under the elected one, and what it does to the old master's
binary log. See `UNIFIED_REJOIN_DESIGN.md` for where this path sits in the rejoin cascade.

## The failure it fixes

Observed on a test cluster (MariaDB 11.8, `gtid_strict_mode=ON`) under sysbench load: the
failover elected a replica that had received the old master's domain up to `1-<old>-1203979`.
The old master had committed 132 more transactions (to `1204112`). The rejoin saved them and
replayed `mariadb-binlog --flashback` through the client; the rewind was written to the old
master's own binary log under new GTIDs (`1204113` to `1204244`), and
`SET GLOBAL gtid_slave_pos = '1-<old>-1203979'` was refused, error 1947. The rejoin fell back to
no method and the server stayed in SlaveErr.

Two facts, both checked on the saved crash binlog and on a throwaway MariaDB 11.8.9:

1. **The flashback output carries no GTID.** `mariadb-binlog --flashback` prints the reversed
   row events as `START TRANSACTION ... COMMIT` blocks, without GTID events and without
   `SET @@session.gtid_domain_id / server_id / gtid_seq_no`. Replayed with the binary log on, each
   block takes the next sequence of the server's own domain (5 reversed transactions moved
   `gtid_binlog_pos` from `-7` to `-12`). MariaDB's own tests replay it the same way
   (`mysql-test/suite/binlog/t/flashback.test`, binlog on); see the KB page *Flashback*.
2. **The lost transactions stay in the binary log.** Even when the replay writes nothing
   (`sql_log_bin=0`: `gtid_binlog_pos` unchanged, data rewound), the binary log still holds the
   lost transactions, written before the crash, past the target. With `gtid_strict_mode=ON`,
   `SET GLOBAL gtid_slave_pos` to the target fails with 1947; with it OFF the same statement is
   accepted with warning 1947, but `gtid_current_pos` stays on the lost transactions (a
   `CURRENT_POS` link would skip the new master's events with those sequences), and turning strict
   mode on again makes the server refuse to log them (1950).

## The fix

0. **Never a flashback of lost events it cannot reverse.** When the lost-events analysis found DDL
   or statement-format DML (`Crash.notFlashbackable`), the flashback is not run: the rejoin goes
   to the other methods. Before, the replay rewound the row events and left the rest (seen on a
   test failover whose lost events held 4 DDL of a sysbench prepare: 212 of 215 rewound).

1. **Replay out of the binary log.** The client of the replay runs
   `--init-command='SET SESSION sql_log_bin=0'` (`dbhelper.SessionNoBinlog`,
   `flashbackReplayArgs`). Always, whatever the switch below: it deletes nothing. The
   `mariadb-binlog` process is waited for; a decoder that died half-way fed the client part of the
   rewind and the server is never positioned after it.
2. **Drop the binary log of an asynchronous old master** (`flashbackDropPlan` in
   `cluster/srv_rejoin_flashback_drop.go`, then `positionAfterFlashback`), only after the replay
   ended complete (both processes exited 0), with `autorejoin-async-flashback-drop-binlog` true
   (default), when `gtid_binlog_state` is past the target, and only when **every guard** holds,
   each observed right before the drop (F5). The decision (`flashbackDropFacts.check`) reads only
   the facts gathered:

   | Guard | Holds when | Observed from |
   | ----- | ---------- | ------------- |
   | `semi-sync` | the old master was not in semi-sync at the failover | `Crash.FailoverSemiSyncMasterStatus`: its `Rpl_semi_sync_master_status` as last read before the failover (the elected replica's `Rpl_semi_sync_slave_status` stays ON until its IO thread restarts after the master's semi-sync was turned off: not used) |
   | `copy` | the lost events were copied first | the copy the flashback read (`autorejoin-backup-binlog`), not empty |
   | `replay` | the replay applied exactly the saved transactions | the row transactions counted on the replay's input (`flashbackTxCounter`) equal the saved GTIDs |
   | `max-transactions` | no more lost transactions than the cap | `autorejoin-async-flashback-drop-binlog-max-transactions`, default 10000 (0 = default, never unbounded): a failover under load loses hundreds; beyond ten thousand a reseed is the repair. The binlog size is not read: the transaction count bounds the replay, the size of a binlog says little about it |
   | `domain` | one GTID domain | `gtid_binlog_state` (live) and the target carry one domain (no multi-source, no other cluster's writes) |
   | `lost-transactions` | past the target, only what was rewound | in `gtid_binlog_state` only the old master's `server_id` is past the target; the saved GTIDs (the GTID events the analysis of the copy recorded, `Crash.DeltaGTIDs`; for a rejoin re-armed after a restart, those of the decoded copy `Crash.DeltaDecoded`) are exactly target+1 .. head of that server, their count the head minus the target |
   | `readers` | nobody reads that binary log | no binlog dump thread on the old master (live), no replication of any monitored cluster (native channel, CDC feed, child cluster) whose source is it |

   A guard that fails keeps the binary log, logs it and opens **WARN0365** (server, guard,
   values) for a day; the rejoin goes on as before (with `gtid_strict_mode` the position is refused
   and the rejoin falls back to a reseed).

   **The save is a hard gate.** The lost transactions must be saved, whole, before any
   `RESET MASTER`: the binary log is the last place they are. When `copy` or `lost-transactions`
   fails (no copy, a copy that cannot be read, or saved transactions that are not exactly those the
   binary log holds past the target), the rejoin **stops** there instead of going on: no
   `RESET MASTER`, no position, no reseed (it would overwrite what is not saved), no attach; the
   binary log, the link and the server are left as they are, the capture is archived, and
   **ERR00141** (server, guard, what failed) is open for a day (`errLostEventsNotSaved`,
   `stopFlashbackUnsaved`). When every guard holds, the copy is first archived into the crash's own
   `crash-bin-<ts>/` (`saveLostEventsBeforeDrop` → `saveBinlog`; the staging copy in the working
   directory is wiped by the next capture) and the archive must be that whole copy (same size); a
   failed or short archive stops the rejoin the same way (ERR00141). WARN0364 then names the
   archive. When all hold and the archive is in place: `RESET MASTER` (`server.ResetMaster`)
   and `SET GLOBAL gtid_binlog_state = '<target>'` (`dbhelper.SetGTIDBinlogState`), and only then
   `SET GLOBAL gtid_slave_pos = '<target>'` (`ReplicationLink().SetPosition`). The server's next
   binlogged event follows the target in strict mode.

   Seen on a test failover: target `-1354480`, binary log head `-1354615`, the copy (from the
   failover's binlog position) held `-1354482` to `-1354615`: 134 saved for 135 past the target,
   `-1354481` in neither the copy nor the new master. The `lost-transactions` guard refuses that
   drop: the transaction left out of the copy was not rewound either. Why the failover position
   and its GTID disagree by one transaction is still to be found.
3. **Then the link**, as before: `SetReplicationGTIDSlavePosFromServer` (stop, `CHANGE MASTER` to
   the elected master with `MASTER_USE_GTID=SLAVE_POS`), start.

With the switch false the binary log is kept (the behaviour before): with `gtid_strict_mode`
the position is refused (1947) and the rejoin falls back to the other methods (reseed).

**Why not in semi-sync.** A semi-sync master commits only what a replica acknowledged
(`AFTER_SYNC`), or binlogs before the acknowledgement (`AFTER_COMMIT`, MariaDB's default and what
repman leaves: its moduleset does not set `rpl_semi_sync_master_wait_point`). MariaDB 10.6+
truncates the unacknowledged transactions from the binary log at crash recovery when the server
restarts with `rpl_semi_sync_slave_enabled=ON` (MDEV-21117), so its binary log is not past the
position. If it still is, the binary log is kept and the rejoin falls back.

## State and binlog chain (F7, F12)

The drop deletes that server's binlogs. It opens **WARN0364** on the server (the time, the
number of lost transactions, the GTID it was set to, where their copy is, the binlogs that were
there), checked every tick by
`checkFlashbackBinlogResetState` and closed by the server's next completed backup (logical or
physical) started after the drop. When a backup archive is attached, the drop is also a
**binlog gap** (`noteBinlogGap`, WARN0259, persisted in `binlog-gaps.json`), cleared by the next
backup in the archive like any other gap. WARN0364 is in memory: a repman restart forgets it, the
archive gap stays. The drop is recorded right after `RESET MASTER` succeeds, before
`gtid_binlog_state` is set: a refused `SET GLOBAL gtid_binlog_state` still leaves WARN0364 (its
GTID reads "nothing (... failed: ...)") and the binlog gaps, and the server is not positioned.

The lost transactions stay saved with the crash (`crash-bin-<ts>/`: the binlog copy, its `.sql`
and `.flashback.sql`). Older binlogs of the old master are kept only if the binlog backup copied
them.

## Logged and reproducible (F11)

Logged: the replay as one pipeline the operator can run again, each word shell-quoted, the
password replaced with `XXXX`; the drop decision and its reason; `RESET MASTER`,
`SET GLOBAL gtid_binlog_state`, `SET GLOBAL gtid_slave_pos` through `LogSQL`.

## Channels (T27)

The change stops, repoints and resets no replication channel. `RESET MASTER` resets the server's
own binary log, not a link; `gtid_slave_pos` is the position as before. The managed channel is
repointed by the same code as before, after the positioning.

## The reverse preview of the lost events (#2501)

`decodeLostEvents` (`cluster/srv_lostevents.go`) renders, next to the archived lost events, `<archive>.flashback.sql`
(`--flashback -v`) for the viewer. It does not execute it; the replay above is a separate command.

**When it is asked for.** Only when the analysis found the delta reversible (`DeltaFlashable`) and the utility is not
established to lack the option. The utility is `GetMysqlBinlogPath`'s, resolved once for the probe and the decode. A lack
of `--flashback` is read from its own `<utility> --help` (`binlogLacksFlashback`), never from the cluster's flavor, the
file's name or the cached client version: the embedded fallback prints `Ver 3.3` and offers the option, and a host's
`mysqlbinlog` may be `mariadb-binlog`. The probe is bounded like the myloader version probe: a 5 s deadline, at most
2 s more for its output pipe (`WaitDelay`, counted from the context being done or the command's exit, whichever comes
first), and at most 128 KiB of its output retained. It reports a lack only when the command succeeded (exit status 0)
and printed a recognizable option listing, within the retained-output bound, with its `--help` and `--version` option
lines and no `--flashback` option line (at the start of the line, alone or after its short form: a description, the
variables table or `--flashback-x` do not count). This recognizes a listing; it does not prove that the listing is
complete. Every other result (timeout, not runnable, another exit status, empty, unrecognised or oversized output)
preserves the existing reverse-decode attempt. A utility found to lack the option is treated as a delta that is not
reversible, for this preview only: one INFO line, no reverse decode. `DeltaFlashable`, `Diverged()` and the recovery
path do not read it.

**Publication.** The reverse decode writes to a unique temporary file `<archive>.flashback.sql.tmp-<random>` next to the
preview (mode 0600; its name ends in neither `.sql` nor `.flashback.sql`, so the archive backfill cannot take it for a
preview) and renames it to the preview only when the utility exited 0 and wrote something. A failed decode, one that
exited 0 with no output, or a failed rename is not published as a completed preview (none in the record), and the
temporary file is removed on these normal error paths. A process that ends during a decode (a kill, or a stop or
restart that lands inside it) or a removal that fails can leave its `.tmp-*` file next to the archive; it is never
linked as a preview. The next decode of the same archive removes those leftovers (see below), so, when that removal
succeeds, their number next to an archive does not grow with the interrupted attempts; until then a leftover stays, and it
goes with its crash directory when that is purged. The error logged is the utility's exit status or "wrote nothing".

**The archive was just written.** `saveBinlog` calls `decodeLostEvents` only for an archive it has just written, possibly
over the capture of an earlier rejoin of the same crash, whose reverse preview a re-armed record still carries. That
preview is not the reverse preview of this archive, so `decodeLostEvents` first clears `DeltaFlashbackDecoded` and
attempts to remove the file, whether the reverse decode is then skipped (not reversible, utility without the option,
utility missing), fails, or succeeds and replaces it. A failed removal is logged and does not fail the capture; the file
may then stay on disk. The same step removes the temporary files that earlier decodes of this archive left
(`removeFlashbackPreviewTemps`): regular files named `<archive>.flashback.sql.tmp-<digits>` in the archive's directory,
found by listing it and matching the name literally, whatever the new decode then does. Another archive's temporary
files (the server id is in the name), the previews, the archive, `crash.json`, directories and symlinks are not
touched. It runs inside `rejoinMaster`'s per-server guard (`rejoinInProgress`), which runs the decodes of one server one
after the other in a process, so none is in flight at that point; the guard does not coordinate several repman
processes that share a working directory. A listing or removal that fails is logged and does not fail the capture or
change any recovery decision. With no new
capture `saveBinlog` decodes nothing and the previews stay. Nothing recovery-related reads `DeltaFlashbackDecoded`: the
viewer, the API, the MCP tool and the archive backfill do.

**Backfill.** `backfillDeltaFromArchiveDir` does not link a zero-length `.flashback.sql`.

The forward preview (`<archive>.sql`, `DeltaDecoded`) is produced as before.

## Tests

`cluster/srv_rejoin_flashback_test.go`: the replay arguments carry `sql_log_bin=0` and log
redacted; each guard passing and refusing alone; the saved GTIDs read from a decoded copy; the
replay's transaction count; the cap's default; the order binlog position read, drop,
`gtid_binlog_state`, `gtid_slave_pos`; no drop keeps the binlog; a refused `RESET MASTER` never
positions; a refused `gtid_binlog_state` after the reset still records WARN0364 and never
positions; a missing or incomplete save stops the rejoin with ERR00141 and no statement past the
reads, another guard keeps the binlog and goes on; the archive before the drop, short or refused,
stops the rejoin (`TestFlashbackDropPlanStopsWhenNotSaved`, `TestSaveLostEventsBeforeDrop`).
`cluster/srv_lostevents_flashback_preview_test.go` (utilities are shell scripts, no database): the option line against
look-alikes; a skip only for a recognizable listing without it, the existing attempt preserved otherwise (not runnable,
exit 1, no output, a listing without `--version`, a listing past the bound with the option in the part the bound drops);
a hanging probe and a child holding the pipe; no reverse decode and no probe for a delta that is not reversible; a
utility without the option never invoked with `--flashback` while the forward preview is published; the attempt
preserved when no lack is established; a failed or empty reverse decode not published (no file, path or temporary file
left on the tested paths); the reverse preview of a replaced archive removed whether the
decode is skipped, fails, or the utility is missing, replaced when it succeeds, a failed removal logged; `saveBinlog` with
no new capture keeps the previews, with a new capture and no reverse decode leaves none in the record, on disk or in
`crash.json`; the temporary file's name while a decode runs; the temporary files of earlier decodes of the archive removed
whether the next decode succeeds, is skipped, is not attempted, cannot run or fails, and before it starts, with another
archive's temporary files, near-miss names, a directory, a symlink and its target, the previews, the raw archive and
`crash.json` untouched, and a listing or removal that fails logged without failing the capture (not run as root).
`cluster/crash_delta_test.go`: a zero-length reverse
preview is not linked, the forward preview and a non-empty reverse preview are. Regtests:
`testFailoverAssyncAutoRejoinFlashback`, `testFailoverSemisyncAutoRejoinFlashback`.
