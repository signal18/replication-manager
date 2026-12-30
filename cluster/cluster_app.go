package cluster

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/pelletier/go-toml"
	"github.com/signal18/replication-manager/cluster/configurator"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/share"
	"github.com/signal18/replication-manager/utils/misc"
	"github.com/signal18/replication-manager/utils/state"
	"github.com/spf13/viper"
)

// isSafeAppHostToken reports whether s is safe as an apps/<s>.toml path
// component: non-empty, no path separators, not "." or "..".
func isSafeAppHostToken(s string) bool {
	if s == "" || s == "." || s == ".." {
		return false
	}
	if strings.ContainsAny(s, "/\\") {
		return false
	}
	return filepath.Base(s) == s
}

func (cluster *Cluster) NewAppConfig(apphost, port string) *config.AppConfig {
	agents := cluster.GetAppAgents(nil)
	appcnf := &config.AppConfig{
		AppHost:           apphost,
		AppPort:           port,
		ProvAppDiskType:   "volume",
		ProvAppAgents:     agents,
		ProvAppHATopology: cluster.GetAppHATopology(nil),
		Deployment:        config.NewDeploymentConfig(),
	}
	// Populate resource fields from cluster defaults so the stored TOML is explicit
	// and the UI never shows zero resources. Sizing mode stays empty (legacy) — the
	// operator must explicitly switch to "unit" or "manual" to enable managed sizing.
	cluster.GetAppMemory(appcnf)
	cluster.GetAppCores(appcnf)
	cluster.GetAppDisk(appcnf)
	return appcnf
}

func (cluster *Cluster) appendConfAppIfAbsent(appcnf *config.AppConfig) bool {
	if appcnf == nil {
		return false
	}
	cluster.Lock()
	defer cluster.Unlock()
	for _, cnf := range cluster.Conf.Apps {
		if cnf.AppHost == appcnf.AppHost && cnf.AppPort == appcnf.AppPort {
			return false
		}
	}
	cluster.Conf.Apps = append(cluster.Conf.Apps, appcnf)
	return true
}

func (cluster *Cluster) removeConfApp(appcnf *config.AppConfig, srv, port string) bool {
	cluster.Lock()
	defer cluster.Unlock()
	for i, cnf := range cluster.Conf.Apps {
		if cnf == appcnf || (cnf.AppHost == srv && cnf.AppPort == port) {
			cluster.Conf.Apps = append(cluster.Conf.Apps[:i], cluster.Conf.Apps[i+1:]...)
			return true
		}
	}
	return false
}

func (cluster *Cluster) LoadAppConfigs() error {
	dirname := filepath.Join(cluster.WorkingDir, "apps")

	// Check if the directory exists
	_, err := os.Stat(dirname)
	if os.IsNotExist(err) {
		// Create the directory if it does not exist
		err = os.MkdirAll(cluster.WorkingDir+"/apps", 0750)
		if err != nil {
			return err
		}
	}

	// The app list is the section's apps then the files of the apps it does not have, unless a
	// config file sets the list itself (APP_CONFIG_SECTION.md)
	if _, pinned := cluster.Conf.GetImmuableFlag(appsSectionTable); !pinned {
		return cluster.loadAppConfigsFromSection(dirname)
	}

	// Set the new configuration
	if cluster.Conf.Apps == nil {
		cluster.Conf.Apps = make([]*config.AppConfig, 0)
	}

	// Walk through the directory and load all the configuration files
	var firstErr error
	failedCount := 0
	walkErr := filepath.WalkDir(dirname, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		if filepath.Ext(path) == ".toml" {
			appname := strings.TrimSuffix(filepath.Base(path), ".toml")
			if loadErr := cluster.LoadAppConfig(dirname, appname); loadErr != nil {
				// ParseConfigMeasurement warnings are non-fatal and were historically ignored.
				var parseErrs config.ErrorConfigs
				if errors.As(loadErr, &parseErrs) {
					cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlWarn,
						"App config %q loaded with measurement warnings: %v", path, loadErr)
					return nil
				}
				failedCount++
				if firstErr == nil {
					firstErr = loadErr
				}
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlErr,
					"Failed to load app config %q: %v", path, loadErr)
			}
		}
		return nil
	})
	if walkErr != nil {
		return walkErr
	}
	if failedCount > 0 {
		return fmt.Errorf("failed to load %d app config file(s): %w", failedCount, firstErr)
	}

	return nil
}

// GatewayConflict describes a single app that failed a gateway route conflict
// check.  Detection functions return this type; callers decide policy (log,
// abort startup, reject API write).  No detection function mutates Conf.Apps.
type GatewayConflict struct {
	AppHost string
	AppPort string
	Detail  string
}

// DetectIntraClusterGatewayConflicts detects route collisions between apps in
// this cluster that share the same gateway service.  It reports every conflict
// and returns a combined error, but does NOT mutate cluster.Conf.Apps or the
// live app list.
func (cluster *Cluster) DetectIntraClusterGatewayConflicts() ([]GatewayConflict, error) {
	gateway := strings.ToLower(cluster.Conf.PrimaryGatewayService())
	if gateway == "" {
		return nil, nil
	}

	cluster.Lock()
	apps := make([]*config.AppConfig, len(cluster.Conf.Apps))
	copy(apps, cluster.Conf.Apps)
	cluster.Unlock()

	var conflicts []GatewayConflict
	var errs []error
	var acceptedRoutes [][]config.Route

	for _, appcnf := range apps {
		if appcnf == nil || appcnf.Deployment == nil {
			continue
		}
		normalized := config.NormalizedCopy(appcnf.Deployment.Routes)
		if len(normalized) == 0 {
			continue
		}

		var conflictDetails []string
		var acceptedFromApp []config.Route
		for _, route := range normalized {
			// Build priors = accepted from all prior apps + accepted so far from this app,
			// so routes within the same app are also checked against each other.
			priors := make([][]config.Route, len(acceptedRoutes))
			copy(priors, acceptedRoutes)
			if len(acceptedFromApp) > 0 {
				priors = append(priors, acceptedFromApp)
			}
			if err := config.CheckGatewayConflicts([]config.Route{route}, priors...); err != nil {
				lbl := route.Label()
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlWarn,
					"Intra-cluster gateway conflict for app %q route %s: %v — fix route config to resolve", appcnf.AppHost, lbl, err)
				conflictDetails = append(conflictDetails, "route "+lbl+": "+err.Error())
				errs = append(errs, fmt.Errorf("app %q (cluster %s) route %s: %w", appcnf.AppHost, cluster.Name, lbl, err))
			} else {
				acceptedFromApp = append(acceptedFromApp, route)
			}
		}
		if len(conflictDetails) > 0 {
			conflicts = append(conflicts, GatewayConflict{AppHost: appcnf.AppHost, AppPort: appcnf.AppPort, Detail: strings.Join(conflictDetails, "; ")})
		}
		if len(acceptedFromApp) > 0 {
			acceptedRoutes = append(acceptedRoutes, acceptedFromApp)
		}
	}

	return conflicts, errors.Join(errs...)
}

// DetectCrossClusterGatewayConflicts detects cross-cluster gateway route
// collisions against priorRoutes — the already-committed routes from clusters
// processed before this one in startup order.  It reports every conflict and
// returns a combined error, but does NOT mutate cluster.Conf.Apps or the live
// app list.
func (cluster *Cluster) DetectCrossClusterGatewayConflicts(priorRoutes [][]config.Route) ([]GatewayConflict, error) {
	gateway := strings.ToLower(cluster.Conf.PrimaryGatewayService())
	if gateway == "" {
		return nil, nil
	}

	if len(priorRoutes) == 0 {
		return nil, nil
	}

	cluster.Lock()
	defer cluster.Unlock()

	var conflicts []GatewayConflict
	var errs []error

	for _, appcnf := range cluster.Conf.Apps {
		if appcnf == nil || appcnf.Deployment == nil {
			continue
		}
		normalized := config.NormalizedCopy(appcnf.Deployment.Routes)
		if len(normalized) == 0 {
			continue
		}

		var conflictDetails []string
		for _, route := range normalized {
			if err := config.CheckGatewayConflicts([]config.Route{route}, priorRoutes...); err != nil {
				lbl := route.Label()
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlWarn,
					"Cross-cluster gateway conflict for app %q route %s: %v — fix route config to re-enable", appcnf.AppHost, lbl, err)
				conflictDetails = append(conflictDetails, "route "+lbl+": "+err.Error())
				errs = append(errs, fmt.Errorf("app %q (cluster %s) route %s: %w", appcnf.AppHost, cluster.Name, lbl, err))
			}
		}
		if len(conflictDetails) > 0 {
			conflicts = append(conflicts, GatewayConflict{AppHost: appcnf.AppHost, AppPort: appcnf.AppPort, Detail: strings.Join(conflictDetails, "; ")})
		}
	}

	return conflicts, errors.Join(errs...)
}

// MarkGatewayConflicts stores detected gateway conflicts on the cluster and logs
// a WARN for each one.  The conflict set blocks gateway/OpenSVC publication for
// affected apps and surfaces the state through the monitoring loop.
func (cluster *Cluster) MarkGatewayConflicts(conflicts []GatewayConflict) {
	if len(conflicts) == 0 {
		return
	}
	cluster.Lock()
	// Copy-on-write: build a new map so callers that snapshotted the old pointer
	// under a prior lock can read it safely without holding the lock.
	size := len(conflicts)
	if cluster.GatewayConflicts != nil {
		size += len(cluster.GatewayConflicts)
	}
	next := make(map[string]string, size)
	for k, v := range cluster.GatewayConflicts {
		next[k] = v
	}
	for _, c := range conflicts {
		next[c.AppHost+":"+c.AppPort] = c.Detail
	}
	cluster.GatewayConflicts = next
	cluster.Unlock()
	for _, c := range conflicts {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlWarn,
			"Gateway route conflict for app %q on cluster %s: %s — gateway routes blocked until config is fixed",
			c.AppHost, cluster.Name, c.Detail)
	}
}

// IsAppGatewayConflicted reports whether the app identified by host:port has a
// recorded gateway conflict.
func (cluster *Cluster) IsAppGatewayConflicted(host, port string) (bool, string) {
	cluster.Lock()
	defer cluster.Unlock()
	if cluster.GatewayConflicts == nil {
		return false, ""
	}
	reason, ok := cluster.GatewayConflicts[host+":"+port]
	return ok, reason
}

// ClearGatewayConflict removes the gateway-conflict marker for the given app.
// Call this when a route edit resolves the conflict so that the monitoring loop
// and OpenSVC publication unblock on the next cycle without requiring a restart.
func (cluster *Cluster) ClearGatewayConflict(host, port string) {
	cluster.Lock()
	// Copy-on-write: produce a new map without the cleared entry so that
	// concurrent readers holding the old snapshot are not affected.
	if cluster.GatewayConflicts != nil {
		key := host + ":" + port
		next := make(map[string]string, len(cluster.GatewayConflicts))
		for k, v := range cluster.GatewayConflicts {
			if k != key {
				next[k] = v
			}
		}
		cluster.GatewayConflicts = next
	}
	cluster.Unlock()
}

