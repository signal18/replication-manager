package server

import (
	"testing"
	"time"

	"github.com/signal18/replication-manager/cluster"
	"github.com/signal18/replication-manager/config"
)

// Deleting a cluster gives its room back to the pool at once: its servers' and apps' plans
// and its BKU plan leave the ledger (they stayed there until the next restart, on every
// instance, as the deleted cluster's monitor loop that cleared them is stopped).
func TestDeleteClusterReleasesItsPlans(t *testing.T) {
	rm := cluster.NewResourceManager()
	rm.SetQuotaPct(50)
	rm.SetInfraCapacity(&cluster.AgentCapacity{Cores: 28, MemMB: 159944, DiskGB: 849, Iops: 20000})
	now := time.Now()
	dbu := rm.Ratios(cluster.ProfileDatabase)
	plan := func(c, srv string, n float64) {
		r := rm.ComputeUsedDBU(now, now, int64(n*dbu.MemMBPerUnit)*1024*1024, n*dbu.CoresPerUnit, n*dbu.IopsPerUnit, int64(n*dbu.DiskGBPerUnit)*1024*1024*1024)
		rm.SetPlan(cluster.ResourceKey{Cluster: c, Server: srv}, &r)
	}
	apu := rm.Ratios(cluster.ProfileCompute)
	r := rm.ComputeUsedAPU(now, now, int64(apu.MemMBPerUnit)*1024*1024, apu.CoresPerUnit, int64(apu.DiskGBPerUnit)*1024*1024*1024)
	rm.SetAppPlan(cluster.AppKey{Cluster: "old", App: "proxysql1", Kind: cluster.KindApp}, &r)
	for _, s := range []string{"db1", "db2", "db3"} {
		plan("old", s, 1)
	}
	plan("kept", "db1", 3)
	plan("kept", "db2", 3)
	rm.SetStoragePlan("old", 2)
	rm.SetBorrowed("old", "db", cluster.PhysicalUsage{CpuCores: 1})

	before := rm.Ledger()
	if before.ReservedUnits.Dbu != 9 || before.ReservedUnits.Apu != 1 || before.ReservedUnits.Bku != 2 {
		t.Fatalf("precondition: reserved %+v, want 9 DBU 1 APU 2 BKU", before.ReservedUnits)
	}
	repman := &ReplicationManager{
		Clusters:        map[string]*cluster.Cluster{},
		Conf:            &config.Config{WorkingDir: t.TempDir()},
		resourceManager: rm,
	}
	repman.DeleteCluster("old")

	after := rm.Ledger()
	if after.ReservedUnits.Dbu != 6 || after.ReservedUnits.Apu != 0 || after.ReservedUnits.Bku != 0 {
		t.Fatalf("after delete: reserved %+v, want only the kept cluster's 6 DBU", after.ReservedUnits)
	}
	if got := after.PlanPotUnits.Dbu - before.PlanPotUnits.Dbu; got < 3 {
		t.Fatalf("the pool got %.2f DBU back, want at least the 3 DBU of the deleted cluster", got)
	}
	if after.Borrowed.Cores != 0 {
		t.Fatalf("the deleted cluster's borrow is still counted: %v cores", after.Borrowed.Cores)
	}
	if rm.GetPlan(cluster.ResourceKey{Cluster: "kept", Server: "db1"}) == nil {
		t.Fatal("another cluster's plan was dropped")
	}
}
