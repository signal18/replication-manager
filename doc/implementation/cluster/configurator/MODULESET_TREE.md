# The moduleset tree: templates, delivery scripts, tags and filters

The guide for anyone who changes a configurator template or a product's delivery script: where it
lives, how a server gets it, and how tags and version filters choose what a server gets.
The rule behind it is law T21 (doc/implementation/DEVELOPMENT_LAWS.md).
Tree format and commands: share/opensvc/modulesets/README.md.
Rendering details: CONFIGURATOR_TYPES.md. Delivery design: doc/implementation/cluster/SERVICE_DESCRIPTION.md section 8.

## 1. One source

Every configurator moduleset lives as source files under `share/opensvc/modulesets/<moduleset>/`:
the config fragments, the products' delivery scripts, file properties and filtersets.

    share/opensvc/modulesets/<moduleset>/moduleset.json            modulesets, filtersets, ruleset order
    share/opensvc/modulesets/<moduleset>/rulesets/<ruleset>/ruleset.json   filterset, variables (path, mode, fmt)
    share/opensvc/modulesets/<moduleset>/rulesets/<ruleset>/<file>         a file variable's content, as is

Three things are built from it, never edited by hand:

| Built | By | Used by |
|---|---|---|
| `share/opensvc/moduleset_*.json` (the exports, embedded in the binary) | `make modulesets` | the configurator of every instance |
| `share/dashboard/static/configurator/onpremise/<packaging>/<os>/<product>/` (the served host scripts) | `make modulesets` | hosts that download a bootstrap |
| the collector's rulesets | `go run ./tools/moduleset feed`, release build only | the collector |

`make modulesets-check` fails when an export or a served script is not the build of the tree; it
can run on every build. A change made on the collector is drift: `go run ./tools/moduleset
decompile -in <export>` writes it as a tree, compare it, bring it in with a commit.

**To change a template or a script:** edit the file in the tree, run `make modulesets`, commit the
tree and the regenerated files together, in a commit or a pull request like any code. No collector
access is needed: a contributor or a partner fixes a product's delivery the same way.

## 2. The delivery scripts

One ruleset per product, packaging and OS:
`<moduleset>.cnf.host.<packaging>.<os>.<product>`.

| Ruleset (`packaging.os.product`) | Filterset | Scripts |
|---|---|---|
| `repository.debian.mariadb` | `system.deb` | bootstrap, install, start, upgrade, jemalloc.conf |
| `repository.redhat.mariadb` | `system.rpm` | bootstrap, install, start, upgrade, jemalloc.conf |
| `repository.debian.mysql` | `system.deb` | bootstrap, start |
| `package.linux.mariadb` | `system.package` | bootstrap, start |
| `repository.debian.proxysql`, `repository.redhat.proxysql` | `system.deb`, `system.rpm` | bootstrap, install, start |
| `repository.debian.haproxy`, `repository.redhat.haproxy` | `system.deb`, `system.rpm` | bootstrap, install |
| `package.linux.proxysql` | `system.package` | bootstrap, start |
| `package.linux.haproxy` | `system.package` | bootstrap |

- Each script is a file variable with `mode: 755`. It lands in the server's config.tar.gz at
  `init/host/<product>/<script>`, executable, its `#!` line first.
- `jemalloc.conf` (the systemd drop-in: `LD_PRELOAD` from `prov-db-docker-jemalloc-preload`,
  `MALLOC_ARENA_MAX` from `prov-cores`, as the containers get) needs `%%ENV%%` values, so it is in
  the archive only, never in the served copy. It is written only when the library is on the host.
- **Which action runs is the orchestrator's choice:**
  - on-premise (a client's existing host): bootstrap, start, upgrade; never install;
  - a VM repman created (Proxmox, OpenStack, the script contract): install first (it ends with
    `systemctl enable`, so the product comes back after a reboot of the VM), then the others;
  - a container (OpenSVC, Kubernetes, localhost) or SlapOS: the image or the software release
    replaces install and upgrade; the configuration comes through the same archive.
- The VM's first step (wget, the package manager, the ProxySQL repository) stays in repman: the
  archive is downloaded with wget, so wget cannot come from it.

## 3. How tags select a ruleset

- repman compares the **last segment** of a ruleset's filterset name with **one** tag:
  `system.deb` ↔ `deb`, `system.rpm` ↔ `rpm`, `system.package` ↔ `package`, `mariadb.engine.spider`
  ↔ `spider`. A filterset is one tag; repman does not evaluate several conditions combined.
- The tags in force are the cluster's tags of that type (`prov-db-tags`, `prov-proxy-tags`,
  `prov-<app>-tags`), plus, for the `cnf.host.*` rulesets only, tags implied by the orchestrator's
  delivery kind (never stored):

