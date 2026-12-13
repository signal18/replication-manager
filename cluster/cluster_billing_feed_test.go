// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"testing"
	"time"

	"github.com/signal18/replication-manager/config"
)

// dbuBillingCluster is a cluster with a 36 EUR DBU at 150% over / 80% under and the given
// database plan; servers are added by the test.
func dbuBillingCluster(t *testing.T, plan int, provisioned bool) (*Cluster, *ResourceManager) {
	t.Helper()
	m := NewResourceManager()
	m.SetPrices(BillingPrices{DBU: 36, APU: 20, BKU: 26, BAU: 2, OverPct: 150, UnderPct: 80})
	if err := m.SetBillingDir(t.TempDir(), nil); err != nil {
		t.Fatal(err)
	}
	c := &Cluster{Name: "belair", Conf: &config.Config{ProvServicePlanDbu: plan, ProvCores: "8", ProvMem: "32768"}}
	c.IsProvision = provisioned
	c.SetResourceManager(m)
	return c, m
}

func dbuServer(c *Cluster, name, state string, measured float64, age time.Duration) *ServerMonitor {
	s := &ServerMonitor{Name: name, Host: name, Port: "3306", URL: name + ":3306", State: state, ClusterGroup: c}
	if measured >= 0 {
		s.DBUConsumed = &DBUReading{Dbu: measured, ReceivedAt: time.Now().Add(-age)}
	}
	c.Servers = append(c.Servers, s)
	return s
}

// databaseRow pushes one tick of BillingUsage through the ledger and returns the database row.
func databaseRow(t *testing.T, c *Cluster, m *ResourceManager) UnitBillingRow {
	t.Helper()
	now := time.Now().UTC()
	m.RecordUsage(c.Name, c.BillingIdentity(), c.BillingUsage(), now)
	st, err := m.Statement("", now)
	if err != nil {
		t.Fatal(err)
	}
	cs := st.Clusters[c.Name]
	if cs == nil {
		t.Fatal("no statement row for the cluster")
	}
	for _, u := range cs.Units {
		if u.Family == BillingFamilyDatabase {
			return u
		}
	}
	t.Fatal("no database row")
	return UnitBillingRow{}
}

// An unprovisioned cluster holds nothing: 0 DBU billable, its whole plan credited at 80%.
func TestDatabaseBillingUnprovisionedCreditsThePlan(t *testing.T) {
	c, m := dbuBillingCluster(t, 3, false)
	row := databaseRow(t, c, m)
	if row.Plan != 3 || row.Billable != 0 || row.UnderCommit != 3 || row.OverCommit != 0 {
		t.Fatalf("plan 3, billable 0, under 3: %+v", row)
	}
	if !near(row.UnderCredit, 3*36*0.8) || !near(row.Rate, 3*36-3*36*0.8) {
		t.Fatalf("credit 3 x 36 x 0.8 = 86.4, rate 21.6: %+v", row)
	}
}

// A provisioned cluster whose servers are all down bills 0 DBU, like an unprovisioned one.
func TestDatabaseBillingAllServersDown(t *testing.T) {
	c, m := dbuBillingCluster(t, 4, true)
	dbuServer(c, "db1", stateFailed, 2, 0)
	dbuServer(c, "db2", stateFailed, -1, 0)
	if row := databaseRow(t, c, m); row.Billable != 0 || !near(row.UnderCredit, 4*36*0.8) {
		t.Fatalf("no running server: billable 0, plan credited: %+v", row)
	}
}

// Running under the plan: each running server bills max(1, ceil(measured)), the rest of the
// plan is credited. The configured size (8 cores / 32 GB here, far above the plan) is never
// billed: an idle grown configuration is not over-commit.
func TestDatabaseBillingRunningBelowPlanIsCredited(t *testing.T) {
	c, m := dbuBillingCluster(t, 6, true)
	dbuServer(c, "db1", stateMaster, 0.4, 0)
	dbuServer(c, "db2", stateSlave, 1.6, 0)
	row := databaseRow(t, c, m)
	if row.Billable != 3 || row.OverCommit != 0 || row.UnderCommit != 3 {
		t.Fatalf("1 + 2 = 3 billable against plan 6: %+v", row)
	}
	if !near(row.UnderCredit, 3*36*0.8) || !near(row.Rate, 6*36-3*36*0.8) {
		t.Fatalf("credit 3 x 36 x 0.8: %+v", row)
	}
}