// RefreshGatewayConflicts re-runs intra-cluster conflict detection for this
// cluster and atomically replaces the GatewayConflicts map with a fresh
// intra-cluster snapshot.  Cross-cluster conflicts are then appended by the
// caller via MarkGatewayConflicts so that both types are cached, APPERR005
// fires for all blocked apps, and stale gateway fragments are withdrawn.
func (cluster *Cluster) RefreshGatewayConflicts() {
	gateway := strings.ToLower(cluster.Conf.PrimaryGatewayService())
	if gateway == "" {
		cluster.Lock()
		cluster.GatewayConflicts = nil
		cluster.Unlock()
		return
	}

	intraConflicts, _ := cluster.DetectIntraClusterGatewayConflicts()

	fresh := make(map[string]string, len(intraConflicts))
	for _, c := range intraConflicts {
		fresh[c.AppHost+":"+c.AppPort] = c.Detail
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlWarn,
			"Gateway route conflict (refreshed) for app %q: %s", c.AppHost, c.Detail)
	}

	cluster.Lock()
	cluster.GatewayConflicts = fresh
	cluster.Unlock()
}

// OwnGatewayRoutes returns the normalized routes contributed by this cluster's
// surviving apps, filtered to the given gateway service.  Returns nil when the
// cluster is not attached to that gateway.  Used by the startup loop to build
// the cumulative prior-routes slice in ClusterList order.
func (cluster *Cluster) OwnGatewayRoutes(gateway string) [][]config.Route {
	if !cluster.Conf.HasGateway(gateway) {
		return nil
	}
	return cluster.allAppRoutes()
}

// OwnGatewayRoutesAny returns the routes of this cluster's surviving apps when it is
// attached to at least one gateway (#1873: peers share any gateway).
func (cluster *Cluster) OwnGatewayRoutesAny() [][]config.Route {
	if cluster.Conf.PrimaryGatewayService() == "" {
		return nil
	}
	return cluster.allAppRoutes()
}

// refreshAppS3Providers rebuilds the S3 provider host:port list from the app configs (after
// an app-s3-provider flip), the same list newAppList builds at load.
func (cluster *Cluster) refreshAppS3Providers() {
	providers := make([]string, 0)
	for _, app := range cluster.Apps {
		if app != nil && app.AppConfig != nil && app.AppConfig.AppS3Provider {
			providers = append(providers, app.GetHost()+":"+app.GetPort())
		}
	}
	cluster.Lock()
	cluster.AppS3Providers = providers
	cluster.Unlock()
}

// pruneEjectedAppsLocked removes entries from cluster.Apps that no longer have
// a corresponding AppConfig in cluster.Conf.Apps.  Caller must hold the cluster
// lock.  Rebuilds AppS3Providers and bumps appListEpoch.
func (cluster *Cluster) pruneEjectedAppsLocked() {
	accepted := make(map[*config.AppConfig]bool, len(cluster.Conf.Apps))
	for _, appcnf := range cluster.Conf.Apps {
		accepted[appcnf] = true
	}
	filtered := make([]*App, 0, len(cluster.Apps))
	newS3Providers := make([]string, 0)
	for _, app := range cluster.Apps {
		if app == nil || app.AppConfig == nil || !accepted[app.AppConfig] {
			continue
		}
		filtered = append(filtered, app)
		if app.AppConfig.AppS3Provider {
			hostport := app.GetHost() + ":" + app.GetPort()
			newS3Providers = append(newS3Providers, hostport)
		}
	}
	cluster.Apps = filtered
	cluster.AppS3Providers = newS3Providers
	cluster.bumpAppListVersion()
}

// pruneEjectedAppsFromLiveList acquires the cluster lock and delegates to
// pruneEjectedAppsLocked.  Use this from callers that do not already hold the
// lock; use pruneEjectedAppsLocked directly when the lock is already held.
func (cluster *Cluster) pruneEjectedAppsFromLiveList() {
	cluster.Lock()
	cluster.pruneEjectedAppsLocked()
	cluster.Unlock()
}

// allAppRoutes returns a normalized route slice per app for this cluster,
// excluding apps that have a cached gateway conflict (their routes are blocked
// from publication and must not occupy gateway address space for peer clusters).
// Routes are read via GetDeploymentRoutesSnapshot so API mutations don't race
// with the copy.
func (cluster *Cluster) allAppRoutes() [][]config.Route {
	// Snapshot conflicts and the live app list together under one lock so we
	// don't race with MarkGatewayConflicts or app-list updates.
	cluster.Lock()
	conflicts := cluster.GatewayConflicts
	apps := make([]*App, len(cluster.Apps))
	copy(apps, cluster.Apps)
	cluster.Unlock()

	var result [][]config.Route
	for _, app := range apps {
		if app == nil || app.AppConfig == nil {
			continue
		}
		if _, conflicted := conflicts[app.AppConfig.AppHost+":"+app.AppConfig.AppPort]; conflicted {
			continue
		}
		// GetDeploymentRoutesSnapshot holds the app lock while copying routes,
		// preventing a race with concurrent API route mutations.
		if normalized := config.NormalizedCopy(app.GetDeploymentRoutesSnapshot()); len(normalized) > 0 {
			result = append(result, normalized)
		}
	}
	return result
}

// GetAppsCopy returns a shallow copy of the Apps slice taken under the cluster
// lock.  Use this in the server package to iterate apps without holding the
// cluster lock for the duration of the loop.
func (cluster *Cluster) GetAppsCopy() []*App {
	cluster.Lock()
	defer cluster.Unlock()
	if len(cluster.Apps) == 0 {
		return nil
	}
	cp := make([]*App, len(cluster.Apps))
	copy(cp, cluster.Apps)
	return cp
}

// WithdrawConflictedGatewayRoutes removes any HAProxy fragments that were
// previously published for apps now flagged with a gateway conflict.  Called
// after MarkGatewayConflicts / RefreshGatewayConflicts so that stale fragments
// left over from a prior (valid) run are cleaned up without waiting for the
// next OpenSVCProvisionRoute cycle.  Best-effort: errors are logged as warnings.
func (cluster *Cluster) WithdrawConflictedGatewayRoutes() {
	if cluster.Conf.PrimaryGatewayService() == "" {
		return
	}
	cluster.Lock()
	conflicts := cluster.GatewayConflicts
	apps := cluster.Apps
	cluster.Unlock()
	if len(conflicts) == 0 {
		return
	}
	for _, app := range apps {
		if app == nil || app.AppConfig == nil {
			continue
		}
		if _, conflicted := conflicts[app.AppConfig.AppHost+":"+app.AppConfig.AppPort]; !conflicted {
			continue
		}
		if err := cluster.withdrawGatewayRoutes(app); err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn,
				"Failed to withdraw stale gateway routes for conflicted app %q: %v", app.Name, err)
		}
	}
}

// CanonicalizeAppContent runs the legacy path/level migration and the
// app-volume row merge over app/template TOML content, then stamps the
// result with the explicit app-config-version marker (see
// config.StampAppConfigVersionTOML). appName selects the volume naming
// convention used by CanonicalizeAppVolumesTOML: "" for template content
// ("{name}-<pool>"), or the resolved app's name for app config content
// ("<app>-<pool>"). The combined result reports Changed if any pass rewrote
// the content, so callers can drive a single atomic rewrite from it.
func CanonicalizeAppContent(content []byte, appName string) ([]byte, config.AppTemplateCanonicalizationResult, error) {
	pathContent, res, err := config.CanonicalizeAppTemplateTOML(content)
	if err != nil {
		return nil, res, err
	}

	volContent, volRes, err := config.CanonicalizeAppVolumesTOML(pathContent, appName)
	if err != nil {
		return nil, res, err
	}

	res.Changed = res.Changed || volRes.Changed
	res.MergedVolumePools = volRes.MergedVolumePools
	res.MergedVolumeRows = volRes.MergedVolumeRows
	res.RewrittenVolumeReferences = volRes.RewrittenVolumeReferences

	versionedContent, versionRes, err := config.StampAppConfigVersionTOML(volContent)
	if err != nil {
		return nil, res, err
	}

	res.Changed = res.Changed || versionRes.Changed
	res.StampedAppConfigVersion = versionRes.StampedAppConfigVersion

	return versionedContent, res, nil
}

// LoadAppConfig loads apps/<appname>.toml of dirname into the cluster's app list (Conf.Apps).
// An error when the file does not exist or cannot be read; the list is then unchanged.
func (cluster *Cluster) LoadAppConfig(dirname, appname string) error {
	filename := filepath.Join(dirname, appname+".toml")

	// Load the configuration file
	_, err := os.Stat(filename)
	if err != nil {
		return err
	}

	rawContent, err := os.ReadFile(filename)
	if err != nil {
		return err
	}

	appcnf, canonicalContent, canonicalChanged, err := cluster.parseAppConfig(rawContent, appname, filename)
	if err != nil {
		return err
	}

	// the file of a legacy shape is rewritten in its canonical shape, while the file is the
	// app's store (app-config-in-section off): with the section, the save writes the entry
	if canonicalChanged && !cluster.appConfigInSection() {
		t, err := toml.LoadBytes(canonicalContent)
		if err != nil {
			return err
		}
		if err := cluster.writeTomlAtomically(t, filename); err != nil {
			return err
		}
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlInfo,
			"Canonicalized legacy app config template in %q", filename)
	}

	return cluster.addLoadedAppConfig(appcnf, appname, filename)
}

// parseAppConfig reads an app's config, the content of an apps/<app>.toml file or of the app's
// entry of the cluster's config ([[saved-<cluster>.apps]]): canonicalized, decoded, its paths,
// volumes and routes checked and normalized, its host defaulted to appname. One parser for both
// stores, so an app reads the same from either (APP_CONFIG_SECTION.md). source names the store
// in the logs. It returns the canonical content and whether canonicalizing changed it.
func (cluster *Cluster) parseAppConfig(rawContent []byte, appname, source string) (*config.AppConfig, []byte, bool, error) {
	filename := source

	// Create a new configuration struct
	appcnf := &config.AppConfig{}
	appcnf.Deployment = config.NewDeploymentConfig()

	canonicalContent, canonicalRes, err := CanonicalizeAppContent(rawContent, appname)
	if err != nil {
		return nil, nil, false, err
	}

	// Open TOML file
	appViper := viper.New()
	appViper.SetConfigType("toml")
	err = appViper.ReadConfig(bytes.NewBuffer(canonicalContent))
	if err != nil {
		// If there is an error reading the TOML file don't change the configuration
		return nil, nil, false, err
	}

	// Decode TOML file into the configuration struct
	err = appViper.Unmarshal(appcnf)
	if err != nil {
		// If there is an error decoding the TOML file don't change the configuration
		return nil, nil, false, err
	}
	if appcnf.Deployment != nil {
		if resolveErrs := appcnf.Deployment.ResolvePaths(); len(resolveErrs) > 0 {
			for _, resolveErr := range resolveErrs {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlErr,
					"App config %q deployment path resolution error: %v", filename, resolveErr)
			}
			return nil, nil, false, fmt.Errorf("invalid deployment path mapping in app config %q", filename)
		}
		// Normalize volume sizes. Invalid sizes are preserved as-is and logged as
		// warnings so that apps with stale persisted configs remain loadable.
		// OpenSVC provisioning is blocked at the provision entrypoints before any
		// remote state is written — see validateAppVolumeSizes in prov_opensvc_app.go.
		if sizeErrs := appcnf.Deployment.NormalizeVolumeSizes(); len(sizeErrs) > 0 {
			for _, sizeErr := range sizeErrs {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlWarn,
					"App config %q has invalid volume size (provisioning blocked until fixed): %v", filename, sizeErr)
			}
		}
		// Normalize routes eagerly so in-memory state always has canonical
		// mode/sourcePort/destPort values, regardless of how old the TOML is.
		appcnf.Deployment.NormalizeRoutes()
		if err := appcnf.Deployment.ValidateRoutes(); err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlErr,
				"App config %q has invalid routes: %v — fix route config before restarting", filename, err)
			return nil, nil, false, fmt.Errorf("invalid routes in app config %q: %w", filename, err)
		}
		for _, route := range appcnf.Deployment.Routes {
			if route.Monitor == nil || route.Monitor.AuthType == "" {
				continue
			}
			if route.Protocol == "http" {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlWarn,
					"App config %q: monitor auth (%s) configured on plain HTTP route %s — credentials will be transmitted unencrypted",
					filename, route.Monitor.AuthType, route.CName)
			} else if route.Protocol == "https" {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlWarn,
					"App config %q: monitor auth (%s) configured on HTTPS route %s with unverified certificate (InsecureSkipVerify=true)",
					filename, route.Monitor.AuthType, route.CName)
			}
		}
	}

	// Fall back to the file name if app-host is unset, unresolved, or unsafe
	// as a path component (it gets joined into a path by ImportAppConfig/SaveApp).
	if appcnf.AppHost == "" || strings.Contains(appcnf.AppHost, "{{") {
		appcnf.AppHost = appname
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlInfo,
			"App config %q had no resolved app-host; using filename as host: %s", filename, appname)
	} else if !isSafeAppHostToken(appcnf.AppHost) {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlWarn,
			"App config %q has unsafe app-host %q; using filename as host instead: %s", filename, appcnf.AppHost, appname)
		appcnf.AppHost = appname
	}
	if appcnf.AppPort == "" {
		appcnf.AppPort = "80"
	}

	if len(appcnf.ProvAppTemplateOverrides) == 0 {
		appcnf.ProvAppTemplateOverrides = nil // one reading of "none", whatever the store wrote
	}
	return appcnf, canonicalContent, canonicalRes.Changed, nil
}

