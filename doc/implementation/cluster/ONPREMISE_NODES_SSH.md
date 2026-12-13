# On-premise node read and the bounds of the monitor's SSH (#2532)

The on-premise orchestrator reaches the database and proxy hosts over SSH (`onpremise-ssh`,
`onpremise-ssh-port`, `onpremise-ssh-credential`, `onpremise-ssh-private-key`). The monitor uses
that SSH in two places: the node list (`OnPremiseGetNodes`, off the tick) and the reachability check
(`CheckOnPremiseSSHConnect`, in the tick). Both could hold a goroutine for good.

## What blocked

**The node list.** `initOrchetratorNodes` reads the orchestrator's nodes in a goroutine tracked by
`tickWG` (first tick, then every 30 ticks, never two at once: `inInitNodes`). The on-premise
version sent every SSH error on `cluster.errorChan`. That channel is unbuffered and its only
receivers are the provisioning operations (see `ERRORCHAN_PROVISIONING.md`): in the monitor nobody
receives, so the goroutine blocked at the first host it could not read. With `onpremise-ssh` off,
the default, the dial fails at once, so every on-premise instance, active and standby, kept that
goroutine from its first tick (seen in a lab pair: `chan send` at `prov_onpremise_db.go`, minutes
after the start, on both instances). Consequences:

- `inInitNodes` stayed true: the node list was never read again;
- the goroutine held `tickWG`: every `ReloadConfig` waited `reloadDrainTimeout` (10 s) with
  `reloadMu` held, so the tick stopped for 10 s at each reload;
- the send stayed pending for the next receiver: a provisioning operation that came later read
  that SSH error as its own result, and its own result then blocked (the cross-talk of #1769,
  from a sender outside the provisioning operations).

With `onpremise-ssh` on and SSH working, a host whose `/proc/cpuinfo` has no `cpu MHz` line (arm64)
made `re.FindAllString(...)[0]` panic in a goroutine without recover: the process stopped.

**The reachability check.** `CheckOnPremiseSSHConnect` runs in the tick (every 30 ticks, the tick
waits for it). It probed TCP with a 5 s timeout, host after host, then opened the SSH connection
with go-sshclient, whose dial has no deadline on the handshake. A host that accepts the TCP
connection and never answers (an SSH server stalled at `MaxStartups`, a filtering proxy, a wrong
port) held the tick for good. Seen in the lab on the 3.1.55 candidate before this change (the same
code on develop): the cluster tick parked in `sync.WaitGroup.Wait` for minutes, the check in
`ssh.readVersion`, and a replica database stopped meanwhile still shown `Slave`, `failCount=0`:
nothing was monitored any more (F2).

## What changed

- `OnPremiseGetNodes` returns its error: a host that cannot be read is left out of the list and
  named in the error (`errorInitNodes`, shown by `WaitOrchestratorNodes` when a provisioning waits
  for the nodes); the hosts read are listed. Nothing is sent on `errorChan` from the monitor any
  more. A missing line reads 0 (`onPremiseFirstNumber`), never a panic.
- `OnPremiseSSHRun(host, cmds...)` is the monitor's SSH: `net.DialTimeout`, then a deadline on the
  connection, so the TCP connect, the handshake and the authentication complete within
  `db-servers-connect-timeout` (5 s when unset); then each command within `db-servers-exec-timeout`
  (10 s when unset), again a deadline on the connection: a command that stays silent longer is cut,
  which is intended for these reads. A host that stops answering fails the call and nothing is left
  running: the SSH client's reader ends on the deadline error, the connection is closed on return.
  The first command that fails ends the call, so a host costs at most one connect timeout plus one
  exec timeout. A command's standard output is read up to 64 KiB (`onPremiseSSHOutputMax`): a host
  that prints more fails the read, it never fills the monitor's memory (F4). Without commands it
  checks the connection and the authentication.
- `OnPremiseGetNodes` reads the hosts together, like the check of the tick: the read lasts one
  host's bounds, so silent hosts do not keep `inInitNodes` (and `tickWG`) for the sum of theirs.
- `CheckOnPremiseSSHConnect` opens one bounded connection per database and proxy host, all hosts
  at once: the tick waits at most one `db-servers-connect-timeout`, whatever the number of hosts.
  `WARN0178` (config domain) names the hosts that fail, with the reason, as before.
- `onPremiseSSHClientConfig` is the one SSH client configuration of the orchestrator (the user and
  password of `onpremise-ssh-credential`, or the private key when the password is empty; the host
  key is not checked, as before; the TCP connect bounded by `db-servers-connect-timeout`). The
  monitor's `OnPremiseSSHRun` and `OnPremiseConnect` / `OnPremiseConnectProxy` (provisioning, jobs,
  scripts, through `onPremiseDial`) both use it; the authentication code was written twice before.
  `OnPremiseConnect` keeps go-sshclient, whose `Cmd`, `Shell` and `Sftp` its callers use: its TCP
  connect is bounded now, its handshake is not (the library dials itself). These are operator
  actions, not the monitor; the volume snapshot executor bounds its run with its own context.
- The SSH address is `net.JoinHostPort`: an IPv6 host gets its brackets.

## Settings and states

No new setting: `db-servers-connect-timeout` and `db-servers-exec-timeout` are the connect and
execution timeouts to the database hosts; the SSH connection goes to the same hosts. With
`onpremise-ssh` on, `WARN0178` is the state that says why node information is missing (the hosts SSH
cannot reach). With `onpremise-ssh` off no node information is expected: no state, the reason is in
`errorInitNodes`.

## Not changed

Election, failover, arbitration and topology discovery. The lab pair that showed the hang also
showed a separate case: after a failover made by the standby while the active and its database
were down, the old active restarted, took Active back, and could not designate the new primary
while the old primary's database stayed down (no replica points at the new primary). That case is
in the arbitration and topology code and is not addressed here.

## Tests

`cluster/prov_onpremise_db_test.go`:

- `TestOnPremiseGetNodesReturnsWithoutErrorChan`: SSH off, two hosts: the list returns at once with
  both hosts named and nothing sent on the unbuffered `errorChan` (blocked forever before).
- `TestOnPremiseSSHRunBoundsTheHandshake`: a listener that accepts and never answers fails the
  connection within the connect timeout; the node list leaves that host out.
- `TestCheckOnPremiseSSHConnectBounded`: six silent hosts cost one connect timeout, not six; `WARN0178` set.
- `TestOnPremiseGetNodesReadsCapacity`: an in-process SSH server answers the four commands; cores,
  kernel, memory are read, a missing `cpu MHz` reads 0.
- `TestOnPremiseSSHRunBoundsACommand`: a command the host never answers fails within the exec
  timeout.
- `TestOnPremiseGetNodesReadsHostsTogether`: six silent hosts cost one connect timeout, every one
  named in the error.
- `TestOnPremiseSSHRunCapsTheOutput`: an output above 64 KiB fails the read, a small one is read
  whole.
