// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.
package cluster

import (
	"fmt"
	"math"
	"time"
)

// The physical ledger (Stéphane 2026-09-28): DBU, APU and BKU are strongly correlated, they
// are the SAME metal projected through three ratios, so the free pot of one unit must be
// computed by subtracting what the OTHER units already hold. Two pots per axis, because a
// plan is a GUARANTEE and a borrowed resource is not:
//
//   plan pot        = capacity × quota − Σ plans (every cluster, every unit)
//                     what a PLAN INCREASE may still be admitted against; consumption plays
//                     no role, only other plans can bind a plan;
//   over-commit pot = capacity − Σ plans − Σ borrowed
//                     what an EXISTING plan may still grow into beyond itself: the space
//                     above the quota that no plan owns, lent, never sold.
//
// PRECEDENCE (documented rule): a plan increase always wins over borrowed resources. A plan
// admitted into the plan pot may drive the over-commit pot negative; the borrowed part must
// then give way (no further borrow is admitted, ProduceLedgerState raises the reclaim
// warning on the clusters that borrowed, and the dynamic driver's shrink path brings them
// back toward their plan). Neither pot ever reads consumption.
//
// CLUSTERS FOR SALE (#2144, applied to the ledger 2026-12-01): a cluster for sale
// (cloud18-shared) holds plans nobody bought yet. It keeps its floor (Cluster.PlanFloorUnits:
// 1 DBU per database node, 1 APU per proxy and per running app instance, an admin-locked plan
// whole, its BKU whole); its plan above that floor is RELEASABLE room. With
// cloud18-self-service-clusters-can-consume-for-sale on, both gates count it on top of their
// pot: plan room = plan pot + releasable, borrow room = over-commit pot + releasable. A
// cluster that is itself for sale never counts it (an offer does not grow on another offer's
// room). What a plan or a borrow takes from that room is a LOAN from the offer, not a sale:
// when the offer is sold (cloud18-shared off) or raises its plan, the releasable part
// shrinks and the precedence above applies, the real plan wins. A borrow then gives way like
// any borrow (Overdrawn on the borrow room, GWARN017, the shrink path); a plan sold on that
// room cannot shrink, so the state that says so (GWARN029, PlansOnForSale) names the offers
// that must be sold at their floor, and GWARN016 fires once the room is gone.
//
// Per unit, a pot is the smallest of its axes after the ratio (an axis with ratio 0 or an
// unknown capacity is excluded). Disk here is the NVMe class (DBU disk, backups, app disk);
// the archive class (BAU) has no capacity source yet, so no BAU pot is derived.

// LedgerAxes is a signed physical quantity per axis (a pot may be negative once a plan
// increase took precedence over borrowed resources).
type LedgerAxes struct {
	Cores     float64 `json:"cores"`
	MemBytes  float64 `json:"memBytes"`
	Iops      float64 `json:"iops"`
	DiskBytes float64 `json:"diskBytes"`
}

func (a LedgerAxes) sub(b LedgerAxes) LedgerAxes {
	return LedgerAxes{Cores: a.Cores - b.Cores, MemBytes: a.MemBytes - b.MemBytes, Iops: a.Iops - b.Iops, DiskBytes: a.DiskBytes - b.DiskBytes}
}

func (a LedgerAxes) add(b LedgerAxes) LedgerAxes {
	return LedgerAxes{Cores: a.Cores + b.Cores, MemBytes: a.MemBytes + b.MemBytes, Iops: a.Iops + b.Iops, DiskBytes: a.DiskBytes + b.DiskBytes}
}

// negative reports whether an axis the capacity knows is below zero.
func (a LedgerAxes) negative(capacity LedgerAxes) bool {
	return (capacity.Cores > 0 && a.Cores < 0) || (capacity.MemBytes > 0 && a.MemBytes < 0) ||
		(capacity.Iops > 0 && a.Iops < 0) || (capacity.DiskBytes > 0 && a.DiskBytes < 0)
}

func (a LedgerAxes) scale(f float64) LedgerAxes {
	return LedgerAxes{Cores: a.Cores * f, MemBytes: a.MemBytes * f, Iops: a.Iops * f, DiskBytes: a.DiskBytes * f}
}

func axesOf(p PhysicalUsage) LedgerAxes {
	return LedgerAxes{Cores: p.CpuCores, MemBytes: float64(p.MemBytes), Iops: p.IoIops, DiskBytes: float64(p.DiskBytes)}
}