// addLoadedAppConfig adds a parsed app config to the cluster's app list, unless an app of the
// same host and port is there already. source names the store in the logs.
func (cluster *Cluster) addLoadedAppConfig(appcnf *config.AppConfig, appname, filename string) error {
	// Skip duplicate entries (same host+port already loaded, e.g. from main config).
	for _, existing := range cluster.Conf.Apps {
		if existing.AppHost == appcnf.AppHost && existing.AppPort == appcnf.AppPort {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlDbg,
				"App config %s:%s already loaded, skipping duplicate from %q", appcnf.AppHost, appcnf.AppPort, filename)
			return nil
		}
	}

	cluster.Conf.Apps = append(cluster.Conf.Apps, appcnf)

	errormap := config.ParseConfigMeasurement(appcnf, cluster.Conf.DefaultFlagMap, cluster.Conf.MeasurementAutoClampLimit)
	if len(errormap) > 0 {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlWarn, "Error parsing app config %s: %v", appname, errormap)
		return errormap
	}

	return nil
}

// // LoadConfig loads the configuration from a file to the configuration struct.
// // If the file does not exist, it will return an error.
// // If the file exists but cannot be read, it will return the old configuration and the error.
// func (cluster *Cluster) LoadDeploymentsConfig(dirpath, appname string, appcnf *config.AppConfig) error {

// 	// Create a new configuration struct
// 	var result config.Deployment
// 	dirname := filepath.Join(dirpath, appname)
// 	if _, err := os.Stat(dirname); os.IsNotExist(err) {
// 		os.MkdirAll(dirname, os.ModePerm)
// 	}

// 	filename := filepath.Join(dirpath, appname, "deployments.toml")

// 	// Load the configuration file
// 	_, err := os.Stat(filename)
// 	if err != nil {
// 		return err
// 	}

// 	// Open TOML file
// 	appViper := viper.New()
// 	appViper.SetConfigFile(filename)
// 	err = appViper.ReadInConfig()
// 	if err != nil {
// 		// If there is an error reading the TOML file don't change the configuration
// 		return err
// 	}

// 	// Decode TOML file into the configuration struct
// 	err = appViper.Unmarshal(&result)
// 	if err != nil {
// 		// If there is an error decoding the TOML file don't change the configuration
// 		return err
// 	}

// 	// Set the new configuration
// 	appcnf.Deployments = result

// 	for _, dep := range appcnf.Deployments {
// 		if dep.Variables == nil {
// 			dep.Variables = make([]config.VariableMapping, 0)
// 		}
// 		if dep.Path == nil {
// 			dep.Path = make([]config.PathMapping, 0)
// 		}
// 		if dep.Routes == nil {
// 			dep.Routes = make([]config.Route, 0)
// 		}
// 		if dep.GitClones == nil {
// 			dep.GitClones = make([]config.GitClone, 0)
// 		}
// 	}

// 	return nil
// }

func (cluster *Cluster) SaveAppConfigs() (bool, error) {
	var has_changed bool
	for _, app := range cluster.Apps {
		changed, err := cluster.SaveApp(app, "")
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlErr, "Error saving app %s: %s", app.Name, err)
			// return err
		}

		if changed {
			has_changed = true
		}
	}
	return has_changed, nil
}

// SaveAppAsTemplate writes the app's config as a local template (save as template): a template
// file, not the app's config, which only the config save writes (T25).
func (cluster *Cluster) SaveAppAsTemplate(app *App, templatePath string) error {
	if templatePath == "" {
		return errors.New("no template path")
	}
	_, err := cluster.SaveAppConfigFile(app, "", templatePath)
	return err
}

// SaveApp writes apps/<app>.toml, the app's store while app-config-in-section is off: called by
// the config save only (SaveAppConfigs), every other change asks for the save (T25).
func (cluster *Cluster) SaveApp(app *App, templatePath string) (bool, error) {
	var has_changed bool
	_, file, no, ok := runtime.Caller(1)
	if ok {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlDbg, "Saved called from %s#%d\n", file, no)
	}

	filePath := cluster.WorkingDir + "/apps/" + app.Name + ".toml"

	// Save the main configuration file
	changed, err := cluster.SaveAppConfigFile(app, filePath, templatePath)
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlWarn, "Error during save app config: %s", err)
		return false, err
	}

	if changed {
		has_changed = true
	}

	return has_changed, nil
}

func (cluster *Cluster) SaveAppConfigFile(app *App, filePath, templatePath string) (bool, error) {

	// Marshal and write TOML configuration
	readconf, err := toml.Marshal(app.AppConfig)
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlErr, "Error marshalling toml: %s", err)
		return false, err
	}

	// Load TOML and sort keys
	t, err := toml.LoadBytes(readconf)
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlErr, "Error loading toml: %s", err)
		return false, err
	}

	if filePath != "" { // "": the template only (SaveAppAsTemplate)
		if err := cluster.writeTomlAtomically(t, filePath); err != nil {
			if os.IsPermission(err) {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlWarn, "File permission denied: %s", filePath)
			} else {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlErr, "Error writing app file atomically: %s", err)
			}
			return false, err
		}
	}

	if templatePath != "" {
		parentDir := filepath.Dir(templatePath)
		if _, err := os.Stat(parentDir); os.IsNotExist(err) {
			if err := os.MkdirAll(parentDir, 0750); err != nil {
				return false, err
			}
		}
		if err := cluster.writeTomlAtomically(t, templatePath); err != nil {
			if os.IsPermission(err) {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlWarn, "File permission denied: %s", templatePath)
			} else {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlErr, "Error writing template file atomically: %s", err)
			}
			return false, err
		}
	}

	return true, nil
}

// writeTomlAtomically writes a TOML tree via temp-file + fsync + rename to avoid
// truncating a target file on partial writes.
func (cluster *Cluster) writeTomlAtomically(t *toml.Tree, filePath string) error {
	parentDir := filepath.Dir(filePath)
	// 0750: owner rwx, group rx, other none — more restrictive than os.ModePerm
	// (0777) to protect config dirs that may hold database credentials.
	if err := os.MkdirAll(parentDir, 0750); err != nil {
		return err
	}

	perm := os.FileMode(0640)
	if fi, err := os.Stat(filePath); err == nil {
		perm = fi.Mode()
	}

	tmpFile, err := os.CreateTemp(parentDir, ".repman-toml-*")
	if err != nil {
		return err
	}
	tmpPath := tmpFile.Name()
	defer os.Remove(tmpPath)

	if _, err := t.WriteTo(tmpFile); err != nil {
		tmpFile.Close()
		return err
	}
	if err := tmpFile.Sync(); err != nil {
		tmpFile.Close()
		return err
	}
	if err := tmpFile.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmpPath, perm); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, filePath); err != nil {
		return err
	}

	if dir, err := os.Open(parentDir); err == nil {
		if syncErr := dir.Sync(); syncErr != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn,
				"writeTomlAtomically: directory fsync failed for %s: %v (rename durability not guaranteed)", parentDir, syncErr)
		}
		if closeErr := dir.Close(); closeErr != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn,
				"writeTomlAtomically: directory close failed for %s: %v", parentDir, closeErr)
		}
	}

	return nil
}

// func (cluster *Cluster) SaveAppDeploymentsFile(app *App) (bool, error) {
// 	filePath := app.Datadir + "/deployments.toml"

// 	// Write sorted values to file
// 	file, err := os.OpenFile(filePath, os.O_CREATE|os.O_TRUNC|os.O_RDWR, 0666)
// 	if err != nil {
// 		if os.IsPermission(err) {
// 			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlWarn, "File permission denied: %s", filePath)
// 		} else {
// 			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlErr, "Error opening file: %s", err)
// 		}
// 		return false, err
// 	}
// 	defer file.Close()

// 	// Marshal and write TOML configuration
// 	readconf, err := toml.Marshal(app.GetAppConfig().Deployments)
// 	if err != nil {
// 		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlErr, "Error marshalling toml: %s", err)
// 		return false, err
// 	}

// 	// Load TOML and sort keys
// 	t, err := toml.LoadBytes(readconf)
// 	if err != nil {
// 		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlErr, "Error loading toml: %s", err)
// 		return false, err
// 	}

// 	_, err = t.WriteTo(file)
// 	if err != nil {
// 		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModConfigLoad, config.LvlErr, "Error writing toml: %s", err)
// 		return false, err
// 	}

// 	return true, nil
// }

