# Remote on-premise site through an embedded WireGuard tunnel (design)

Status: design note, 2026-12-18. No implementation code exists. The decisions the maintainer
took on 2026-12-18 are recorded in section 1. Every new configuration key is listed in
section 4.1 and needs his approval before any code is written. The questions only he can
answer are in section 11.

Measured on `origin/develop` at `648e24793`.

This note answers the open point "the network path to a remote orchestrator (VPN)" of
`ORCHESTRATOR_INTERFACE.md` (section 14.4, on the GUI branch for the orchestrator blocks),
and picks its option 2: repman manages the tunnel. It builds on the named orchestrator
blocks (`ORCHESTRATOR_INTERFACE.md` sections 3 and 14.1), the on-premise SSH backend
(`ONPREMISE_SSH_SETTINGS.md`, `ONPREMISE_NODES_SSH.md`), the false-positive checks
(`FALSE_POSITIVE_HEARTBEAT.md`) and arbitration (`HEARTBEAT_AND_ARBITRATION.md`).

---

## 1. The case and the decisions already taken

A client runs replication-manager in our infrastructure, or in its own head office, and
wants it to manage databases on a **remote on-premise site**: a branch office, a second
datacenter, or a site behind NAT with no inbound access. Today repman assumes every host is
routable from the monitor. When it is not, the operator builds a VPN outside repman, or uses
the legacy SSH bastion (`monitoring-tunnel-host`, section 2.3), which covers SQL only.

Decisions of 2026-12-18:

1. **A remote site is an orchestrator instance.** Each orchestrator type keeps one entry
   named after its type (`onpremise`, `opensvc`, `proxmox`, `openstack`). The admin may add
   extra instances, one per remote site, such as `[orchestrator.onpremise-bis]`. **Each
   extra instance carries its own tunnel.**
2. **The tunnel is WireGuard, embedded and pure Go:** `golang.zx2c4.com/wireguard` with its
   userspace network stack (gVisor netstack, `tun/netstack`). There is no kernel module and
   no root, and repman stays `CGO_ENABLED=0`. Section 3.1 checks these claims.
3. **Both directions work:** repman dials the site, or the site dials repman (section 3.3).
4. **SSH, SQL and the proxies' admin connections** of the clusters on that orchestrator all
   go through its tunnel. Otherwise the site cannot be monitored.
5. **The feature is commercial (enterprise) by default**, like every new interface
   implementation. Section 3.4 splits it between the public core and the plugin repository.
   The monitoring path never depends on a plugin crash (F2).

## 2. What exists today

### 2.1 How repman dials a host

Every dial goes to the OS network stack, through one of three drivers or a plain
`net.Dial`. No single function owns the dial. The table lists every dial point toward a
monitored host. Rewiring these is the T2 work of section 3.2.

| Path | Where | How it dials |
|---|---|---|
| Monitor SQL DSN (MySQL, MariaDB) | `cluster/srv_set.go:316` `SetDSN` | `tcp(host:port)` in the DSN, so go-sql-driver dials |
| Monitor SQL DSN (PostgreSQL) | `cluster/srv_set.go:316` `SetDSN` (`pgdsn`) | `host= port=` in the DSN, so lib/pq dials |
| Monitor connect, all engines | `cluster/srv_get.go:1228` `connectBounded` | `sqlx.ConnectContext(driver, dsn)` |
| Other SQL opens on a server | `cluster/srv_set.go:212`, `cluster/prov_localhost_db.go:217,339` | `sqlx.Open("mysql", DSN)` |
| Agent check type | `cluster/srv.go:916` | `http.Client.Get("http://host:10001/check/")` |
| On-premise SSH, provisioning and jobs | `cluster/prov_onpremise_db.go:57` `onPremiseDial` (line 62) | `sshcli.Dial` (helloyi, which calls `ssh.Dial`) |
| On-premise SSH, monitor | `cluster/prov_onpremise_db.go:144` `OnPremiseSSHRun` (line 150) | `net.DialTimeout` + `ssh.NewClientConn` |
| Web terminal SSH | `utils/tty/tty.go:714` | `ssh.Dial` |
| Legacy SSH bastion | `cluster/tunnel.go:117,124` | `ssh.Dial`, then `conn.Dial` |
| ProxySQL admin | `router/proxysql/proxysql.go:121` | `sqlx.Connect` on `mysql.Config.FormatDSN()` |
| Proxy SQL (write route, ProxySQL backends) | `cluster/prx_get.go:59,68,116,125` | `sqlx.Open("mysql", dsn)` |
| PostgreSQL proxy | `cluster/prx_postgres.go:53` | `sqlx.Open("postgres", dsn)` |
| Shard proxy, MyProxy | `cluster/prx_mariadbshardproxy.go:824`, `cluster/prx_myproxy.go:66` | `sqlx.Open` / `sql.Open` |
| Sphinx / Manticore | `router/sphinx/sphinx.go:37` | `sqlx.Connect` |
| HAProxy runtime API | `router/haproxy/runtime_api.go:27` | `net.DialTimeout("tcp")` |
| MaxScale maxadmin | `router/maxscale/maxscale.go:273` | `net.DialTimeout("tcp")` |
| MaxScale REST | `router/maxscale/maxscale.go:121,152,196,477,498` | `http.Client{}` (default transport) |
| False-positive external probe | `cluster/cluster_chk.go:493` `isExternalOk` | `http.Client.Get(master.Host)` |
| Rolling host wait | `cluster/cluster_roll_host.go:37` | `net.DialTimeout` |
| SST / reseed send to a host's receiver | `cluster/cluster_sst.go:698,737,763,994` | `net.Dial`, `tls.Dial` |
| Volume snapshot port check | `cluster/srv_volume_snapshot.go:917` | `net.DialTimeout` |
| Apps at the site | `cluster/app_chk.go:583`, `cluster/app_chk_ping.go:177`, `cluster/monitor_app_memcached.go:57`, `cluster/monitor_app_redis.go:66`, `cluster/monitor_app.go:93` | `net.Dialer.DialContext`, `http.Client` |
| OpenSVC agents and collector | `opensvc/clusterapi.go:40` `GetHttpClient`, `opensvc/collectorapi.go` (18 clients, one per call, from line 483) | `http.Client{Transport: tr}` |
| CDC targets | `plugins/replication/cdc/apply.go:418,452,477` | `sqlx.Open` **in a replication plugin process** |

Some connections run **outside the repman process**, so an in-process dialer cannot reach
them:

- **The client binaries repman runs locally**: `mariadb-dump`/`mysqldump`, `mydumper`/`myloader`,
  `mariadb-binlog`/`mysqlbinlog`, `mysql`, `sysbench`. Their paths are resolved in
  `cluster/cluster_get.go:220-352`, and their `--host`/`--port` arguments are built by the
  backup, binlog and test code.