// UnitPots is a pot projected into the three units sharing the metal.
type UnitPots struct {
	Dbu float64 `json:"dbu"`
	Apu float64 `json:"apu"`
	Bku float64 `json:"bku"`
}

// ResourceLedger is the infrastructure-wide physical ledger and its two pots.
type ResourceLedger struct {
	Known         bool       `json:"known"`
	QuotaPct      float64    `json:"quotaPct"`
	Capacity      LedgerAxes `json:"capacity"`      // the metal (agents summed, config override winning)
	Sellable      LedgerAxes `json:"sellable"`      // capacity × quota: what plans may add up to
	Reserved      LedgerAxes `json:"reserved"`      // Σ plans of every cluster, DBU + APU + BKU, physical
	Borrowed      LedgerAxes `json:"borrowed"`      // Σ resources granted above the plans (DB config over plan, BKU usage over plan)
	PlanPot       LedgerAxes `json:"planPot"`       // sellable − reserved
	OverCommitPot LedgerAxes `json:"overCommitPot"` // capacity − reserved − borrowed
	PlanPotUnits  UnitPots   `json:"planPotUnits"`  // plan pot per unit (smallest axis)
	BorrowPot     UnitPots   `json:"borrowPot"`     // over-commit pot per unit (smallest axis)
	ReservedUnits UnitPots   `json:"reservedUnits"` // Σ plans per unit, as sold (DBU, APU, BKU)
	Overdrawn     bool       `json:"overdrawn"`     // a borrow room axis is negative: borrowed resources must give way

	ConsumeForSale   bool                `json:"consumeForSale"`             // cloud18-self-service-clusters-can-consume-for-sale: the gates count ForSale
	ForSale          LedgerAxes          `json:"forSale"`                    // releasable physical room, whatever the switch
	ForSaleUnits     UnitPots            `json:"forSaleUnits"`               // releasable DBU and APU, as sold (BKU stays whole: 0)
	ForSaleByCluster map[string]UnitPots `json:"forSaleByCluster,omitempty"` // releasable DBU/APU per cluster for sale
	PlanRoom         LedgerAxes          `json:"planRoom"`                   // plan pot + ForSale when the switch is on, else the plan pot
	BorrowRoom       LedgerAxes          `json:"borrowRoom"`                 // over-commit pot + ForSale when the switch is on, else the over-commit pot
	PlanRoomUnits    UnitPots            `json:"planRoomUnits"`              // plan room per unit (smallest axis)
	BorrowRoomUnits  UnitPots            `json:"borrowRoomUnits"`            // borrow room per unit (smallest axis)
	PlansOnForSale   bool                `json:"plansOnForSale"`             // the plan pot is negative but the plan room is not: plans rest on room the offers still hold
}

// SetInfraCapacity records the infrastructure's physical capacity (the server assembles it
// from the agents and the resource-manager-infra-* overrides). nil clears it.
func (m *ResourceManager) SetInfraCapacity(c *AgentCapacity) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.infraCapacity = c
}

// SetStoragePlan records a cluster's BKU plan (prov-db-bku), in units.
func (m *ResourceManager) SetStoragePlan(clusterName string, units int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if units <= 0 {
		delete(m.storagePlan, clusterName)
		return
	}
	m.storagePlan[clusterName] = units
}

// SetBorrowed records the physical resources one cluster holds ABOVE its plan on one track
// ("db": the configured DB resources over the DBU plan; "bku": backup usage over the BKU
// plan). A zero usage clears the entry.
func (m *ResourceManager) SetBorrowed(clusterName, track string, p PhysicalUsage) {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := clusterName + "|" + track
	if p == (PhysicalUsage{}) {
		delete(m.borrowed, key)
		return
	}
	m.borrowed[key] = p
}

// SetForSale records whether a cluster is for sale (cloud18-shared, provisioned) and the DBU
// and APU it keeps at its floor (Cluster.ForSaleFloor); nil: not for sale. The ledger derives
// its releasable room from its own plans, so the figure never lags the plan.
func (m *ResourceManager) SetForSale(clusterName string, floor *UnitPots) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if floor == nil {
		delete(m.forSaleFloor, clusterName)
		return
	}
	if m.forSaleFloor == nil {
		m.forSaleFloor = make(map[string]UnitPots)
	}
	m.forSaleFloor[clusterName] = *floor
}

// SetConsumeForSale sets cloud18-self-service-clusters-can-consume-for-sale: on, the plan and
// borrow gates count the releasable room of the clusters for sale; off, only the pots.
func (m *ResourceManager) SetConsumeForSale(on bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.consumeForSale = on
}

