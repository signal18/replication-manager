# The configurator overlay (approved 24/12/2026)

Status: **approved and coded** for the engine (build of the links, check, render, embedding), the
jobs script and one directory per database product (25/12); the move of the host bootstrap scripts
is held on the points of section 8.1. It replaced the
"the moduleset tree in repman is the reference" direction of the same day (law T21 and
MODULESET_TREE.md rewritten).

## 1. What a server gets

The configurator builds one deployment tree per server, `config.tar.gz`, rooted like the target
file system:

    etc/mysql/my.cnf, conf.d/, replication-manager.d/, custom.d/, ssl/, dbjob.cnf
    data/.system/...
    init/bootstrap, start, launcher, dbjobs, post_bootstrap, ...

The orchestrator decides where it is unpacked: on a host (on-premise, a VM) the bootstrap extracts
it and copies `etc/mysql/` into `/etc/mysql`; in a container the init container extracts it into the
service's volume; on SlapOS under the binary's chroot directory (paths rewritten by the configurator).

## 2. Two sources, one tree

1. **The compliance** (the collector's moduleset, `share/opensvc/moduleset_*.json`, unchanged): the
   base and the knowledge base, edited in the collector, exported as before.
2. **The overlay**, in repman's source: it follows the compliance's own branches, one directory per
   ruleset branch, and each directory inherits that branch's filter (decided 24/12). No new tag
   logic: the filters are the collector's. It is where code contributions land (a pull request),
   without access to the collector.

    share/configurator/overlay/
    ├── mysql/                           = mariadb.svc.mrm.db.cnf, for a MySQL server (same branches)
    ├── percona/                         = mariadb.svc.mrm.db.cnf, for a Percona server (same branches)
    └── mariadb/                         = mariadb.svc.mrm.db.cnf, for a MariaDB server
        ├── generic/                     = ...cnf.generic        (no filter)
        │   ├── etc/mysql/...            config files added or replaced
        │   └── init/dbjobs_new          replaces the collector's (truncated at 64 KB)
        ├── docker/                      = ...cnf.docker         [system.docker]
        │   ├── etc/...
        │   └── init/...
        ├── deb/                         = ...cnf.deb            [system.deb]
        │   ├── etc/...
        │   └── bootstrap/x86_64/bootstrap install start upgrade
        ├── rpm/                         = ...cnf.rpm            [system.rpm]
        │   ├── etc/...
        │   └── bootstrap/x86_64/...
        └── package/                     = ...cnf.package        [system.pkg]
            ├── deb/                     = ...cnf.package.deb    [system.deb]
            │   ├── etc/...
            │   └── bootstrap/x86_64/...
            └── rpm/                     = ...cnf.package.rpm    [system.rpm]
                ├── etc/...
                └── bootstrap/x86_64/...

- **One directory per database product** (decided 25/12): `mariadb/`, `mysql/`, `percona/`. MySQL
  and MariaDB have diverged and their binaries no longer come from the same repositories. The three
  mirror the branches of the one database compliance (`mariadb.svc.mrm.db.cnf`), with its filters,
  and each carries the compliance's links. A database server takes **only** the directory of its
  product: the flavor of the version its configuration is rendered for (`SVC_CONF_ENV_DB_VERSION`:
  the version the server reports, else the one of the MariaDB image it is deployed from), else the
  product of the cluster's database image (`prov-db-docker-img`, the product the cluster chose),
  `mariadb` when neither names one of the three (what every server took before). When the running
  server reports another product than the image names, the server's wins (it is what runs) and a
  warning says so. No new setting.
- **A file common to the products is one file**: `mysql/generic/init/dbjobs_new` and
  `percona/generic/init/dbjobs_new` are relative symbolic links to
  `../../../mariadb/generic/init/dbjobs_new`. A link of the overlay that leaves the archive is such
  a shared file: the manifest names the file it links to and the archive gets its content (go:embed
  keeps no link); a link that stays in the archive (`../replication-manager.d/x.cnf`) is written as a
  link. A product that later needs its own file replaces the link by a real file.
- A directory is named after a compliance branch without the `mariadb.svc.mrm.db.cnf.` prefix
  (nested branches nested: `package/deb/` = `...cnf.package.deb`); the proxies under
  `mariadb.svc.mrm.proxy.cnf` the same way, each app under its own moduleset.
- Under a branch: the path of the file in the archive (`etc/...`, `init/...`, `bootstrap/<arch>/...`).
- A directory that matches no compliance branch is refused at build time.
- **The compliance's files appear in the overlay as symbolic links, at their path in the archive**
  (decided 24/12). The decompiled tree is kept as a generated, read-only copy of the collector's
  export, and `make modulesets` puts, in each overlay branch, a link to every file that branch of the
  compliance writes. Opening a branch directory therefore shows the branch as it lands in the archive:
  links = what the collector gives, real files = what the overlay adds or replaces.

      share/configurator/overlay/mariadb/generic/etc/mysql/replication-manager.d/
        engine_spider.cnf    -> .../opensvc/modulesets/mariadb.svc.mrm.db/rulesets/mariadb.svc.mrm.db.cnf.generic/db_cnf_engine_spider.cnf
        with_rep_wsrep.cnf   -> .../rulesets/mariadb.svc.mrm.db.cnf.generic/db_cnf_rep_wsrep.cnf
        ...
        my_contribution.cnf     a real file: added by the overlay
        engine_tokudb.cnf       a real file in place of the link: replaces the collector's

  - To replace a compliance file: replace its link by a real file of the same name.
  - To add one: put a real file. Its activation link in `etc/mysql/conf.d/` goes in the branch whose
    filter must activate it, as the collector does.
  - The links are regenerated by `make modulesets` (a missing or stale link fails
    `make modulesets-check`); a real file is never overwritten by the build. The files behind the
    links are never edited (regenerated from the export).
- `bootstrap/<arch>/` (x86_64, aarch64: `uname -m`) is the one level the compliance does not have:
  the architecture comes from the host (on-premise: the read-only `uname -sm` the SSH jobs already
  run; a VM: its image), never guessed.

### 2.1 The binary package
Its scripts are under `package/<deb|rpm>/bootstrap/<arch>/`. The tarball (today one name per cluster,
`prov-db-binary-tarball-name`, untarred into `init/`) should be chosen the same way (product,
version, OS, architecture).

## 3. Rules

- The repman directory is merged after the moduleset is rendered, before the archive is made.
- A branch directory applies when its compliance branch applies to the server (the branch's filter,
  and its parents'); for `bootstrap/<arch>/`, only the server's architecture.
- A file replaces the file the compliance gives at the same path, else it is added.
- `%%ENV:...%%` placeholders are substituted as in the moduleset.
- A file executable in git arrives executable (0755), else 0644. Ownership as the moduleset's files.
- The overlay is embedded in the binary (like the moduleset exports), so an instance needs nothing
  else.

## 4. Contributions, then the knowledge base

A contribution lands in the overlay (a pull request on the public repository). **Signal18 then
takes the contributions it accepts and loads them into the collector** to enrich the knowledge base
(the moduleset), at its own pace: the collector stays the base, the overlay is where new things
arrive first. Once a file is in the moduleset, its overlay copy is removed (or kept only if it must
stay different, e.g. dbjobs while the collector truncates it).

## 5. What it replaces (today's two ad-hoc cases, neither documented as one tree)

- **The package bootstrap scripts**, `share/dashboard/static/configurator/onpremise/<packaging>/<os>/<product>/`:
  served apart, outside the archive. They move to `overlay/mariadb/<deb|rpm|package/...>/bootstrap/<arch>/`;
  the host fetches them from the archive (the small entry bootstrap stays served, to download the
  archive).
- **The dbjobs script** (done), `share/scripts/dbjobs_new.sh`, written in Go at a hard-coded path in the
  middle of the render (cluster/configurator/configurator.go, "Override the dbjobs_new script"): it
  moves to `overlay/mariadb/generic/init/dbjobs_new`, the Go special case removed.

## 6. What must be undone from 24/12 if approved

- The host scripts as rulesets `<moduleset>.cnf.host.*` in the decompiled moduleset tree: they move to
  the overlay (they have nothing to do in the collector).
- The decompiled tree `share/opensvc/modulesets/` as the reference, `make modulesets` building the
  exports from it, and the T21 text saying so: the export is again the collector's. Keeping the
  decompiled tree as a generated, read-only view (to grep and to see in git what changed in the
  collector) is optional: maintainer's choice.
- The typo fixes made in the tree (`blackhole`, `loggeneral`, ...) go to the collector, then a
  re-export; the Go rename of a stored `backhole` tag stays.

Unchanged: the release-series option lists and their filter, the imposed values (their `imposed`
key travels in a moduleset variable or can live in the overlay: to decide), the delivery selection by
orchestrator, the BO pull copy.

## 7. Questions for the maintainer

1. ~~Keep the decompiled tree as a read-only view, or drop it?~~ Kept, read-only; its files appear in the overlay as symbolic links (24/12).
2. The imposed values: in the collector's variables (as now) or as overlay files?
. The binary package: where the tarballs per product, version, OS and architecture are stored, and which ones we ship.

## 8. Implementation (24/12) and what waits

- `utils/moduleset/overlay.go`: the branch of an overlay path (`SplitOverlayPath`: the longest
  leading directories naming a ruleset, then a first archive directory, one the moduleset writes
  into or `bootstrap`), the entries a ruleset writes (`TreeEntries`), the build and check of the
  links and of the manifest (`BuildOverlay`). The host scripts' rulesets (`*.cnf.host.*`) get no
  branch: they are to leave the export.
- `share/configurator/overlay.txt`, the manifest: mode, ruleset, path in the archive, path in the
  overlay (its top directory first: the render takes the lines of the server's product only), and a
  link's target or the file a shared file links to, of every real entry. The binary embeds `share/configurator/`; `go:embed` keeps
  neither the modes nor the symbolic links, the manifest carries both.
- `cluster/configurator/overlay.go`: the render. Database: where the jobs script was written (after
  the root checksum, so the archive is unchanged); proxy: before the archive; app: among its files.
  The server's architecture is `DBConfigFacts.Arch` (nothing fills it yet: no bootstrap/ entry
  exists).
- The variables without a content file of their own (13: post_bootstrap, the .pem files) get one
  from the decompile, empty when the collector has no content (the directories have none to link;
  dbjobs_new, cut by the collector, does not parse and has none: the overlay's file is there).

### 8.1 The host bootstrap scripts: what does not work as written (to decide)

Decided 25/12: the scripts go under `<product>/<deb|rpm|package/deb|package/rpm>/bootstrap/x86_64/`
(MariaDB's under `mariadb/`, MySQL's under `mysql/`, Percona's to be written), the proxies' under
`proxy/haproxy/bootstrap/x86_64/` and `proxy/proxysql/default/bootstrap/x86_64/`, selected by the
tags the delivery implies; the `cnf.host.*` rulesets leave the exports. The per-product directories
are coded (section 2); the move of the scripts is **held** on the points below (25/12), the scripts
staying where 24/12 put them until they are decided:

- **The server's architecture is unknown at render.** `bootstrap/<arch>/` applies for the server's
  architecture only, none when it is unknown (section 3), and nothing fills it
  (`DBConfigFacts.Arch` is never set, the proxy render passes none). As written, the scripts would
  leave every archive instead of moving into it. Ways out: the archive carries every
  `bootstrap/<arch>/` the overlay has when the architecture is unknown and the host's bootstrap takes
  its own (`uname -m`), repman's start and upgrade, which send the archive's script over SSH, reading
  `uname -m` in the same session; or repman learns the architecture from the host before the render
  (the SSH jobs' `uname -sm`; the first render, before any SSH, would still have none); or no `<arch>`
  level until a script differs.
- **The two proxy branches write the same archive paths.** `proxysql.default` and `haproxy` have no
  filter: both apply to every proxy archive (one archive holds every proxy product's files, the render
  does not know the proxy's type), and both would write `bootstrap/x86_64/bootstrap` (and `install`):
  one overwrites the other. Today they are apart (`init/host/haproxy/`, `init/host/proxysql/`). Ways
  out: the proxy render selects the branch of the proxy's type for `bootstrap/` (the type is the
  proxy's own, `GetType()`), or a product level in the archive (`bootstrap/<arch>/<product>/`).
- Not blocking, for the record: within one product directory `deb/` and `package/deb/` would both
  write `bootstrap/x86_64/bootstrap`; the selection by implied tags must make them exclusive (a
  binary package: `package/<os>/` only, else `<os>/`), the OS family of a binary package from the rpm
  tag (debian otherwise). The served entry bootstrap is today's full bootstrap (it downloads the
  archive and installs): it would be served from the overlay's `bootstrap/x86_64/bootstrap` of each
  product and OS, and the VM install fragment read from the embedded overlay instead of the served
  copy. A MySQL server on-premise would take MySQL's bootstrap (today every database server takes
  MariaDB's).

1. **The proxies' moduleset has no deb, rpm or package branch** (its branches: haproxy,
   proxysql.default, proxysql.readwritesplit, proxysql.pgsql, masterslave, ...). The HAProxy and
   ProxySQL scripts have no `<deb|rpm|package/...>/bootstrap/<arch>/` to go to. They are the same
   for every OS (the served copies are identical byte for byte), so `proxy/haproxy/bootstrap/<arch>/`
   and `proxy/proxysql/default/bootstrap/<arch>/` would do, if that is the choice.
2. **MariaDB and MySQL share the database moduleset**: `mariadb/deb/bootstrap/x86_64/bootstrap` can
   hold one of the two (today repository/debian/mariadb and repository/debian/mysql). A product level
   (`bootstrap/<arch>/<product>/`) or the MySQL ones dropped (the gap list says no server uses them).
3. **The branch filters do not match the delivery's tags**: `cnf.package` is on `system.pkg` (tag
   `pkg`) while the delivery uses `package`; `cnf.deb` needs a `deb` tag, which a cluster rarely has
   (debian is the default, no tag says it; the host rulesets matched an implied `deb`). As written,
   an on-premise debian server would get no bootstrap from `deb/`, a binary package none from
   `package/`. Either the implied tags of the delivery also select the overlay's `bootstrap/`
   branches (`deb`, `rpm`, `package` as the host rulesets had them, with `package` matching
   `system.pkg`), or the collector's filters change.
4. (24/12) Until decided, the host scripts stay where 24/12 put them (rulesets `*.cnf.host.*` of the
   exports, the served tree their build).

### 8.2 The two hand edits of 24/12 still in the exports

The exports are the collector's except two edits of 24/12, held: the host scripts' rulesets
(section 8.1) and the typo renames (filterset `mariadb.engine.backhole` renamed `blackhole`, filter
values `blachole`, `loggeneral`, `no128rowmaxsize` changed to `blackhole`, `general`,
`no128krowmaxsize`). Reverting the renames to the collector's names changes the archive of a server
with the `blackhole` tag (its `conf.d/01_engine_blackhole.cnf` link goes: the Go rename of a stored
`backhole` tag to `blackhole` then matches no filterset), so they stay until the collector carries
them, then a re-export.
