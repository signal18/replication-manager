# The configurator overlay (design for review, 24/12/2026)

Status: **design, not coded.** To be read by the maintainer before any code. It replaces the
"the moduleset tree in repman is the reference" direction of the same day (law T21 text and
MODULESET_TREE.md sections 1 to 3 must be rewritten once this is approved).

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
    └── mariadb/                         = mariadb.svc.mrm.db.cnf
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

- A directory is named after a compliance branch without the `mariadb.svc.mrm.db.cnf.` prefix
  (nested branches nested: `package/deb/` = `...cnf.package.deb`); the proxies under
  `mariadb.svc.mrm.proxy.cnf` the same way, each app under its own moduleset.
- Under a branch: the path of the file in the archive (`etc/...`, `init/...`, `bootstrap/<arch>/...`).
- A directory that matches no compliance branch is refused at build time.
- **Each branch directory carries a symbolic link `compliance`** to the same branch of the
  decompiled tree (decided 24/12: the decompiled tree is kept as a generated, read-only view of the
  collector's export). So the author sees, side by side, what the collector gives and what the
  overlay adds:

      share/configurator/overlay/mariadb/deb/compliance
          -> ../../../../opensvc/modulesets/mariadb.svc.mrm.db/rulesets/mariadb.svc.mrm.db.cnf.deb
      share/configurator/overlay/mariadb/package/deb/compliance
          -> ../../../../../opensvc/modulesets/mariadb.svc.mrm.db/rulesets/mariadb.svc.mrm.db.cnf.package.deb

  The links are made by `make modulesets` (a missing or wrong link fails `make modulesets-check`);
  the files behind them are never edited (they are regenerated from the export). The `compliance`
  name is reserved: never a path of the archive.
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
- **The dbjobs script**, `share/scripts/dbjobs_new.sh`, written in Go at a hard-coded path in the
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

1. ~~Keep the decompiled tree as a read-only view, or drop it?~~ Kept, read-only, linked from each overlay branch (24/12).
2. The imposed values: in the collector's variables (as now) or as overlay files?
. The binary package: where the tarballs per product, version, OS and architecture are stored, and which ones we ship.