// AddSeededApp adds an app from a docker image or a template, or, with monitorOnly, a
// monitor-only app without either (#2209): the opt-in is explicit, a missing image is
// never read as monitor-only.
func (cluster *Cluster) AddSeededApp(srv, port, dockerImg, template string, monitorOnly bool) error {
	var newViper *viper.Viper
	var content []byte
	var err error

	srv = strings.TrimSpace(srv)
	port = strings.TrimSpace(port)
	dockerImg = strings.TrimSpace(dockerImg)
	template = strings.TrimSpace(template)

	if srv == "" {
		return errors.New("app host is required")
	}

	if monitorOnly && (dockerImg != "" || template != "") {
		return errors.New("a monitor-only app has no docker image nor template")
	}
	if !monitorOnly && dockerImg == "" && template == "" {
		return errors.New("docker image or template is required")
	}

	if template != "" {
		content, err = cluster.GetTemplateContent(template)
		if err != nil {
			return err
		}

		newViper, err = cluster.LoadTemplateToViper(content)
		if err != nil {
			return err
		}

		if port == "" || port == "0" {
			port = newViper.GetString("app-port")
			if port == "" || port == "0" {
				port = "80"
			}
		}

		if dockerImg == "" {
			dockerImg = newViper.GetString("prov-app-docker-img")
			if dockerImg == "" {
				return errors.New("Docker image is required in the template")
			}
		}
	}

	if port == "" || port == "0" {
		return errors.New("app port is required")
	}

	portNumber, convErr := strconv.Atoi(port)
	if convErr != nil || portNumber < 1 || portNumber > 65535 {
		return errors.New("app port must be between 1 and 65535")
	}

	appcnf := cluster.NewAppConfig(srv, port)
	appcnf.ProvAppDockerImg = dockerImg
	appcnf.ProvAppTemplate = template
	appcnf.AppMonitorOnly = monitorOnly
	if err := cluster.RunAddMonitorScript(cluster.monitorHookApp(appcnf, nil)); err != nil {
		return err
	}
	if appended := cluster.appendConfAppIfAbsent(appcnf); !appended {
		return errors.New("App already exists. If you want to add new deployment, please use the app deployment menu")
	}

	appAdded := true
	rollbackAddedApp := func() {
		if !appAdded {
			return
		}
		cluster.revokeAppAPIToken(appcnf) // a token minted for an add that failed
		_ = cluster.removeConfApp(appcnf, srv, port)
		_ = cluster.newAppList()
		appAdded = false
	}

	if err := cluster.newAppList(); err != nil {
		rollbackAddedApp()
		return err
	}

	app := cluster.GetAppByConfig(appcnf)
	if app == nil {
		rollbackAddedApp()
		return fmt.Errorf("failed to create app object for %s:%s", srv, port)
	}
	app.CheckPrimaryRoute()

	if template != "" {
		// Database auto-create (#1870): a template referencing {{app.db.*}} gets its
		// schema, user and password defaulted before the substitution runs.
		if appDbWanted(appcnf, content) {
			appcnf.AppDbAutoCreate = true
			if err := cluster.ApplyAppDbDefaults(appcnf); err != nil {
				rollbackAddedApp()
				return err
			}
			app.AppClusterSubstitute = ""
		}
		// Generated password: a template referencing {{app.randompassword}} gets one,
		// generated here and stored encrypted, before the substitution runs.
		if appRandomPasswordWanted(content) {
			if err := cluster.ApplyAppRandomPassword(appcnf); err != nil {
				rollbackAddedApp()
				return err
			}
			app.AppClusterSubstitute = ""
		}
		// API token (#2158): a template referencing {{app.api.token}} gets one, minted here
		// (read-only, scoped to the cluster) and stored encrypted, before the substitution runs.
		if appAPITokenWanted(content) {
			if err := cluster.ApplyAppAPIToken(app); err != nil {
				rollbackAddedApp()
				return err
			}
			app.AppClusterSubstitute = ""
		}
		resolvedContent, err := cluster.ParseTemplateContent(app, content)
		if err != nil {
			rollbackAddedApp()
			return err
		}

		canonicalContent, _, err := CanonicalizeAppContent(resolvedContent, app.Name)
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModApp, config.LvlWarn,
				"Error canonicalizing parsed template content for %s: %s", template, err)
			rollbackAddedApp()
			return err
		}

		newViper, err = cluster.LoadTemplateToViper(canonicalContent)
		if err != nil {
			rollbackAddedApp()
			return err
		}
		newViper.Set("app-host", srv)
		newViper.Set("app-port", port)
		newViper.Set("prov-app-docker-img", dockerImg)
		newViper.Set("prov-app-template", template)
		// the version of the template the app is rendered from (APP_CONFIG_SECTION.md)
		newViper.Set("prov-app-template-version", AppTemplateVersion(content))

		// Unmarshal the parsed content into the app configuration
		err = newViper.Unmarshal(appcnf)
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModApp, config.LvlWarn, "Error unmarshalling parsed template file %s: %s", template, err)
			rollbackAddedApp()
			return err
		}
		// a template written before the configurator types names its engine: its monitor mode
		if msg := migrateAppConfigurator(appcnf); msg != "" {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModApp, config.LvlInfo, "App template %s: %s", template, msg)
		}
		if err := cluster.ApplyAppDbDefaults(appcnf); err != nil { // app-db-auto-create set by the template itself
			rollbackAddedApp()
			return err
		}
		cluster.EncryptDeploymentSecrets(appcnf.Deployment) // template literals (#2248)

		if appcnf.Deployment != nil {
			if resolveErrs := appcnf.Deployment.ResolvePaths(); len(resolveErrs) > 0 {
				for _, resolveErr := range resolveErrs {
					cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModApp, config.LvlErr,
						"App template %q deployment path resolution error: %v", template, resolveErr)
				}
				rollbackAddedApp()
				return fmt.Errorf("invalid deployment path mapping for template %q", template)
			}
			appcnf.Deployment.NormalizeRoutes()
			if err := appcnf.Deployment.ValidateRoutes(); err != nil {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModApp, config.LvlErr,
					"App template %q has invalid routes: %v", template, err)
				rollbackAddedApp()
				return fmt.Errorf("invalid routes in template %q: %w", template, err)
			}
		}
	}
	// The app's reservation is a PLAN increase (its APU, or DBU for a stateful app, at
	// least one unit, times its instances) and must pass the same gate as ChangePlanUnits:
	// added unconditionally, apps were provisioned over the reservation until the plan pot
	// went negative and every plan change was refused (preprod 2026-10-07, 53 APU on 64
	// cores; MCP app-add, #1906). A refusal leaves nothing behind.
	if ok, reason := cluster.appPlanIncreaseAllowed(appcnf, app); !ok {
		rollbackAddedApp()
		return fmt.Errorf("app %s refused: %s", srv, reason)
	}
	appAdded = false
	// A member of a replicated engine cluster belongs to one agent (#1925).
	cluster.placeReplicatedEngineMember(appcnf)
	// An engine (a database with a monitor) added this way is a CLUSTER change: it becomes
	// a monitored server and its agents join prov-db-agents; the template only gives the
	// deployment definition and the placement.
	cluster.registerEngineAppAsServer(appcnf)
	// the template gave the app its monitor mode: its configurator type and the tags its monitor
	// relies on (the app list was built before the template was read)
	cluster.ensureAppConfigurator(app)
	return nil
}

// appPlanIncreaseAllowed asks the physical ledger whether the reservation this app will
// register (appPlanReservation, the one RefreshComputePlanAPU registers) fits the plan pot:
// whole DBU for a stateful app (the one DBU definition, DBUReservation: its iops included),
// the app's APU shape otherwise. A monitored engine server (PostgreSQL app) reserves through the
// cluster's DBU plan, not here. Unknown capacity never gates.
func (cluster *Cluster) appPlanIncreaseAllowed(appcnf *config.AppConfig, app *App) (bool, string) {
	if cluster.resources == nil || appcnf == nil || appcnf.IsMonitorOnly() {
		return true, ""
	}
	if app != nil && cluster.engineServerOfApp(app) != nil {
		return true, ""
	}
	n := 1
	if app != nil {
		n = cluster.appInstanceCount(app)
	}
	d, r := cluster.appPlanReservation(time.Now(), appcnf, n)
	if d != nil {
		// A stateful app (app-stateful: minio, rustfs) is sold in DBU (RESOURCE_MANAGER.md,
		// "Stateful apps are DBU") and reserves what its DBU reserve, iops included, like a
		// database: an exhausted io pot refuses it. The refusal says it is a stateful app.
		if ok, why := cluster.resources.CanPlanIncrease(cluster.Name, ProfileDatabase, d.Dbu); !ok {
			return false, "stateful app, counted in DBU: " + why
		}
		return true, ""
	}
	if ok, why := cluster.resources.CanPlanReserve(cluster.Name, ProfileCompute, r.Apu, r.Physical()); !ok {
		return false, "app, counted in APU: " + why
	}
	return true, ""
}

// appPlanReservation is the plan an app reserves: the one RefreshComputePlanAPU registers and the
// one its add is gated on (appPlanIncreaseAllowed), a single computation (T2). A stateful app
// (app-stateful) returns its DBU reading, any other app its APU reading.
//
// PER-APP sizing: each app reserves from its OWN AppConfig (GetApp* fall back to the cluster
// default only when the app sets nothing). A STATEFUL app (e.g. minio) takes the same declared
// shape on the DATABASE profile -> whole DBU, reserved in the DBU pool and billed at the DBU price
// (Stéphane 2026-09-29: "minio should account as DBU because it is a stateful service"): its
// shape gives its DBU count (the pivot of the declared axes at the Database ratio), and those DBU
// reserve what any DBU reserves on every axis, 1000 iops each included (DBUReservation, the one
// DBU definition). Floor 1 unit (1 DBU, or 1 APU like a proxy): a sub-1 shape is the unit's. The shape is PER
// INSTANCE: a flex app runs one instance per agent (n x the shape), a failover app runs ONE (its
// standby agents only hold a copy of its volume, billed as disk in BKU; Stéphane 2026-09-28:
// "failover consume disk, no memory, no cpu").
func (cluster *Cluster) appPlanReservation(now time.Time, appcnf *config.AppConfig, n int) (*DBUReading, *APUReading) {
	if appcnf != nil && appcnf.AppStateful {
		units := cluster.computePlanDBUReading(now, cluster.GetAppMemory(appcnf), cluster.GetAppCores(appcnf), cluster.GetAppDisk(appcnf)).Dbu
		if units < 1 {
			units = 1
		}
		if n > 1 {
			units *= float64(n)
		}
		d := cluster.resources.DBUReservation(now, units)
		return &d, nil
	}
	r := cluster.computePlanAPUReading(now, cluster.GetAppMemory(appcnf), cluster.GetAppCores(appcnf), cluster.GetAppDisk(appcnf))
	if r.Apu < 1 {
		cr := cluster.resources.Ratios(ProfileCompute)
		r = cluster.resources.ComputeUsedAPU(now, now,
			int64(cr.MemMBPerUnit)*1024*1024, cr.CoresPerUnit, int64(cr.DiskGBPerUnit)*1024*1024*1024)
	}
	if n > 1 {
		r = cluster.resources.ComputeUsedAPU(now, now,
			r.MemMaxBytes*int64(n), r.CpuMaxCores*float64(n), r.DiskMaxBytes*int64(n))
	}
	return nil, &r
}

// registerEngineAppAsServer adds an engine app to the cluster's monitored servers
// (db-servers-hosts) and its agents to prov-db-agents. Anything that has a monitor is a
// server of the cluster, never only an app: one monitor, the database plan, the server
// actions. PostgreSQL servers are declared host:port/database.
func (cluster *Cluster) registerEngineAppAsServer(appcnf *config.AppConfig) {
	if !isDatabaseEngineApp(appcnf) {
		return // its monitor is not the rdbms family's (a product, php, a port check): an app, not a server
	}
	host := appcnf.AppHost + ":" + appcnf.AppPort
	if appConfiguratorTypeOf(appcnf) == configurator.TypePostgres {
		host += "/postgres"
	}
	if !strings.Contains(","+cluster.Conf.Hosts+",", ","+host+",") {
		if err := cluster.AddSeededServer(host); err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModApp, config.LvlErr, "Engine app %s not added to the cluster servers: %s", appcnf.AppHost, err)
		} else {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModApp, config.LvlInfo, "Engine app %s is a server of the cluster: %s", appcnf.AppHost, host)
		}
	}
	if cluster.IsVariableImmutable("prov-db-agents") {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModApp, config.LvlWarn, "prov-db-agents is defined in the cluster configuration file: kept, the agents of %s (%s) are not added to it", appcnf.AppHost, cluster.GetAppAgents(appcnf))
		return
	}
	agents := strings.Split(cluster.Conf.ProvAgents, ",")
	for _, a := range strings.Split(cluster.GetAppAgents(appcnf), ",") {
		a = strings.TrimSpace(a)
		if a == "" {
			continue
		}
		known := false
		for _, k := range agents {
			if strings.TrimSpace(k) == a {
				known = true
			}
		}
		if !known {
			agents = append(agents, a)
		}
	}
	cleaned := []string{}
	for _, a := range agents {
		if a = strings.TrimSpace(a); a != "" {
			cleaned = append(cleaned, a)
		}
	}
	cluster.SetProvDbAgents(strings.Join(cleaned, ","))
}

