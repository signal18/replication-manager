# The modulesets, their decompiled copy and the overlay: templates, delivery scripts, tags and filters

The guide for anyone who changes a configurator template or a product's delivery script: where it
lives, how a server gets it, and how tags and version filters choose what a server gets.
The rule behind it is law T21 (doc/implementation/DEVELOPMENT_LAWS.md); the overlay's design is
OVERLAY.md. Tree format and commands: share/opensvc/modulesets/README.md.
Rendering details: CONFIGURATOR_TYPES.md. Delivery design: doc/implementation/cluster/SERVICE_DESCRIPTION.md section 8.

## 1. Two sources: the collector, then the overlay

1. **The collector** (the OpenSVC compliance) is the base and the knowledge base. Its moduleset
   exports, `share/opensvc/moduleset_*.json`, are embedded in the binary. They are edited in the
   collector and exported from it, never by hand in this repository.
2. **The overlay**, `share/configurator/overlay/`, is where a change arrives by a commit or a pull
   request, without access to the collector: a file added to a server's archive, or a file of the
   collector replaced. Signal18 later loads the contributions it accepts into the collector, and the
   overlay copy goes away (OVERLAY.md section 4).

Generated, never edited by hand (`make modulesets`; `make modulesets-check` fails when they are not
what it writes, and can run on every build):

| Generated | From | What for |
|---|---|---|
| `share/opensvc/modulesets/<moduleset>/` | the decompile of the export | a read-only copy to read, grep, and see in git what changed in the collector |
| the symbolic links of `share/configurator/overlay/` | the decompiled copy | each branch directory shows what the collector writes there |
| `share/configurator/overlay.txt` | the overlay's real files and links | the manifest the render applies (the embedded binary has neither the modes nor the links of git) |
| `share/dashboard/static/configurator/onpremise/` | the overlay's `bootstrap/x86_64/bootstrap` | the served entry bootstraps (section 2) |

    share/opensvc/modulesets/<moduleset>/moduleset.json            modulesets, filtersets, ruleset order
    share/opensvc/modulesets/<moduleset>/rulesets/<ruleset>/ruleset.json   filterset, variables (path, mode, fmt)
    share/opensvc/modulesets/<moduleset>/rulesets/<ruleset>/<file>         a file variable's content, as is

**To change a template:** on the collector, then export it into `share/opensvc/moduleset_<name>.json`
and `make modulesets`; commit the export and the regenerated files together. **Without the
collector:** put the file in the overlay (OVERLAY.md section 2), `make modulesets`, commit.

### 1.1 The overlay

    share/configurator/overlay/<top>/<branch...>/<path in the archive>

