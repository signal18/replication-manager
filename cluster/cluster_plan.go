// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"fmt"
	"math"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/signal18/replication-manager/config"
)

// PlanUnit is the service-plan unit a ChangePlanUnits call targets. The plan is a TECHNICAL
// resource RESERVATION contract (not a billing thing): a client-set cap that reserves fleet
// physical capacity; the provisioned resource (prov-db-* / prov-proxy·app-*) lives UNDER it.
type PlanUnit string

const (
	PlanUnitDBU PlanUnit = "DBU" // database reservation  -> prov-service-plan-dbu
	PlanUnitAPU PlanUnit = "APU" // compute reservation   -> prov-service-plan-apu
	PlanUnitBKU PlanUnit = "BKU" // backup storage reservation, PER CLUSTER -> prov-db-bku
	PlanUnitGWU PlanUnit = "GWU" // gateway network reservation, PER CLUSTER -> prov-gateway-units (#1872)
)

// ChangePlanUnits moves this cluster's reservation for ONE unit by a relative delta. The
// SIGN carries the direction, so there is a single method for db/app/proxy (no per-unit
// duplication -- T2/T7); the only per-unit-varying data is the {current, floor, setter}
// triple in planUnitSpec.
//
//	ADMIN LOCK (both directions) -> if the plan variable is pinned immutable (/etc) for this
//	              cluster it is admin-controlled and FROZEN: neither a client increase nor a
//	              client give-back may move it. Checked FIRST, before anything is written.
//	delta < 0  -> DECREASE (unlocked): allowed, clamped at the per-unit floor, applied + persisted.
//	delta > 0  -> INCREASE (unlocked): prov-plan-increase-script may still refuse it; the
//	              fleet-pool overcommit is TRACKED as GWARN016, never hard-blocked.
//
// It is validation + hooking only. The plan is a client-set config variable; the dynamic
// config manager persists it (SaveConfig) and the resource keeps living under the cap.
// CanPlanIncrease asks the physical ledger whether `delta` more units of a plan can be SOLD:
// the per-instance delta is multiplied by the instances it applies to (DBU per node ×
// #nodes, APU per proxy × #proxies, BKU per cluster) and must fit the plan pot on every
// axis. A plan is a guarantee: only other plans bind it, never consumption or borrows.
func (cluster *Cluster) CanPlanIncrease(unit PlanUnit, delta int) (bool, string) {
	if cluster.resources == nil || delta <= 0 {
		return true, ""
	}
	switch unit {
	case PlanUnitDBU:
		return cluster.resources.CanPlanIncrease(cluster.Name, ProfileDatabase, float64(delta*len(cluster.Servers)))
	case PlanUnitAPU:
		return cluster.resources.CanPlanIncrease(cluster.Name, ProfileCompute, float64(delta*len(cluster.Proxies)))
	case PlanUnitBKU:
		return cluster.resources.CanPlanIncrease(cluster.Name, ProfileStorage, float64(delta))
	}
	return true, ""
}

func (cluster *Cluster) ChangePlanUnits(unit PlanUnit, delta int) error {
	if delta == 0 {
		return nil
	}
	cur, floor, apply, err := cluster.planUnitSpec(unit)
	if err != nil {
		return err
	}
	target := cur + delta
	if target < floor {
		target = floor // a decrease never drops below the minimum reservation
	}
	if target == cur {
		return nil
	}

	// The admin lock freezes the reservation in BOTH directions: a plan variable pinned in the
	// immutable /etc config is admin-controlled, so neither a client increase nor a give-back may
	// move it. Refuse BEFORE writing anything -- otherwise the dynamic overwrite layer would
	// silently win over the lock (the bug that let a decrease bypass a locked plan).
	if !cluster.CanPlanChange(unit) {
		return fmt.Errorf("plan %s is admin-locked (immutable) for this cluster; the reservation cannot be changed", unit)
	}
	if target > cur { // increase -> the plan pot, then prov-plan-increase-script may still refuse it
		if ok, reason := cluster.CanPlanIncrease(unit, target-cur); !ok {
			return fmt.Errorf("plan increase refused for %s: %s", unit, reason)
		}
		if err := cluster.RunPlanIncreaseScript(unit, cur, target); err != nil {
			return fmt.Errorf("plan increase refused for %s by prov-plan-increase-script: %w", unit, err)
		}
	}

	apply(target)                                    // move the reservation variable (the contract)
	cluster.ConfigManager.SaveConfig(cluster, false) // persist via the dynamic config manager
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlInfo,
		"Plan reservation %s changed %d -> %d (delta %+d)", unit, cur, target, delta)

	// The reservation moved; now make the RESOURCE follow it. Back-driven and centralized
	// here (never in the frontend): the caller only ever sends a signed delta.
	cluster.applyPlanResourceFollow(unit, cur, target)
	return nil
}

