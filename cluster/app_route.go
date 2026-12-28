// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/signal18/replication-manager/config"
)

// The routes of an app on the gateway: their validation, the conflicts between the apps that
// share a gateway, the DNS of their host names and the HAProxy fragments they become. The
// fragments are written on the gateway service by the OpenSVC backend (plugins/orchestrators/
// opensvc PublishRoutes, WithdrawRoutes), a leftover of that backend until the routes are common
// code over the gateway's SetConfigKey (SERVICE_DESCRIPTION.md section 8).

// withdrawGatewayRoutes deletes any HAProxy config fragments previously
// published for app from the shared gateway service.  Used to clean up stale
// fragments when an app is marked as gateway-conflicted so the live gateway
// state matches the blocked publication state.  Best-effort: errors are
// returned but logged by the caller as warnings rather than halting startup.
func (cluster *Cluster) withdrawGatewayRoutes(app *App) error {
	var errs []error
	for _, gwRef := range cluster.Conf.GatewayServices() { // #1873: every gateway
		gwNamespace, gwService, ok := config.GatewayServiceParts(gwRef)
		if !ok {
			continue
		}
		if err := cluster.openSVCWithdrawRoutes(app, gwNamespace, gwService); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (cluster *Cluster) OpenSVCProvisionRoute(app *App) error {
	// Block publication for apps with a detected gateway conflict.  Conflicts are
	// set at startup and cleared when the route config is fixed and the conflict
	// check re-runs.  The rest of the cluster (monitoring, replication) is unaffected.
	if app.AppConfig != nil {
		if conflicted, reason := cluster.IsAppGatewayConflicted(app.AppConfig.AppHost, app.AppConfig.AppPort); conflicted {
			return fmt.Errorf("gateway routes for app %q are blocked: %s — fix route config and reload to clear", app.Name, reason)
		}
	}

	agents := app.GetAppAgents()
	b := cluster.openSVCBackend()
	numBE := len(agents)
	if app.AppConfig != nil && app.AppConfig.ProvAppHATopology == "failover" {
		numBE = 1
	}
	if numBE < 1 {
		numBE = 1
	}

	gateways := cluster.Conf.GatewayServices() // #1873: fragments go to every gateway
	if len(gateways) == 0 {
		return fmt.Errorf("invalid Cloud18GatewayService format: %q", cluster.Conf.Cloud18GatewayService)
	}
	for _, gwRef := range gateways {
		if _, _, ok := config.GatewayServiceParts(gwRef); !ok {
			return fmt.Errorf("invalid Cloud18GatewayService format: %q", gwRef)
		}
	}
	opensvcDNS := cluster.openSVCAppDNSName(app)

	// Step 1: normalize then validate — fail closed before any OpenSVC write.
	app.AppConfig.Deployment.NormalizeRoutes()
	if err := app.AppConfig.Deployment.ValidateRoutes(); err != nil {
		return fmt.Errorf("route validation failed for app %s: %w", app.Name, err)
	}

	// Step 2: gateway-scoped conflict check.
	// Collect normalized route slices from every app in every cluster that
	// shares the same Cloud18GatewayService, excluding this app.
	// Cloud18GatewayService (namespace/type/service) uniquely identifies the
	// shared HAProxy instance regardless of DNS domain aliases.
	if cluster.Conf.PrimaryGatewayService() != "" {
		var externalRoutes [][]config.Route
		collectOthers := func(cl *Cluster) {
			if !cl.Conf.SharesGateway(cluster.Conf) {
				return
			}
			for _, other := range cl.GetAppsCopy() {
				if other == nil || other.AppConfig == nil {
					continue
				}
				if cl.Name == cluster.Name && other.Name == app.Name {
					continue
				}
				// Conflicted apps are blocked from publication and must not
				// be counted as owning gateway address space.
				if conflicted, _ := cl.IsAppGatewayConflicted(other.AppConfig.AppHost, other.AppConfig.AppPort); conflicted {
					continue
				}
				if normalized := config.NormalizedCopy(other.GetDeploymentRoutesSnapshot()); len(normalized) > 0 {
					externalRoutes = append(externalRoutes, normalized)
				}
			}
		}
		// Same-cluster other apps always contribute — they have equal priority.
		collectOthers(cluster)
		// Peer clusters: apply "first wins" — only collect routes from clusters
		// that appear BEFORE this cluster in clusterOrder.  Clusters appearing
		// later cannot preempt an earlier cluster's gateway-listener ownership.
		// Fall back to checking all peers if clusterOrder is not set.
		if len(cluster.clusterOrder) > 0 {
			for _, name := range cluster.clusterOrder {
				if name == cluster.Name {
					break
				}
				if peer, ok := cluster.clusterList[name]; ok {
					collectOthers(peer)
				}
			}
		} else {
			for _, cl := range cluster.clusterList {
				if cl != nil && cl.Name != cluster.Name {
					collectOthers(cl)
				}
			}
		}
		if err := config.CheckGatewayConflicts(app.AppConfig.Deployment.Routes, externalRoutes...); err != nil {
			return fmt.Errorf("gateway conflict for app %q: %w", app.Name, err)
		}
	}

	// Step 2.5: managed host-route DNS stale-record cleanup.
	//
	// Before writing new fragments we reconcile the DNS state so that renamed or
	// dropped managed host-route CNAMEs are removed from the DNS provider.
	//
	// State is persisted in a small JSON file in app.Datadir so that the set of
	// previously provisioned CNAMEs is known across restarts and non-API provision
	// paths (config file edits, reloads, etc.).
	{
		oldManagedCNAMEs, loadErr := loadProvisionedManagedCNAMEs(app)
		if loadErr != nil {
			return fmt.Errorf("cannot load managed CNAME state for app %s: %w — delete %s to reset", app.Name, loadErr, managedCNAMEsFile(app))
		}

		// Compute desired managed CNAMEs from current host routes.
		newManagedCNAMEs := make(map[string]struct{})
		for _, route := range app.AppConfig.Deployment.Routes {
			if route.Mode == "host" {
				if _, managed := cluster.ManagedHostCNAME(route.CName); managed {
					newManagedCNAMEs[strings.ToLower(strings.TrimRight(route.CName, "."))] = struct{}{}
				}
			}
		}

		persisted, reconcileErr := cluster.reconcileStaleManagedCNAMEs(app, oldManagedCNAMEs, newManagedCNAMEs)
		if reconcileErr != nil {
			return reconcileErr
		}

		if err := saveProvisionedManagedCNAMEs(app, persisted); err != nil {
			return fmt.Errorf("cannot save managed CNAME state for app %s: %w", app.Name, err)
		}
	}

	// Step 3: build the desired fragment set, provisioning DNS for host routes.
	desired := make(map[string]string) // fragmentKey → haproxyfragment

	// Group host routes by destination port so that multiple CNAMEs targeting
	// the same port share one fragment with multiple use_backend rules instead
	// of overwriting each other in the desired map.
	hostRoutesByPort := make(map[string][]config.Route)
	var hostPortOrder []string // preserve declaration order for deterministic output
	for _, route := range app.AppConfig.Deployment.Routes {
		if route.Mode == "host" || route.Mode == "" {
			if _, seen := hostRoutesByPort[route.DestinationPort]; !seen {
				hostPortOrder = append(hostPortOrder, route.DestinationPort)
			}
			hostRoutesByPort[route.DestinationPort] = append(hostRoutesByPort[route.DestinationPort], route)
		}
	}

	for _, destPort := range hostPortOrder {
		routes := hostRoutesByPort[destPort]
		for _, route := range routes {
			if err := cluster.provisionHostRouteDNS(route); err != nil {
				return fmt.Errorf("DNS provisioning failed for route %s (app %s): %w", route.CName, app.Name, err)
			}
		}
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModApp, config.LvlWarn,
			"app %s host routes on port %s: fragment adds use_backend rules to the shared 'frontend https' block; ensure the gateway base config defines that frontend or the HAProxy reload will fail",
			app.Name, destPort)
		key, frag, fragErr := buildGroupedHostRouteFragment(routes, opensvcDNS, numBE)
		if fragErr != nil {
			return fmt.Errorf("cannot build host route fragment for app %s port %s: %w", app.Name, destPort, fragErr)
		}
		desired[key] = frag
	}

	// Port routes are per-route (CName+port combo is already unique by validation).
	for _, route := range app.AppConfig.Deployment.Routes {
		if route.Mode == "port" {
			key, frag, fragErr := buildRouteFragment(route, opensvcDNS, numBE)
			if fragErr != nil {
				return fmt.Errorf("cannot build route fragment for app %s: %w", app.Name, fragErr)
			}
			desired[key] = frag
		}
	}

	// Step 4: list existing gateway fragments and delete stale or legacy ones.
	//
	// Two naming schemes may coexist after an upgrade:
	//   desired: haproxy.cfg.d/<opensvcDNS>_<route...>
	//   stale branch scheme: haproxy.cfg.d/repman_<cluster>_<app>_<routeToken>.cfg
	//
	// Both are discovered and removed if no longer in the desired set.
	// Steps 4 to 6, on each gateway: the app's fragments no longer desired and those of the
	// former naming scheme deleted, the desired ones upserted, the merge task run on its nodes.
	return cluster.openSVCPublishRoutes(b, app, opensvcDNS, gateways, desired)
}

// provisionHostRouteDNS calls cloud18-domain-add-script with the full
// normalized FQDN.  The script is the authority on which domains it manages;
// repman does not restrict by suffix.  If no script is configured DNS is
// considered operator-managed and provisioning is skipped without error.
func (cluster *Cluster) provisionHostRouteDNS(route config.Route) error {
	cname := normalizeRouteCNAME(route.CName)
	if cname == "" {
		return fmt.Errorf("host route has an empty CNAME — set a valid hostname before provisioning")
	}
	if cluster.Conf.Cloud18DomainAddScript == "" {
		if _, managed := cluster.ManagedHostCNAME(cname); !managed {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn,
				"cloud18-domain-add-script not configured and CNAME %s is not in the managed suffix %s; DNS is operator-managed and collision prevention is the operator's responsibility", cname, cluster.Cloud18ManagedSuffix())
		}
		return nil
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo,
		"Provisioning DNS for CNAME %s via add script", cname)
	return cluster.BashScriptProvDNS(cname)
}

