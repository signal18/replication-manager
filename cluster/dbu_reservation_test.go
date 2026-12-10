package cluster

import (
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/signal18/replication-manager/config"
)

// testDBURatio is a Database ratio no path can hard-code (2 cores / 3 GB / 7 GB / 500 iops per
// DBU): a path that multiplies its own constants, or reads a ratio and multiplies it in its own
// way, gives other axes than DBUReservation and fails below.
var testDBURatio = UnitRatios{CoresPerUnit: 2, MemMBPerUnit: 3072, DiskGBPerUnit: 7, IopsPerUnit: 500}

func testDBUManager() *ResourceManager {
	m := NewResourceManager()
	m.SetProfileRatios(ProfileDatabase, testDBURatio)
	return m
}

// capacityOf is an infrastructure exactly the size of p, quota 100 %: the plan pot is p.
func capacityOf(m *ResourceManager, p PhysicalUsage) {
	m.SetQuotaPct(100)
	m.SetInfraCapacity(&AgentCapacity{Cores: p.CpuCores, MemMB: float64(p.MemBytes) / (1024 * 1024),
		DiskGB: float64(p.DiskBytes) / (1024 * 1024 * 1024), Iops: p.IoIops})
}

// One DBU definition: every path that reserves, checks or records DBU gives, for N DBU, the axes
// DBUReservation(N) gives, and DBUReservation(N) is N times the ratio on every axis, io included.
func TestDBUReservationIsTheOneDefinition(t *testing.T) {
	for _, n := range []int{1, 2, 3} {
		t.Run(strconv.Itoa(n)+"DBU", func(t *testing.T) {
			now := time.Now()
			m := testDBUManager()
			wd := m.DBUReservation(now, float64(n))
			want := wd.Physical()
			N := float64(n)
			if want.CpuCores != 2*N || want.MemBytes != int64(3072*N)*1024*1024 || want.DiskBytes != int64(7*N)*1024*1024*1024 || want.IoIops != 500*N {
				t.Fatalf("DBUReservation(%d) = %+v, want %v x the ratio on every axis", n, want, N)
			}
			if d := m.DBUReservation(now, N); d.Dbu != N {
				t.Fatalf("DBUReservation(%d) records %v DBU", n, d.Dbu)
			}

			// The database plan (RefreshDBUPlan).
			cl := &Cluster{Name: "db", resources: m, IsProvision: true, Conf: &config.Config{ProvDbDbu: n}}
			cl.Servers = []*ServerMonitor{{URL: "db1:3306", ClusterGroup: cl, Datadir: t.TempDir()}}
			cl.RefreshDBUPlan()
			if got := m.GetPlan(ResourceKey{Cluster: "db", Server: "db1:3306"}).Physical(); got != want {
				t.Fatalf("database plan record = %+v, want %+v", got, want)
			}

			// The stateful app plan (RefreshComputePlanAPU through appPlanReservation): a shape of
			// 2N cores is N DBU at this ratio, and those N DBU reserve what any N DBU reserve.
			sm := testDBUManager()
			st := &Cluster{Name: "apps", resources: sm, IsProvision: true, Conf: &config.Config{}}
			appcnf := &config.AppConfig{ProvAppCpuCores: strconv.Itoa(2 * n), ProvAppMem: "1024", ProvAppDisk: "1",
				ProvAppHATopology: "failover", AppStateful: true, Deployment: config.NewDeploymentConfig()}
			st.Apps = []*App{{Name: "minio", Mutex: &sync.Mutex{}, AppConfig: appcnf}}
			st.RefreshComputePlanAPU()
			if got := sm.GetStatefulPlan(AppKey{Cluster: "apps", App: "minio", Kind: KindApp}).Physical(); got != want {
				t.Fatalf("stateful app plan record = %+v, want %+v", got, want)
			}

			// The gates (CanPlanIncrease, CanBorrow, the stateful app add) and the ledger's DBU pot,
			// on an infrastructure exactly N DBU large: N fit, N DBU with one iops less do not.
			for _, short := range []bool{false, true} {
				g := testDBUManager()
				p := want
				if short {
					p.IoIops--
				}
				capacityOf(g, p)
				gc := &Cluster{Name: "apps", resources: g, Conf: &config.Config{}}
				planOK, _ := g.CanPlanIncrease("", ProfileDatabase, N)
				borrowOK, _ := g.CanBorrow("", ProfileDatabase, N)
				appOK, _ := gc.appPlanIncreaseAllowed(appcnf, nil)
				if planOK == short || borrowOK == short || appOK == short {
					t.Fatalf("short of 1 iops=%v: plan gate %v, borrow gate %v, stateful app gate %v", short, planOK, borrowOK, appOK)
				}
				if pot := g.Ledger().PlanPotUnits.Dbu; !short && (pot < N-1e-9 || pot > N+1e-9) {
					t.Fatalf("ledger DBU pot = %v, want %v", pot, N)
				}
			}

			// The DB resource aligned to the plan, the container caps, the dynamic steps (1 DBU).
			cl.alignDBResourceToPlan(n)
			memMB, _ := config.ParseUnitMeasurementToInt("M,bytes,required", cl.Conf.ProvMem, true)
			diskGB, _ := config.ParseUnitMeasurementToInt("G,bytes,required", cl.Conf.ProvDisk, true)
			if cl.Conf.ProvCores != strconv.Itoa(int(want.CpuCores)) || int64(memMB)*1024*1024 != want.MemBytes ||
				int64(diskGB)*1024*1024*1024 != want.DiskBytes || cl.Conf.ProvIops != strconv.Itoa(int(want.IoIops)) {
				t.Fatalf("aligned resource %s cores / %s / %s / %s iops, want %+v", cl.Conf.ProvCores, cl.Conf.ProvMem, cl.Conf.ProvDisk, cl.Conf.ProvIops, want)
			}
			if got := cl.GetDBContainerCPUCapCores(); got != want.CpuCores {
				t.Fatalf("container cpu cap = %v, want %v", got, want.CpuCores)
			}
			if got := cl.GetDBContainerMemoryCapMB(); int64(got)*1024*1024 != want.MemBytes {
				t.Fatalf("container memory cap = %v MB, want %v bytes", got, want.MemBytes)
			}
			od := m.DBUReservation(now, 1)
			one := od.Physical()
			c, mb := cl.dbuRatioInts()
			if float64(c) != one.CpuCores || int64(mb)*1024*1024 != one.MemBytes ||
				int64(cl.dbuDiskGBPerUnit())*1024*1024*1024 != one.DiskBytes || float64(cl.dbuIopsPerUnit()) != one.IoIops {
				t.Fatalf("dynamic step %d cores / %d MB / %d GB / %d iops, want %+v", c, mb, cl.dbuDiskGBPerUnit(), cl.dbuIopsPerUnit(), one)
			}
		})
	}
}