// applyPlanResourceFollow makes the provisioned resource follow a plan change. Whether a plan
// change also moves the resource is a method decision backed by a variable (the per-domain
// dynamic-resource flag) -- not a frontend concern:
//
//	FOLLOW-PLAN mode (dynamic-resource OFF -- the common/on-premise case): the resource tracks
//	    the reservation 1:1, BOTH directions -- align it to the new unit.
//	DYNAMIC mode (ON -- e.g. many DB instances packed on one host where we cannot hand each its
//	    full reservation): the resize loop OWNS the resource UNDER the cap. A plan increase only
//	    lifts the ceiling (DriveDynamicResize grows into it on demand); a plan decrease that
//	    drops the cap below the live resource is reconciled by the resize loop. We deliberately
//	    do NOT "align to cap" here: in dynamic mode the live resource legitimately sits below the
//	    cap, so setting it to the cap would GROW it -- the opposite of intent.
//	    TODO(dynamic-decrease): force-clamp the live resource to the new cap here if the resize
//	    loop's reconcile latency proves too slow.
//
// The per-dimension setters it calls already branch on the same variable internally (live resize
// vs reprovision), so this only decides WHETHER to align, not HOW.
func (cluster *Cluster) applyPlanResourceFollow(unit PlanUnit, cur, target int) {
	if cluster.resources == nil {
		return
	}
	switch PlanUnit(strings.ToUpper(string(unit))) {
	case PlanUnitDBU:
		if !cluster.Conf.ProvDBDynamicResource {
			cluster.alignDBResourceToPlan(target)
		}
	case PlanUnitAPU:
		// Proxies (and, once folded in, apps) have no live-resize path: the resource always
		// follows the plan directly, in both directions.
		cluster.alignProxyResourceToPlan(target)
	case PlanUnitBKU:
		// The BKU plan reserves backup STORAGE, nothing is provisioned from it: the
		// measurement (RefreshBackupUnits) compares real backup disk with it, over-commit
		// is billed, never blocked.
	}
}

// AlignDBResourceToPlan sizes a new cluster's DB resource from its per-node DBU before its servers
// are provisioned: ChangePlanUnits aligns only on a change, and a cluster created at the
// default DBU kept the resource flags' own defaults (1 core / 4G / 300 IOPS for 2 DBU:
// innodb_io_capacity_max 300 on belair-staging-test, #2124).
func (cluster *Cluster) AlignDBResourceToPlan(perNodeDBU int) {
	if cluster.resources == nil {
		return
	}
	cluster.alignDBResourceToPlan(perNodeDBU)
}

// alignDBResourceToPlan sets the per-node DB resource (cores/mem/disk/iops) from the PER-NODE DBU
// reservation (prov-db-dbu) via the one DBU definition (ResourceManager.DBUReservation -- no
// hardcoded unit constants, no ratio multiplied here). All DB nodes are identical, so one per-node value sizes
// every node (mirror of alignProxyResourceToPlan).
func (cluster *Cluster) alignDBResourceToPlan(perNodeDBU int) {
	if perNodeDBU < 1 {
		perNodeDBU = 1
	}
	res := cluster.resources.DBUReservation(time.Now(), float64(perNodeDBU))
	cores := int(math.Round(res.CpuMaxCores))
	if cores < 1 {
		cores = 1
	}
	memMB := int(math.Round(float64(res.MemMaxBytes) / (1024 * 1024)))
	diskGB := int(math.Round(float64(res.DiskMaxBytes) / (1024 * 1024 * 1024)))
	// an axis set in /etc is kept: each start would read it back (ERR00119 / WARN0266, #2142)
	align := func(axis string, set func()) {
		if cluster.resourceAxisPinned(axis) {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlWarn,
				"Plan DBU %d/node: keeping pinned %s, set in /etc", perNodeDBU, dynamicResourceAxisKeys[axis])
			return
		}
		set()
	}
	align("cpu", func() { cluster.SetDBCores(strconv.Itoa(cores)) })
	align("mem", func() { cluster.SetDBMemorySize(strconv.Itoa(memMB)) })
	align("disk", func() { cluster.SetDBDiskSize(strconv.Itoa(diskGB)) })
	if res.IoMaxIops > 0 {
		align("io", func() { cluster.SetDBDiskIOPS(strconv.Itoa(int(math.Round(res.IoMaxIops)))) })
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlInfo,
		"Plan DBU %d/node -> DB resource aligned to %dc/%dMB/%dGB per node", perNodeDBU, cores, memMB, diskGB)
}