// GetAppByHostPort finds an app by the host as declared (its name) or as monitored (the
// name qualified with the orchestrator's domain), and its port: a drop by the host as typed
// found nothing and dropped nothing.
func (cluster *Cluster) GetAppByHostPort(host, port string) (*App, int) {
	// Check if the app exists in the cluster
	for i, app := range cluster.Apps {
		if (app.GetHost() == host || app.GetName() == host) && app.GetPort() == port {
			return app, i // Return the existing app and its index
		}
	}

	return nil, -1
}

func (cluster *Cluster) GetAppByConfig(appcnf *config.AppConfig) *App {
	// Check if the app exists in the cluster
	for _, app := range cluster.Apps {
		if app.AppConfig != nil && app.AppConfig.AppHost == appcnf.AppHost && app.AppConfig.AppPort == appcnf.AppPort {
			return app
		}
	}

	return nil
}

func (cluster *Cluster) GetAppAgents(appcnf *config.AppConfig) string {
	if appcnf != nil {
		// Get the app config
		if appcnf.ProvAppAgents != "" {
			// If the app config has agents, return them
			return appcnf.ProvAppAgents
		}
	}

	// If the app config does not have agents, return the cluster agents
	agents := cluster.Conf.ProvAppAgents
	if agents == "" {
		// If the cluster does not have agents, return the default agents
		agents = cluster.Conf.ProvAgents
	}

	if agents != "" && appcnf != nil {
		appcnf.ProvAppAgents = agents
	}

	return agents
}

// normalizeAppMeasure turns a sized value ("4G", "1024M", "4") into the whole number of
// the base unit the renderers expect ("4" GB for a disk, "1024" MB for memory); an
// unparsable value is returned as is (a template placeholder left unresolved, say).
func normalizeAppMeasure(tag, value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return value
	}
	if n, err := config.ParseUnitMeasurementToInt(tag, value, false); err == nil {
		return strconv.Itoa(n)
	}
	return value
}

func (cluster *Cluster) GetAppDisk(appcnf *config.AppConfig) string {
	if appcnf != nil && appcnf.ProvAppDisk != "" {
		// If the app config has disk, return it, in whole GB whatever unit it was
		// written with (a template may carry the cluster's "4G": the volume render
		// appends its own unit and zfs refused "4Gg" as a zero size, curepipe 2026-10-02).
		appcnf.ProvAppDisk = normalizeAppMeasure("G,bytes", appcnf.ProvAppDisk)
		return appcnf.ProvAppDisk
	}

	// If the app config does not have disk, return the cluster disk
	disk := cluster.Conf.ProvAppDisk
	if disk == "" {
		// If the cluster does not have disk, return the default disk
		disk = cluster.Conf.ProvDisk
	}

	if disk != "" && appcnf != nil {
		appcnf.ProvAppDisk = disk
	}

	return disk
}

func (cluster *Cluster) GetAppMemory(appcnf *config.AppConfig) string {
	if appcnf != nil && appcnf.ProvAppMem != "" {
		// If the app config has memory, return it, in whole MB whatever unit it was written with
		appcnf.ProvAppMem = normalizeAppMeasure("M,bytes", appcnf.ProvAppMem)
		return appcnf.ProvAppMem
	}

	// If the app config does not have memory, return the cluster memory
	mem := cluster.Conf.ProvAppMem
	if mem == "" {
		// If the cluster does not have memory, return the default memory
		mem = cluster.Conf.ProvMem
	}

	if mem != "" && appcnf != nil {
		appcnf.ProvAppMem = mem
	}

	return mem
}

// GetAppCores returns the cores for the app.
func (cluster *Cluster) GetAppCores(appcnf *config.AppConfig) string {
	if appcnf != nil && appcnf.ProvAppCpuCores != "" {
		// If the app config has cores, return it
		return appcnf.ProvAppCpuCores
	}

	// If the app config does not have cores, return the cluster cores
	cores := cluster.Conf.ProvAppCpuCores
	if cores == "" {
		// If the cluster does not have cores, return the default cores
		cores = cluster.Conf.ProvCores
	}

	if cores != "" && appcnf != nil {
		appcnf.ProvAppCpuCores = cores
	}

	return cores
}

func (cluster *Cluster) GetAppDiskIops(appcnf *config.AppConfig) string {
	if appcnf != nil && appcnf.ProvAppDiskIops != "" {
		return appcnf.ProvAppDiskIops
	}

	iops := cluster.Conf.ProvIops
	if iops != "" && appcnf != nil {
		appcnf.ProvAppDiskIops = iops
	}

	return iops
}

// computePlanAPUReading parses config resource strings (memory in M, disk in G,
// cores as a float) into bytes/cores and projects them into APU via the Compute
// profile. Used to size the PLAN of a stateless Compute unit (app or proxy).
func (cluster *Cluster) computePlanAPUReading(now time.Time, memStr, coresStr, diskStr string) APUReading {
	memMB, _ := config.ParseUnitMeasurementToInt("M,bytes,required", memStr, true)
	diskGB, _ := config.ParseUnitMeasurementToInt("G,bytes,required", diskStr, true)
	cores, _ := strconv.ParseFloat(strings.TrimSpace(coresStr), 64)
	return cluster.resources.ComputeUsedAPU(now, now,
		int64(memMB)*1024*1024, cores, int64(diskGB)*1024*1024*1024)
}

// IngestAppConsumedAPU converts a compute-sensor push (raw cgroup maxima for ONE
// stateless Compute unit -- an app deployment or a proxy) into an APUReading via the
// Compute profile and records it as consumed, so AppConsumedByCluster reflects live
// app/proxy compute (and the per-cluster GUI graph can read it). Mirror of the DB
// track's IngestDBUMaxes. Returns the reading for logging; no-op (zero reading) when
// no manager is wired.
func (cluster *Cluster) IngestAppConsumedAPU(kind ComputeKind, name string, start, end time.Time, memMaxBytes int64, cpuMaxCores float64, diskMaxBytes int64) APUReading {
	if cluster == nil || cluster.resources == nil {
		return APUReading{}
	}
	k := AppKey{Cluster: cluster.Name, App: name, Kind: kind}
	if kind == KindApp && cluster.appIsStateful(name) {
		// Stateful app: the same cgroup maxima, projected with the DATABASE ratio (io axis
		// unmeasured by the pg sensor -> 0) and stored on the DBU track.
		d := cluster.resources.ComputeUsedDBU(start, end, memMaxBytes, cpuMaxCores, 0, diskMaxBytes)
		cluster.resources.SetStatefulConsumed(k, &d)
		cluster.resources.SetAppConsumed(k, nil)
		return APUReading{}
	}
	r := cluster.resources.ComputeUsedAPU(start, end, memMaxBytes, cpuMaxCores, diskMaxBytes)
	cluster.resources.SetAppConsumed(k, &r)
	cluster.resources.SetStatefulConsumed(k, nil)
	return r
}

// appIsStateful reports whether the named app deployment is accounted on the Database
// profile (app-stateful, e.g. minio from the cloud18 template).
func (cluster *Cluster) appIsStateful(name string) bool {
	for _, app := range cluster.Apps {
		if app != nil && app.Name == name && app.AppConfig != nil && app.AppConfig.AppStateful {
			return true
		}
	}
	return false
}

// computePlanDBUReading is the stateful-app twin of computePlanAPUReading: the declared
// prov-app-* shape projected with the Database ratio, to COUNT its DBU. An app declares no
// IOPS, so the count follows cores, memory or disk; what those DBU reserve (iops included)
// is DBUReservation's, never this reading's (appPlanReservation).
func (cluster *Cluster) computePlanDBUReading(now time.Time, memStr, coresStr, diskStr string) DBUReading {
	memMB, _ := config.ParseUnitMeasurementToInt("M,bytes,required", memStr, true)
	diskGB, _ := config.ParseUnitMeasurementToInt("G,bytes,required", diskStr, true)
	cores, _ := strconv.ParseFloat(strings.TrimSpace(coresStr), 64)
	return cluster.resources.ComputeUsedDBU(now, now,
		int64(memMB)*1024*1024, cores, 0, int64(diskGB)*1024*1024*1024)
}

// RefreshComputePlanAPU projects the PLANNED resources of every stateless Compute
// unit -- the configurator app deployments (cluster.Apps) and the proxies
// (cluster.Proxies) -- into APU (Compute profile) and records each as its plan in
// the ResourceManager, so AppPlanByCluster reflects the cluster's committed Compute
// reservation. The plan is deterministic from config (prov-app-* / prov-proxy-*),
// so no sensor is needed here; the CONSUMED side (a compute sensor on the app/proxy
// cgroups, like the DB sensor) is the remaining follow-up. Apps use cluster-level
// app sizing for now (per-app AppConfig matching is a refinement).
func (cluster *Cluster) RefreshComputePlanAPU() {
	if cluster == nil || cluster.resources == nil {
		return
	}
	now := time.Now()
	// An UNPROVISIONED cluster reserves nothing (see RefreshDBUPlan): clear its app and proxy
	// plans so no rollup counts them, then materialize a zero contract.
	if !cluster.IsProvision {
		for _, app := range cluster.Apps {
			if app != nil {
				cluster.resources.SetAppPlan(AppKey{Cluster: cluster.Name, App: app.Name, Kind: KindApp}, nil)
				cluster.resources.SetStatefulPlan(AppKey{Cluster: cluster.Name, App: app.Name, Kind: KindApp}, nil)
			}
		}
		for _, prx := range cluster.Proxies {
			if prx != nil {
				cluster.resources.SetAppPlan(AppKey{Cluster: cluster.Name, App: prx.GetName(), Kind: KindProxy}, nil)
			}
		}
		cluster.Conf.ProvServicePlanApu = 0
		cluster.RefreshComputeBilling()
		return
	}
	for _, app := range cluster.Apps {
		if app == nil {
			continue
		}
		if cluster.engineServerOfApp(app) != nil {
			// an engine that is a monitored SERVER: its plan is the database plan (prov-db-*)
			// and its DBU the server's, nothing is counted on the app side
			continue
		}
		k := AppKey{Cluster: cluster.Name, App: app.Name, Kind: KindApp}
		if app.AppConfig.IsMonitorOnly() {
			// a monitor-only app (#2209) runs elsewhere: nothing reserved here
			cluster.resources.SetAppPlan(k, nil)
			cluster.resources.SetStatefulPlan(k, nil)
			continue
		}
		if app.AppConfig != nil && app.AppConfig.AppStateful {
			d, _ := cluster.appPlanReservation(now, app.AppConfig, cluster.appInstanceCount(app))
			cluster.resources.SetStatefulPlan(k, d)
			cluster.resources.SetAppPlan(k, nil)
			if app.Agent != "" {
				cluster.resources.SetAppAgent(k, app.Agent)
			}
			continue
		}
		cluster.resources.SetStatefulPlan(k, nil)
		_, r := cluster.appPlanReservation(now, app.AppConfig, cluster.appInstanceCount(app))
		cluster.resources.SetAppPlan(k, r)
		if app.Agent != "" {
			cluster.resources.SetAppAgent(k, app.Agent)
		}
	}
	for _, prx := range cluster.Proxies {
		if prx == nil {
			continue
		}
		// The proxy reservation is prov-proxy-apu APU per proxy (default 2 = 2c/2GB/20GB) --
		// the CONTRACT, independent of the docker resource actually provisioned (mirrors DBU's
		// plan-vs-given split). Built from the Compute ratios x the per-proxy APU, so it
		// auto-follows a ratio change. The proxy is the controlled stateless class: this is the
		// reservation ChangePlanUnits(APU) moves and the resource-follow aligns.
		apu := cluster.Conf.ProvProxyApu
		if apu < 1 {
			apu = 1
		}
		cr := cluster.resources.Ratios(ProfileCompute)
		r := cluster.resources.ComputeUsedAPU(now, now,
			int64(float64(apu)*cr.MemMBPerUnit)*1024*1024, float64(apu)*cr.CoresPerUnit,
			int64(float64(apu)*cr.DiskGBPerUnit)*1024*1024*1024)
		pk := AppKey{Cluster: cluster.Name, App: prx.GetName(), Kind: KindProxy}
		cluster.resources.SetAppPlan(pk, &r)
		if ag := prx.GetAgent(); ag != "" {
			cluster.resources.SetAppAgent(pk, ag) // placement, for the per-agent view (was unset for proxies)
		}
	}

	// Materialize the per-cluster APU contract -- the REAL cluster-level number (the service plan's
	// APU) every reader uses = the SUM of the per-service reservations (proxies at prov-proxy-apu +
	// apps at their own config), i.e. AppPlanByCluster. Derived and recomputed each tick from the
	// per-instance inputs; the client moves those (prov-proxy-apu / per-app), never this directly,
	// so it stays a real cluster number without re-locking in /etc.
	cluster.Conf.ProvServicePlanApu = int(cluster.resources.AppPlanByCluster(cluster.Name).Apu + 0.5)
	cluster.RefreshComputeBilling()
}

