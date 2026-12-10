# The declared HTTP proxy of the database containers (prov-db-http-proxy)

## Why

An infrastructure whose containers have IPv6 addresses only (no NAT64, no DNS64) cannot reach an
IPv4-only service. Its operator runs an HTTP proxy (Squid) on an IPv6 address of each node, and a
service reaches IPv4 only if its OpenSVC definition declares that proxy. replication-manager's own
service declares it by hand; the database services get it from replication-manager, so that the
MariaDB S3 engine (and ColumnStore's or DuckDB's storage) can use an IPv4-only S3 storage: a
partner's, or the Cloud18 storage.

## The settings

- `prov-db-http-proxy` (`Conf.ProvDBHttpProxy`): one proxy URL for every node
  (`http://[2001:db8::1]:3128`), or `node=URL` pairs separated by commas, one per orchestrator node:
  each database service is pinned to its node (`GetDatabaseAgent`) and uses that node's proxy; a
  node not listed gets none. Empty: no proxy (the off switch, T14). Set it in the instance's
  `[Default]` section to apply it to every cluster of the infrastructure, or per cluster.
- `prov-db-no-proxy` (`Conf.ProvDBNoProxy`): names, domains and ranges added to the exclusions.
  `localhost,127.0.0.1,::1,.svc.{clustername}` (the orchestrator's service names, resolved by
  OpenSVC) are always excluded.

Both go through `/api/clusters/{c}/settings/actions/set/{name}/{value}` (rule `/settings`), the
setters refuse a value that does not parse or would break the environment line (a space, a quote,
a brace). GUI: Configs, DB configuration, rows "Database HTTP Proxy" and "Database No Proxy".

## What is written

`ServerMonitor.OpenSVCGetDBContainerEnvironment` appends to `container#db`'s `environment`:
`http_proxy`, `https_proxy`, `HTTP_PROXY`, `HTTPS_PROXY` (libcurl reads the lower case names) and
`no_proxy` / `NO_PROXY`. Only the database container: the jobs and sensor containers keep theirs.
It reaches a running service with `update-opensvc-template` on the server, then a restart.

## What goes through the proxy

Only what the database fetches over HTTP(S) with a library that reads these variables. MariaDB's
S3 engine uses libmarias3, which drives libcurl without setting any proxy option, so libcurl takes
the proxy from the environment (CONNECT for https). Replication, CDC and monitoring speak the MySQL
protocol: no proxy variable applies to them.