// alignProxyResourceToPlan sets the proxy resource from the PER-PROXY APU reservation
// (prov-proxy-apu) via the ProfileCompute ratios. Every proxy is sized to its own reservation
// (default 2 APU = 2c/2GB/20GB). Apps are a different class -- sized from their own config in
// RefreshComputePlanAPU, never here.
func (cluster *Cluster) alignProxyResourceToPlan(perProxyAPU int) {
	if perProxyAPU < 1 {
		perProxyAPU = 1
	}
	r := cluster.resources.Ratios(ProfileCompute)
	cores := int(math.Round(float64(perProxyAPU) * r.CoresPerUnit))
	if cores < 1 {
		cores = 1
	}
	memMB := int(math.Round(float64(perProxyAPU) * r.MemMBPerUnit))
	diskGB := int(math.Round(float64(perProxyAPU) * r.DiskGBPerUnit))
	cluster.SetProxyCores(strconv.Itoa(cores))
	cluster.SetProxyMemorySize(strconv.Itoa(memMB))
	cluster.SetProxyDiskSize(strconv.Itoa(diskGB))
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlInfo,
		"Plan APU %d/proxy -> proxy resource aligned to %dc/%dMB/%dGB", perProxyAPU, cores, memMB, diskGB)
}

// planUnitSpec returns the ONLY per-unit-varying data: the current reservation, the floor
// (minimum reservation the units require), and the setter that moves the reservation.
func (cluster *Cluster) planUnitSpec(unit PlanUnit) (cur int, floor int, apply func(int), err error) {
	switch PlanUnit(strings.ToUpper(string(unit))) {
	case PlanUnitDBU:
		// prov-db-dbu is the PER-NODE DBU reservation the DB configurator moves. All nodes are
		// identical (any can become master), so the cluster contract = prov-db-dbu x #nodes (the
		// PlanByCluster rollup). Floor is 1 DBU/node, ColumnStore's 2 (ColumnstoreMinDBU).
		// Client-controlled (dynamic layer), never pinned in /etc -- the mirror of prov-proxy-apu.
		floor := 1
		if cluster.HasConfigTopoColumnstore() {
			floor = ColumnstoreMinDBU
		}
		return cluster.Conf.ProvDbDbu, floor,
			func(v int) { cluster.Conf.ProvDbDbu = v }, nil
	case PlanUnitAPU:
		// prov-proxy-apu is the PER-PROXY reservation the proxy configurator moves -- the proxy
		// is the controlled stateless class repman sizes. Per-proxy floor is 1 APU. Apps carry
		// their OWN per-app reservation (their AppConfig) and feed the contract rollup
		// (AppPlanByCluster) separately; they are not moved here.
		return cluster.Conf.ProvProxyApu, 1,
			func(v int) { cluster.Conf.ProvProxyApu = v }, nil
	case PlanUnitBKU:
		// prov-db-bku is the PER-CLUSTER backup storage reservation (backups are of the dataset,
		// not of each node). Floor 1 BKU. Default 6 (three times the default 2 DBU/node).
		return cluster.Conf.ProvDbBku, 1,
			func(v int) { cluster.Conf.ProvDbBku = v }, nil
	case PlanUnitGWU:
		// prov-gateway-units pins the PER-CLUSTER gateway bandwidth plan in GWU; 0 = follow the
		// gateway capacity / clusters present (the default). Floor 0.
		return cluster.Conf.ProvGatewayUnits, 0,
			func(v int) { cluster.Conf.ProvGatewayUnits = v }, nil
	default:
		return 0, 0, nil, fmt.Errorf("ChangePlanUnits: unit %q not supported yet", unit)
	}
}

