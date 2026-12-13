// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"sort"
	"time"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/graphite"
)

// The cluster's side of billing: it knows its plans and what it really holds per unit
// family, and who sponsors it; it pushes that to the ResourceManager every tick, which
// prices it and keeps the month statement (resource_manager_billing.go).

// BillingUsage is the plan and the billable units of the five families at this tick: the
// database technical plan against the DBU the servers really use (databaseUnits, unit
// monitoring), and the four unit objects the cluster already maintains.
func (cluster *Cluster) BillingUsage() []UnitUsage {
	plan := float64(cluster.GetPlanDbu())
	billable := cluster.databaseUnits(plan)
	// Prices: the ResourceManager's price list, the instance's one, the same its unit
	// readings price with (never the cluster's copy of a server-scope setting).
	c := cluster.Conf
	pr := cluster.unitPrices()
	over, under := pr.OverPct, pr.UnderPct
	out := []UnitUsage{{Family: BillingFamilyDatabase, Unit: "DBU", Plan: plan, Billable: billable, Priced: true,
		UnitPrice: pr.DBU, OverPct: over, UnderPct: under}}
	st := UnitUsage{Family: BillingFamilyStateful, Unit: "DBU", Priced: true, UnitPrice: pr.DBU, OverPct: over, UnderPct: under}
	if b := cluster.StatefulUnits; b != nil {
		st.Plan, st.Billable = float64(b.Plan), float64(b.BillableUnits)
		if b.UnitPrice > 0 {
			st.UnitPrice, st.OverPct, st.UnderPct = b.UnitPrice, b.OverPricePct, b.UnderPricePct
		}
	}
	co := UnitUsage{Family: BillingFamilyCompute, Unit: "APU", Priced: true, UnitPrice: pr.APU, OverPct: over, UnderPct: under}
	if b := cluster.ComputeUnits; b != nil {
		co.Plan, co.Billable = float64(b.Plan), float64(b.BillableUnits)
		if b.UnitPrice > 0 {
			co.UnitPrice, co.OverPct, co.UnderPct = b.UnitPrice, b.OverPricePct, b.UnderPricePct
		}
	}
	bk := UnitUsage{Family: BillingFamilyBackup, Unit: "BKU", Priced: true, UnitPrice: pr.BKU, OverPct: over, UnderPct: under}
	if b := cluster.BackupUnits; b != nil {
		// The units really consumed, not BilledUnits (floored at the plan): the ledger
		// derives the over-commit AND the under-commit from plan vs consumed, so the
		// unused BKU is credited like the other families (Stéphane 2026-10-02).
		bk.Plan, bk.Billable = float64(b.Plan), float64(b.ConsumedUnits)
		if b.UnitPrice > 0 {
			bk.UnitPrice, bk.OverPct, bk.UnderPct = b.UnitPrice, b.OverPricePct, b.UnderPricePct
		}
	}
	// Archives: priced unless the client brought its own storage; before the first
	// reading of the day there are no units yet, the price still shows.
	ar := UnitUsage{Family: BillingFamilyArchive, Unit: "BAU", NoPlan: true, Priced: !c.Cloud18MarketplaceBAUClientStorage, UnitPrice: pr.BAU}
	if b := cluster.BackupArchiveUnits; b != nil {
		ar.Billable, ar.Priced = float64(b.BilledUnits), b.Priced
		if b.UnitPrice > 0 {
			ar.UnitPrice = b.UnitPrice
		}
	}
	out = append(out, st, co, bk, ar)
	if gw, ok := cluster.gatewayUsage(pr); ok {
		out = append(out, gw)
	}
	return out
}

// databaseUnits is the database family's DBU at this tick, as unit monitoring measures it
// against the technical plan (what the cluster is sized and reserved for), by the rule the
// compute (APU) and stateful (DBU) families already follow (computeUnitBilling): each running
// server counts max(1, ceil(measured DBU)), a server that is down (IsDown: failed, suspect or
// error-auth) counts 0, and an unprovisioned cluster holds nothing, so 0. The technical plan
// left unused is the unused-plan credit (under the technical plan), the DBU above it is
// over-commit (over the technical plan).
//
// The measured DBU is the server's last sensor reading (peak of the four axes over its
// window). A running server without a fresh reading (no sensor push, or one older than the
// freshness window) is not measured: it counts its share of the technical plan (plan /
// servers), so a silent sensor shows neither an unused-plan credit nor DBU over the technical
// plan (F5: no reading is never read as "idle"). The configured size (prov-db-*) is never
// counted: the dynamic resize keeps it at or above the technical plan (it never shrinks under
// it, #1903), so counting it could never show an unused plan and showed a grown but idle
// configuration as over-commit.
func (cluster *Cluster) databaseUnits(plan float64) float64 {
	if !cluster.IsProvision || len(cluster.Servers) == 0 {
		return 0
	}
	unmeasured := 0
	units := make([]apuBillingUnit, 0, len(cluster.Servers))
	for _, srv := range cluster.Servers {
		if srv == nil || srv.IsDown() {
			continue
		}
		r := srv.DBUConsumed
		if r == nil || srv.ResourceReadingStale() {
			unmeasured++
			continue
		}
		units = append(units, apuBillingUnit{Name: srv.URL, Floor: 1, Measured: r.Dbu})
	}
	return float64(computeUnitBilling(units, 0, 0, 0, 0).Billable) + float64(unmeasured)*plan/float64(len(cluster.Servers))
}

// BillingIdentity is who pays whom: the infrastructure's Cloud18 identity and the
// identities holding the sponsor role on the cluster (emails for SSO).
func (cluster *Cluster) BillingIdentity() ClusterIdentity {
	id := ClusterIdentity{Sponsors: []string{}}
	if c := cluster.Conf; c.Cloud18 && c.Cloud18Domain != "" {
		id.Partner = c.Cloud18Domain + "/" + c.Cloud18SubDomain + "-" + c.Cloud18SubDomainZone
	}
	for name, u := range cluster.GetAPIUsers() {
		if u.Roles[config.RoleSponsor] {
			id.Sponsors = append(id.Sponsors, name)
		}
	}
	sort.Strings(id.Sponsors)
	return id
}

// pushBillingUsage is the per-tick feed; returns the metrics to send with the batch.
func (cluster *Cluster) pushBillingUsage(now time.Time) []graphite.Metric {
	if cluster.resources == nil {
		return nil
	}
	return cluster.resources.RecordUsage(cluster.Name, cluster.BillingIdentity(), cluster.BillingUsage(), now)
}
