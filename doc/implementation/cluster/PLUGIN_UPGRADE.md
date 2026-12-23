# Plugin upgrade: a delivered build installed and taken by the running plugins

Issue #2602, pull request #2603. Code: `server/server_git.go` (`gitPluginCopyFile`, the pull
sync), `cluster/cluster_replplugin.go` (the supervisor: `replPluginNewBuild`,
`probeReplPluginWire`, `replPluginBusy`), `plugins/replication/cdc/capture.go` (`-wire`),
`config/config.go` (`plugin-upgrade`).

## The delivery path

1. The back office publishes the plugins of the instance's plan into its delivery git repository.
2. The pull sync clones it into `<datadir>/.pull/plugins`.
3. For each plugin that changed (`gitPluginFilesEqual`), the sync checks its signature, then
   installs it in `<datadir>/plugins`, where repman loads and runs the plugins from.

## Installing over a running binary

Linux refuses to open for writing a binary that a process executes (`ETXTBSY`, "text file
busy"). The sync used to truncate and rewrite the installed file in place: every plugin running
as a process at that moment (a CDC link, an index) failed to install, kept its old build, and
logged one warning per file at every pull.

`gitPluginCopyFile` now writes a temporary file `.<name>.tmp-*` in the same folder, syncs it, gives
it the installed file's mode (0644 for a new file), and renames it over the installed one. The
rename is atomic on one file system:

- a running process keeps the old file (its inode) until it exits;
- the next start runs the new file;
- no loader ever reads a half-written binary;
- a temporary file left by a crash is never loaded: the plugin loader skips dot files.

## When a running plugin takes the new build: `plugin-upgrade`

A plugin run at each check (a monitoring or log plugin) takes a new build at its next run,
whatever the setting. `plugin-upgrade` governs the plugins that run as long-lived processes:
today the replication plugins, supervised by `CheckReplicationPlugins`.

`plugin-upgrade` is an instance setting (`scope:"server"`), like the delivery itself. It is set in
the global settings, in the API (`/api/clusters/settings/actions/set/plugin-upgrade/<mode>`) and
in the GUI (Global Settings, Plugin Upgrade). It is copied to every cluster's configuration.

| Mode | A running plugin |
|---|---|
| `auto` (default) | restarts on the new build by itself, under the rules below |
| `restart` | keeps its build until its next restart: a crash, a change of its TOML, a stop and start of the link |
| `request` | planned: the operator chooses when (an upgrade action on the link). The API refuses it until that action exists; a configuration file that sets it behaves as `restart` |

## `auto`: the restart on a new build

Each runner records the build its process started from (`replPluginBuild`: path, size,
modification time, and a sha256 prefix for the logs). At each tick, `replPluginNewBuild` compares
it with the binary the plugin would run now (`replPluginBinary`). A file whose path, size or date
differs gets its checksum once; the same checksum as the running build is the same build (the
same content written again): the record takes the new date and nothing restarts. A different
build is acted on only when all of these hold:

1. **The plugin runs.** A plugin already stopped (a crash, its backoff) needs nothing: its next
   start runs the new build.
2. **It speaks this replication-manager's wire.** A replication-manager refuses a plugin of
   another wire version, and the reverse (`wire.WireVersion`, checked by the plugin at its
   start). Restarting on such a build would stop the link. So the build is asked first: the
   core's plugins answer `-wire` with their wire version. `probeReplPluginWire` runs it once per
   build, its signature checked first, with a 10 s timeout, in its own goroutine (never under the
   supervisor's lock), one check at a time per plugin (`probing`): a file rewritten during a
   check is checked at the next tick. The check runs in `auto` only: with `restart` the build's
   wire is never asked, nothing is restarted on it. A build of another wire, or one that does not answer (built before the
   flag), is never restarted on by itself.
3. **A restart loses nothing** (`replPluginBusy`). It waits while:
   - a restore feeds the plugin's stdin (`sendReplPluginInput` fails a restore whose plugin
     restarted);
   - the plugin is still starting (its status is not `running`);
   - an index is in its initial load (an `InitProgress` without `DoneAt`);
   - an index is being rebuilt (`Builds`).

When all hold, the runner is stopped as a TOML change stops it (SIGTERM, the grace period, its
checkpoint kept) and the next tick starts it on the new build. The link, its channel and its
position are not touched (T27): only the process changes.

## What the operator sees

- **Plugin log module**, at the restart:
  `Replication plugin <plugin> of <cluster>: upgrading from build <sha256, size, date> to build <...>, restarting on it (<toml>)`.
- **Plugin log module**, once per build, when it waits:
  `... build <...> installed, still running build <...>; it moves to the new build after <reason> (<toml>)`.
- **State CINF0044** (INFO, cluster level, REPL), while one or more plugins wait: one line per
  plugin, with its TOML, the new build and what it waits for (the load of index X, the check of
  its wire version, a replication-manager of its wire, a restart by hand, its next restart with
  `plugin-upgrade = restart`). It stays open, raised again at each tick, as long as a newer build
  is installed and not running: it is the sign of a pending upgrade, not an alarm (INFO). It
  closes when nothing waits. A plugin whose index keeps being rebuilt never reaches its new build
  under `auto`; CINF0044 says so until the operator stops and starts the link (or, later, the
  `request` action).
- **The plugin's stderr log** (`replPluginStderrLogPath`, next to its TOML): each start writes
  `=== <time>: started (<binary>, build <sha256, size, date>)`.

## Tests

- `server/server_git_plugin_copy_test.go`: a binary replaced while it runs (fails with "text
  file busy" on the old copy), the mode kept, no temporary file left.
- `cluster/cluster_replplugin_build_test.go`: a build installed during an index load waits and
  restarts once the load is done; a steady plugin restarts at once; a build of another wire, or
  one without `-wire`, is never restarted on (CINF0044 says why); the stderr log names each
  start's build.