// PlanFloorUnits simulates the cluster giving its plans back as far as the plan rules let it,
// without moving anything: the DBU and APU it still holds once every unit is at its floor.
// The floors are ChangePlanUnits' (planUnitSpec: DBU per node, APU per proxy) and the
// billing's for the apps (one APU per running instance: a failover app holds 1, a flex app 1 per
// agent, appInstanceCount); a plan the admin pinned immutable cannot be given back and stays
// whole. A stateful app or an engine that is a monitored server holds no APU.
func (cluster *Cluster) PlanFloorUnits() (dbu, apu float64) {
	floorOf := func(unit PlanUnit, instances int) float64 {
		cur, floor, _, err := cluster.planUnitSpec(unit)
		if err != nil {
			return 0
		}
		if !cluster.CanPlanChange(unit) {
			floor = cur
		}
		return float64(floor * instances)
	}
	dbu = floorOf(PlanUnitDBU, len(cluster.Servers))
	apu = floorOf(PlanUnitAPU, len(cluster.Proxies))
	for _, app := range cluster.Apps {
		if app == nil || cluster.engineServerOfApp(app) != nil || (app.AppConfig != nil && app.AppConfig.AppStateful) {
			continue
		}
		apu += float64(cluster.appInstanceCount(app))
	}
	return dbu, apu
}

// ForSaleFloor is what the ledger needs of a cluster for sale (cloud18-shared, provisioned):
// the DBU and APU it keeps at its floor (PlanFloorUnits); its plans above are releasable room
// (ResourceManager.SetForSale, #2144). nil when the cluster is not for sale or holds no plan.
func (cluster *Cluster) ForSaleFloor() *UnitPots {
	if !cluster.IsProvision || cluster.Conf == nil || !cluster.Conf.Cloud18Shared {
		return nil
	}
	dbu, apu := cluster.PlanFloorUnits()
	return &UnitPots{Dbu: dbu, Apu: apu}
}

// planFlag is the config flag name backing a unit's reservation -- the admin-lock target.
func (cluster *Cluster) planFlag(unit PlanUnit) string {
	switch PlanUnit(strings.ToUpper(string(unit))) {
	case PlanUnitAPU:
		return "prov-proxy-apu"
	case PlanUnitBKU:
		return "prov-db-bku"
	case PlanUnitGWU:
		return "prov-gateway-units"
	}
	return "prov-db-dbu"
}

// CanPlanChange reports whether the client may change this unit's reservation in EITHER
// direction. The ONLY hard refuse is the admin lock: the plan variable is pinned immutable for
// this cluster (/etc -> immutable.toml), which freezes it both ways. The fleet-pool overcommit
// is deliberately NOT gated here -- it is TRACKED as the GWARN016 global state (over-reservation
// is allowed and surfaced; the admin caps it by locking the plan immutable). Pool room is a
// signal, not a gate.
func (cluster *Cluster) CanPlanChange(unit PlanUnit) bool {
	return !cluster.IsVariableImmutable(cluster.planFlag(unit))
}

// RunPlanIncreaseScript invokes the client-overridable prov-plan-increase-script, fired PER
// CLUSTER when the client RAISES a unit's plan/contract (ChangePlanUnits, DBU or APU). It is a
// DIFFERENT hook from the resize scripts (those decide HOW to apply a resize; this authorises
// WHETHER to raise the contract) and from the per-service over-plan borrow hook. Non-zero exit
// REFUSES the increase (a client-overridable action); empty script = allowed. Non-secret context
// is argv (unit, from, to, cluster); credentials ride GetExecEnv.
func (cluster *Cluster) RunPlanIncreaseScript(unit PlanUnit, from, to int) error {
	if cluster.Conf.ProvPlanIncreaseScript == "" {
		return nil
	}
	scriptCmd := exec.Command(cluster.Conf.ProvPlanIncreaseScript,
		string(unit), strconv.Itoa(from), strconv.Itoa(to), cluster.Name)
	scriptCmd.Env = append(cluster.GetExecEnv(),
		"REPMAN_PLAN_UNIT="+string(unit),
		"REPMAN_PLAN_FROM="+strconv.Itoa(from),
		"REPMAN_PLAN_TO="+strconv.Itoa(to),
		"REPMAN_CLUSTER="+cluster.Name,
	)
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlInfo,
		"prov-plan-increase-script: %s %d -> %d on cluster %s", unit, from, to, cluster.Name)
	out, err := scriptCmd.CombinedOutput()
	if len(out) > 0 {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlInfo,
			"prov-plan-increase-script output: %s", strings.TrimSpace(string(out)))
	}
	return err
}