- `<top>`: one per database product for mariadb.svc.mrm.db, `mariadb`, `mysql` and `percona` (the
  same branches and links in each; a server takes its product's only: the flavor it reports, else
  its cluster's image, `mariadb` when neither says), `proxy` (mariadb.svc.mrm.proxy), the product of
  an app moduleset (`valkey` = valkey.svc.mrm.db, ...). A file common to the products is one file,
  the other products' copy a relative symbolic link to it (`mysql/generic/init/dbjobs_new ->
  ../../../mariadb/generic/init/dbjobs_new`); a product that needs its own replaces the link by a
  real file.
- `<branch...>`: a ruleset of the moduleset without its `<moduleset>.cnf` prefix, one directory per
  dot: `generic/`, `generic/enginespider/`, `deb/ssl/`, `package/deb/`, `proxysql/default/`,
  `haproxy/`. A file directly under `<top>` belongs to the root ruleset `<moduleset>.cnf`.
- Then the file's path in the archive: `etc/...`, `init/...`, `data/...`, and `bootstrap/<arch>/...`
  (x86_64, aarch64), the one directory the compliance has not.
- In every branch, the symbolic links to the decompiled copy's files are what the collector writes
  there; a ruleset's own symbolic link (`conf.d/01_x.cnf -> ../replication-manager.d/x.cnf`) is
  that same link. A **real file** at a link's path replaces the collector's file; a real file
  elsewhere adds one; a real symbolic link adds a link (an activation link goes in the branch whose
  filter activates it). The build never touches a real file; a directory naming no branch is
  refused.
- At render (`cluster/configurator/overlay.go`), after the moduleset: a branch applies when its
  ruleset applies as the render writes its files and every filtered ancestor matches a tag in force;
  `bootstrap/<arch>/` from the delivery's branch only (section 2), every architecture when the
  server's is unknown; `%%ENV%%` substituted; the generated header as the moduleset's files; 0755
  when executable in git, else 0644. An app gets the overlay's files among its files.
- Today the overlay holds `mariadb/generic/init/dbjobs_new` (the full jobs script; the collector's
  copy is truncated at 64 KB), shared by `mysql/` and `percona/`, and the host scripts (section 2).

## 2. The delivery scripts (host scripts)

In the overlay since 25/12 (OVERLAY.md section 8.1), never in the collector:

| Overlay directory | Scripts |
|---|---|
| `mariadb/deb/bootstrap/x86_64/`, `mariadb/rpm/...` | bootstrap, install, start, upgrade, jemalloc.conf (rpm's install and jemalloc.conf link to deb's) |
| `mariadb/package/deb/...`, `mariadb/package/rpm/...` | bootstrap, start (rpm links to deb) |
| `mysql/deb/...`, `mysql/rpm/...` | bootstrap, install, start, upgrade (one OS-independent set, rpm links to it; MySQL's own repository, `mysqld --initialize-insecure`), jemalloc.conf (links to MariaDB's). New 25/12, not yet tested on a real VM |
| `percona/deb/...`, `percona/rpm/...` | the same, with percona-release. New 25/12, not yet tested on a real VM |
| `mysql/package/*`, `percona/package/*` | links to MariaDB's package scripts (product-neutral, what these servers got before) |
| `proxy/haproxy/bootstrap/x86_64/` | bootstrap, install (the same for every OS) |
| `proxy/proxysql/default/bootstrap/x86_64/` | bootstrap, install, start |

- In a server's config.tar.gz they land at `bootstrap/<arch>/<script>`, executable, the `#!` line
  first then the generated header, as the moduleset's files. The server's architecture is unknown at
  render: the archive carries every `bootstrap/<arch>/` the overlay has, and the host takes its own
  (`uname -m`). Today only `x86_64/` exists (the scripts are shell; an `aarch64/` is added only when a
  script differs).
- **One branch per archive**, chosen by the delivery, never by the collector's filters:
  - a database server: the directory of its product, then `package/<os>/` for a binary package (the
    `package` database tag, or an orchestrator delivering a tarball), else `<os>/`; `<os>` is `rpm`
    with the `rpm` database tag, else `deb` (debian is the default, no tag says it);
  - a proxy: the branch of its own type (`haproxy`, `proxysql/default`);
  - an image (OpenSVC, Kubernetes, localhost) or a software release (SlapOS): none.
- Only the **entry bootstrap**, which downloads the archive, is served:
  `share/dashboard/static/configurator/onpremise/<repository/debian|repository/redhat|package/linux>/<product>/bootstrap`,
  built by `make modulesets` from each product's `bootstrap/x86_64/bootstrap` (deb, rpm, package/deb;
  the proxies' in the three). Its action dispatch (`REPLICATION_MANAGER_ACTION`) runs the archive's
  `bootstrap/$(uname -m)/<action>`.
- `jemalloc.conf` (the systemd drop-in: `LD_PRELOAD` from `prov-db-docker-jemalloc-preload`,
  `MALLOC_ARENA_MAX` from `prov-cores`) needs `%%ENV%%` values: in the archive only. Written only
  when the library is on the host.
- **Which action runs is the orchestrator's choice:**
  - on-premise (a client's existing host): bootstrap, start, upgrade; never install. repman's start
    and upgrade read `uname -m` on the host over SSH and send the archive's
    `bootstrap/<arch>/<action>` (the configuration rendered first when the archive lacks it), the
    `onpremise-ssh-*-db-script` setting first;
  - a VM repman created (Proxmox, OpenStack, the script contract): install first (from the embedded
    overlay, for the guest's `uname -m`; it ends with `systemctl enable`, so the product comes back
    after a reboot), then the others;
  - a container or SlapOS: the image or the software release replaces install and upgrade.
- The VM's first step (wget, the package manager, the ProxySQL repository) stays in repman: the
  archive is downloaded with wget, so wget cannot come from it.
- **To add a case** (an OS, a packaging, a product, an architecture): a directory of the overlay
  under the matching branch, `make modulesets`, commit.

## 3. How tags select a ruleset

- repman compares the **last segment** of a ruleset's filterset name with **one** tag:
  `system.deb` ↔ `deb`, `system.rpm` ↔ `rpm`, `system.package` ↔ `package`, `mariadb.engine.spider`
  ↔ `spider`. A filterset is one tag; repman does not evaluate several conditions combined.
- The tags in force are the cluster's tags of that type (`prov-db-tags`, `prov-proxy-tags`,
  `prov-<app>-tags`). The host scripts are not selected by tags (section 2).

### 3.1 Making a filter for a specific tag (step by step)
Example: a config fragment written only for a database cluster that has the tag `mytag`. Filtersets
and rulesets are the collector's: this is done on the collector, then exported.

1. **Name the filterset** `<engine>.<category>.<tag>`, e.g. `mariadb.feature.mytag`. repman matches
   the last segment (`mytag`) with the cluster's tags; the GUI shows the tag under the category
   (`feature`). Every filterset of the export is in the GUI tag catalogue.
2. **Create the ruleset** on the collector. Its name must contain the module's render prefix:
   `mariadb.svc.mrm.db.cnf` (database), `mariadb.svc.mrm.proxy.cnf` (proxy), `<moduleset>.cnf` (an
   app). E.g. `mariadb.svc.mrm.db.cnf.generic.featuremytag`, contextual, on the filterset, attached
   to its parent (`mariadb.svc.mrm.db.cnf.generic`). Two patterns exist:
   - a **file** variable (path, mode, content);
   - a **symlink** variable that links a fragment already written by the untagged generic ruleset
     into `conf.d` (how `spider` does it: `.../etc/mysql/conf.d/01_engine_spider.cnf` →
     `../replication-manager.d/engine_spider.cnf`).
3. **Export** it into `share/opensvc/moduleset_<moduleset>.json`, `make modulesets`, commit.
4. **Use it**: add `mytag` to the cluster's tags (GUI tag catalogue, or `prov-db-tags`); the next
   render writes the fragment, removing the tag removes it.

A new file for an existing tag needs no collector: a real file in the tag's overlay branch
(section 1.1). A new tag needs its filterset, which only the collector makes.

Limits: one tag per filterset (no AND of two tags: use two rulesets); a version condition is not a
tag (use the release-series filter or an `imposed` value, section 4). The host rulesets use
`system.package`, which is not declared in `filtersets` (it matches, but `package` is not offered by
the GUI catalogue, which shows the older `system.pkg` → `pkg`): a gap to close.

## 4. Filters on variables

### 4.1 Options a release series does not know
- One option list per release series, `share/opensvc/variables/<flavor>-<major>.<minor>.txt`
  (captured from `--verbose --help` of the latest patch of each series; `SOURCES.txt` gives the
  version). Today 24 MariaDB series (10.3 to 13.1) and 14 MySQL series (5.7 to 9.7). A patch release
  adds no option, so one list per series.
- The server's series picks the list; an option it does not name is commented out of the render,
  with the reason. Only the groups the server reads are judged (`[mysqld]`, `[server]`,
  `[mariadb]`, `[mariadbd]`, `[galera]`, the series group). The preserved and delta files are
  filtered too.
- Never dropped: an option the running server reports; the `skip_`, `disable_`, `enable_`,
  `maximum_` forms and abbreviations of a known option; a family the list does not contain (spider,
  rocksdb, ...).
- Unknown version (first render after a start): unfiltered, rendered again once the version is
  read. A version with no list (Percona, a series not captured): unfiltered + CINF0045. PostgreSQL is
  not judged by series.
- The server's own config check (single-file mode, dbjobs `--help --verbose`) stays as the
  reconciliation: WARN0395 when it finds an option the list names (recapture), except the option of
  a plugin the server does not load.
- Switch: `prov-db-config-series-filter` (cluster, default on; off = the render of before).
- Capture again: `share/scripts/capture_db_variables.sh [mariadb:12.3 ...]` where Docker runs, or
  the manual workflow *Capture database option lists*; commit the changed files.

### 4.2 A value imposed by version
A file variable's `$value` in `ruleset.json` may carry, beside `path` and `fmt`:

    "imposed": [{"flavor": "MariaDB", "from": "11.4", "to": "12.0",
                 "section": "mysqld", "name": "innodb_log_file_size", "value": "1G"}]

`from` inclusive, `to` exclusive (each optional), `section` default the file's first server group,
`flavor` empty for any. The option's line is rewritten in place, or added to its group. It travels in
the export and the collector feed. An unknown version gets nothing imposed.

### 4.3 Precedence (one function: `configurator.ResolveConfigValue`)
1. An option the server's series does not know is never written, even a preserved one (WARN0394
   names the server, the option and where the preserved value came from).
2. A preserved value (server-specific, then cluster-level) always wins otherwise.
3. Then the imposed value.
4. Then the template.

## 5. Getting a change to instances

- **Release:** the build embeds the exports and the overlay.
- **Our own instances before a release:** an instance prefers the back office's pull copy of a
  moduleset over the embedded one and applies a new one after its accept (CRC). The back office
  delivers the collector's new export as the pull copy to named instances only, never to every paid
  instance (on-premise clients get release snapshots). An overlay change reaches an instance with
  its binary (the nightly for the marketplace).
- The collector feed (`go run ./tools/moduleset feed -name <moduleset> -groups-like <moduleset>`:
  additive, never deletes or detaches; connection from `COLLECTOR_API`, `COLLECTOR_USER`,
  `COLLECTOR_PASSWORD`; `COLLECTOR_DRY_RUN=1` reads only) is optional and wired into no build: the
  collector is edited directly, contributions are loaded into it by Signal18.
- A branch that commits an export first checks that no other open branch commits the same export
  (`git diff origin/develop...origin/<branch> -- share/opensvc/moduleset_<moduleset>.json`): the
  file is replaced whole at each export.

## 6. Gaps

- No `remove` script (no remove command exists today).
- The MySQL scripts are not used: every database server takes the mariadb ones.
- No upgrade for the proxies; the proxies' start is still an inline `systemctl start`.
- No install for the binary package; no jemalloc drop-in for it.
- A distribution whose MariaDB unit is `mysql.service` does not read the drop-in.
- A cluster with both `rpm` and `package` tags matches both host rulesets (the bootstrap prefers
  package, start and upgrade prefer rpm: today's behaviour, kept until decided).
- The jemalloc setting is named `prov-db-docker-jemalloc-preload` although hosts use it too.
