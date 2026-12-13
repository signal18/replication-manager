package cluster

import (
	"testing"

	"github.com/signal18/replication-manager/config"
)

// TestOpenSVCCPUQuotaKeyword pins the om3 pg_cpu_quota syntax that means "N cores" on
// any node: pct = cores × 100 of one core, no "@" multiplier (om3 rc43 measured: "200%" =
// 2 cores, "@all" multiplies by the node's thread count and capped nothing on 32 cores).
func TestOpenSVCCPUQuotaKeyword(t *testing.T) {
	cases := []struct {
		cores float64
		want  string
	}{
		{0, ""},
		{-1, ""},
		{1, "100%"},
		{3, "300%"},
		{0.5, "50%"},
		{2.25, "225%"},
		{24, "2400%"},
	}
	for _, c := range cases {
		if got := OpenSVCCPUQuotaKeyword(c.cores); got != c.want {
			t.Errorf("cores=%v: got %q want %q", c.cores, got, c.want)
		}
	}
}

// TestOverPlanGrowAllowedCPUStep pins the CPU +1 step gate: free within the plan, past the
// plan it passes only inside the rounded overcommit envelope, on every server.
func TestOverPlanGrowAllowedCPUStep(t *testing.T) {
	newCluster := func(cores string, planDbu, pct int) *Cluster {
		cl := &Cluster{Name: "t", resources: NewResourceManager(), Conf: &config.Config{}}
		cl.Conf.ProvCores = cores
		cl.Conf.ProvMem = "768"
		cl.Conf.ProvIops = "800"
		cl.Conf.ProvDisk = "2"
		cl.Conf.ProvDbDbu = planDbu
		cl.Conf.ProvDBOvercommitPct = pct
		cl.Servers = []*ServerMonitor{
			{URL: "db1:3306", State: stateMaster},
			{URL: "db2:3306", State: stateSlave},
			{URL: "db3:3306", State: stateFailed}, // down: not consulted
		}
		return cl
	}
	// dev3 shape: 1 DBU/node plan, cores 1 -> step to 2 = 2 DBU/node (cpu binds).
	cl := newCluster("1", 1, 50)
	target := cl.projectConfigDBUPerNode(2, -1).Dbu
	if target < 1.99 || target > 2.01 {
		t.Fatalf("projected target = %.2f, want 2 (cpu-bound)", target)
	}
	if ok, reason := cl.overPlanGrowAllowed(target); !ok {
		t.Fatalf("1 DBU plan + 50%% must allow one step to 2: %s", reason)
	}
	// same step with no overcommit budget: refused, names the server
	cl0 := newCluster("1", 1, 0)
	if ok, reason := cl0.overPlanGrowAllowed(target); ok || reason == "" {
		t.Fatalf("0%% overcommit must refuse a step past the plan")
	}
	// second step (2 -> 3) exceeds ceil(1.5) = 2: refused
	cl2 := newCluster("2", 1, 50)
	if ok, _ := cl2.overPlanGrowAllowed(cl2.projectConfigDBUPerNode(3, -1).Dbu); ok {
		t.Fatalf("3 DBU/node must be refused on a 1 DBU plan at 50%%")
	}
	// within the plan is always free, whatever the budget
	clIn := newCluster("1", 4, 0)
	if ok, reason := clIn.overPlanGrowAllowed(clIn.projectConfigDBUPerNode(2, -1).Dbu); !ok {
		t.Fatalf("in-plan step must be free: %s", reason)
	}
	// there is no "no plan" state: with prov-db-dbu unset GetPlanDbu derives the plan from
	// the config (1 core -> 1 DBU/node), so a step past it is gated like any other.
	clNo := newCluster("1", 0, 0)
	if ok, _ := clNo.overPlanGrowAllowed(clNo.projectConfigDBUPerNode(2, -1).Dbu); ok {
		t.Fatalf("config-derived plan must still gate a step past it at 0%% overcommit")
	}
}