// appCopyCount is how many agents hold the app's volume: the app's agents, else the cluster
// app agents, else the cluster agents; never under 1. A failover app replicates its volume
// on every one of them, a flex app has one volume per instance.
func (cluster *Cluster) appCopyCount(app *App) int {
	n := 0
	for _, a := range strings.Split(cluster.GetAppAgents(app.AppConfig), ",") {
		if strings.TrimSpace(a) != "" {
			n++
		}
	}
	if n < 1 {
		n = 1
	}
	return n
}

// appInstanceCount is how many instances of the app RUN, the compute it really consumes:
// one per agent when flex (load balanced), exactly one when failover (the standby agents
// hold a volume copy, no cpu, no memory).
func (cluster *Cluster) appInstanceCount(app *App) int {
	if cluster.GetAppHATopology(app.AppConfig) == "flex" {
		return cluster.appCopyCount(app)
	}
	return 1
}

func (cluster *Cluster) GetAppHATopology(appcnf *config.AppConfig) string {
	if appcnf != nil && appcnf.ProvAppHATopology != "" {
		// If the app config has HA topology, return it
		return appcnf.ProvAppHATopology
	}

	// If the app config does not have HA topology, return the cluster HA topology
	haTopology := cluster.Conf.ProvAppHATopology
	if haTopology != "" && appcnf != nil {
		appcnf.ProvAppHATopology = haTopology
	}

	return haTopology
}

// appRefreshStaleThreshold picks the staleness/stuck threshold for
// APPERR007: the largest of three lower bounds.
//
//  1. A flat floor (10x the tick interval), covering the bootstrap case
//     before any batch has ever completed.
//  2. 4x the last observed batch duration -- adapts to a fleet that has
//     been steady for a while, without needing to know its size,
//     concurrency, or timeout directly.
//  3. A theoretical bound derived from the *current* fleet size,
//     ceil(appCount/concurrency) rounds x timeoutSeconds, x4 for headroom
//     (apps commonly have more than one route, and each route check is
//     bounded by timeoutSeconds, not the whole app). Bound (2) alone lags
//     by one batch: if the fleet just grew (e.g. 1 app -> 11 apps), the
//     last observed duration is still the old, small one, so the first
//     larger batch would false-positive as "stuck" before bound (2) has
//     any data reflecting the new size. Bound (3) reacts immediately
//     because it's computed from the current snapshot, not history.
//
// This is a deliberately coarse, heuristic pipeline-health signal, not a
// per-app health check -- see App's own LastRefresh*/RefreshInProgress
// fields (app.go, set via SetRefreshInProgress/SetRefreshResult) for which
// specific app is slow. The x4 in bound (3) is a fixed safety margin, not a
// measurement: a fleet with unusually route-heavy apps (e.g. most apps
// having 5+ routes, each potentially doing a local+external check) can
// still exceed it on the very first batch after a fleet/route-count jump,
// producing one false "stuck"/"stale" warning. This is accepted as a known
// limitation rather than chased further: it's warning noise, not a
// functional failure (app monitoring itself is unaffected), and it
// self-corrects on the very next completed batch once bound (2) reflects
// the new reality. Closing it fully would require summing actual route
// counts across the snapshot under each app's own lock before every
// threshold check, adding real complexity for a one-cycle, self-healing
// symptom -- not worth it without production evidence that the x4 margin
// is actually being hit in practice.
func appRefreshStaleThreshold(monitoringTicker int64, appCount, concurrency, timeoutSeconds int, lastDurationMs int64) time.Duration {
	threshold := time.Duration(10*monitoringTicker) * time.Second

	if appCount > 0 && timeoutSeconds > 0 {
		workers := concurrency
		if workers <= 0 {
			workers = 1
		}
		rounds := (appCount + workers - 1) / workers // ceil division
		if fleetBound := time.Duration(4*rounds*timeoutSeconds) * time.Second; fleetBound > threshold {
			threshold = fleetBound
		}
	}

	if lastDurationMs > 0 {
		if adaptive := time.Duration(4*lastDurationMs) * time.Millisecond; adaptive > threshold {
			threshold = adaptive
		}
	}

	return threshold
}

// appRefreshStaleness reports whether the last completed app-refresh batch
// is too old (stale) or the current batch has been running too long
// (stuck), relative to threshold. Pure function, factored out of the tick
// loop for direct unit testing.
func appRefreshStaleness(inProgress bool, lastStart, lastEnd, now time.Time, threshold time.Duration) (stale, stuck bool) {
	stale = !inProgress && !lastEnd.IsZero() && now.Sub(lastEnd) > threshold
	stuck = inProgress && !lastStart.IsZero() && now.Sub(lastStart) > threshold
	return stale, stuck
}

// startAppChecks starts the apps' due checks (monitor_subscription.go): one goroutine per app,
// each bounded by its deadline, never waited for by the tick. An app whose check still runs is
// skipped (counted) and, past its deadline, counted as a failed check (App.CheckLate). Each check
// publishes the app's findings when it ends (publishAppCheck).
func (cluster *Cluster) startAppChecks() {
	subs := cluster.subscriptionsSnapshot(subscriptionHasPrefix(subscriptionAppPrefix))
	skipped := 0
	for _, s := range subs {
		if s.running.Load() {
			skipped++
		}
	}
	cluster.startDueSubscriptions(subs, time.Now(), cluster.publishAppCheck)
	oldest, lastEnd, longest, _ := subscriptionsFreshness(subs)
	cluster.Lock()
	cluster.AppRefreshLastStart = oldest
	cluster.AppRefreshLastEnd = lastEnd
	cluster.AppRefreshLastDurationMs = longest.Milliseconds()
	cluster.AppRefreshLastSuccess = true
	cluster.AppRefreshLastError = ""
	cluster.AppRefreshLastAppCount = len(subs)
	cluster.AppRefreshSkippedCount = skipped
	cluster.Unlock()
}

// publishAppCheck publishes an app's findings once its check has ended: its entry is replaced,
// then the aggregate EmitAppErrors reads is rebuilt and stored at once, so a reader never sees a
// half-written app. Keyed by state.BuildStateKey(errKey, ServerUrl): two apps can raise the same
// code.
func (cluster *Cluster) publishAppCheck(s *monitorSubscription) {
	app, ok := s.config().Monitor.(*App)
	if !ok || app == nil {
		return
	}
	states := make(map[string]state.State)
	app.Lock()
	for key, st := range app.ErrState {
		if st.ErrKey == "" {
			st.ErrKey = key
		}
		states[state.BuildStateKey(key, st.ServerUrl)] = st
	}
	app.Unlock()
	cluster.appErrStatesMu.Lock()
	if cluster.appErrStatesByApp == nil {
		cluster.appErrStatesByApp = make(map[string]map[string]state.State)
	}
	cluster.appErrStatesByApp[app.GetId()] = states
	cluster.publishAppErrStatesLocked()
	cluster.appErrStatesMu.Unlock()
	atomic.AddUint64(&cluster.appRefreshEpoch, 1)
}

// dropAppErrStates removes an unsubscribed app's findings from the aggregate.
func (cluster *Cluster) dropAppErrStates(appID string) {
	cluster.appErrStatesMu.Lock()
	defer cluster.appErrStatesMu.Unlock()
	if _, ok := cluster.appErrStatesByApp[appID]; !ok {
		return
	}
	delete(cluster.appErrStatesByApp, appID)
	cluster.publishAppErrStatesLocked()
}

// publishAppErrStatesLocked rebuilds the aggregate; appErrStatesMu held.
func (cluster *Cluster) publishAppErrStatesLocked() {
	aggregated := make(map[string]state.State)
	for _, states := range cluster.appErrStatesByApp {
		for k, st := range states {
			aggregated[k] = st
		}
	}
	cluster.publishedAppErrStates.Store(&aggregated)
}

// EmitAppErrors feeds the cluster-wide state machine from the apps'
// published findings (see publishAppCheck). It deliberately
// does not read cluster.Apps live: since app refresh runs asynchronously
// and can be mid-batch on any given tick, reading live per-app state here
// would risk mixing already-refreshed apps with stale ones into a single
// "cluster-wide" snapshot. Reading the published aggregate instead means
// this always reflects one fully-coherent batch, old or new.
//
// SetState is called with st.ErrKey (the bare error code), not the map key:
// the map key is a composite (state.BuildStateKey) used only to keep
// different apps' same-error-code entries from colliding in the published
// snapshot. AddState independently re-derives the correct per-app storage
// key from st.ServerUrl, so passing the bare key here keeps ErrKey on the
// stored state as the plain error code, matching what callers (UI, alerts,
// config.ClusterError lookups) expect.
func (cluster *Cluster) EmitAppErrors() {
	snap := cluster.publishedAppErrStates.Load()
	if snap == nil {
		return
	}
	for _, st := range *snap {
		// a product plugin's finding goes to its domain's state machine (T3), the app's health
		// to the HA view
		switch appProductStateDomain(st.ErrKey) {
		case AppProductDomainWorkload:
			cluster.WorkloadStateMachine.AddState(st.ErrKey, st)
		case AppProductDomainConfig:
			cluster.ConfigStateMachine.AddState(st.ErrKey, st)
		default:
			cluster.SetState(st.ErrKey, st)
		}
	}
}