// IsForSale reports whether the ledger holds the cluster as for sale.
func (m *ResourceManager) IsForSale(clusterName string) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	_, ok := m.forSaleFloor[clusterName]
	return ok
}

// forSaleReleasable is the room the clusters for sale hold above their floors (the caller
// holds m.mu): per cluster, the DBU plan of its servers and the APU plan of its proxies and
// apps minus the floor, and the physical share of those plans it stands for. A stateful app's
// DBU and the BKU plan are never releasable (the floor keeps them whole).
func (m *ResourceManager) forSaleReleasable() (axes LedgerAxes, units UnitPots, byCluster map[string]UnitPots) {
	for name, floor := range m.forSaleFloor {
		var dbu, apu float64
		var dbuAxes, apuAxes LedgerAxes
		for k, r := range m.plan {
			if k.Cluster == name && r != nil {
				dbu += r.Dbu
				dbuAxes = dbuAxes.add(axesOf(r.Physical()))
			}
		}
		for k, r := range m.appPlan {
			if k.Cluster == name && r != nil {
				apu += r.Apu
				apuAxes = apuAxes.add(axesOf(r.Physical()))
			}
		}
		rel := UnitPots{Dbu: math.Max(0, dbu-floor.Dbu), Apu: math.Max(0, apu-floor.Apu)}
		if rel.Dbu > 0 {
			axes = axes.add(dbuAxes.scale(rel.Dbu / dbu))
		}
		if rel.Apu > 0 {
			axes = axes.add(apuAxes.scale(rel.Apu / apu))
		}
		units.Dbu += rel.Dbu
		units.Apu += rel.Apu
		if byCluster == nil {
			byCluster = make(map[string]UnitPots)
		}
		byCluster[name] = rel
	}
	return axes, units, byCluster
}

// BorrowedByCluster is what a cluster holds above its plans, every track summed.
func (m *ResourceManager) BorrowedByCluster(clusterName string) PhysicalUsage {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var p PhysicalUsage
	for k, v := range m.borrowed {
		if len(k) > len(clusterName) && k[:len(clusterName)+1] == clusterName+"|" {
			p.add(v)
		}
	}
	return p
}

// unitAxes is one unit of a profile in physical terms (the caller holds m.mu).
func (m *ResourceManager) unitAxes(profile WorkloadProfile) LedgerAxes {
	return m.unitsAxes(profile, 1)
}

// unitsAxes is what `units` of a profile reserve in physical terms (the caller holds m.mu). A
// DBU goes through the one DBU definition (dbuReservationOf, DBUReservation's arithmetic); the
// APU and BKU keep their ratio times the units.
func (m *ResourceManager) unitsAxes(profile WorkloadProfile, units float64) LedgerAxes {
	r := m.ratios[profile]
	if profile == ProfileDatabase {
		d := dbuReservationOf(r, time.Time{}, units)
		return axesOf(d.Physical())
	}
	return LedgerAxes{Cores: r.CoresPerUnit, MemBytes: r.MemMBPerUnit * 1024 * 1024, Iops: r.IopsPerUnit, DiskBytes: r.DiskGBPerUnit * 1024 * 1024 * 1024}.scale(units)
}

// potUnits projects a physical pot into units of a profile: the smallest axis after the
// ratio, over the axes the profile uses and the capacity knows (capacity > 0).
func potUnits(pot, capacity, unit LedgerAxes) float64 {
	best := math.Inf(1)
	consider := func(p, c, u float64) {
		if u > 0 && c > 0 && p/u < best {
			best = p / u
		}
	}
	consider(pot.Cores, capacity.Cores, unit.Cores)
	consider(pot.MemBytes, capacity.MemBytes, unit.MemBytes)
	consider(pot.Iops, capacity.Iops, unit.Iops)
	consider(pot.DiskBytes, capacity.DiskBytes, unit.DiskBytes)
	if math.IsInf(best, 1) {
		return 0
	}
	return best
}