// managedCNAMEsFile returns the path of the per-app JSON file that records
// which managed host-route CNAMEs have been provisioned in the DNS provider.
// This allows reconcile to detect and clean up stale records when routes are
// dropped or renamed between runs.
func managedCNAMEsFile(app *App) string {
	return filepath.Join(app.Datadir, "managed_cnames.json")
}

// loadProvisionedManagedCNAMEs reads the persisted set of managed CNAMEs for
// the given app.  Returns an empty set when the file does not exist yet.
func loadProvisionedManagedCNAMEs(app *App) (map[string]struct{}, error) {
	data, err := os.ReadFile(managedCNAMEsFile(app))
	if os.IsNotExist(err) {
		return make(map[string]struct{}), nil
	}
	if err != nil {
		return nil, err
	}
	var list []string
	if err := json.Unmarshal(data, &list); err != nil {
		return nil, err
	}
	set := make(map[string]struct{}, len(list))
	for _, c := range list {
		set[c] = struct{}{}
	}
	return set, nil
}

// saveProvisionedManagedCNAMEs writes the current managed CNAME set to disk
// atomically: write to a temp file in the same directory then rename so that
// a crash cannot leave an empty or partially-written file.
func saveProvisionedManagedCNAMEs(app *App, set map[string]struct{}) error {
	list := make([]string, 0, len(set))
	for c := range set {
		list = append(list, c)
	}
	data, err := json.Marshal(list)
	if err != nil {
		return err
	}
	dest := managedCNAMEsFile(app)
	tmp, err := os.CreateTemp(filepath.Dir(dest), ".managed_cnames_*.json")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if err := tmp.Chmod(0644); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return err
	}
	return os.Rename(tmpName, dest)
}