func (cluster *Cluster) GetAppByURL(url string) (*App, int) {
	var host, port string
	newURL := strings.TrimSpace(url)
	if newURL == "" {
		return nil, -1 // Return nil if the URL is empty
	}

	// Split the URL and strip the protocol if present
	if strings.Contains(newURL, "://") {
		parts := strings.SplitN(newURL, "://", 2)
		if len(parts) == 2 {
			newURL = parts[1] // Use the part after the protocol
		}
	}

	// Split the URL into host and port
	parts := strings.SplitN(newURL, ":", 2)
	if len(parts) == 2 {
		host = parts[0]
		port = parts[1]
	} else {
		host = parts[0]
		port = "80" // Default port if not specified
	}

	return cluster.GetAppByHostPort(host, port)
}

func (cluster *Cluster) GetAppDecryptedVariableValue(app *App, key string) (string, error) {
	if app == nil || app.AppConfig == nil || app.AppConfig.Deployment == nil {
		return "", errors.New("app or app configuration is not initialized")
	}

	for _, variable := range app.AppConfig.Deployment.Variables {
		if variable.Name == key {
			return cluster.Conf.GetDecryptedPassword(key, variable.Value), nil
		}
	}

	return "", errors.New("variable not found")
}

func (cluster *Cluster) GetAppEncryptedVariableValue(app *App, key string) (string, error) {
	decrypted, err := cluster.GetAppDecryptedVariableValue(app, key)
	if err != nil {
		return "", err
	}

	return cluster.Conf.GetEncryptedString(decrypted), nil
}

// ResolveEnvVariableValue resolves template placeholders in rawValue using the app's
// substitution context. Returns the resolved value only when all placeholders are resolved;
// returns rawValue unchanged if substitution data is unavailable or any placeholder is unresolvable.
func (cluster *Cluster) ResolveEnvVariableValue(app *App, rawValue string) string {
	if app == nil {
		return rawValue
	}
	sub := app.AppClusterSubstitute
	if sub == "" {
		var err error
		sub, err = cluster.GetAppsSubstitutionJSon(app)
		if err != nil || sub == "" {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModApp, config.LvlWarn,
				"App %s: substitution data unavailable for env variable resolution", app.Name)
			return rawValue
		}
	}
	resolved, err := cluster.ParseAppTemplate(rawValue, sub)
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModApp, config.LvlDbg,
			"App %s: env variable has unresolvable placeholders, keeping raw value: %v", app.Name, err)
		return rawValue
	}
	return resolved
}

func (cluster *Cluster) SetAppVariableValue(app *App, v config.VariableMapping) error {
	if app == nil || app.AppConfig == nil || app.AppConfig.Deployment == nil {
		return errors.New("app or app configuration is not initialized")
	}
	newValue := v.Value
	if v.Type == config.VariableTypeSecret {
		newValue = cluster.Conf.GetEncryptedString(cluster.Conf.GetDecryptedPassword(v.Name, v.Value))
	} else if v.Type == config.VariableTypeEnv {
		newValue = cluster.ResolveEnvVariableValue(app, v.Value)
	}

	for i, variable := range app.AppConfig.Deployment.Variables {
		if variable.Name == v.Name {
			app.AppConfig.Deployment.Variables[i].Value = newValue
			app.AppConfig.Deployment.Variables[i].Type = v.Type
			return nil
		}
	}

	// If the variable does not exist, add it — preserve all fields from the input
	newVar := v
	newVar.Value = newValue
	if v.Type == config.VariableTypeEnv && len(v.Conditional) > 0 {
		resolvedCond := make(config.AVSlice, len(v.Conditional))
		copy(resolvedCond, v.Conditional)
		for i, c := range resolvedCond {
			resolvedCond[i].Value = cluster.ResolveEnvVariableValue(app, c.Value)
		}
		newVar.Conditional = resolvedCond
	}
	app.AppConfig.Deployment.Variables = append(app.AppConfig.Deployment.Variables, newVar)
	return nil
}

// EncryptDeploymentSecrets encrypts the secret values a deployment copied from a template
// or a peer holds in clear (#2248): secret variables and their per-agent values, git clone
// passwords and S3 mount secret keys. A ciphertext is left as it is: a value that starts with
// hash_ (decrypted whole, as GetDecryptedPassword does; an encrypted empty value has only 32
// hex digits), or a value with an encrypted token inside it, which a template placeholder put
// there (a DSN with {{app.db.password}}) and provisioning decrypts in place. A clear value
// that merely contains "hash_" is encrypted. It reports whether a value was encrypted.
func (cluster *Cluster) EncryptDeploymentSecrets(d *config.Deployment) bool {
	if d == nil {
		return false
	}
	changed := false
	encrypt := func(value *string) {
		if *value == "" || strings.HasPrefix(*value, "hash_") || config.HasEncryptedToken(*value) {
			return
		}
		if encrypted := cluster.Conf.GetEncryptedString(*value); encrypted != *value { // no key: unchanged
			*value = encrypted
			changed = true
		}
	}
	for i := range d.Variables {
		if d.Variables[i].Type != config.VariableTypeSecret {
			continue
		}
		encrypt(&d.Variables[i].Value)
		for j := range d.Variables[i].Conditional {
			encrypt(&d.Variables[i].Conditional[j].Value)
		}
	}
	for _, gc := range d.Storages.GitClones {
		if gc != nil {
			encrypt(&gc.GitPass)
		}
	}
	for _, s3 := range d.Storages.S3Mounts {
		if s3 != nil {
			encrypt(&s3.SecretKey)
		}
	}
	return changed
}

func normalizeTemplateIdentifier(template string) (string, error) {
	trimmed := strings.TrimSpace(template)
	if trimmed == "" {
		return "", fmt.Errorf("template name must be provided")
	}

	cleanTemplateName := filepath.Clean(filepath.FromSlash(trimmed))
	if cleanTemplateName == "." || cleanTemplateName == string(filepath.Separator) {
		return "", fmt.Errorf("template name must be provided")
	}
	if filepath.IsAbs(cleanTemplateName) {
		return "", fmt.Errorf("template name must be relative to templates root")
	}

	relFromRoot, err := filepath.Rel(".", cleanTemplateName)
	if err != nil {
		return "", fmt.Errorf("template path validation failed: %w", err)
	}
	if relFromRoot == ".." || strings.HasPrefix(relFromRoot, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("template name contains invalid path traversal")
	}

	return filepath.ToSlash(cleanTemplateName), nil
}

// GlobalTemplatesRoot returns the global templates directory shared across all clusters.
func GlobalTemplatesRoot(workingDir string) string {
	return filepath.Join(workingDir, ".templates", "apps")
}

// TemplateRepoCacheRoot returns the pull-only app template repository cache root.
func TemplateRepoCacheRoot(workingDir string) string {
	return filepath.Join(workingDir, ".templates", "repos", "apps")
}

// ClusterTemplatesRoot returns the cluster-specific templates directory.
func (cluster *Cluster) ClusterTemplatesRoot() string {
	return filepath.Join(cluster.Conf.WorkingDir, cluster.Name, ".templates", "apps")
}

func buildTemplateAbsPath(root, normalizedName string) (string, error) {
	rootAbs, err := filepath.Abs(filepath.Clean(root))
	if err != nil {
		return "", fmt.Errorf("invalid templates root path: %w", err)
	}
	pathAbs, err := filepath.Abs(filepath.Clean(filepath.Join(rootAbs, filepath.FromSlash(normalizedName)+".toml")))
	if err != nil {
		return "", fmt.Errorf("invalid template path: %w", err)
	}
	rel, err := filepath.Rel(rootAbs, pathAbs)
	if err != nil {
		return "", fmt.Errorf("template path validation failed: %w", err)
	}
	rel = filepath.ToSlash(rel)
	if rel == ".." || strings.HasPrefix(rel, "../") {
		return "", fmt.Errorf("template name contains invalid path traversal")
	}
	return pathAbs, nil
}

// resolveTemplateLocalCachePath returns the canonical write path for a template.
// Cache writes (from embedded/repo) always go to the global root.
func (cluster *Cluster) resolveTemplateLocalCachePath(template string) (string, string, error) {
	normalizedTemplateName, err := normalizeTemplateIdentifier(template)
	if err != nil {
		return "", "", err
	}

	localPathAbs, err := buildTemplateAbsPath(GlobalTemplatesRoot(cluster.Conf.WorkingDir), normalizedTemplateName)
	if err != nil {
		return "", "", err
	}
	return normalizedTemplateName, localPathAbs, nil
}

// resolveTemplateReadPaths returns paths to check in order: cluster-specific first, then global.
func (cluster *Cluster) resolveTemplateReadPaths(normalizedName string) []string {
	clusterPath, _ := buildTemplateAbsPath(cluster.ClusterTemplatesRoot(), normalizedName)
	globalPath, _ := buildTemplateAbsPath(GlobalTemplatesRoot(cluster.Conf.WorkingDir), normalizedName)
	return []string{clusterPath, globalPath}
}

func resolveSharedTemplateRepoPath(normalizedTemplate string) (string, error) {
	templateName := normalizedTemplate
	if strings.HasPrefix(templateName, "shared/") {
		templateName = strings.TrimPrefix(templateName, "shared/")
	}
	cleanName := filepath.Clean(filepath.FromSlash(templateName))
	if cleanName == "." || cleanName == string(filepath.Separator) {
		return "", fmt.Errorf("template name must include a path")
	}
	relFromRoot, err := filepath.Rel(".", cleanName)
	if err != nil {
		return "", fmt.Errorf("template path validation failed: %w", err)
	}
	relFromRoot = filepath.ToSlash(relFromRoot)
	if relFromRoot == ".." || strings.HasPrefix(relFromRoot, "../") {
		return "", fmt.Errorf("template name contains invalid path traversal")
	}
	return filepath.ToSlash(filepath.Join("app", "templates", filepath.ToSlash(cleanName)+".toml")), nil
}

func IsSharedDummyTemplate(normalizedTemplate string) bool {
	return strings.TrimSpace(normalizedTemplate) == "shared/dummy"
}

func (cluster *Cluster) loadLocalTemplate(path, template string) ([]byte, error) {
	content, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, os.ErrNotExist
		}
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModApp, config.LvlWarn,
			"Error reading local template file %s: %s", template, err)
	}
	return content, err
}

func (cluster *Cluster) readTemplateFromRepoCache(repoDir, template string) ([]byte, error) {
	templatePath, err := buildTemplateAbsPath(repoDir, template)
	if err != nil {
		return nil, err
	}
	content, err := os.ReadFile(templatePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, os.ErrNotExist
		}
		return nil, fmt.Errorf("error reading template from repo cache: %w", err)
	}
	return content, nil
}

// loadTemplateFromRepo reads a template from the repository cache: refreshed first when
// forceRefresh, synced (cloned the first time) when it is not in the cache, unless noSync: then
// a template not in the cache is an error and the network is never used.
func (cluster *Cluster) loadTemplateFromRepo(template string, forceRefresh, noSync bool) ([]byte, error) {
	repoDir, err := cluster.Conf.ResolveAppTemplateRepoCacheDir()
	if err != nil {
		return nil, err
	}

	// Uses config's shared repo lock so a concurrent refresh can't rename the
	// dir mid-read. Must not hold the read lock across SyncAppTemplateRepoCache
	// below (it takes the write lock; RWMutex isn't reentrant).
	unlockRead := config.LockAppTemplateRepoRead(repoDir)
	_, readErrBeforeSync := cluster.readTemplateFromRepoCache(repoDir, template)
	hasStaleCopy := readErrBeforeSync == nil
	unlockRead()

	if noSync && !hasStaleCopy {
		return nil, fmt.Errorf("template %q is not in the repository cache (not read without a sync)", template)
	}
	if forceRefresh || !hasStaleCopy {
		if _, syncErr := cluster.Conf.SyncAppTemplateRepoCache(forceRefresh); syncErr != nil {
			if hasStaleCopy {
				cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModApp, config.LvlWarn,
					"Unable to refresh template repo cache, serving stale template %s: %s", template, syncErr)
			} else {
				return nil, syncErr
			}
		}
	}

	unlockRead = config.LockAppTemplateRepoRead(repoDir)
	defer unlockRead()

	content, err := cluster.readTemplateFromRepoCache(repoDir, template)
	if err != nil {
		return nil, err
	}

	return content, nil
}