- **The plugin executables**: the replication plugins (CDC), the archive plugins, and the
  orchestrator executables (`orchestrator-proxmox`, `orchestrator-openstack`,
  `ORCHESTRATOR_INTERFACE.md` 14.2), which call the site's hypervisor API.

### 2.2 How the site calls repman back

The hosts at the site also open connections **to** repman:

- the backup and reseed streams to the receivers (`cluster/cluster_sst.go:151,191,219,275,329`,
  `scheduler-db-servers-receiver-ports`);
- the dbjobs and init scripts that call the API (`monitoring-address`, `api-port`,
  `http-port`; for example `cluster/app_get.go:639`, `cluster/prov_k8s_db.go:511`);
- the cpimport and aria-pack tasks, which receive `monitoring-address` as the address to call
  (`cluster/cluster_replplugin_cpimport.go:143`, `cluster/cluster_replplugin_pack.go:55`).

`cluster.Conf.MonitorAddress` is read in 45 places in `cluster/`. Through a tunnel, the address
the site must call is this instance's address **inside the tunnel**, not `monitoring-address`.

### 2.3 The legacy SSH bastion (T2), retired

**Retired on 2026-12-18 (decision below).** The forward, its DSN rewrite and the proxy tunnel
fields (`Proxy.Tunnel`, `TunnelPort`, `TunnelWritePort`, never set by any code) are removed:
`cluster/tunnel.go` is gone, `SetDSN` and the proxy connections always dial the server or proxy
address, `Release` has no listener to close, and `db-servers-monitor-extra-port` applies whatever
`monitoring-tunnel-host` says. The three keys stay in `config.Config` so that an old file still
loads (T16), with no flag, no GUI field and no Swagger entry; the credential stays a masked secret
(F10). While the default section or a cluster sets one of them, the instance shows **GWARN036**
(instance level, config domain `ErrFrom: CONF`, WARNING), produced every tick by
`ProduceRetiredSettingStates` (`server/server_state.go`) and naming where the keys are set. No SQL,
arbitration, peer, proxy or provisioning path used the tunnel: only `SetDSN` read its port.
`TestRetiredTunnelCodeGone` keeps the removed code and any `log.Fatal`/`os.Exit` out of the
monitor and proxy connection files.

What it was, for the record:

`monitoring-tunnel-host`, `monitoring-tunnel-credential` and `monitoring-tunnel-key-path`
(`config/config.go:89-91`) start one SSH port-forward per server (`cluster/tunnel.go`,
started at `cluster/srv.go:556`) and rewrite the DSN to `127.0.0.1:<port>`
(`cluster/srv_set.go:334`). Their flags are commented out (`server/server.go:531`). The
forward calls `log.Fatalln` on any SSH error, which kills the monitor and breaks F2. It covers
SQL only: no on-premise SSH, no proxies.

This design does not add a second tunnel mechanism beside it. The network path of section 3.2
is the single seam, and the bastion becomes a second implementation of it, or is retired
(question Q8). Either way, its `log.Fatalln` calls go.

## 3. Architecture

### 3.1 The library: are the claims true?

Checked on 2026-12-18 against `github.com/WireGuard/wireguard-go` master (last commit
2026-10-24):

| Claim | Holds? | Detail |
|---|---|---|
| Pure Go, no cgo | **Yes** | `tun/netstack/tun.go` has no build tag and no `import "C"`. gVisor's `pkg/tcpip` is pure Go. The `conn` package uses `golang.org/x/sys`, not cgo. A `CGO_ENABLED=0` build works; this is how wireguard-go and Tailscale's userspace mode are built. |
| No kernel module | **Yes** | `netstack.CreateNetTUN(localAddresses, dnsServers, mtu)` returns a `tun.Device` backed by a gVisor stack in memory. No `/dev/net/tun` and no WireGuard kernel module. |
| No root | **Yes, with one limit** | The process only binds an ordinary UDP socket. No `CAP_NET_ADMIN`, no route or interface changes. The limit: a listen port below 1024 would need the bind before repman drops root. The design refuses ports below 1024 (section 4.1). |
| Usable API | **Yes** | `*netstack.Net` gives `DialContext`, `DialContextTCPAddrPort`, `ListenTCP`, `ListenUDP` and `LookupContextHost` (DNS through the tunnel). `device.NewDevice(tun, conn.NewDefaultBind(), logger)` plus `IpcSet` (the UAPI text format) configures the keys and peers. `IpcGet` reads `last_handshake_time_sec`, `rx_bytes` and `tx_bytes` per peer. |
| Versioning | **Caution** | wireguard-go has **no semver releases**: it is pinned by pseudo-version (snapshot). `go.mod` asks for Go 1.23.1 (repman builds with 1.26). It pins `gvisor.dev/gvisor v0.0.0-20250503011706-39ed1f5ac29c`. gVisor must be taken from its `go` branch, never its `master`, and it moves fast. This is a dependency-management argument for keeping the library out of repman's `go.mod` (section 3.4). |
| Throughput | **Caution** | A userspace TCP stack is slower than the kernel. It is plenty for monitoring and SSH. Large backup and reseed streams through the tunnel will be slower than on a LAN. The Docker test of section 9 measures it, and the GUI says so. |

None of the four claims (pure Go, no kernel module, no root, no cgo) is false. The caveats are
versioning and throughput.

### 3.2 One network path per orchestrator instance

A **network path** is how this monitor reaches the hosts of one orchestrator instance. The
public core defines it as an interface, with one implementation per kind of path:

```go
// cluster/network_path.go (core, public). The name follows the open point 14.4 of
// ORCHESTRATOR_INTERFACE.md ("network path"), T19.
type NetworkPath interface {
    Name() string                                   // the orchestrator instance
    DialContext(ctx context.Context, network, addr string) (net.Conn, error)
    Forward(ctx context.Context, addr string) (local string, err error) // 127.0.0.1:N for a local binary
    CallbackAddress() string                        // this instance's address as the site sees it
    ProxyURL() *url.URL                             // socks5://user:pass@127.0.0.1:N for an executable, nil if direct
    Status() NetworkPathStatus                      // up, last handshake, peer endpoint, bytes
}
```

- **`directPath`** is today's behaviour: a `net.Dialer` with `db-servers-connect-timeout`.
  `Forward` returns the address unchanged, `CallbackAddress` returns `monitoring-address`, and
  `ProxyURL` is nil. Every cluster with no tunnel uses it, so nothing changes for existing
  installs.
- **`tunnelPath`** forwards every call to the tunnel process of section 3.4.