| Orchestrator delivery | Implied for `cnf.host.*` | Host scripts in the archive |
|---|---|---|
| none (on-premise), packages (VM) | `rpm` or `package` from the db tags; `deb` when neither is set (debian is the default) | the matching OS ruleset |
| tarball (binary package) | `package` | `package.linux.*` |
| image (OpenSVC, Kubernetes, localhost), software release (SlapOS) | nothing | none |

- Every other ruleset matches exactly as before: only the tags set on the cluster.
- **To add a case** (a new OS, packaging or product): add a ruleset directory named on the pattern,
  on a filterset whose last segment is the tag, with its scripts; `make modulesets`.

### 3.1 Making a filter for a specific tag (step by step)
Example: a config fragment written only for a database cluster that has the tag `mytag`.

1. **Name the filterset** `<engine>.<category>.<tag>`, e.g. `mariadb.feature.mytag`. repman matches
   the last segment (`mytag`) with the cluster's tags; the GUI shows the tag under the category
   (`feature`).
2. **Declare it** in `share/opensvc/modulesets/<moduleset>/moduleset.json`, `filtersets`, so the
   tag appears in the GUI tag catalogue (the catalogue is the list of declared filtersets). Copy an
   existing entry (e.g. `mariadb.engine.spider`) without its `id` fields:

       {"fset_stats": false, "fset_name": "mariadb.feature.mytag",
        "filters": [{"filter": {"f_op": "=", "f_field": "tag_name", "f_value": "mytag",
                     "f_table": "v_tags"}, "f_order": 0, "f_log_op": "AND", "filterset": null}]}

3. **Create the ruleset** `rulesets/<ruleset>/ruleset.json`. Its name must contain the module's
   render prefix: `mariadb.svc.mrm.db.cnf` (database), `mariadb.svc.mrm.proxy.cnf` (proxy),
   `<moduleset>.cnf` (an app). E.g. `mariadb.svc.mrm.db.cnf.generic.featuremytag`, with
   `"fset_name": "mariadb.feature.mytag"`, `"ruleset_type": "contextual"`, `"ruleset_public": false`,
   and its variables. Two patterns exist:
   - a **file** variable (`var_class: file`, `$value` with `path`, `fmt: @file:<name>`, optional
     `mode`) and its content in a file next to `ruleset.json`;
   - a **symlink** variable that links a fragment already written by the untagged generic ruleset
     into `conf.d` (how `spider` does it: `.../etc/mysql/conf.d/01_engine_spider.cnf` →
     `../replication-manager.d/engine_spider.cnf`).
4. **Attach it**: add its name to its parent's `rulesets` list (e.g. `mariadb.svc.mrm.db.cnf.generic`)
   and to the `rulesets` order in `moduleset.json`. repman renders every ruleset of the module; the
   attachment is what the collector feed reproduces.
5. **Build and check**: `make modulesets`, then `make modulesets-check`; commit the tree and the
   regenerated `share/opensvc/moduleset_<moduleset>.json` together.
6. **Use it**: add `mytag` to the cluster's tags (GUI tag catalogue, or `prov-db-tags`); the next
   render writes the fragment, removing the tag removes it.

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

- **Release:** the build embeds the exports; the release build feeds the collector
  (`go run ./tools/moduleset feed -name <moduleset> -groups-like <moduleset>`, additive only, never
  deletes or detaches; connection from `COLLECTOR_API`, `COLLECTOR_USER`, `COLLECTOR_PASSWORD`;
  `COLLECTOR_DRY_RUN=1` reads only). Never from a nightly.
- **Our own instances before a release:** an instance prefers the back office's pull copy of a
  moduleset over the embedded one and applies a new one after its accept (CRC). Fix the tree on
  develop and `make modulesets`; the back office delivers the built export as the pull copy to named
  instances only, never to every paid instance (on-premise clients get release snapshots). The next
  release carries the fix and feeds the collector.
- Before changing a moduleset on a branch, check that no other open branch changes the same tree
  (`git diff origin/develop...origin/<branch> -- share/opensvc/modulesets/<moduleset>`).

## 6. Gaps

- No `remove` script (no remove command exists today).
- The MySQL scripts are not used: every database server takes the mariadb ones.
- No upgrade for the proxies; the proxies' start is still an inline `systemctl start`.
- No install for the binary package; no jemalloc drop-in for it.
- A distribution whose MariaDB unit is `mysql.service` does not read the drop-in.
- A cluster with both `rpm` and `package` tags matches both host rulesets (the bootstrap prefers
  package, start and upgrade prefer rpm: today's behaviour, kept until decided).
- The jemalloc setting is named `prov-db-docker-jemalloc-preload` although hosts use it too.