// Measured use above the plan is over-commit at the surcharge.
func TestDatabaseBillingOverPlanIsOverCommit(t *testing.T) {
	c, m := dbuBillingCluster(t, 6, true)
	dbuServer(c, "db1", stateMaster, 4.2, 0)
	dbuServer(c, "db2", stateSlave, 3.1, 0)
	row := databaseRow(t, c, m)
	if row.Billable != 9 || row.OverCommit != 3 || row.UnderCommit != 0 {
		t.Fatalf("5 + 4 = 9 billable against plan 6: %+v", row)
	}
	if !near(row.OverCost, 3*36*2.5) || row.UnderCredit != 0 {
		t.Fatalf("over 3 x 36 x 2.5: %+v", row)
	}
}

// A running server with no reading, or a stale one, counts its share of the plan (no credit,
// no over-commit on a silent sensor); a down server counts 0 whatever its last reading.
func TestDatabaseBillingUnmeasuredAndDownServers(t *testing.T) {
	c, _ := dbuBillingCluster(t, 8, true)
	dbuServer(c, "db1", stateMaster, -1, 0)              // never measured: plan share 2
	dbuServer(c, "db2", stateSlave, 5, 10*time.Minute)   // stale: plan share 2
	dbuServer(c, "db3", stateFailed, 5, 0)               // down: 0
	dbuServer(c, "db4", stateSlave, 0.3, 30*time.Second) // fresh: max(1, ceil) = 1
	if got := c.databaseBillable(float64(c.GetPlanDbu())); got != 5 {
		t.Fatalf("2 + 2 + 0 + 1 = 5, got %v", got)
	}
	// a cluster whose sensors are all silent bills exactly its plan
	c2, m2 := dbuBillingCluster(t, 6, true)
	dbuServer(c2, "db1", stateMaster, -1, 0)
	dbuServer(c2, "db2", stateSlave, -1, 0)
	if row := databaseRow(t, c2, m2); row.Billable != 6 || row.UnderCredit != 0 || row.OverCost != 0 {
		t.Fatalf("unmeasured cluster bills its plan, no credit, no over: %+v", row)
	}
	// a plan that does not divide by the servers: the shares still add up to the plan
	c3, m3 := dbuBillingCluster(t, 5, true)
	for _, n := range []string{"db1", "db2", "db3"} {
		dbuServer(c3, n, stateSlave, -1, 0)
	}
	if row := databaseRow(t, c3, m3); !near(row.Billable, 5) || row.UnderCredit != 0 || row.OverCost != 0 {
		t.Fatalf("plan 5 on 3 unmeasured servers bills 5: %+v", row)
	}
	// every split of a plan over unmeasured servers adds up to exactly the plan
	for _, pc := range [][2]int{{7, 3}, {10, 7}, {1, 3}, {5, 3}} {
		cp, _ := dbuBillingCluster(t, pc[0], true)
		for i := 0; i < pc[1]; i++ {
			dbuServer(cp, string(rune('a'+i)), stateSlave, -1, 0)
		}
		if got := cp.databaseBillable(float64(pc[0])); got != float64(pc[0]) {
			t.Fatalf("plan %d on %d unmeasured servers bills %v, want exactly the plan", pc[0], pc[1], got)
		}
	}
	// a provisioned cluster without servers bills 0; a fresh 0 or 2.0 reading bills 1 and 2
	c4, _ := dbuBillingCluster(t, 4, true)
	if got := c4.databaseBillable(4); got != 0 {
		t.Fatalf("no server: 0, got %v", got)
	}
	dbuServer(c4, "db1", stateMaster, 0, 0)
	dbuServer(c4, "db2", stateSlave, 2.0, 0)
	if got := c4.databaseBillable(4); got != 3 {
		t.Fatalf("floor 1 + exact 2 = 3, got %v", got)
	}
}