// TestDynamicGrowRefusalIsTrackedState pins that a refused step is STATE, not a log line:
// growAxisInPlan sets ResourceGrowRefused, and a later applied step clears it.
func TestDynamicGrowRefusalIsTrackedState(t *testing.T) {
	cl := &Cluster{Name: "t", resources: NewResourceManager(), Conf: &config.Config{}}
	cl.Conf.ProvCores = "1"
	cl.Conf.ProvMem = "768"
	cl.Conf.ProvIops = "800"
	cl.Conf.ProvDisk = "2"
	cl.Conf.ProvDbDbu = 1
	cl.Conf.ProvDBOvercommitPct = 0 // no budget: the +1 cpu step past the plan must be refused
	cl.Servers = []*ServerMonitor{{URL: "db1:3306", State: stateMaster}}

	if cl.growAxisInPlan("cpu", 0) {
		t.Fatalf("cpu step past the plan with 0%% overcommit must be refused")
	}
	r := cl.ResourceGrowRefused
	if r == nil || r.Axis != "cpu" || r.From != "1" || r.To != "2" || r.Reason == "" || r.Since.IsZero() {
		t.Fatalf("refusal must be tracked on the cluster, got %+v", r)
	}
	if r.TargetDbu < 1.99 || r.TargetDbu > 2.01 {
		t.Fatalf("refusal must carry the projected target, got %.2f", r.TargetDbu)
	}
	// a refusal stamps the cooldown: the step is re-evaluated once per window, not per tick
	if cl.lastDynamicResize.IsZero() {
		t.Fatalf("a refusal must stamp the scale-up cooldown")
	}
	// a repeated identical refusal keeps its original timestamp (one state, not a flap)
	since := r.Since
	cl.growAxisInPlan("cpu", 0)
	if cl.ResourceGrowRefused.Since != since {
		t.Fatalf("identical refusal must not restamp Since")
	}
	// an applied step clears it
	cl.recordDynamicGrow("cpu", 0)
	if cl.ResourceGrowRefused != nil {
		t.Fatalf("an applied step must clear the refusal")
	}
}

// TestDynamicShrinkTargetAlignsToTheDBU pins the step-down decision (2026-09-16): the axis
// lands in one move on the smallest whole DBU that keeps every server's peak consumption
// under the high-water mark (1 - safety-pct), bounded by the undercommit floor
// (floor(plan x (1 - undercommit-pct)), >= 1 DBU) -- never the plan itself.
func TestDynamicShrinkTargetAlignsToTheDBU(t *testing.T) {
	newCluster := func(cores, memMB string, planDbu, undercommit int, cpuUsed, memUsed []float64) *Cluster {
		cl := &Cluster{Name: "t", resources: NewResourceManager(), Conf: &config.Config{}}
		cl.Conf.ProvCores = cores
		cl.Conf.ProvMem = memMB
		cl.Conf.ProvIops = "800"
		cl.Conf.ProvDisk = "2"
		cl.Conf.ProvDbDbu = planDbu
		cl.Conf.ProvDBCapSafetyPct = 15
		cl.Conf.ProvDBUndercommitPct = undercommit
		for i := range cpuUsed {
			cl.Servers = append(cl.Servers, &ServerMonitor{URL: "db:3306", State: stateSlave,
				DBUConsumed: &DBUReading{DbuCpu: cpuUsed[i], DbuMem: memUsed[i]}})
		}
		return cl
	}
	// dev3 idle: 2 cores over a 1 DBU plan, 0.2 core used -> 1 core in one move (ceil(0.2/0.85))
	cl := newCluster("2", "768", 1, 50, []float64{0.2, 0.15, 0.18}, []float64{0.15, 0.15, 0.15})
	if from, to, ok := cl.dynamicShrinkTarget("cpu"); !ok || from != "2" || to != "1" {
		t.Fatalf("2 cores at 0.2 used must align to 1, got %s->%s ok=%v", from, to, ok)
	}
	// 4 cores, peak 1.0 core on one server -> ceil(1.0/0.85) = 2 in ONE move (not 4->3)
	cl = newCluster("4", "768", 1, 100, []float64{0.2, 1.0, 0.3}, []float64{0.1, 0.1, 0.1})
	if _, to, ok := cl.dynamicShrinkTarget("cpu"); !ok || to != "2" {
		t.Fatalf("4 cores with a 1.0-core peak must align to 2, got %s ok=%v", to, ok)
	}
	// 2 cores, peak 1.0 core: 1 core would sit at 100% -> stays at 2 (anti-flap landing)
	cl = newCluster("2", "768", 1, 50, []float64{1.0, 0.2, 0.2}, []float64{0.1, 0.1, 0.1})
	if _, _, ok := cl.dynamicShrinkTarget("cpu"); ok {
		t.Fatalf("2 cores with a 1.0-core peak must not move (1 core would be saturated)")
	}
	// cpu never under the PLAN (#1903): 4 DBU plan at 50% undercommit, 4 cores at 0.2 used
	// stay at 4 (the slice keeps the plan's cores; memory below still floors at 2)
	cl = newCluster("4", "768", 4, 50, []float64{0.2}, []float64{0.1})
	if _, _, ok := cl.dynamicShrinkTarget("cpu"); ok {
		t.Fatalf("cpu must never shrink under the plan (4 DBU), got a move")
	}
	// over the plan it still aligns down to the plan, not under: 8 cores over a 4 DBU plan -> 4
	cl = newCluster("8", "768", 4, 50, []float64{0.2}, []float64{0.1})
	if _, to, ok := cl.dynamicShrinkTarget("cpu"); !ok || to != "4" {
		t.Fatalf("8 cores over a 4 DBU plan must align to 4, got %s ok=%v", to, ok)
	}
	// memory keeps the undercommit floor: 4 DBU plan at 50% -> 2 DBU = 8192MB
	cl = newCluster("4", "16384", 4, 50, []float64{0.2}, []float64{0.1})
	if _, to, ok := cl.dynamicShrinkTarget("mem"); !ok || to != "8192" {
		t.Fatalf("memory keeps the undercommit floor (2 DBU = 8192MB), got %s ok=%v", to, ok)
	}
	// undercommit 0%: never under the plan (4)
	cl = newCluster("4", "768", 4, 0, []float64{0.2}, []float64{0.1})
	if _, _, ok := cl.dynamicShrinkTarget("cpu"); ok {
		t.Fatalf("0%% undercommit must keep the config at the plan")
	}
	// memory: 12288MB with a 0.6 DBU peak -> ceil(0.6/0.85) = 1 DBU = 4096MB (plan 1, 50%)
	cl = newCluster("2", "12288", 1, 50, []float64{0.1}, []float64{0.6})
	if from, to, ok := cl.dynamicShrinkTarget("mem"); !ok || from != "12288" || to != "4096" {
		t.Fatalf("12288MB at 0.6 DBU must align to 4096, got %s->%s ok=%v", from, to, ok)
	}
	// memory already under one DBU (768MB): the 1 DBU floor, nothing to shrink
	cl = newCluster("2", "768", 1, 50, []float64{0.1}, []float64{0.1})
	if _, _, ok := cl.dynamicShrinkTarget("mem"); ok {
		t.Fatalf("768MB is under the 1 DBU floor: no move")
	}
	// no consumed reading anywhere: no evidence, no move
	cl = newCluster("2", "768", 1, 50, nil, nil)
	cl.Servers = []*ServerMonitor{{URL: "db1:3306", State: stateMaster}}
	if _, _, ok := cl.dynamicShrinkTarget("cpu"); ok {
		t.Fatalf("no reading must mean no move")
	}
	// already aligned: shrinkAxisInPlan acts on nothing and does not stamp the cooldown
	cl = newCluster("1", "768", 1, 50, []float64{0.2}, []float64{0.1})
	if cl.shrinkAxisInPlan("cpu") || !cl.lastDynamicResize.IsZero() {
		t.Fatalf("already aligned: the shrink must be a no-op")
	}
}