// Ledger computes the physical ledger from the manager's plans, borrows and capacity.
func (m *ResourceManager) Ledger() ResourceLedger {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var l ResourceLedger
	if m.infraCapacity == nil {
		return l
	}
	cap := axesOf(m.infraCapacity.Physical())
	if cap.Cores <= 0 && cap.MemBytes <= 0 && cap.DiskBytes <= 0 {
		return l
	}
	l.Known = true
	l.QuotaPct = m.quotaPct
	q := m.quotaPct / 100
	if q <= 0 || q > 1 {
		q = 1
	}
	l.Capacity = cap
	l.Sellable = cap.scale(q)

	var reserved, borrowed LedgerAxes
	for _, r := range m.plan {
		if r != nil {
			p := axesOf(r.Physical())
			reserved.Cores += p.Cores
			reserved.MemBytes += p.MemBytes
			reserved.Iops += p.Iops
			reserved.DiskBytes += p.DiskBytes
			l.ReservedUnits.Dbu += r.Dbu
		}
	}
	for _, r := range m.appPlan {
		if r != nil {
			p := axesOf(r.Physical())
			reserved.Cores += p.Cores
			reserved.MemBytes += p.MemBytes
			reserved.DiskBytes += p.DiskBytes
			l.ReservedUnits.Apu += r.Apu
		}
	}
	for _, r := range m.statefulPlan { // stateful apps: DBU pool, physical axes incl. io
		if r != nil {
			p := axesOf(r.Physical())
			reserved.Cores += p.Cores
			reserved.MemBytes += p.MemBytes
			reserved.Iops += p.Iops
			reserved.DiskBytes += p.DiskBytes
			l.ReservedUnits.Dbu += r.Dbu
		}
	}
	bkuUnit := m.unitAxes(ProfileStorage)
	for _, u := range m.storagePlan {
		reserved.DiskBytes += float64(u) * bkuUnit.DiskBytes
		l.ReservedUnits.Bku += float64(u)
	}
	for _, p := range m.borrowed {
		b := axesOf(p)
		borrowed.Cores += b.Cores
		borrowed.MemBytes += b.MemBytes
		borrowed.Iops += b.Iops
		borrowed.DiskBytes += b.DiskBytes
	}
	l.Reserved, l.Borrowed = reserved, borrowed
	l.PlanPot = l.Sellable.sub(reserved)
	l.OverCommitPot = cap.sub(reserved).sub(borrowed)

	dbu, apu := m.unitAxes(ProfileDatabase), m.unitAxes(ProfileCompute)
	l.PlanPotUnits = UnitPots{Dbu: potUnits(l.PlanPot, cap, dbu), Apu: potUnits(l.PlanPot, cap, apu), Bku: potUnits(l.PlanPot, cap, bkuUnit)}
	l.BorrowPot = UnitPots{Dbu: potUnits(l.OverCommitPot, cap, dbu), Apu: potUnits(l.OverCommitPot, cap, apu), Bku: potUnits(l.OverCommitPot, cap, bkuUnit)}

	l.ConsumeForSale = m.consumeForSale
	l.ForSale, l.ForSaleUnits, l.ForSaleByCluster = m.forSaleReleasable()
	l.PlanRoom, l.BorrowRoom = l.PlanPot, l.OverCommitPot
	if l.ConsumeForSale {
		l.PlanRoom, l.BorrowRoom = l.PlanPot.add(l.ForSale), l.OverCommitPot.add(l.ForSale)
	}
	l.PlanRoomUnits = UnitPots{Dbu: potUnits(l.PlanRoom, cap, dbu), Apu: potUnits(l.PlanRoom, cap, apu), Bku: potUnits(l.PlanRoom, cap, bkuUnit)}
	l.BorrowRoomUnits = UnitPots{Dbu: potUnits(l.BorrowRoom, cap, dbu), Apu: potUnits(l.BorrowRoom, cap, apu), Bku: potUnits(l.BorrowRoom, cap, bkuUnit)}
	// A borrow admitted on the offers' room gives way once that room is reclaimed (an offer
	// sold or raised): overdrawn is measured on the borrow room, not on the bare pot.
	l.Overdrawn = l.BorrowRoom.negative(cap)
	l.PlansOnForSale = l.ConsumeForSale && l.PlanPot.negative(cap) && !l.PlanRoom.negative(cap)
	return l
}

// fits reports whether a physical request fits a pot on every axis the capacity knows.
func fits(req, pot, capacity LedgerAxes) (bool, string) {
	check := func(r, p, c float64, axis, unit string) string {
		if c > 0 && r > 0 && r > p+1e-9 {
			return fmt.Sprintf("%s: %.2f %s asked, %.2f free", axis, r, unit, p)
		}
		return ""
	}
	if s := check(req.Cores, pot.Cores, capacity.Cores, "cpu", "cores"); s != "" {
		return false, s
	}
	if s := check(req.MemBytes/1024/1024, pot.MemBytes/1024/1024, capacity.MemBytes, "mem", "MB"); s != "" {
		return false, s
	}
	if s := check(req.Iops, pot.Iops, capacity.Iops, "io", "iops"); s != "" {
		return false, s
	}
	if s := check(req.DiskBytes/1024/1024/1024, pot.DiskBytes/1024/1024/1024, capacity.DiskBytes, "disk", "GB"); s != "" {
		return false, s
	}
	return true, ""
}