// reconcileStaleManagedCNAMEs computes the persisted managed CNAME set after
// attempting to remove stale entries (those in old but not in new).
//
// When stale entries exist and cloud18-domain-drop-script is not configured,
// cleanup is skipped with a warning and the stale entries are merged back into
// the returned persisted set so they can be cleaned later once a drop script is
// available.  This allows HAProxy fragment generation to continue even when the
// optional DNS cleanup cannot run.
func (cluster *Cluster) reconcileStaleManagedCNAMEs(
	app *App,
	oldManagedCNAMEs map[string]struct{},
	newManagedCNAMEs map[string]struct{},
) (persisted map[string]struct{}, err error) {
	// Collect stale entries: in old but not desired.
	var staleCNAMEs []string
	for cname := range oldManagedCNAMEs {
		if _, stillWanted := newManagedCNAMEs[cname]; !stillWanted {
			staleCNAMEs = append(staleCNAMEs, cname)
		}
	}

	// Start persisted set from the desired (new) set.
	persisted = make(map[string]struct{}, len(newManagedCNAMEs))
	for k := range newManagedCNAMEs {
		persisted[k] = struct{}{}
	}

	if len(staleCNAMEs) == 0 {
		return persisted, nil
	}

	if cluster.Conf.Cloud18DomainDropScript == "" {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn,
			"App %s has %d stale managed DNS record(s) %v but cloud18-domain-drop-script is not configured — "+
				"proceeding with route reconcile; stale entries retained in state for later cleanup",
			app.Name, len(staleCNAMEs), staleCNAMEs)
		// Retain stale entries so they are not forgotten and can be cleaned
		// once a drop script is configured.
		for k := range oldManagedCNAMEs {
			persisted[k] = struct{}{}
		}
		return persisted, nil
	}

	for _, fqdn := range staleCNAMEs {
		if _, managed := cluster.ManagedHostCNAME(fqdn); !managed {
			// The FQDN was recorded under a previous managed suffix (cluster
			// rename, domain/subdomain/zone config change, etc.).  Log a warning
			// and retain the entry rather than aborting the whole reconcile — a
			// drop-script call for an unrecognised zone would be worse than
			// leaving the entry for manual cleanup.
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn,
				"Stale CNAME %s (app %s) does not match the current managed suffix — skipping drop; retaining in state for manual cleanup",
				fqdn, app.Name)
			persisted[fqdn] = struct{}{}
			continue
		}
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo,
			"Deleting stale managed DNS record %s (app %s)", fqdn, app.Name)
		if err := cluster.BashScriptDeprovDNS(fqdn); err != nil {
			return nil, fmt.Errorf("failed to delete stale managed DNS record %s (app %s): %w", fqdn, app.Name, err)
		}
	}

	return persisted, nil
}