**Resolution.** `cluster.networkPath(server)` returns the path of
`cluster.orchestrator(server)`, the per-server resolver of `ORCHESTRATOR_INTERFACE.md` 3.3.
A cluster that spans two sites gets the right path per server. The registry is built with the
orchestrator list (`newOrchestratorList()`). A path belongs to the repman instance, not to a
cluster: every cluster on `onpremise-bis` shares one tunnel.

**The dial points of section 2.1, rewired once each:**

- **go-sql-driver (MySQL, MariaDB, ProxySQL, Sphinx).**
  `mysql.RegisterDialContext("rmpath-<name>", path.DialContext)` registers one network per
  path, and `SetDSN` writes `rmpath-<name>(host:port)` in place of `tcp(host:port)`. Every
  `sqlx.Open`/`Connect` on that DSN is then covered without touching the call sites.
  ProxySQL's `mysql.Config.Net` gets the same name. Registration is process-wide and cannot
  be undone, but it is keyed by the instance name and bounded by the number of instances. A
  path that is removed is replaced by a dial function that fails immediately.
- **lib/pq (PostgreSQL).** lib/pq has no network registry. `connectBounded`
  (`cluster/srv_get.go:1228`) becomes the only place a PostgreSQL pool is opened:
  `pq.NewConnector(dsn)`, then `connector.Dialer(pathDialer)`, then `sql.OpenDB`, then
  `sqlx.NewDb`. The three other `sqlx.Open("postgres")` sites (`prx_postgres.go:53` and the
  commented one) call it.
- **SSH.** `onPremiseDial` and `OnPremiseSSHRun` already share `onPremiseSSHClientConfig`.
  Both dial through `cluster.networkPath(host).DialContext`, then `ssh.NewClientConn`, which is
  already the shape of `OnPremiseSSHRun`. `onPremiseDial` stops using `sshcli.Dial`. One catch:
  `helloyi/go-sshclient` has no constructor that takes an existing `*ssh.Client` (its field is
  unexported), and its `Client` reaches about 15 call sites (`srv_job_ssh_cli.go` among them).
  Those callers move to a small repman wrapper around `*ssh.Client` that offers the helpers they
  use (run a command, run a script). That leaves one SSH client type (T2) and drops the
  dependency. `utils/tty/tty.go:714` receives the dialer from its caller.
- **Raw TCP and HTTP** (HAProxy runtime, maxadmin, MaxScale REST, the agent check, the
  external probe, SST send, the rolling wait, apps, OpenSVC). Each takes a `DialContext`
  instead of calling `net.Dial`. HTTP clients get
  `&http.Transport{DialContext: path.DialContext, ...}` from one helper,
  `cluster.httpClientFor(path, timeout)`. This also folds the 18 per-call clients of
  `opensvc/collectorapi.go` into one. The router packages (`router/*`) receive a `Dial` field
  in their struct, set by the `cluster` proxy code, so they never import `cluster`.
- **Local binaries** (dump, binlog, client, sysbench). Their `--host --port` arguments come
  from `path.Forward(host:port)`, which returns `127.0.0.1:N`. The forward is opened on demand,
  bounded (section 6), and closed when idle. With `directPath` the arguments do not change.
- **Plugin executables** (CDC, archive, orchestrator executables). They receive
  `ALL_PROXY=<path.ProxyURL()>` in their environment. Go's `net/http` honours a `socks5://`
  proxy for HTTPS APIs (Proxmox, OpenStack). A replication plugin's SQL target uses `Forward`,
  passed in its configuration as the target address.
- **Callbacks.** One getter, `cluster.callbackAddress(server)`, replaces the reads of
  `Conf.MonitorAddress` that are given **to a host** (job tasks, scripts, templates, SST
  receivers, API addresses in app variables). It returns `path.CallbackAddress()`. Reads that
  are not given to a host (mail titles, alert cards) keep `monitoring-address`.

**No fallback.** When a path is a tunnel, its dials never fall back to the OS network. A dial
through a tunnel that is down fails immediately with `ErrNetworkPathDown`, which names the
orchestrator. Falling back would reach whatever the OS routes at that address, which may be
another client's host with the same private range (section 7.3).

### 3.3 Both directions

WireGuard has no client and no server: two peers each know the other's public key. Either
peer starts the handshake when it has an endpoint for the other. "Who dials" only decides
**which side needs an endpoint** and **which side must be reachable over UDP**.

| Mode | repman side (per tunnel) | Site side | Who must be reachable over UDP |
|---|---|---|---|
| **repman dials the site** (the site has a public UDP port, or a port forwarded on its firewall) | `prov-orchestrator-tunnel-peer-endpoint = "site.example:51820"`; `prov-orchestrator-tunnel-keepalive-interval = 25`, because repman sits behind our NAT and the site must be able to send back to it | `ListenPort = 51820`; no `Endpoint` for repman's peer | the site |
| **The site dials repman** (behind NAT, no inbound) | `prov-orchestrator-tunnel-peer-endpoint` empty; `prov-orchestrator-tunnel-listen-port = 51821`; repman learns the site's endpoint from the first authenticated handshake (WireGuard roaming) | `Endpoint = <repman public address>:51821`; `PersistentKeepalive = 25` keeps the site's NAT mapping open, so repman can always send toward it | repman |
| **Both** (either may restart first) | endpoint and listen port both set | `ListenPort` and `Endpoint` both set | both |

**Keepalive.** A side behind NAT must send a keepalive more often than the NAT drops UDP state
(typically 30 s; 25 s is WireGuard's usual value). Without traffic from the side behind NAT,
the other side cannot reach it once the mapping expires. The monitor's own traffic (a ping
every `monitoring-ticker`) usually keeps the tunnel warm, but the keepalive is what guarantees
it.

**Exposing repman's UDP port in a container behind our gateways.** Our gateways (the HAProxy
in front of repman) proxy HTTP and TCP, not UDP: community HAProxy has no UDP proxying. A site
that dials repman therefore needs a UDP port published **outside the gateway**:

- **Docker / OpenSVC container:** publish the port on the host (`-p 51821:51821/udp`, or the
  `ports` / `netns` of the OpenSVC container resource). Each inbound tunnel needs its own
  port (one device per tunnel, section 3.4). The operator publishes a small range, for example
  `51820-51829/udp`, and assigns ports from it.
- **The node's public address:** the published UDP port is reached on the node's own public
  address or a floating IP, not on the HTTP gateway's virtual host. When repman moves to
  another node (OpenSVC failover), the site follows only if the address follows: use a
  floating IP, or a DNS name with a short TTL that the site's `Endpoint` names. WireGuard
  re-resolves the endpoint only when its configuration is reloaded, so the site needs a reload
  hook or a floating IP (question Q4).
