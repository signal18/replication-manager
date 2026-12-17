# The platform's sysops on a new cluster of a Cloud18 instance

## Problem

On a partner's Cloud18 instance the owner is the partner's account (the Cloud18 git user, `sysops dbops`), and the
platform's sysops account holds `extsysops` on every cluster. A cluster created through the API
(`POST /api/clusters/actions/add/<name>`, then the self-service create sequence) got the local `admin` and the owner
only: the platform account did not see it until someone added it with `users/add`.

## Where the account comes from on the existing clusters

Per cluster, never instance-wide:

- the cluster's `cloud18-external-sysops` and `cloud18-external-sysops-status` (set by the admin's cluster setting,
  `setExternalOps`, or by the external-ops quote / accept workflow), and
- the API user, added by `AcceptExternalOps` or `AcceptSubscription` (`server/server_cloud.go`).

The default section's `cloud18-external-sysops` is empty on the partner instances, and `createCluster` drops every
external user a new cluster inherits from the default section anyway, then adds back `admin` and the owner. Nothing
named the platform account for a new cluster.

## Design

- `platformExtSysOps` (`server/server_add.go`): on a Cloud18 instance, the accounts that hold `extsysops`, and not
  `sysops`, on **every** other cluster, never the owner, `admin` or `system`. Observed from the clusters: no email in the
  code, no new setting.
- At least `platformSysOpsMinOthers` (2) other clusters: with one other cluster, "on every other cluster" says nothing,
  and a customer's external sysops sold for that one cluster would follow onto every new cluster.
- One other cluster without the account stops the copy: an external sysops on some clusters only is a per-cluster
  relationship (a sold service), not the platform's.
- The copy reuses the child-cluster inheritance: `Cluster.CopyAPIUser(from, name)` (the loop body of
  `InheritAPIUsers`) adds the account with the roles, grants and credential it has on the first other cluster in the
  cluster order. An SSO-only account stays SSO-only, so its Cloud18 session passes the ACL. `addUser` writes the add
  to the cluster's security log (user, delegator `admin`, grants).
- The cluster's `cloud18-external-sysops` and its status are not set: they drive external-ops invoicing. Only the API
  account is added.

## Call sites

- `StartCluster`, the entry of every cluster started at run time: API and GUI add, sharding add, gRPC add, git
  import (`loadAndStartImportedCluster`), config-repo discovery. Not the instance's start (`initCluster` in the startup
  loop), so existing clusters are never changed.
- `createCluster` again, after it drops the inherited external users: API and GUI add, self-service, create-staging.
  The account added by `StartCluster` is dropped there with the others, so it is added a second time (two lines in the
  security log, as for the owner and `system`).

## Limits

- The first cluster and the second one of an instance get nothing (no inference from fewer than two other clusters):
  the platform account is added there by hand or through the external-ops workflow.
- An account removed by hand from one cluster stops the copy to new clusters.
- An explicit instance-level setting naming the platform's accounts would remove both limits; it is a new setting, not
  added without the maintainer's decision.