// TestRaiseCPUToPlan: a config under the plan's cores is raised to the plan (and only to it),
// a config at or over the plan is left to the shrink / grow paths (#1903).
func TestRaiseCPUToPlan(t *testing.T) {
	newCluster := func(cores string, planDbu int) *Cluster {
		cl := &Cluster{Name: "t", resources: NewResourceManager(), Conf: &config.Config{}}
		cl.Conf.ProvCores = cores
		cl.Conf.ProvMem = "768"
		cl.Conf.ProvDbDbu = planDbu
		// SetDBCores without the live resize stamps a reprov cookie in each datadir
		cl.Servers = []*ServerMonitor{{URL: "db:3306", State: stateMaster, ClusterGroup: cl, Datadir: t.TempDir()}}
		return cl
	}
	cl := newCluster("1", 2)
	if !cl.raiseCPUToPlan() || cl.Conf.ProvCores != "2" || cl.lastDynamicResize.IsZero() {
		t.Fatalf("1 core under a 2 DBU plan must be raised to 2, got %s", cl.Conf.ProvCores)
	}
	cl = newCluster("2", 2)
	if cl.raiseCPUToPlan() || cl.Conf.ProvCores != "2" {
		t.Fatalf("at the plan: no move")
	}
	cl = newCluster("4", 2)
	if cl.raiseCPUToPlan() || cl.Conf.ProvCores != "4" {
		t.Fatalf("over the plan: the raise never touches it (shrink aligns it down to the plan)")
	}
	cl = newCluster("1", 0)
	if cl.raiseCPUToPlan() {
		t.Fatalf("no plan: no move")
	}
}

// TestUndercommitFloorDBU pins the floor formula next to the ceiling one.
func TestUndercommitFloorDBU(t *testing.T) {
	cases := []struct {
		plan float64
		pct  int
		want float64
	}{
		{1, 50, 1}, {2, 50, 1}, {3, 50, 1}, {4, 50, 2}, {4, 0, 4}, {4, 100, 1}, {0, 50, 1}, {10, 10, 9},
	}
	for _, c := range cases {
		if got := UndercommitFloorDBU(c.plan, c.pct); got != c.want {
			t.Errorf("UndercommitFloorDBU(%v, %d) = %v, want %v", c.plan, c.pct, got, c.want)
		}
	}
}

