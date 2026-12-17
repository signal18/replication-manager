# Instance accounts: one declaration, every cluster

## Model

- `api-credentials` (scope server, a server secret): the instance's accounts. Every cluster loads them
  (`LoadAPIUsers`, cluster/cluster_acl.go), a cluster created later included.
- `api-credentials-acl-allow` / `-acl-discard` (scope server): their grants and roles. The main ACL wins
  over a cluster's own (strict override of the grants, roles added).
- `api-credentials-external` and its `-acl-*-external` lists: the dynamic per-cluster accounts (users/add,
  the self-service sponsor, the external-ops workflow), in each cluster's own configuration.

Immutable when set in the configuration file under /etc, the command line or the environment (T16);
otherwise the local admin changes them live in Global settings, HTTP & API.

## ACL entry forms

| Entry | Applies to | Roles |
|---|---|---|
| `user:grants` | every cluster | none (visitor unless a cluster's own ACL gives one) |
| `user:grants:clusters:roles` | the listed clusters | the roles |
| `user:grants::roles` | every cluster, a new one included | the roles |

The third form is read only when every word after `::` is a role name repman knows (`isRoleList`):
a list of cluster names there keeps its old meaning and is never read as roles. A cluster named like a
role (`sysops`) reads `u:grants::sysops` as its own name, every other cluster as the role: do not name a
cluster after a role. The global settings refuse a word that is no role in that form (a typo would
otherwise drop the whole entry), and any discard entry for `admin`.

## Cluster creation

`createCluster` (server/api.go) drops the external accounts a new cluster inherits from the default
section (`dropInheritedExternalUsers`), then adds back the local admin, the Cloud18 git user and
`system`. It never touches `api-credentials` and its ACL: an account declared there, with its roles
and grants, is on the new cluster exactly as on the clusters loaded at start.

Example, a partner instance where the platform's account is extsysops on every cluster:

    api-credentials = "admin:<password>,platform@example.com:"
    api-credentials-acl-allow = "admin:cluster db proxy prov global grant show sale extrole terminal app token alert,platform@example.com:cluster db proxy prov show::extsysops"

`platform@example.com:` has no password: it signs in through Cloud18 only.

## Global settings

- `api-credentials`: the GUI shows the account names only (`apiCredentialsUsers`, in the monitor
  payload for the local admin's session; the value itself stays masked). The edited list is sent base64
  encoded; `config.MergeAPIUserList` keeps the stored password of `name`, adds `name:` without a
  password, sets `name:password`; an account left out is removed; `admin` always stays. The change goes
  through the server secrets path: the instance's credential chain, the server secret file, every cluster
  reloads its users.
- `api-credentials-acl-allow` / `-discard`: checked (`validInstanceACL`: entries `user:grants...`,
  `admin` keeps an entry with a `global` grant), written to the instance and to every cluster, which
  reloads its users.