// A stateful app of N DBU reserves N x 1000 iops at the default ratio, in the add gate AND in the
// record; with the io pot exhausted it is refused in the app's words, while a stateless app (APU,
// no iops) still fits.
func TestStatefulAppReservesDBUIops(t *testing.T) {
	now := time.Now()
	for _, n := range []int{1, 2} {
		m := NewResourceManager()
		cl := &Cluster{Name: "apps", resources: m, IsProvision: true, Conf: &config.Config{}}
		stateful := &config.AppConfig{AppHost: "app1", AppPort: "80", ProvAppMem: "1024", ProvAppCpuCores: strconv.Itoa(n),
			ProvAppDisk: "10", ProvAppHATopology: "failover", AppStateful: true, Deployment: config.NewDeploymentConfig()}
		d, _ := cl.appPlanReservation(now, stateful, 1)
		if d == nil || d.Dbu != float64(n) || d.IoMaxIops != float64(n)*1000 {
			t.Fatalf("%d DBU stateful app reservation = %+v, want %d DBU and %d iops", n, d, n, n*1000)
		}
		cl.Apps = []*App{{Name: "minio", Mutex: &sync.Mutex{}, AppConfig: stateful}}
		cl.RefreshComputePlanAPU()
		if r := m.GetStatefulPlan(AppKey{Cluster: "apps", App: "minio", Kind: KindApp}); r == nil || r.IoMaxIops != float64(n)*1000 {
			t.Fatalf("%d DBU stateful app record = %+v, want %d iops", n, r, n*1000)
		}
	}

	// io is the only exhausted axis: quota 10 % of 10000 iops, one database DBU sold.
	m := NewResourceManager()
	m.SetQuotaPct(10)
	m.SetInfraCapacity(&AgentCapacity{Cores: 640, MemMB: 5760 * 1024, DiskGB: 40500, Iops: 10000})
	db := m.DBUReservation(now, 1)
	m.SetPlan(ResourceKey{Cluster: "c", Server: "db1"}, &db)
	if got := m.Ledger().PlanPot.Iops; got > 1e-9 {
		t.Fatalf("fixture: the io plan pot must be exhausted, %v free", got)
	}
	cl := &Cluster{Name: "t", resources: m, Conf: &config.Config{}}
	app := &config.AppConfig{AppHost: "app1", AppPort: "80", ProvAppMem: "1024", ProvAppCpuCores: "1", ProvAppDisk: "10"}
	if ok, why := cl.appPlanIncreaseAllowed(app, nil); !ok {
		t.Fatalf("a stateless app (APU, no iops) must fit: %s", why)
	}
	stateful := *app
	stateful.AppStateful = true
	ok, why := cl.appPlanIncreaseAllowed(&stateful, nil)
	if ok {
		t.Fatalf("io exhausted: a stateful app (1 DBU, 1000 iops) must be refused")
	}
	for _, want := range []string{"stateful app, counted in DBU: ", "1 more DBU", "io:"} {
		if !strings.Contains(why, want) {
			t.Fatalf("refusal %q lacks %q", why, want)
		}
	}
	if strings.Contains(why, "database") {
		t.Fatalf("refusal %q calls the app a database", why)
	}
	// cpu exhausted too: the stateless app is refused, in APU words.
	big := m.ComputeUsedDBU(now, now, 0, 64, 0, 0)
	m.SetPlan(ResourceKey{Cluster: "c", Server: "db2"}, &big)
	if ok, why := cl.appPlanIncreaseAllowed(app, nil); ok || !strings.Contains(why, "app, counted in APU: ") || !strings.Contains(why, "more APU") {
		t.Fatalf("cpu exhausted: a stateless app is refused in APU, got %v %q", ok, why)
	}
}