func (cluster *Cluster) loadTemplateFromShared(template string) ([]byte, error) {
	if !IsSharedDummyTemplate(template) {
		return nil, fmt.Errorf("shared fallback is only available for shared/dummy")
	}

	templatePath, err := resolveSharedTemplateRepoPath(template)
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModApp, config.LvlWarn,
			"Error validating shared template path %s: %s", template, err)
		return nil, err
	}

	content, err := share.ReadFileFromSharedDir(
		cluster.Conf.WithEmbed,
		cluster.Conf.ShareDir,
		templatePath,
	)
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModApp, config.LvlWarn,
			"Error reading template file %s: %s", templatePath, err)
		return nil, err
	}
	return content, nil
}

func (cluster *Cluster) GetTemplateContent(template string) ([]byte, error) {
	return cluster.getTemplateContent(template, false, false)
}

// ReadTemplateContent is GetTemplateContent that only reads: a local copy whose canonical form
// differs is read in its canonical form, not rewritten, and the repository is read from its cache
// only, never synced or cloned (a question to the assistant reads the catalogue as it is, it never
// changes it nor waits on the network).
func (cluster *Cluster) ReadTemplateContent(template string) ([]byte, error) {
	return cluster.getTemplateContent(template, false, true)
}

// RefreshTemplateContent bypasses local cache and refreshes template content
// from repo/shared source, then overwrites local cache with validated canonical
// content.
func (cluster *Cluster) RefreshTemplateContent(template string) ([]byte, error) {
	return cluster.getTemplateContent(template, true, false)
}

func (cluster *Cluster) loadAndValidateLocalTemplate(path, normalizedName string, rewriteOnChange bool) ([]byte, error) {
	content, err := cluster.loadLocalTemplate(path, normalizedName)
	if err != nil {
		return nil, err
	}
	canonicalContent, canonicalRes, canonErr := CanonicalizeAppContent(content, "")
	if canonErr != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModApp, config.LvlWarn,
			"Error canonicalizing local template file %s: %s", path, canonErr)
		return nil, canonErr
	}
	if err := cluster.validateTemplateDeploymentPaths(canonicalContent, normalizedName); err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModApp, config.LvlWarn,
			"Invalid local template file %s after canonicalization: %s", path, err)
		return nil, err
	}
	if rewriteOnChange && canonicalRes.Changed {
		t, err := toml.LoadBytes(canonicalContent)
		if err != nil {
			return nil, err
		}
		if err := cluster.writeTomlAtomically(t, path); err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModApp, config.LvlWarn,
				"Error writing canonical local template file %s: %s", path, err)
			return nil, err
		}
	}
	return canonicalContent, nil
}

// getTemplateContent reads a template: a local copy (rewritten in its canonical form when it
// differs, unless readOnly), else the repo cache (refreshed when forceRefresh, synced when the
// template is not in it, unless readOnly), else the shared dummy.
func (cluster *Cluster) getTemplateContent(template string, forceRefresh, readOnly bool) ([]byte, error) {
	normalizedTemplateName, err := normalizeTemplateIdentifier(template)
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModApp, config.LvlWarn,
			"Error validating template path %s: %s", template, err)
		return nil, err
	}

	if !forceRefresh {
		// Walk layered read paths: cluster-specific first, then global.
		for _, readPath := range cluster.resolveTemplateReadPaths(normalizedTemplateName) {
			content, err := cluster.loadAndValidateLocalTemplate(readPath, normalizedTemplateName, !readOnly)
			if err == nil {
				return content, nil
			}
			if !errors.Is(err, os.ErrNotExist) {
				return nil, err
			}
		}
	}

	// Try repo cache, then fall back to embedded/shared dir
	content, err := cluster.loadTemplateFromRepo(normalizedTemplateName, forceRefresh, readOnly)
	if err != nil {
		if IsSharedDummyTemplate(normalizedTemplateName) {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModApp, config.LvlWarn,
				"Error loading template %s from repo cache, trying shared dummy fallback: %s", normalizedTemplateName, err)
			content, err = cluster.loadTemplateFromShared(normalizedTemplateName)
			if err != nil {
				return nil, err
			}
		} else {
			return nil, fmt.Errorf("template %q not found in local or repo cache", normalizedTemplateName)
		}
	}

	canonicalContent, _, err := CanonicalizeAppContent(content, "")
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModApp, config.LvlWarn,
			"Error canonicalizing template file %s: %s", normalizedTemplateName, err)
		return nil, err
	}
	if err := cluster.validateTemplateDeploymentPaths(canonicalContent, normalizedTemplateName); err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModApp, config.LvlWarn,
			"Invalid template file %s after canonicalization: %s", normalizedTemplateName, err)
		return nil, err
	}

	return canonicalContent, nil
}

func (cluster *Cluster) validateTemplateDeploymentPaths(content []byte, template string) error {
	appViper := viper.New()
	appViper.SetConfigType("toml")
	if err := appViper.ReadConfig(bytes.NewBuffer(content)); err != nil {
		return err
	}

	var appcnf config.AppConfig
	appcnf.Deployment = config.NewDeploymentConfig()
	if err := appViper.Unmarshal(&appcnf); err != nil {
		return err
	}

	if appcnf.Deployment == nil {
		return nil
	}
	if resolveErrs := appcnf.Deployment.ResolvePaths(); len(resolveErrs) > 0 {
		for _, resolveErr := range resolveErrs {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModApp, config.LvlErr,
				"Template %q deployment path resolution error: %v", template, resolveErr)
		}
		return fmt.Errorf("invalid deployment path mapping for template %q", template)
	}

	return nil
}

func (cluster *Cluster) LoadTemplateToViper(content []byte) (*viper.Viper, error) {
	if content == nil {
		return nil, errors.New("template content is empty")
	}

	// read parsed content (toml format) and merge it into the app configuration
	appViper := viper.New()
	appViper.SetConfigType("toml")
	err := appViper.ReadConfig(bytes.NewBuffer(content))
	if err != nil {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModApp, config.LvlWarn, "Error reading parsed template file: %s", err)
		return nil, err
	}

	return appViper, nil
}

func (cluster *Cluster) ParseTemplateContent(app *App, content []byte) ([]byte, error) {
	var err error

	if app.AppClusterSubstitute == "" {
		// If the app cluster substitute is empty, generate it
		app.AppClusterSubstitute, err = cluster.GetAppsSubstitutionJSon(app)
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModApp, config.LvlWarn, "Error getting app cluster substitute for %s:%s: %s", app.Host, app.Port, err)
		}
	}

	// If the app cluster substitute is still empty, use the template as is
	var parsed = string(content)
	if app.AppClusterSubstitute != "" {
		parsed, err = cluster.ParseAppTemplate(string(content), app.AppClusterSubstitute)
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModApp, config.LvlWarn, "Error parsing template file: %s", err)
			return nil, err
		}
	}
	return []byte(parsed), nil
}

func (cluster *Cluster) RefreshAppTemplateMD5(app *App) error {
	if app.IsHashingTemplate {
		return nil
	}
	// a monitor-only app (#2209) is never provisioned: it has no service definition to hash,
	// and rendering one refuses it (no image) with APPERR012, which failed the app
	if app.AppConfig != nil && app.AppConfig.IsMonitorOnly() {
		return nil
	}
	// the hash is the OpenSVC service definition's: another orchestrator has none to render, and a
	// value it refuses is not this app's failure there (APPERR012)
	if !cluster.rawOrchestrator().Traits().HasServiceConfigKeys {
		return nil
	}

	app.IsHashingTemplate = true
	defer func() {
		app.IsHashingTemplate = false
	}()

	// Get the current app template MD5
	res, err := cluster.OpenSVCGetAppTemplateV2(app)
	if err != nil {
		return err
	}

	app.TemplateMD5 = misc.GetMD5HashFromBytes(res)

	if app.TemplateMD5Prov != "" {
		if app.HasTemplateMD5Diff() {
			if app.HasProvisionCookie() {
				app.SetReprovCookie()
			}
		} else {
			app.DelReprovisionCookie()
		}
	}
	return nil
}

func (cluster *Cluster) RefreshAllAppTemplateMD5() {
	for _, app := range cluster.Apps {
		if app.IsHashingTemplate {
			continue
		}

		err := cluster.RefreshAppTemplateMD5(app)
		if err != nil {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can not refresh app template MD5 for app %s:  %s ", app.GetId(), err)
		}
	}
}

func (cluster *Cluster) LoadAppTemplateMD5Provisioned(app *App) error {
	templatefile := filepath.Join(app.Datadir, "opensvc_template.json")
	_, err := os.Stat(templatefile)
	if err != nil {
		return err
	}

	content, err := os.ReadFile(templatefile)
	if err != nil {
		return err
	}

	app.TemplateMD5Prov = misc.GetMD5HashFromBytes(content)
	return nil
}

func (cluster *Cluster) LoadAllAppTemplateMD5Provisioned() {
	for _, app := range cluster.Apps {
		err := cluster.LoadAppTemplateMD5Provisioned(app)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "Can not load app template MD5 provisioned for app %s:  %s ", app.GetId(), err)
		}

		if cluster.RefreshTemplateMD5Chan == nil {
			cluster.RefreshTemplateMD5Chan = make(chan *App, 10)
		}
		cluster.EnqueueRefreshAppTemplateMD5(app)
	}
}

// InitiateRefreshTemplateMD5Worker starts a worker to refresh app template MD5 hashes.
// It exits cleanly when the channel is closed.
func (cluster *Cluster) CreateTemplateMD5Channel() {
	cluster.RefreshTemplateMD5Chan = make(chan *App, 10)
}

func (cluster *Cluster) InitiateRefreshTemplateMD5Worker() {
	for app := range cluster.RefreshTemplateMD5Chan {
		if app == nil {
			continue
		}

		if err := cluster.RefreshAppTemplateMD5(app); err != nil {
			cluster.LogModulePrintf(
				cluster.Conf.Verbose,
				config.ConstLogModOrchestrator,
				config.LvlErr,
				"Cannot refresh app template MD5 for app %s: %s",
				app.GetId(), err,
			)
		}
	}

	cluster.LogModulePrintf(
		cluster.Conf.Verbose,
		config.ConstLogModOrchestrator,
		config.LvlInfo,
		"RefreshTemplateMD5 worker stopped (channel closed)",
	)
}

func (cluster *Cluster) CloseRefreshTemplateMD5Worker() {
	close(cluster.RefreshTemplateMD5Chan)
}

func (cluster *Cluster) EnqueueRefreshAppTemplateMD5(app *App) {
	if app == nil {
		return
	}

	defer func() {
		_ = recover() // ignore panic if channel is closed
	}()

	select {
	case cluster.RefreshTemplateMD5Chan <- app:
		// Enqueued successfully
	default:
		// Channel full — drop silently
	}
}