- **Active / DR pair:** each repman instance is a separate WireGuard peer with its own key and
  its own published port (section 4.2). The site lists both.

Which hosts, addresses and ports exist on our side is answered by the infrastructure
reference (`INFRASTRUCTURE.md`, private, law T22). This note does not copy any of it.

The "repman dials" mode needs nothing published on our side. It is the mode to recommend
whenever the site can open one UDP port.

### 3.4 Core or plugin: where the tunnel lives

The tunnel runs in **a separate signed executable**, one process per tunnel, of a new plugin
family `tunnel-` (wire 1). It is delivered and verified like the `orchestrator-` executables
(`plugins/signature/pluginsig.go:219` `FamilyOf`, licence of the instance). The name is
`tunnel-wireguard`.

| | Public core (this repository) | Private plugin repository (`source/tunnel-wireguard`) |
|---|---|---|
| Code | `NetworkPath` interface, `directPath`, `tunnelPath` (the client of the wire), the rewired dial points of 3.2, the supervision of the process, the states, the API, the GUI, the client config generator, key generation and storage, the regtest | the WireGuard device, the gVisor netstack, the SOCKS5 server, the forwards, the inbound listeners |
| Dependencies | none new (`golang.org/x/net/proxy` is already in the module graph through `x/net`) | `golang.zx2c4.com/wireguard`, `gvisor.dev/gvisor` |
| Licence | free | commercial, signed, needs a licence of the instance |

**Why a process rather than core code, beyond the licence rule:**

1. **F2.** A bug in the netstack (a panic, a leak, a runaway goroutine) kills one tunnel
   process. It does not kill the monitor, and it does not affect another site. In-process, a
   gVisor panic would take down the whole monitor and every client's monitoring with it.
2. **F3/F4.** The netstack's memory (TCP buffers per connection) lives in the plugin's heap,
   which can be bounded by a cgroup or by `GOMEMLIMIT` in its environment. It does not count
   against the monitor.
3. **Dependencies.** gVisor's pinning (section 3.1) stays out of repman's `go.mod`.
4. **CGO_ENABLED=0** rules out Go's `plugin` package, so an in-process plugin is not possible
   anyway. Every enterprise plugin is already an executable.

**The wire between repman and the tunnel process.** It runs over a Unix socket in the plugin
run directory, mode 0600, owned by repman's user:

- **Control channel** (JSON lines, wire 1): `configure` (the UAPI text, which carries
  repman's private key: section 7.1 explains why this is not a leak), `status` (per peer:
  handshake time, endpoint, bytes), `forward host:port` (returns `127.0.0.1:N`), `close-forward`
  and `shutdown`.
- **Data:** a SOCKS5 server (RFC 1928, CONNECT only), listening on a second Unix socket for
  repman and on `127.0.0.1:N` with a random user and password per start (RFC 1929) for the
  plugin executables. `tunnelPath.DialContext` is `proxy.SOCKS5("unix", sock, ...)` from
  `golang.org/x/net/proxy`.
- **Inbound:** the process listens on its netstack address, inside the tunnel only, for the
  callback ports of section 2.2 (`api-port`, `http-port`, `scheduler-db-servers-receiver-ports`
  and the SST sender port), and splices each connection to `127.0.0.1:<same port>`. No other
  port is open inside the tunnel.

**F2 when the process is gone.** If the tunnel process is not running (crashed, missing, or no
licence), `tunnelPath.DialContext` fails within a millisecond: the Unix socket refuses. It
never hangs. The cluster's servers are then unreachable, exactly as with a tunnel that is down
(section 8), and every other cluster and site is untouched. The supervisor restarts the
process with a capped backoff (1 s, doubling, at most 60 s), and the restarts are a tracked
state (section 5). The tick never waits on the process: `Status` reads the last report the
supervisor polled, not a live call.

**Without a licence** the block keeps its configuration, the process is not started, a config
ERROR state says so, and the clusters behind it are unreachable. The direct path is never used
as a fallback (3.2). A free install that never configured a tunnel runs `directPath` for every
cluster, as today.

## 4. Configuration

### 4.1 The new keys (each needs the maintainer's OK)

The tunnel is not specific to `onpremise`: an `opensvc-bis` or `proxmox-dc2` behind a VPN needs
it too. The keys take the existing family prefix of orchestrator settings, `prov-orchestrator-`
(siblings: `prov-orchestrator`, `prov-orchestrator-cluster`, `prov-orchestrator-script`,
`prov-orchestrator-script-timeout`, `prov-orchestrator-enable`). Like the OpenStack settings
(`ORCHESTRATOR_INTERFACE.md` 14.1), they **exist in a block only**, never in the flat
per-cluster form: a tunnel is an instance's, shared by every cluster on the block.

Each key is a `config.OrchestratorConfig` field with its `config.Config` twin
(`TestOrchestratorConfigTwins`), the three tags in the mechanical transform of T19, and
`scope:"server"`.

| Key | Type, default | Meaning | Sibling it follows |
|---|---|---|---|
| `prov-orchestrator-tunnel` | bool, `false` | The off-switch (T14). Off: the block's clusters use the direct path, and the process is not started. | `onpremise-ssh` (bool enabling a path) |
| `prov-orchestrator-tunnel-addresses` | string, empty | This monitor's address inside the tunnel, one per repman instance of the pair, comma separated: `10.18.7.1,10.18.7.2`. Instance *n* takes entry *n* (Q2). It is the `CallbackAddress`. | `db-servers-hosts` (comma list) |
| `prov-orchestrator-tunnel-allowed-ips` | string, empty, **required** | The site's networks reachable through the tunnel, CIDR, comma separated: `192.168.10.0/24,192.168.11.5/32`. This is the whitelist (7.2). | `*-hosts` comma lists; WireGuard's own name `AllowedIPs` |
| `prov-orchestrator-tunnel-peer-public-key` | string, empty, **required** | The site's WireGuard public key (base64). Public, not a secret. | `opensvc-p12-certificate` (a credential reference) |
| `prov-orchestrator-tunnel-peer-endpoint` | string, empty | `host:port` of the site. Empty means the site dials repman. | `opensvc-host` (`host:port`) |
| `prov-orchestrator-tunnel-listen-port` | int, `0` | The UDP port repman listens on for this tunnel. `0` means a random source port (dial-only mode). Values 1-1023 are refused (section 3.1). | `onpremise-ssh-port`, `api-port` |
| `prov-orchestrator-tunnel-keepalive-interval` | int (seconds), `25` | WireGuard `PersistentKeepalive`. `0` turns it off. | T19: a cadence is an `Interval` |
| `prov-orchestrator-tunnel-dns` | string, empty | A DNS server **inside** the tunnel used to resolve the site's host names. Empty means host names must be IP literals, or names that resolve (OS resolver) inside `allowed-ips`. | `prov-net-cni-cluster` style |
| `prov-orchestrator-tunnel-private-key` | string (path), empty | The path of this instance's private key file. Empty means `<monitoring-datadir>/tunnel/<block>.key`, generated at the first start (4.2). | `onpremise-ssh-private-key` (a key **path**) |

