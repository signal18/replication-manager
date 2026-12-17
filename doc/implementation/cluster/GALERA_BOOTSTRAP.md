# Galera bootstrap: one node starts the cluster (#2191)

## The problem

When every node of a Galera cluster (multi-master-wsrep) is down, exactly one node must
start a new cluster; the others must join it. Two settings start a new cluster on MariaDB:

- an empty member list, `wsrep_cluster_address = gcomm://`;
- the start option `--wsrep_new_cluster`.

replication-manager rendered them from two independent rules:

| Setting | Rendered by | Rule before |
|---|---|---|
| member list | `GetGComm()` (template placeholder `%%ENV:SVC_CONF_ENV_GCOMM%%`, OpenSVC env `gcomm`) | empty whenever all servers were failed at render time |
| start option | `isGaleraBootstrapNode()` (OpenSVC container `command` / `run_command`) | the master still known, else lastmaster, else **every** node |

A 3-node provision on a cluster whose servers were all down rendered db1 while everything
was down (empty list: db1 started cluster A, db2 then joined it), and gave
`--wsrep_new_cluster` to db3, the last master saved in clusterstate.json (db3 started
cluster B alone). Both clusters were PRIMARY and Synced; writes to db3 never reached db1
and db2.

The split was not reported either: `IsSameWsrepUUID` (ERR00083) ran only inside
`CheckFailed`'s false-positive chain, which returns early when the cluster has no master.

## The rule now

`isGaleraBootstrapNode(server)` is the only rule. It answers true, on a wsrep topology
target with the cluster down, for:

1. lastmaster, from memory, else from clusterstate.json: the last node seen when the cluster
   went down (see below);
2. else the master still known (`GetMaster`, including a remembered vmaster);
3. else the **first declared server** (`cluster.Servers[0]`): never "any node", since the
   member list and the start option are rendered at different times.

`GetGComm(server)` returns the empty list only when `isGaleraBootstrapNode(server)` is
true. Every other node gets the full list with `?pc.wait_prim=yes` and waits for the
Primary component. `GetGComm(nil)` (proxy services) always returns the full list.
Group replication is unaffected: `isGaleraBootstrapNode` is false outside wsrep, so its
seed list is unchanged.

The rule answers only while the cluster is down. A config rendered once the first node is
Synced gives every node the full list, the bootstrap node included: a later restart of
that node alone joins the running cluster instead of starting a new one.

The `Servers[0]` fallback depends on the declared order. If both the master and lastmaster
are unknown and a config reload reorders `db-servers-hosts` between two renders, two nodes
could each be "first"; the provision pin below covers a full provision, a hand-made
reorder in the middle of a manual restart is not covered.

## The last node seen (#2350)

Galera lets only the last node to leave bootstrap (`safe_to_bootstrap: 1`); any other refuses,
which protects the data but leaves the cluster down. Given the time, the virtual master moves to
a surviving node, so the master is the last one. Nodes lost within the master's failure retries
(`failcount`, about 10 s) leave the node stopped first as master, and the last one elsewhere.

`TopologyClusterDown` keeps `lastmaster` on the right node (`trackGaleraLastNodeSeen`): while the
master has failed and one node is left, that node is `lastmaster`, and the failed master does not
overwrite it when the cluster is entirely down. With a healthy master, or several nodes left,
there is none: a survivor of an earlier partial outage is never reused. Several nodes lost in the
same monitor tick leave the last one unknown: the master stays the choice and WARN0317 says so.
Master and replicas lost in one tick look like the master leaving last, with no state.

`lastmaster` is read before `GetMaster` for the same reason: `GetMaster` still answers with the
failed virtual master. When repman did not see the end of the outage (it was down), or after a hard
crash (every node at `safe_to_bootstrap: 0`), Galera refuses the start and an operator decides.

## Provision order

A full provision (`ProvisionServices`) is serialized on Galera: each node is started and
waited for before the next, so joiners take their SST one at a time. It used to start the
servers in declared order, assuming the first one bootstraps. Once the bootstrap node
could be another one (the last master), a joiner started before it waited
`pc.wait_prim_timeout` (30 s) for a Primary component that did not exist yet and aborted
("failed to reach primary view"; seen on dev1: db1 at 15:31:39, aborted at 15:32:15,
the bootstrap node db3 started at 15:35:40). `galeraProvisionOrder()` puts the bootstrap
node first, then the others in declared order; other topologies keep the declared order.

