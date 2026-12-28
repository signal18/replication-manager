# One catalogue: images and distributions in repos.json

Issue #2684.

## What it replaces

Until this change two files said where repman gets a product and in which version:

| File | Since | Content | Reader |
|---|---|---|---|
| `share/repo/repos.json` | 2019 | each product's Docker image and its tags | `config.GetDockerRepos`, `ReloadDockerRepos`, `ReloadServiceRepos`, `config/image_catalog.go` |
| `share/plugins/data/db_distributions.json` | May 2026 | MariaDB's package repositories per OS family, the deploy methods | `cluster/configurator/distribution.go`, for `ServerMonitor.GetSshEnv` only |

The second is the same concept as the first (T2). It is gone from the tree: its data is the
`distribution` block of the `mariadb` entry of `repos.json`, its types and selection functions
are in `config/catalog_distribution.go`, next to `DockerRepo`.

## Shape

A product entry of `repos.json` may carry a `distribution` block, the exact shape of the former
file without its `version` / `generated_at` header (those described the file, not the product):

```json
{
  "name": "mariadb",
  "image": "mariadb",
  "distribution": {
    "os_families": [
      { "filter": "rpm", "repo_type": "yum",
        "repo_base_url": "https://mirror.mariadb.org/yum",
        "repo_key_url": "https://mariadb.org/mariadb_release_signing_key.asc",
        "os_versions": ["8", "9"],
        "url_pattern": "{repo_base_url}/{major_minor}/rhel/{os_version}/x86_64" },
      { "filter": "", "repo_type": "apt",
        "repo_base_url": "https://mirror.mariadb.org/repo",
        "repo_key_url": "https://mariadb.org/mariadb_release_signing_key.pgp",
        "codenames": ["bookworm", "trixie", "jammy", "noble"],
        "url_pattern": "{repo_base_url}/{major_minor}/{os_id}" }
    ],
    "deploy_methods": [
      { "filter": "docker", "type": "docker", "image": "mariadb" },
      { "filter": "package", "type": "tarball", "tarball_base_url": "https://downloads.mariadb.org/interstitial" },
      { "filter": "", "type": "repository", "comment": "uses os_family repo to install via apt-get or yum/dnf" }
    ]
  },
  "tags": { "count": 957, "results": [ ... ] }
}
```

- **OS families** (where to get the packages) belong to the product: each product has its own
  mirrors and keys.
- **Deploy methods** (how to install: docker image, tarball, OS repository) are placed in the
  product's block too, next to its OS families, because their data is the product's: the docker
  method names the product's image, the tarball method the product's download site. The meaning
  is unchanged: the tag selects the method (`docker`, `package`, none), and a container
  orchestrator (OpenSVC, Kubernetes) turns the default into `docker`
  (`Configurator.GetActiveDBDeployMethod`). The method *selection* rule is code, not data, and
  stays in the configurator.
- No package names or service name: the former file had none, and nothing reads them yet (the
  scripts name their packages). They get a field when a reader needs them.

Only MariaDB has a block today, with the data of the former file, unchanged (the tests compare
them). Other products' blocks come in their own change.

`DockerRepo.Distribution` is a pointer with `omitempty`: an entry without it marshals as before,
so the API's `serviceRepos` only grows by the MariaDB block.

## Who reads it

`GetSshEnv` exports, for the MariaDB entry whatever the cluster's flavor (as before):

| Variable | From |
|---|---|
| `REPLICATION_MANAGER_DB_REPO_TYPE` | selected OS family `repo_type` |
| `REPLICATION_MANAGER_DB_REPO_BASE_URL` | selected OS family `repo_base_url` (when not empty) |
| `REPLICATION_MANAGER_DB_REPO_KEY_URL` | selected OS family `repo_key_url` (when not empty) |
| `REPLICATION_MANAGER_DB_DEPLOY_METHOD` | selected deploy method `type` |

`REPLICATION_MANAGER_DB_DOCKER_IMG` (the target version) still comes from `prov-db-docker-img`.

`cluster/srv_get_distribution_test.go` checks the full environment, byte for byte, against the
one the former code produced (recorded on develop before the change), for every tag combination
(none, rpm, package, docker, rpm+docker, rpm+package), every orchestrator (on-premise, OpenSVC,
Kubernetes), with and without a docker image, and from each source below.

## Sources and compatibility

`config.LoadDistribution(pluginDataDir, product)` takes the first source that has the product's
block:

1. `{share-dir}/plugins/data/repos.json`, the catalogue the back office pushes;
2. for MariaDB, `{share-dir}/plugins/data/db_distributions.json`, the former file, which the back
   office keeps pushing for the binaries that read it;
3. the embedded `share/repo/repos.json`.

A source that is absent, does not parse, or has no block for the product is passed over. A
pushed file that does not parse is returned in `skipped` and logged as a warning by the
configurator; the source used is returned too (debug log when it is not the pushed repos.json).
Only names and blocks are decoded, never the tags. (The former loader stopped on a pushed file
that did not parse and exported no repository at all; the back office validates both files with
`jq` before pushing, so this only differs on a broken push, where the next source is now used.)
As before, the first entry with a matching non-empty filter wins, and the entry with the empty
filter is the default.

Step 2 stays: an air-gapped instance, an older back office or a pull repository not yet updated
has a pushed `db_distributions.json` and a `repos.json` without the block, and must keep its
mirror. It can go only if the maintainer decides it, once no back office pushes a
`repos.json` without the block.

Binaries before this change (the 3.1.x and 4.0.x releases) decode `repos.json` with `encoding/json`
into `DockerRepo{Name, Image, Tags}`: the new `distribution` field is unknown to them and
ignored; their GUI tag lists are unchanged. They keep reading `db_distributions.json`, which is
why the back office pushes both files, same content, as long as one of them runs.

| Binary | BO pushes repos.json with block + db_distributions.json | BO pushes the old repos.json + db_distributions.json | nothing pushed |
|---|---|---|---|
| before this change | works: block ignored, db_distributions.json read | works (today) | embedded db_distributions.json |
| this change and after | block of repos.json | db_distributions.json (step 2) | embedded repos.json block |

## Maintenance

- `scripts/updaterepo.sh` (`make repos`) scrapes the tags and carries every `distribution` block
  over from the committed `repos.json`: the blocks are edited by hand in that file. The merge
  keeps any other field of an entry. To check it by hand: strip the blocks
  (`jq '.repos |= map(del(.distribution))'`), run the script's merge on the result against the
  committed file, and `diff` with the committed file: no difference.
- The back office's `generate-docker-repos.sh` adds the same blocks to the `repos.json` it
  pushes; `generate-db-distributions.sh` keeps pushing the former file from the same source.

## Reload

`syncPluginDataFromPull` (server/server_git.go) calls `Configurator.ReloadDBDistribution` after a
pull that changed a plugin data file, as it did for the former file.