// prov-proxy-disk-size carries its unit: "20G" renders 20g, a bare "20" too, junk 1g (#1897, proxy side).
func TestProvProxyDiskSizeForOpenSVC(t *testing.T) {
	for in, want := range map[string]string{"20G": "20g", "20": "20g", "1536M": "1g", "x": "1g", "": "1g"} {
		cl := &Cluster{Name: "t", Conf: &config.Config{ProvProxDisk: in}}
		if got := cl.provProxyDiskSizeForOpenSVC(); got != want {
			t.Errorf("%q: got %s want %s", in, got, want)
		}
	}
}

// ArmOpenSVCPGCap arms the cookie only where the cap lives on the om3 PG slice: OpenSVC
// without the collector API and without the docker run-arg limit (PR #1899 review).
func TestArmOpenSVCPGCap(t *testing.T) {
	mk := func(orch string, dockerLimit bool) *ServerMonitor {
		cl := &Cluster{Name: "t", Conf: &config.Config{ProvOrchestrator: orch, ProvDBDockerRunArgsLimit: dockerLimit}}
		return &ServerMonitor{URL: "db:3306", ClusterGroup: cl, Datadir: t.TempDir()}
	}
	s := mk(config.ConstOrchestratorOpenSVC, false)
	s.ArmOpenSVCPGCap()
	if !s.hasCookie(cookiePGCapPending) {
		t.Fatalf("om3 with the cap on the slice: the cookie must be armed")
	}
	for _, s := range []*ServerMonitor{mk(config.ConstOrchestratorOpenSVC, true), mk(config.ConstOrchestratorKubernetes, false)} {
		s.ArmOpenSVCPGCap()
		if s.hasCookie(cookiePGCapPending) {
			t.Fatalf("docker run-arg limit or another orchestrator: never armed")
		}
	}
}

// TestDynamicShrinkWaitsForRestore (#2557): no resource shrink while a server of the cluster is
// reseeded or restored. A CPU shrink fired during a restore: its consumption is not the load to
// size for, and a cap lowered under it slows it down or stops it.
func TestDynamicShrinkWaitsForRestore(t *testing.T) {
	newCluster := func() (*Cluster, *ServerMonitor) {
		cl := &Cluster{Name: "t", resources: NewResourceManager(), Conf: &config.Config{}}
		cl.Conf.ProvCores = "2"
		cl.Conf.ProvMem = "768"
		cl.Conf.ProvIops = "800"
		cl.Conf.ProvDisk = "2"
		cl.Conf.ProvDbDbu = 1
		cl.Conf.ProvDBCapSafetyPct = 15
		cl.Conf.ProvDBUndercommitPct = 50
		cl.Conf.ScaleDownConfigInPlanSpeed = "1m" // the instant under-use is the decision
		sv := &ServerMonitor{URL: "db1:3306", State: stateSlave, ClusterGroup: cl, Datadir: t.TempDir(),
			DBUConsumed: &DBUReading{DbuCpu: 0.2, DbuMem: 0.15}, ResourceConsumedUnderConfigAxes: []string{"cpu"}}
		cl.Servers = []*ServerMonitor{sv}
		return cl, sv
	}
	cl, _ := newCluster()
	cl.driveDynamicShrink()
	if cl.Conf.ProvCores != "1" {
		t.Fatalf("control: an idle 2-core config over a 1 DBU plan is shrunk to 1, got %s", cl.Conf.ProvCores)
	}

	cl, sv := newCluster()
	sv.SetInReseedBackup("reseedmariabackup")
	if got := cl.restoreInFlight(); got != sv.URL {
		t.Fatalf("a reseeding server is a restore in flight, got %q", got)
	}
	cl.driveDynamicShrink()
	if cl.Conf.ProvCores != "2" || !cl.lastDynamicResize.IsZero() {
		t.Fatalf("no shrink while a reseed runs: cores %s, cooldown stamped %v", cl.Conf.ProvCores, !cl.lastDynamicResize.IsZero())
	}
	sv.SetInReseedBackup("")
	sv.beginReseedProgress(&ReseedProgress{Backup: "direct stream from db2:3306"}, 0)
	cl.driveDynamicShrink()
	if cl.Conf.ProvCores != "2" {
		t.Fatalf("no shrink while a restore streams: cores %s", cl.Conf.ProvCores)
	}
	sv.stopReseedProgress()
	if got := cl.restoreInFlight(); got != "" {
		t.Fatalf("no restore any more, got %q", got)
	}
	cl.driveDynamicShrink()
	if cl.Conf.ProvCores != "1" {
		t.Fatalf("once the restore is over the shrink goes on, got %s", cl.Conf.ProvCores)
	}
}