// gateRoom is the room a gate admits a request against: the pot, plus the releasable room of
// the clusters for sale when the switch is on and the requester is not itself for sale (an
// offer never grows on an offer's room). The returned note is what the refusal adds: the
// free part and the releasable part, in the profile's unit.
func (m *ResourceManager) gateRoom(l ResourceLedger, requester string, profile WorkloadProfile, pot LedgerAxes) (room LedgerAxes, note string) {
	m.mu.RLock()
	_, offer := m.forSaleFloor[requester]
	unit := m.unitAxes(profile)
	m.mu.RUnlock()
	if !l.ConsumeForSale || offer {
		return pot, ""
	}
	return pot.add(l.ForSale), fmt.Sprintf("%.2f %s free + %.2f %s releasable from clusters for sale",
		potUnits(pot, l.Capacity, unit), profile.Unit(), potUnits(l.ForSale, l.Capacity, unit), profile.Unit())
}

// CanPlanIncrease is the PLAN gate: may `units` more units of a profile be sold to requester
// (a cluster name; "" for a cluster not created yet)? They must fit the plan room, sellable
// minus every plan already sold, plus the releasable room of the clusters for sale (gateRoom),
// on every axis. An unknown capacity cannot gate (true). Consumption is never consulted: a
// plan is a guarantee and only other guarantees can bind it.
func (m *ResourceManager) CanPlanIncrease(requester string, profile WorkloadProfile, units float64) (bool, string) {
	l := m.Ledger()
	if !l.Known || units <= 0 {
		return true, ""
	}
	m.mu.RLock()
	req := m.unitsAxes(profile, units)
	m.mu.RUnlock()
	return m.planPotFits(l, requester, profile, units, req)
}

// CanPlanReserve is CanPlanIncrease for a reservation known by its physical shape (an app's
// declared shape, appPlanReservation) rather than by whole units of the profile: the shape is
// what the ledger will reserve, so it is what must fit. units names it in the refusal.
func (m *ResourceManager) CanPlanReserve(requester string, profile WorkloadProfile, units float64, p PhysicalUsage) (bool, string) {
	l := m.Ledger()
	if !l.Known {
		return true, ""
	}
	return m.planPotFits(l, requester, profile, units, axesOf(p))
}

// planPotFits is the plan gate's check and message, one for both callers.
func (m *ResourceManager) planPotFits(l ResourceLedger, requester string, profile WorkloadProfile, units float64, req LedgerAxes) (bool, string) {
	room, note := m.gateRoom(l, requester, profile, l.PlanPot)
	if ok, why := fits(req, room, l.Capacity); !ok {
		if note != "" {
			why += "; " + note
		}
		return false, fmt.Sprintf("no room in the plan pot for %.4g more %s: %s (sellable = capacity × %.0f%% quota, minus every plan sold)", units, profile.Unit(), why, l.QuotaPct)
	}
	return true, ""
}

// CanBorrow is the OVER-COMMIT gate: may `units` more units of a profile be granted ABOVE a
// plan to requester ("" for a cluster not created yet)? They must fit the borrow room,
// capacity minus every plan minus everything already borrowed, plus the releasable room of
// the clusters for sale (gateRoom). An unknown capacity cannot gate (true). A plan increase
// admitted later, or an offer sold, takes precedence: the borrow is a loan, not a sale.
func (m *ResourceManager) CanBorrow(requester string, profile WorkloadProfile, units float64) (bool, string) {
	l := m.Ledger()
	if !l.Known || units <= 0 {
		return true, ""
	}
	m.mu.RLock()
	req := m.unitsAxes(profile, units)
	m.mu.RUnlock()
	room, note := m.gateRoom(l, requester, profile, l.OverCommitPot)
	if ok, why := fits(req, room, l.Capacity); !ok {
		if note != "" {
			why += "; " + note
		}
		return false, fmt.Sprintf("no unreserved capacity to borrow %.2f %s: %s (capacity minus every plan minus what is already borrowed; plans take precedence)", units, profile.Unit(), why)
	}
	return true, ""
}
