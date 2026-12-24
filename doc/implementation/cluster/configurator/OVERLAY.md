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

1. **The moduleset** (the collector's export, `share/opensvc/moduleset_*.json`, unchanged, with its
   ids): the base. It stays the knowledge base, edited in the collector, exported as before.
2. **The repman script repository**, in repman's source, merged with the unpacked moduleset. It is
   where code contributions land (ours, a partner's, any contributor's, by a pull request), without
   access to the collector. **The product comes first** (decided 24/12):

    share/configurator/overlay/<product>/bootstrap/<os>/<arch>/<script>

    share/configurator/overlay/mariadb/bootstrap/deb/x86_64/bootstrap
    share/configurator/overlay/mariadb/bootstrap/deb/x86_64/install
    share/configurator/overlay/mariadb/bootstrap/deb/x86_64/start
    share/configurator/overlay/mariadb/bootstrap/deb/x86_64/upgrade
    share/configurator/overlay/mariadb/bootstrap/rpm/x86_64/...
    share/configurator/overlay/mariadb/bootstrap/deb/aarch64/...
    share/configurator/overlay/mariadb/bootstrap/package/x86_64/...   (the binary package)
    share/configurator/overlay/proxysql/bootstrap/deb/x86_64/...
    share/configurator/overlay/haproxy/bootstrap/deb/x86_64/...

   - `<product>`: mariadb, mysql, proxysql, haproxy, then the apps.
   - `<os>`: deb, rpm (the OS packages), package (the binary package).
   - `<arch>`: x86_64, aarch64 (`uname -m`).
   - The jobs script goes under the same product, beside `bootstrap/`, at its path in the archive
     (it is the same for every OS and architecture):

    share/configurator/overlay/mariadb/init/dbjobs_new      → init/dbjobs_new in the archive

     It replaces the collector's `dbjobs_new` (truncated at 64 KB by the collector's TEXT column);
     today the same file is `share/scripts/dbjobs_new.sh`, written by Go at a hard-coded path.

The merge: when a server is rendered, repman takes the one directory that matches it (its product,
its OS from the host, its architecture from the host) and puts it in the archive beside what the
moduleset gives (`etc/mysql/...`, `init/...`). The OS and the architecture come from the host:
on-premise from the read-only `uname -sm` the SSH jobs already run (cluster/srv_job_ssh_cli.go),
a VM from its image; never guessed (an unknown host gets no bootstrap directory and a config state
says so).

### 2.1 The binary package

A binary package is not an OS package: the binaries come from a tarball made for one OS and one
architecture (today one name for every server, `prov-db-binary-tarball-name`, untarred into
`init/`). Its scripts are `<product>/bootstrap/package/<arch>/`, and the tarball should be chosen the
same way (per product, version, OS and architecture), not one name per cluster.

## 3. Rules

- The repman directory is merged after the moduleset is rendered, before the archive is made.
- Only the directory matching the server is taken (product, OS, architecture); a file replaces the
  file at the same path in the archive, else it is added. Where it lands in the archive is to confirm.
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
  served apart, outside the archive. They move to `overlay/<product>/bootstrap/<os>/<arch>/`;
  the host fetches them from the archive (the small entry bootstrap stays served, to download the
  archive).
- **The dbjobs script**, `share/scripts/dbjobs_new.sh`, written in Go at a hard-coded path in the
  middle of the render (cluster/configurator/configurator.go, "Override the dbjobs_new script"): it
  moves to `overlay/mariadb/init/dbjobs_new`, the Go special case removed.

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

1. Keep the decompiled tree as a read-only view, or drop it?
2. The imposed values: in the collector's variables (as now) or as overlay files?
. The binary package: where the tarballs per product, version, OS and architecture are stored, and which ones we ship.