Nine keys. The MTU stays fixed at 1420 (WireGuard's default) and the "down" threshold is
WireGuard's own reject-after time (180 s), so neither gets a key. Both appear in Q9 in case the
maintainer wants one.

Example:

```toml
[orchestrator.onpremise-bis]
type = "onpremise"
onpremise-ssh = true
onpremise-ssh-port = 22
onpremise-ssh-credential = "root:"
prov-orchestrator-tunnel = true
prov-orchestrator-tunnel-addresses = "10.18.7.1,10.18.7.2"
prov-orchestrator-tunnel-allowed-ips = "192.168.10.0/24"
prov-orchestrator-tunnel-peer-public-key = "q0V3...site...="
prov-orchestrator-tunnel-peer-endpoint = ""        # the site dials us
prov-orchestrator-tunnel-listen-port = 51821
prov-orchestrator-tunnel-keepalive-interval = 25

[branch-db]
prov-orchestrator = "onpremise-bis"
db-servers-hosts = "192.168.10.11:3306,192.168.10.12:3306"
```

**Load checks** (the WARN0327 / ERR00148 family of `ORCHESTRATOR_INTERFACE.md` 3.4, never a
`log.Fatalln`):

- an unparsable CIDR or key;
- a listen port in 1-1023;
- an address of `prov-orchestrator-tunnel-addresses` that falls inside `allowed-ips` (it would
  shadow a site host);
- **a host of a cluster on the block** (`db-servers-hosts`, proxy hosts, app hosts) that is an
  IP literal outside `allowed-ips`.

Each failure opens a config ERROR at cluster level naming the host and the block. That host is
then never dialed: refused, not routed elsewhere.

### 4.2 Keys: one identity per repman instance, the private key never leaves it

WireGuard routes by key: on the site, each peer owns its `AllowedIPs`. If the active and the DR
repman shared one key, the site would see one peer whose endpoint jumps between two hosts, and
the two would fight over the tunnel. **Each repman instance therefore has its own key pair and
its own tunnel address**, and the site lists both as peers. This matches the rule that active
and standby monitor symmetrically: both need the path.

- **Generation.** At the first start of a tunnel, repman (core, `crypto/ecdh` X25519, no
  plugin needed) writes `<monitoring-datadir>/tunnel/<block>.key`, mode 0600, owned by repman's
  user. Only the public key is ever displayed.
- **Never in git (F9).** The key file is outside the config repository and outside the staged
  list of `PushConfigToGit` (T25). The configuration and the event log carry public keys only.
  No secret of the tunnel reaches git, encrypted or not. That is stronger than F9 requires.
- **Never in a log (F10).** The UAPI text passed to the process on the control socket carries
  the private key. It is never logged, and the process masks it in its own debug output. The
  API returns public keys only.
- **The site's private key never reaches repman.** The site generates its own (`wg genkey`) and
  pastes only its public key into the block.
- **An operator-supplied key** (`prov-orchestrator-tunnel-private-key` set to a path) is read
  from that path and treated the same way.

### 4.3 What the client runs on its side

Stock WireGuard (`wg-quick`, or any WireGuard appliance or router) on one gateway of the site
that reaches the database network. The GUI generates the file with the public keys and
addresses filled in, plus a `<SITE_PRIVATE_KEY>` placeholder (section 10):

```ini
# /etc/wireguard/repman.conf, on the site's gateway
# generated by replication-manager for orchestrator onpremise-bis
[Interface]
PrivateKey = <SITE_PRIVATE_KEY>          # wg genkey on this host; paste `wg pubkey` into repman
ListenPort = 51820                       # only when repman dials the site
# route repman's tunnel addresses to the database network and back
PostUp   = sysctl -w net.ipv4.ip_forward=1
PostUp   = iptables -A FORWARD -i %i -d 192.168.10.0/24 -j ACCEPT
PostUp   = iptables -A FORWARD -o %i -s 192.168.10.0/24 -j ACCEPT
PostDown = iptables -D FORWARD -i %i -d 192.168.10.0/24 -j ACCEPT
PostDown = iptables -D FORWARD -o %i -s 192.168.10.0/24 -j ACCEPT

[Peer]                                   # replication-manager instance 1
PublicKey = <repman instance 1 public key>
AllowedIPs = 10.18.7.1/32
Endpoint = repman.example.net:51821      # only when the site dials repman
PersistentKeepalive = 25

[Peer]                                   # replication-manager instance 2 (DR)
PublicKey = <repman instance 2 public key>
AllowedIPs = 10.18.7.2/32
Endpoint = repman-dr.example.net:51821
PersistentKeepalive = 25
```

**Routing at the site: two choices, with a real difference.**

- **Routed (recommended).** The database hosts (or their default router) route
  `10.18.7.0/29` via the gateway. The hosts then see repman's tunnel address. The monitoring
  user's host grant must allow it (`'repman'@'10.18.7.%'`, or the existing `%`). Callbacks
  (backup streams, API calls from jobs) work, because the hosts can reach `10.18.7.1`.
- **Masqueraded** (add
  `PostUp = iptables -t nat -A POSTROUTING -s 10.18.7.0/29 -o eth0 -j MASQUERADE`). No route
  is needed on the hosts, which see the gateway's address. Monitoring, SSH and proxies work.
  **Callbacks do not** (a host cannot reach `10.18.7.1`), unless the gateway also DNATs a
  local address to it. The GUI must say which features need the routed mode.

## 5. States (T3, T5) and bounds (T18)

The tunnel is the repman instance's, not a cluster's: its own state lives in the **server-level
state machine** (`server/server.go:133`, `repman.StateMachine`), one entry per tunnel. Its
consequence for each cluster lives in that cluster's state machine. State numbers are taken at
implementation from the next free values (today ERR00152 and WARN0392 follow the highest in
`config/error.go`).

| State | Level, domain, severity | Opens when | Closes when |
|---|---|---|---|
| Tunnel down | instance, HA, **ERROR** | no handshake for more than 180 s (WireGuard's `REJECT_AFTER_TIME`: past it, no data passes even if the peer is alive), or the process is not running | a handshake completes |
| Tunnel never up | instance, config, ERROR | configured, but no handshake since the process started more than 180 s ago (wrong key, wrong endpoint, UDP blocked). The text names the mode: "waiting for the site to dial port 51821" or "no answer from site.example:51820" | the first handshake |
| Tunnel process restarting | instance, HA, ERROR | the supervisor restarted the process; the text gives the restart count and the last exit status | the process has stayed up for 10 min |
| Tunnel without licence | instance, config, ERROR | tunnel configured, `tunnel-wireguard` missing or not licensed | the licence or the plugin arrives |
| **Cluster behind a tunnel that is down** | **cluster, HA, ERROR** | a cluster's orchestrator path (or the path of one of its servers) is a tunnel in "Tunnel down" | the tunnel is up |
| Host outside the tunnel's whitelist | cluster, config, ERROR | section 4.1 load check | the host or the whitelist is fixed |
| Tunnel forward limit reached | instance, HA, WARNING | a `Forward` refused at the cap (below) | a forward closes |

The **cluster-level** state is the one that matters in the HA view (T4). It tells the operator
that every server of the cluster shows failed **because this monitor cannot see the site**, not
because the site is down. It is the HA domain because it explains HA states and gates the
failover (section 8). Every other tunnel fact stays out of the cluster's HA view.

The **last handshake age**, the peer's current endpoint and the bytes sent and received are
**measurements, not states**: they change at every tick. They are served in the API and the
GUI (section 10), never as a state line (the same rule as CINF0022 in
`FALSE_POSITIVE_HEARTBEAT.md`).

The alert fires on the transition of "Tunnel down" and of the cluster state (T5). The 180 s
threshold already debounces a lost packet or a rekey, so there is no extra `pstatesN`.

**F2: one site down never stops another.** Each tunnel is its own process, its own netstack,
its own UDP socket. Each cluster dials only its own path. A dial on a down path fails
immediately (3.4). The tick of a cluster on site A never waits on site B. A path that is down
is never retried inside the tick beyond the connect timeout that already bounds each dial.

**Bounds (T18, F3, F4).** These are always on, with no off-switch:

- **Forwards** (`Forward`, for local binaries): at most 64 open per tunnel (a constant; the
  binaries run one per backup slot). An idle forward is closed after 60 s. A refusal at the cap
  opens the WARNING above.
- **SOCKS connections:** at most 1024 per tunnel. Beyond that, the newest is refused. Each
  refusal is counted in the status, and the WARNING opens when refusals keep happening.
- **The process's log output:** read line by line, each line capped at 4 KiB, through the
  existing plugin log path with its rotation.
- **The status history:** none is kept. Only the last report per tunnel is held. Up and down
  transitions are state changes, bounded by the state machine and the event log rotation.
- **The process's memory:** `GOMEMLIMIT` set in its environment (256 MiB by default, a
  constant, Q9), so the netstack cannot grow without bound.

## 6. The F11 audit, and logs

- **Every change of a tunnel is a logged action**, written to the security log
  (`SecurityStateMachine` domain, `security.log`): its creation, a change of its keys, peer or
  whitelist (through the orchestrator API: who, when, which keys changed, public values only),
  a key generation or rotation (the new public key's fingerprint), a client-config download
  (who), and the start and stop of the process.
- **Reproducible by hand:** the API serves the exact `wg`-format configuration of repman's side
  with the private key redacted (`PrivateKey = <redacted: <monitoring-datadir>/tunnel/<block>.key>`)
  and the site's side as in 4.3. An operator can bring the same tunnel up with `wg-quick` on the
  monitor host to check the path outside repman.
- **Dial failures** through a path are logged at DEBUG in the module of the caller, with the
  path's name. The HA log carries only the states of section 5, never a line per failed dial
  (T4).

## 7. Security

### 7.1 Secrets

- repman's private key: a local file, 0600, never in git, never in the API, never in a log
  (4.2). It crosses one boundary: the 0600 Unix control socket to the tunnel process, which
  runs as the same user. That is the same trust as the plugin's own memory.
- The site's private key never leaves the site.
- Optional pre-shared keys (WireGuard `PresharedKey`, a second symmetric secret against a
  future quantum adversary) are not in v1. If added, each one is a secret key of the block,
  `secret:"true"`, encrypted with the local key (F9). See Q7.

### 7.2 The whitelist

- `prov-orchestrator-tunnel-allowed-ips` becomes the peer's `AllowedIPs` on repman's side.
  WireGuard then **drops every packet from the site whose source address is outside it**, and
  sends nothing to an address outside it.
- `tunnelPath.DialContext` checks the destination **after name resolution** and refuses an
  address outside the whitelist before it reaches the tunnel process. The error names the host
  and the block. A host name that resolves elsewhere (a public DNS answer, a wrong
  `/etc/hosts`) is refused, never routed through the OS (the no-fallback rule of 3.2).
- Name resolution: through `prov-orchestrator-tunnel-dns` inside the tunnel when set (the
  netstack's `LookupContextHost`), else the OS resolver, then the whitelist check.

### 7.3 No route leak between sites

- **One netstack per tunnel**, in its own process. Two sites with the same private range
  (`192.168.1.0/24` at two clients, which is common) never conflict, because each path dials in
  its own stack.
- **No forwarding:** gVisor forwarding is off (the netstack's default). A packet from site A
  can reach only the listeners that process opened (the callback ports of 3.4), never site B
  and never the monitor host's own networks. The kernel's routing table is never touched (no
  TUN device, no route).
- **The inbound listeners splice only to `127.0.0.1:<port>`** for the fixed callback ports. A
  site cannot reach repman's peers, its git remote, its arbitrator, or any other address.
- Through the tunnel, the API is reached on the same authenticated listener as from anywhere
  else, so nothing is reachable without credentials. Q6 asks whether the site should reach the
  API at all, or only the receivers.

### 7.4 Key rotation (the credential rotation program)

The private key is a credential like the others, and it rotates without an outage longer than
one probe:

1. **Stage.** `POST .../tunnel/rotate` generates the next key pair beside the current one
   (`<block>.key.next`). A state names the pending public key, the client-config download now
   shows it, and the current key keeps the tunnel up.
2. **Site switch.** The client replaces repman's `PublicKey` in its `[Peer]` and reloads
   (`wg syncconf`). From then on the site rejects the old key.
3. **Promotion.** While a next key exists, the supervisor reads the handshake: when the current
   key has had no handshake for 2 × keepalive (and at least 60 s), it reconfigures the process
   with the next key. On a handshake it promotes it: `.next` becomes the key, and the old key
   is kept as the last previous version only (the versioning of T16's credential exception,
   bounded to one previous key). Without a handshake on the next key either, it returns to the
   current key and retries both in turn every minute. A key that no side accepts never leaves
   the tunnel worse than an operator would.
4. **Audit:** each step is in the security log with the fingerprints (section 6).

The rotation program can drive step 1 like every other credential and report the pending state
until step 3 completes. Rotating the site's key is the client's action: they change
`prov-orchestrator-tunnel-peer-public-key` through the API, which is audited too.

## 8. Failure modes: a tunnel cut looks like a site down

This is the dangerous part. HA code is sensitive: every rule below changes no existing
failover, rejoin or arbitration path without the maintainer's OK and the case matrix being
lab-tested old against new (section 9).

### 8.1 A whole cluster behind one tunnel (the common case)

The tunnel goes down, so every server and proxy of the cluster is unreachable from this
monitor. Today's code, unchanged:

- each server passes `failover-falsepositive-ping-counter` failures and turns failed;
- `CheckFailed` (`cluster/cluster_chk.go:32`) evaluates the chain:
  `isFoundCandidateMaster` (`:372`) finds no reachable replica, opens ERR00032 and returns
  false. **No failover happens.** The site keeps running on its own master, and repman changes
  nothing there: it cannot reach it;
- the proxies at the site are unreachable, so their backends are not changed;
- backups, jobs and reseeds scheduled for these servers fail with their own states.

So the existing chain is already safe in this case. What is wrong is what the operator sees: N
"server failed" states and alerts, read as "the site is down". The cluster state of section 5
("behind a tunnel that is down") sits on top and says the truth: **the site is unobserved, not
observed failed** (F5). Proposal Q3: while that state is open, the per-server failed alerts of
the cluster are held and the one cluster alert is sent. They are still logged and still states
(T4: log everything, present what matters).

**When the tunnel comes back**, the servers return from failed to their previous roles with no
failover in between. The return paths (a failed master coming back unchanged, a replica coming
back) are the ones a repman restart or a network blip already exercises. Section 9 proves them
through the tunnel before release, rather than assuming them.

### 8.2 A cluster that spans two sites (per-server override, `ORCHESTRATOR_INTERFACE.md` 3.3)

The master is on `onpremise-bis` (behind the tunnel). The replicas are on the main site,
reached directly. The tunnel goes down: the master is unreachable, the replicas are reachable,
a candidate exists, and **the chain can fail over**. The only brakes are:

- `isOneSlaveHeartbeatIncreasing` (ERR00028): the replicas still receive from the master over
  the sites' own private path (the infrastructure's site-to-site tunnel, not repman's). This
  cancels the failover, but only where a last receive exists (not MySQL < 5.7, not PostgreSQL)
  and only with `failover-falsepositive-heartbeat` on;
- `isExternalOk`: it probes the master through the same down tunnel (3.2), so it cannot help.

**Proposal (Q1): a new condition in the chain, `NotMasterPathDown`.** While the network path
of the master is a tunnel that is down on this instance, automatic failover is refused, with a
cluster ERROR naming the tunnel. Rationale: F5. A master behind a cut tunnel is not observed
dead. The heartbeat guard is the observation, and it may be off or impossible.

The cost is real: a site that truly burns takes its tunnel down with it, and the guard then
blocks the automatic failover to the other site. The operator fails over manually (switchover
or failover from the GUI, which this condition does not block). The maintainer decides between:

- (a) refuse always (recommended: a double-master on payment data is worse than a manual
  failover);
- (b) refuse unless the replicas' last receive is also old: the site really is gone from the
  replicas' view too, so this extends ERR00028's observation instead of adding a blind rule;
- (c) no new rule, and rely on ERR00028.

### 8.3 Active / DR pair and arbitration

- **Only one instance's tunnel is down.** Monitoring is symmetric: the instance with the tunnel
  up sees the site healthy, the other sees it unobserved. The peers still see each other
  (`/api/heartbeat`), so there is **no split brain** and arbitration is not involved
  (`HEARTBEAT_AND_ARBITRATION.md`). The standby does not fail over under a live active
  (`standbyLeavesFailoverToActive`). An active that has lost its tunnel cannot fail over a
  same-site cluster (8.1), and under (a) or (b) cannot fail over a spanning one (8.2). The GUI
  of each instance shows its own tunnel state.
- **Q5:** should the active hand the site's clusters to the peer that still sees them, or ask
  the peer "do you see this master"? That is a new behaviour across instances, out of v1.
- **Both tunnels down** is the same as 8.1, on both instances.
- **Split brain plus tunnel down.** In split brain, `SetArbitratorReport` sends
  `hosts`/`failed`, and `LostMajority` (`cluster/cluster_topo.go:816`) counts the cluster as
  having lost its majority, because every server looks failed. That is the correct reading for
  this instance (it sees nothing), and the arbitrator's election stays as it is. The arbitrator
  is reached over the Internet, not through the tunnel.

### 8.4 What the GUI shows

- **Cluster list:** the cluster's badge is red with the tunnel's name, "unobserved: tunnel
  onpremise-bis down for 4 min". The servers stay listed with their last known role, marked
  failed as today, under that banner.
- **Setup → Orchestrators:** the tunnel's status (section 10).
- **Never:** "site down". repman cannot know that.

### 8.5 Provisioning through a down tunnel

A provisioning, unprovisioning or job on a block whose tunnel is down is refused before it
starts, with an error naming the tunnel. Nothing is ever half-done (the rule of the open point
14.4).

## 9. Tests (T13)

A regtest in the existing framework (`regtest/`), real engines in Docker, no Go-unit stand-in.

**Topology.**

- Docker network `wan`: repman, plus a "site gateway" container (stock
  `linuxserver/wireguard` or `alpine` + `wireguard-tools`, a WireGuard peer configured from
  the file the GUI generates, section 4.3).
- Docker network `site-a` (internal, `192.168.10.0/24`): MariaDB 11.8 master + 2 replicas, a
  ProxySQL, an SSH-enabled host image for the on-premise backend. The gateway routes into it.
- Docker network `site-b` (internal, **also `192.168.10.0/24`**, the overlap is deliberate):
  MySQL 8.4 master + replica, an HAProxy, behind a second gateway. Section 7.3 is tested by
  construction.
- repman is **not** attached to `site-a` or `site-b`. It can reach them only through its
  tunnels.
- Two blocks: `onpremise-bis` in "repman dials" mode, `onpremise-ter` in "site dials" mode (the
  site-b gateway behind a NAT container that blocks inbound).

**Cases.**

1. Both tunnels come up. Both clusters are discovered and monitored. SQL, the on-premise SSH
   (node commands), ProxySQL and HAProxy admin all work. A logical backup (mysqldump through
   `Forward`) and a reseed (callback to a receiver) complete in the routed mode. In the
   masqueraded mode the reseed fails with a clear state.
2. **Cut site A** (`docker network disconnect wan gw-a`, or `iptables -j DROP` on UDP in the
   gateway): within 180 s, "Tunnel down" and the cluster state open. **No failover** (ERR00032).
   Site B's cluster sees no state change and no added tick time: the test measures tick
   duration before and during the cut. Restore: states close, servers return, no rejoin
   anomaly. This is the case matrix of 8.1, against today's code with the same cut done with
   `directPath` and a dropped route.
3. **Spanning cluster** (8.2): master behind the tunnel, replicas direct, heartbeat check off.
   Cut: old code fails over, new code refuses with the new condition. With the heartbeat check
   on, both refuse (ERR00028). Gated on the maintainer's answer to Q1.
4. **Kill the tunnel process** (`kill -9`): dials fail immediately (no tick stall), the restart
   state opens, the process returns within the backoff, and monitoring resumes. The monitor
   process stays up and site B is untouched (F2).
5. **Whitelist:** a host outside `allowed-ips` is refused at load. A name resolving outside is
   refused at dial. From the site gateway, a connection to an address other than the callback
   ports (repman's peer port, the git remote, site B's addresses) gets no answer.
6. **Rotation** (7.4): stage, switch the gateway's config, promote. The downtime is measured and
   below one keepalive cycle plus 60 s.
7. **Active/DR pair:** two repman containers with their own keys. Cut only the active's UDP:
   no split brain, no failover, the DR keeps seeing the site.
8. **No licence:** the process is not started, the state is shown, and the direct path is
   never used (repman cannot reach the site at all, as designed).
9. **Throughput note:** one reseed of a 10 GiB dataset through the tunnel, timed, so the user
   documentation can give a real figure.

## 10. GUI and API (T6)

**API** (Swagger annotations and `docs/swagger.*` regenerated; ACL `GrantGlobalSettings` in
`globalSettingsACLRules`, like the blocks):

| Method and route | What |
|---|---|
| `GET/POST/DELETE /api/orchestrators/{name}` | existing: the block, now with the `prov-orchestrator-tunnel-*` keys |
| `GET /api/orchestrators/{name}/tunnel` | status: up or down, last handshake age, peer endpoint, bytes, process state, this instance's public key, the pending key if any. Read-only: `GrantGlobalSettings` read |
| `GET /api/orchestrators/{name}/tunnel/client-config` | the site's `wg` file of 4.3 (text/plain, an attachment). It contains public keys and addresses only; the download is audited (6) |
| `POST /api/orchestrators/{name}/tunnel/rotate` | stage a new key (7.4) |
| `POST /api/orchestrators/{name}/tunnel/restart` | restart the process (the GUI's "Reconnect") |

The pair's other instance's public key comes from its own `GET .../tunnel` through the peer
API, so the client config lists both peers.

**GUI**, Setup → Orchestrators (`share/dashboard_react/src/Pages/Settings/OrchestratorBlocks.jsx`):

- in the block editor, a **Tunnel** section with the switch, the fields of 4.1, the mode shown
  in words ("repman dials the site" / "the site dials repman" / "both"), this instance's public
  key with a copy button, and the warning about callbacks in masqueraded mode;
- a status line per block: a green or red dot, "last handshake 12 s ago", the endpoint, the
  bytes; red with the reason for each state of section 5;
- **Download the site configuration** and **Rotate key** (with the pending state shown until
  promotion);
- the notice already planned for extra instances ("a remote orchestrator needs a network
  path") links to the Tunnel section.

**Documentation (T8):** user documentation on docs.signal18.io (Remote sites: the two modes,
the site config, routed vs masqueraded, the UDP port to publish, the rotation), and this file
as the technical documentation.

## 11. Open questions for the maintainer

1. **Failover behind a down tunnel (8.2).** Add `NotMasterPathDown` to the failover chain:
   (a) always refuse, (b) refuse unless the replicas' last receive is also old, or (c) no new
   rule? Recommendation: (b), with (a) for engines that have no last receive.
2. **Tunnel addresses of the active/DR pair.** One comma list in the block, entry *n* for
   instance *n* (which id: `arbitration-external-unique-id`?), or one block per instance?
   Recommendation: the list, indexed by the arbitration id.
3. **Alert folding.** While a cluster is "behind a tunnel that is down", hold the per-server
   failed alerts and send the one cluster alert? This changes alerting, so it is his call.
4. **Our UDP exposure.** For the "site dials" mode: a published UDP port range on the repman
   node with a floating IP, or a UDP DNAT on our gateways? A port per tunnel, or a later
   single-port demultiplexer (possible: WireGuard's `mac1` identifies the responder's key)?
5. **Hand-over between instances.** When only the active's tunnel is down, should the DR take
   the site's clusters? Recommendation: not in v1.
6. **What the site may reach.** Callbacks need the receivers and the API through the tunnel.
   Is the API acceptable through the tunnel (authenticated), or receivers only, with jobs
   reporting another way? Is it different for a Cloud18 partner's site than for a paying
   client's site (the trust boundary of 14.4)?
7. **Pre-shared key:** add WireGuard's `PresharedKey` as an encrypted secret key now, or later?
8. **The legacy SSH bastion** (`monitoring-tunnel-*`): port it as a second `NetworkPath`
   (SSH-forwarded, SQL and SSH only), or retire it with a deprecation notice?
9. **The new keys:** approve the nine keys of 4.1 and their names (prefix
   `prov-orchestrator-tunnel-`, accepted on every orchestrator type, in a block only). Keep
   MTU (1420), down threshold (180 s), forward cap (64), SOCKS cap (1024) and memory limit
   (256 MiB) as constants, or make any of them a key?
10. **Plugin or core:** confirm the separate signed `tunnel-wireguard` executable (3.4),
    recommended for F2 and the dependency pinning, rather than a licence-gated in-process
    implementation in the public core.

## Decisions (Stéphane, 2026-12-18)

- **Failover behind a tunnel that is down: no failover.** Without access to the site, repman cannot fence,
  elect or repoint anything there; a tunnel down is never a reason to fail over.
- **The old SSH tunnel (`monitoring-tunnel-*`) is retired**: it never worked as intended and kills the
  monitor on an SSH error (`log.Fatalln`). The new tunnel replaces it.
- Taken as recommended: one tunnel address list in the block indexed by the arbitration id; one cluster
  alert instead of per-server alerts while a tunnel is down; repman dials the site by default (site-dials
  -repman and its UDP exposure come later); the DR does not take over a site whose tunnel is down only on
  the active in the first version; the site reaches the backup receivers only; WireGuard pre-shared key
  later; the nine `prov-orchestrator-tunnel-*` keys approved, MTU 1420, the 180 s threshold and the caps as
  constants; a separate signed enterprise program per site.