The bootstrap node is chosen once, when the provision starts on a down cluster, and kept
until it ends (`pinGaleraBootstrap`, `galeraProvisionBootstrap`). Without it the order was
computed at the start and each config at its render: the discovery running meanwhile can set
a master (the ERR00012 path takes the first failed server with an empty state), and the
node started first and the node rendered with the empty list could differ again. While a node
is pinned, the pin alone decides every render of the provision (#2643). It used to be checked
against `TopologyClusterDown` at each render as well: for a provision that started on a cluster
seen down this never changed the answer (the discovery is off for the length of the provision,
its failover state), and for the case below it kept the pinned node from bootstrapping. Only a
full provision pins: a single-node reprovision uses the live rule. A config reload during the
provision that removes the pinned server leaves no bootstrap node, and the provision fails as
before the fix ("failed to reach primary view").

### A provision right after an unprovision (#2643)

A provision sent right after an unprovision, before every node was declared failed, pinned no
node: every node rendered the full member list, waited for a Primary component nobody formed,
and the provision failed (seen on a dev instance, 3 nodes on OpenSVC v3: the old master still
Suspect). The monitor's view lags behind the orchestrator's answer for `failcount` ticks after
an unprovision: `ForgetInstance` restarts each node's failure count, so each node is Suspect
again before being declared failed; the discovery keeps the Suspect nodes among the replicas
(their last wsrep status, read before the unprovision, says Primary) or as virtual master; and
`TopologyClusterDown` counts a Suspect replica as alive and a Suspect master as up.

`pinGaleraBootstrap` now pins a node when the monitor sees the cluster down
(`TopologyClusterDown`, as before, called first for what it records), or when
`dbServicesGone` holds:

1. the last unprovision got "removed" or "not found" from the orchestrator for every database
   service of the cluster (`Unprovision` stores it in `dbServicesRemoved`; a removal that failed
   stores false: that service may still run);
2. no database was provisioned since: `ProvisionServices` (after its pin) and
   `InitDatabaseService` clear it at their start, whatever their outcome;
3. none of the cluster's own servers answers: each is Failed, or Suspect (its checks fail, its
   retries are not spent). A server in any other state answers, ErrorAuth included (a database
   that refuses the login), and what is observed now wins over the orchestrator's earlier answer.

The pinned node is chosen as for a cluster entirely down (`galeraBootstrapURL`): after an
unprovision every node starts with an empty datadir, any one of them is right. The pin is logged
at INFO in the orchestrator module (`Galera: the last unprovision removed every database service
of <cluster> and none answers: <node> bootstraps the cluster (#2643)`).

Why this condition (F5): the decision follows what is observed, the orchestrator's answer and
the servers that do not answer, never the failure counters, which only lag behind. The answer is
the one the unprovision received, kept in memory: asking the orchestrator again at the provision
would add nothing for a provision right after an unprovision (during an OpenSVC v3 purge the
services still exist and the provision fails on them anyway), and would need an existence method
on every backend for the one case the kept answer misses, services removed outside
replication-manager, which the counters still catch after `failcount` ticks.

