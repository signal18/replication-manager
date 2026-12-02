# Stopping a running benchmark

## Problem
A benchmark started from the API, the GUI or MCP (`actions/sysbench`) is several sysbench
commands run one after the other in a goroutine: cleanup, prepare, then one run per thread
count. Nothing could end it: a run of `sysbench-time` 86400 held the cluster under load for a
day, and changing `sysbench-time` did not shorten it.

## Design
- `cluster/cluster_sysbench_stop.go`, `sysbenchRun` (one per cluster): the benchmarks in
  progress, a stop flag and the sysbench command running now. `sysbenchOutput` runs every
  command through `sysbenchRun.exec`, which refuses to start one once the benchmark is stopped,
  and registers the started one so the stop can kill it.
- The top-level runs (`RunSysbench`, `RunSysbenchScaleThreads`,
  `RunSysbenchTPCPerMinuteIncreaseThreads`) call `begin` and `end`; `begin` clears a stop left by
  the previous benchmark. The thread loops return at the first `errSysbenchStopped` instead of
  going on with the next thread count.
- A stop is not a failure: `setBenchmarkFailure` logs it and raises no WARN0270.
- The stop does not clean up: the tables of a stopped prepare or run stay, and the Cleanup
  action drops them (the operator may want to keep a 50-warehouse load).

## Interface
- API: `POST /api/clusters/{clusterName}/actions/sysbench-stop`: 200 stopped, 409 nothing
  runs. ACL rule `/actions/sysbench-stop`, grants `cluster-bench` or `cluster-test`, like the run.
- GUI: the Stop button of the sysbench dropdown, with a confirmation.
- MCP: `cluster-sysbench-stop`.

## Settings read at the start of each command
Each sysbench command reads the settings when it starts (`RunBench` reads `sysbench-time`,
`sysbench-threads`; the run and prepare build their command lines then). A setting changed
while a command runs applies to the next command: sysbench takes `--time` once, at its start.
This is the chosen behaviour, rather than restarting a run on a change; the stop action is how
an operator ends a run early. The value given with a request (`?time=`) is stored in the
setting first, so a request and a later setting change follow the same rule.

## Steps: prepare only, run only

`actions/sysbench?steps=` (the GUI's Steps dropdown): `all` (the default) drops the tables, loads
them and runs the test; `prepare` drops and loads only (a TPC-C of hundreds of warehouses takes
hours: loaded once); `run` runs the test on the tables there, nothing dropped or loaded, so what
depends on them (the CDC indexes of a child) is kept (`RunSysbenchSteps`, `SysbenchSteps`). The
thread scale (`threads=0`) prepares and runs: `steps=all` only, any other refused (400).
