package cluster

import (
	"os"
	"strings"
	"testing"
)

// RollingRestart runs on Kubernetes the sequence it runs on OpenSVC for every replica and for the original
// primary: stop, wait until the monitor has seen the database Failed, refresh the definition, start and wait
// for the rejoin of the returning database, then synchronize. Since the cluster action workflow, the order
// lives in the workflow (cluster_action.go, tested with fakes in cluster_action_test.go) and the calls in the
// server member's primitives (cluster_action_members.go): this test reads both. The Kubernetes-only rolling
// pod replacement (K8SRestartDatabaseServiceWaitRejoin) has no way to tell the restarted database's rejoin
// from another one and completes on Pod Ready, before SQL is available: it must not come back.
func TestRollingRestartRunsTheSameSequenceOnEveryOrchestrator(t *testing.T) {
	read := func(name string) string {
		src, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		return string(src)
	}
	roll := read("cluster_roll.go")
	start := strings.Index(roll, "func (cluster *Cluster) RollingRestart() error {")
	end := strings.Index(roll, "func (cluster *Cluster) RollingOptimize()")
	if start < 0 || end < start {
		t.Fatal("RollingRestart not found in cluster_roll.go")
	}
	body := roll[start:end]
	if strings.Contains(body, "K8SRestartDatabaseServiceWaitRejoin") || strings.Contains(body, "ConstOrchestratorKubernetes") {
		t.Error("RollingRestart must not special-case Kubernetes: the stop, wait Failed, refresh, start sequence dispatches by orchestrator")
	}
	if !strings.Contains(body, "cluster.rollingWorkflow(a)") {
		t.Error("RollingRestart no longer runs the rolling workflow")
	}
	members := read("cluster_action_members.go")
	fn := func(name string) string {
		i := strings.Index(members, "func (m *serverActionMember) "+name+"(")
		if i < 0 {
			t.Fatalf("serverActionMember.%s not found", name)
		}
		j := strings.Index(members[i+1:], "\nfunc ")
		return members[i : i+1+j]
	}
	stop, act, startFn := fn("Stop"), fn("Act"), fn("Start")
	if strings.Contains(stop+act+startFn, "K8SRestartDatabaseServiceWaitRejoin") {
		t.Error("the server primitives must not use the Kubernetes pod replacement")
	}
	// Stop: freeze, stop, wait Failed, in that order
	pos := 0
	for _, step := range []string{"m.freeze(a)", "m.stopWhenIdle(stop)", "m.c.WaitDatabaseFailed(m.s)"} {
		i := strings.Index(stop[pos:], step)
		if i < 0 {
			t.Fatalf("serverActionMember.Stop: %s missing or out of order", step)
		}
		pos += i + len(step)
	}
	if !strings.Contains(act, "m.c.UpgradeDatabaseDeploymentOnStart(m.s, true)") {
		t.Error("serverActionMember.Act: the restart no longer refreshes the definition with the image kept")
	}
	if !strings.Contains(startFn, "m.c.StartDatabaseWaitRejoin(m.s)") || !strings.Contains(startFn, "defer m.unfreeze(a)") {
		t.Error("serverActionMember.Start: the start with the rejoin wait, or the unfreeze, is missing")
	}
	// the replicas and the original primary synchronize after their cycle
	wf := read("cluster_action.go")
	if strings.Count(wf, "w.host.syncToMaster(") < 2 {
		t.Error("the rolling workflow lost the sync of the replicas or of the original primary")
	}
}

// The definition refresh of Kubernetes patches the pod template and must find the Deployment at zero replicas:
// the sequence above stops the database (scale to zero) and waits for the monitor to see it Failed first.
func TestK8SDefinitionRefreshNeedsZeroReplicasSoItFollowsTheStop(t *testing.T) {
	src, err := os.ReadFile("prov_k8s_db.go")
	if err != nil {
		t.Fatal(err)
	}
	text := string(src)
	i := strings.Index(text, "func (cluster *Cluster) k8sUpdateDatabaseServiceConfigWithClientImage(")
	if i < 0 {
		t.Fatal("k8sUpdateDatabaseServiceConfigWithClientImage not found")
	}
	if !strings.Contains(text[i:i+3000], "is not scaled to 0 replicas") {
		t.Error("the Kubernetes definition refresh no longer refuses a Deployment that is not at zero replicas")
	}
	stop := text[strings.Index(text, "func (cluster *Cluster) k8sStopDatabaseServiceWithClient("):]
	if !strings.Contains(stop[:400], `{"spec":{"replicas":0}}`) {
		t.Error("the Kubernetes Stop no longer scales the Deployment to zero")
	}
}