Never two bootstrap nodes (#2191): one node is pinned for the whole provision and the pin decides
every render; a database provisioned since the unprovision (a node provisioned alone, a provision
that stopped half-way) clears the answer, so a later full provision follows the monitor's view and
joins it; a node that answers disables it.

| Situation when the full provision starts | Monitor's view | Pinned before | Pinned now |
|---|---|---|---|
| New cluster, never provisioned (nodes never answered) | down | one node | one node |
| Every node declared failed | down | one node | one node |
| Unprovision removed every service, provision before the nodes are declared failed | not down (Suspect nodes) | **none: the provision fails** | one node |
| Same, but a removal failed (the service may still run) | not down | none | none (monitor's view) |
| Same, but a node answers (any state but Failed or Suspect) | not down | none | none (what is observed wins) |
| Unprovision, a node provisioned alone, then a full provision | node up: not down | none (joins it) | none (answer cleared) |
| Unprovision, a full provision that stopped half-way, another full provision | as observed | as observed | as observed (answer cleared by the first) |
| Cluster up | not down | none | none |
| Restart of replication-manager between the unprovision and the provision | down (new monitors never answered) | one node | one node (the answer is in memory only) |
| The monitor's view changes during the provision | | the pinned node only while `TopologyClusterDown` held | the pinned node |
| Not Galera | | none | none |

Not covered: a node provisioned alone (`InitDatabaseService`) right after an unprovision follows
the live rule and waits for the counters, as before; an arbitration peer that did not run the
unprovision keeps its own view; services removed outside replication-manager wait for the counters.
No setting (T14): it decides which node bootstraps in one more situation, with the rule of a
cluster entirely down. No replication link is touched (T27).

## Detection

`IsSameWsrepUUID` runs every monitor tick (after `CheckGaleraSSTAccount`). Two nodes, not
failed and not ignored, reporting different `WSREP_CLUSTER_STATE_UUID` open ERR00083 as an
**ERROR** on the server of the first differing pair: two clusters take writes neither
sees. Only two nodes in a Primary component (`WSREP_CLUSTER_STATUS`) with a real UUID are
compared: a node not read yet, joining, or in SST (not Primary, or the all-zero UUID some
versions report) would otherwise open a false split at every join. The state closes on the
first tick where the UUIDs match, like every tick-set state. The same function still feeds
the failover false-positive check.

## Master kept after a switchover or failover

`VMasterFailover` (ring, Galera, group replication) ended with `cluster.master = nil`. On
Galera the discovery sets the master only when `GetMaster()` is nil, and `GetMaster()`
falls back to the vmaster, so the master stayed nil: `CheckFailed` returned at "Master not
discovered" and the loss of the new master was neither failed over nor reported (no
ERR00002 in manual mode). Found by `testGaleraMasterLoss` run after
`testGaleraSwitchover`; run alone after a fresh discovery it passed. Galera now keeps the
new virtual master as `cluster.master`; ring and group replication are unchanged (group
replication re-reads its PRIMARY every tick).

## Tests

- `cluster/galera_bootstrap_test.go`: `TestGaleraBootstrapNode` (rule order, first declared
  server), `TestGaleraGCommOnlyBootstrapNodeEmpty` (empty list for the bootstrap node only,
  proxy never), `TestGaleraProvisionOrder` (bootstrap node first), `TestGaleraSplitReported`
  (ERR00083 on a split, not on one cluster, an unread node, a zero UUID or a non-Primary
  node), `TestGaleraBootstrapPinnedDuringProvision` (a master set during the provision does
  not move the bootstrap node), `TestGaleraBootstrapAfterSwitchoverThenTotalLoss` (the new
  master is saved as lastmaster and bootstraps).
- `cluster/galera_bootstrap_unprovision_test.go` (#2643): `TestGaleraProvisionAfterUnprovisionBootstrapsOne`
  (the monitor's view after an unprovision: no node without the unprovision's answer, exactly
  one with it, the same for every render while the view changes, the start option and the empty
  list always on the same node), `TestGaleraDBServicesGone` (a node answering in any state but
  Failed or Suspect wins; a child's server does not count), `TestUnprovisionRecordsDBServicesRemoved`
  (removed, not found: set; a removal that failed: not), `TestProvisioningClearsDBServicesRemoved`.
- Regtests (#2186): `testGaleraBootstrap`, `testGaleraSwitchover`, `testGaleraMasterLoss`;
  #2350: `testGaleraFullRestartNotLastFirst`; #2636 (last section): `testGaleraProvisionEndsBootstrap`,
  `testGaleraBootstrapNodeRestartOutside`, `testGaleraFullRestartOneBootstrap`; #2643:
  `testGaleraProvisionAfterUnprovision` (unprovision, every node Suspect, provision: one node
  bootstraps, one Primary component).

## After the bootstrap: losing the virtual master, and the rejoin (#2350)

On Galera the cluster fails over by itself. As long as a majority is up, its nodes keep a Primary
component and every one of them takes writes. replication-manager's virtual master is only the
node it routes the writes to, so moving it is a switchover, never a promotion.

- **The virtual master moves on its own** (`cluster/galera_vmaster.go`), in any failover mode, as
  soon as the Primary component has a synced node (`galeraElectable`: Primary, synced, reachable,
  not failed, ignored or in maintenance). With none there is no majority, and nothing moves.
  - Failed master: `isAutomaticFailover` is true on Galera when a majority is up. There is no
    manual-mode gate and no ERR00002 (the GUI has no failover for Galera, so the cluster waited
    forever). `failover-limit` and `failover-time-limit` do not apply either: they guard
    master-slave promotions, and a cluster losing a node every day would stop routing after five.
  - No master (the last one failed before a restart of replication-manager, so `lastmaster` is a
    failed node, or the master was forgotten when the whole cluster went down): `CheckFailed`
    elects one (`galeraElectVirtualMaster`): the virtual master it still has when that node is
    electable, else the preferred master when electable, else the first electable node in
    declared order. The election is the state WARN0006. It tests `cluster.master`, not
    `GetMaster()`: a forgotten master stays in `cluster.vmaster`, and `GetMaster()` would keep
    answering with that failed node, so nothing would ever replace it.
  - The manual-mode gate applies to Galera only since `06c9757c4` (v3.1.44). Before, Galera
    clusters were discovered as master-slave.
- **The empty member list is never a delta.** A bootstrap node runs with
  `wsrep_cluster_address=gcomm://`. Kept as a runtime delta (`02_delta.cnf`), it made every later
  start bootstrap a new cluster, and Galera refuses that (`safe_to_bootstrap: 0`).
  `config.IsGaleraPerStartVariable` (`wsrep_cluster_address`, `wsrep_start_position`) keeps them
  out of `WriteDeltaVariables`. The configurator strips them when it deploys `02_delta.cnf`
  (`StripGaleraPerStartVariables`), which also cleans a file written before, on a node that is
  down.
- **The bootstrap option is set for one start only.** The provision writes
  `container#db.command = --wsrep_new_cluster` on the node it bootstraps. Before each OpenSVC v3
  start of a Galera node, `openSVCSyncGaleraBootstrapCommandV3` brings it in line with that start
  (`galeraCommandPatch`): set on the bootstrap node of a cluster entirely down
  (`isGaleraBootstrapNode`), removed from any other start. Any other command is the operator's and
  is left alone. OpenSVC v2 (the per-pod `container#20<pod>` section) is not covered yet. Since
  #2636 the provisioning also removes it once the cluster runs, without waiting for a start (last
  section).
- **The start is in two steps: the network, then the database.** OpenSVC v3 adds a name to its
  internal DNS only once it sees the node's IP resource up, and during a start the status is not
  refreshed before the database container runs. A joiner then gets no state transfer: the donor
  reaches it by name, cannot, and the joiner aborts. `wait_dns` on v3 (`WaitDNSRecord`) does not
  help: it does not refresh the status, and any lookup error, "not found" included, ends its wait
  (v2 refreshed the status, waited for the IP in the daemon's data and for a cluster sync, and
  failed the start on a timeout). So `container#db` carries a `blocking_pre_start`
  (`galeraNameWaitCommand`): `om <service> instance status -r` refreshes the status once the
  network is up, then `getent hosts <name>.` retries on "not found", the final dot asking for that
  exact name, up to 30 s, and the start goes on after that. It is set at provisioning, and before a start
  on a service provisioned earlier (`openSVCSyncGaleraBootstrapCommandV3`). An operator's own
  command is left alone.
- **A failed join does not block the next one.** A state transfer that aborts leaves
  `wsrep_sst.pid` and `sst_in_progress` in the datadir. Every later start then waits for a
  transfer that no longer exists and aborts. The OpenSVC `bootstrap` init script, which runs before
  the database container, removes them when the Galera port (4567) is not listening in the service.
- **Regtests and proxies.** Every Galera regtest provisions the proxies that are down
  (`galeraProvisionProxies`; none declared: SKIP) and checks that each one follows the virtual
  master (`galeraProxiesFollow`): a write through the proxy's write port records the node that
  executed it, read back on the master. Galera accepts a write on any node, so a read or a
  successful write would prove nothing.
- **Regtest** (`TestGaleraMasterLoss`): the master must move by itself in either mode, with no
  `FailoverNow` and no ERR00002, and the lost node must rejoin Synced. `galeraGate` fails a
  cluster declared Galera but not discovered Galera. It used to log "Skipping" and return PASS.


## The bootstrap option once the cluster runs (#2636)

Seen on a live 3-node cluster provisioned through the normal path (MariaDB 12.3.4, OpenSVC v3):
once the cluster was Synced and Primary, the node the provision bootstrapped still had
`container#db.command = --wsrep_new_cluster` in its service (its process `mariadbd
--wsrep_new_cluster`), `wsrep_cluster_address=gcomm://` on disk and `safe_to_bootstrap: 0` in
`grastate.dat`. The start path above removes the option only before a start replication-manager
performs. A start by anyone else kept it: the orchestrator restarting the service, `om <service>
restart`, a node reboot, and replication-manager's own restart with a resource id
(`OpenSVCRestartDatabaseService`, a full v3 service restart without the patch). That start
bootstraps again: Galera refuses it (the node left a running cluster: `safe_to_bootstrap: 0`) and
the node stays down, or, where the bootstrap is allowed, the node forms a second cluster.

The provisioning now ends the bootstrap itself (`endGaleraBootstrap`, `cluster/galera_bootstrap.go`),
in the common path, for every orchestrator:

- **Where.** `ProvisionServices`, after the steps every backend needs once its databases answer
  (`WaitDatabaseCanConn`, `afterDatabasesProvisioned`), for the node the full provision pinned
  (`galeraPinnedBootstrapNode`; none pinned: the cluster was up when the provision started, no node
  got the option). `InitDatabaseService` (one server: a node added, a reprovision), for that server
  once it is provisioned.
- **The condition** (`galeraUp`): the node is Synced in a Primary component, and another node of
  the cluster is Synced in that same component (the same cluster state UUID, a real one). Each node
  is read on a connection of its own (`readGaleraMembership`: `dbhelper.GetStatus` on
  `newProvisionStepDB`): during a provisioning the monitor does not read the servers (failover
  state), and what the node answers is what counts (F5). Each read is bounded by
  `db-servers-exec-timeout` (`galeraReader`): the connection is bounded by
  `db-servers-connect-timeout`, but a query only by `db-servers-read-timeout` (an hour by default),
  and the provisioning holds its mutex and the cluster's failover state meanwhile. A node that does
  not answer in time is not asked again during the step: at most one read per node is left behind,
  ending at that read timeout.
  - Not less: a node alone in its component (its joiners not up or failed, a one-node cluster) is
    the whole cluster. Its next start, whoever runs it, must bootstrap again, and Galera lets it (it
    leaves last: `safe_to_bootstrap: 1`). A joiner still in its state transfer is no survivor
    either: the bootstrap node is its donor.
  - Not more (every provisioned node Synced): one joiner that failed would keep the option on the
    bootstrap node while two Synced nodes run, and the restart outside replication-manager this is
    about would bootstrap again.
  - A node of another cluster (a split, ERR00083), not Synced, or not answering is not counted.
- **The wait.** Within the budget of the steps that follow a provisioning (`provisionStepWait`:
  `monitoring-wait-retry` ticks of `monitoring-ticker`, 120 s by default), checked every tick
  (`retryProvisionStep`, the replication user's loop, renamed for both). In a full provision every
  database already answers (`WaitDatabaseCanConn`), so the first check usually holds.
- **The action.** The pin is released (`unpinGaleraBootstrap`: every render follows the live rule
  again, the full member list), then each Synced node of that component goes through its
  orchestrator: `RemoveDatabaseBootstrapOption` (T7). On OpenSVC v3 it is the patch a joining start
  applies (`galeraCommandPatch` with bootstrap false), through the read-patch-write the start path
  uses (`openSVCPatchGaleraDBContainerV3`, now shared). Only a node whose service has the option is
  written: the node this provisioning bootstrapped, or one an earlier bootstrap left with it (a
  cluster provisioned alone, then given nodes). An operator's own command is left alone. The removal
  is logged at INFO in the orchestrator module: `Galera: <node> joins the cluster at its next start:
  --wsrep_new_cluster removed from its container#db` (shown from `log-level-orchestrator = 3`; the
  default, 2, shows the warnings only). A failed removal and a cluster not up within the budget are
  WARNINGs of the same module: when a node refuses to rejoin after a restart outside
  replication-manager (`safe_to_bootstrap: 0` in its error log), that log says whether its option
  was removed, and why not.
- **Nothing restarts.** The running database keeps its arguments, the option and the empty member
  list included: WARN0084 and WARN0179 report that difference until its next start. The option only
  matters for a start, and the next start of any kind is a join.
- **The member list on disk** is rendered again by that start. The init container (`container#02`,
  `detach = false`) runs at every start of the service (an `om` start, restart or boot, the
  orchestrator's own start), fetches the configuration from replication-manager
  (`need-config-fetch`, then the archive), and `GetGComm` gives every node of a cluster that is up
  the full member list. `testGaleraBootstrapNodeRestartOutside` checks it on a real restart. Two
  starts do not render it again, not covered: a start of `container#db` alone (`om <service> start
  --rid container#db`, a `docker restart`), which the generated service never does by itself (no
  `restart` keyword on `container#db`); and a start while replication-manager does not answer (the
  init container keeps the files of the previous start). A bootstrap node never restarted since its
  provision then starts with `gcomm://`, and Galera refuses it (`safe_to_bootstrap: 0`).
- **Not up within the budget:** the option stays, the right one for a node alone; a WARNING in the
  orchestrator module says why; no state. What keeps the cluster from running (a joiner down, a
  failed state transfer, a split) is the monitoring of each node to report, a state for the option
  would only repeat it, and the next start by replication-manager still sets or removes the option
  for that start.
- **Other orchestrators.** OpenSVC v2 and the collector API keep the option in the per-pod section
  (`run_command`), not covered, as at a start: `ErrOrchestratorNotSupported`, logged at debug.
  Kubernetes writes no bootstrap option in its definitions: the empty member list of the rendered
  configuration is the bootstrap, fetched again by the init container at each start of the pod (not
  when the kubelet restarts the database container inside the same pod). On-premise, localhost,
  SlapOS and the script backend hold no service definition with the option.
- **Not covered: a provision whose databases do not all answer.** `ProvisionServices` returns at
  `WaitDatabaseCanConn` before this step, so the option stays, as before. Running the step anyway
  would not make the next start a join: that error path also leaves the cluster in its failover
  state (`SetFailoverState` with no `RemoveFailoverState` on that return): until another
  provisioning or a restart of replication-manager clears it, the monitor skips the topology of
  that cluster, sees it down, and the configuration fetch of the next start renders the empty
  member list for the bootstrap node all the same. Seen on dev3 with develop: the third
  node's state transfer aborted ("Not in primary component" from the donor, then a crash of
  MariaDB 12.3.4 in its abort), the provision failed, `inFailover` stayed true, and an `om` restart
  of the bootstrap node rendered `gcomm://` again and was refused. Separate change.
- **Not covered: a full restart by replication-manager.** With the whole cluster down, the start
  path sets the option on the node it bootstraps (above), and it stays until that node's next start
  by replication-manager: the same gap, outside the provisioning. `testGaleraFullRestartOneBootstrap`
  logs what the bootstrapped node's service holds after its restart.
- No switch (T14): the step removes only the option replication-manager itself wrote, once the
  cluster runs, and changes nothing that runs. No replication link is stopped, repointed or reset
  (T27): Galera has no channel here; the step changes one key of a service definition.

Tests: `cluster/galera_bootstrap_end_test.go` (`TestGaleraUp`: the condition, node alone, joiners in
their state transfer, a split, a zero UUID, a node not answering; `TestEndGaleraBootstrapRemovesOptionOnceUp`,
`TestEndGaleraBootstrapKeepsOptionWhileNotUp`, `TestEndGaleraBootstrapNodeNotAnswering` (a node that takes the
connection and never answers: the step ends within its budget, the node is read once), `TestEndGaleraBootstrapOnlyGalera`,
`TestInitDatabaseServiceGaleraEndsBootstrap`: through the interface, after the provision;
`TestReadGaleraMembership`; `TestOpenSVCRemoveGaleraBootstrapCommandV3` against a fake om3 agent: the
option goes, every other key stays, no write without the option, an operator's command kept;
`TestOpenSVCRemoveDatabaseBootstrapOptionAdapter`: v3 removes, the collector API answers the
sentinel), and the matrix row (`TestOrchestratorMatrix`). Regtests, in this order in the list:
`testGaleraProvisionEndsBootstrap` (a provision from scratch; once Synced, no service holds the
option and nothing restarted), `testGaleraBootstrapNodeRestartOutside` (the bootstrapped node
restarted by the orchestrator alone joins: same cluster UUID, cluster size back, no second Primary
component, the member list in its `wsrep_cluster_address`), `testGaleraFullRestartOneBootstrap`
(the whole cluster stopped and started through replication-manager bootstraps exactly one node, the
last one stopped, #2191).
