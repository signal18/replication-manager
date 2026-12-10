package cluster

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/state"
)

// canonicalExpectStatus returns a sorted, deduplicated representation of a
// (post-Normalize) expect-status string so that "200,204" and "204,200"
// produce the same key.  Falls back to the raw string on parse failure
// (defensive; valid configs always parse after Normalize).
func canonicalExpectStatus(s string) string {
	codes, err := config.ParseExpectStatus(s)
	if err != nil || len(codes) == 0 {
		return s
	}
	sort.Ints(codes)
	parts := make([]string, len(codes))
	for i, c := range codes {
		parts[i] = strconv.Itoa(c)
	}
	return strings.Join(parts, ",")
}

// buildLocalCheckKey returns a deduplication key for a route's local
// reachability probe.  Routes with identical keys exercise the same local
// network path and share a single check result.
//
//	tcp:        local-host + destination-port
//	http/https: local-host + destination-port + monitor contract
//	            (path, expected status, auth type/user/secret ref)
//
// http and https routes collapse to the same "http" local class because TLS
// terminates at the HAProxy gateway; the backend always speaks plain HTTP
// regardless of the external scheme.
func buildLocalCheckKey(appHost string, route config.Route) string {
	port := route.DestinationPort
	if port == "" {
		port = route.Port
	}
	switch route.Protocol {
	case "tcp":
		return "local|tcp|" + appHost + "|" + port
	case "http", "https":
		// Defaults match what RouteMonitor.Normalize() would produce for a zero-value
		// monitor, ensuring nil and explicit-default monitors share the same key.
		monPath, expectStatus, authType, authUser, authSecretVar := "/", "200", "", "", ""
		if route.Monitor != nil {
			m := *route.Monitor
			m.Normalize()
			monPath = m.Path
			expectStatus = canonicalExpectStatus(m.ExpectStatus)
			authType = m.AuthType
			authUser = m.AuthUser
			authSecretVar = m.AuthSecretVar
		}
		return strings.Join([]string{"local", "http", appHost, port, monPath, expectStatus, authType, authUser, authSecretVar}, "|")
	default:
		return "local|unsupported|" + route.Protocol + "|" + appHost + "|" + port
	}
}

func (app *App) GetMonitoringStatus() string {
	cluster := app.ClusterGroup
	routes := app.GetAppConfig().Deployment.Routes
	appErrKeys := []string{ErrAppConnectFailed, ErrAppUnexpectedStatus, ErrAppTCPConnectFailed, ErrAppUnsupportedProto, ErrAppGatewayConflict, ErrAppDbProvision, ErrAppPingFailed, ErrAppCertificate, ErrAppLiveResize, ErrAppServiceDefinition, ErrAppProductCheck, ErrAppCheckSlow, ErrAppTemplateDrift, ErrAppConfigFileConflict, ErrAppRouteNotPublished}
	errStates := make(map[string]state.State)

	// Live resize (prov-app-dynamic-resource): a failed one stays visible until one goes through.
	if msg := app.getLiveResizeError(); msg != "" {
		errStates[ErrAppLiveResize] = state.State{ErrType: "WARN", ErrKey: ErrAppLiveResize, ErrDesc: fmt.Sprintf(config.ClusterError[ErrAppLiveResize], app.GetId(), msg), ServerUrl: app.Host}
	}

	// Service definition refused (a client value the rendering does not take): visible until
	// one renders, the provisioning and the definition refresh cannot run before.
	if msg := app.getServiceDefinitionError(); msg != "" {
		errStates[ErrAppServiceDefinition] = state.State{ErrType: "ERROR", ErrKey: ErrAppServiceDefinition, ErrDesc: fmt.Sprintf(config.ClusterError[ErrAppServiceDefinition], app.GetId(), msg), ServerUrl: app.Host}
	}

	// The app's configuration (APP_CONFIG_SECTION.md): its template moved on (drift), its old
	// file says something else than its entry. States of the config domain.
	if msg := app.getTemplateDrift(); msg != "" {
		errStates[ErrAppTemplateDrift] = state.State{ErrType: "WARN", ErrKey: ErrAppTemplateDrift, ErrDesc: fmt.Sprintf(config.ClusterError[ErrAppTemplateDrift], app.GetId(), msg), ServerUrl: app.Host}
	}
	if msg := cluster.appFileConflict(app.Name); msg != "" {
		errStates[ErrAppConfigFileConflict] = state.State{ErrType: "WARN", ErrKey: ErrAppConfigFileConflict, ErrDesc: fmt.Sprintf(config.ClusterError[ErrAppConfigFileConflict], app.GetId(), app.Name, msg), ServerUrl: app.Host}
	}

	// Database auto-create (#1870): a refused provision stays visible until one goes through.
	if msg := app.DbProvisionError; msg != "" {
		errStates[ErrAppDbProvision] = state.State{ErrType: "WARN", ErrKey: ErrAppDbProvision, ErrDesc: fmt.Sprintf(config.ClusterError[ErrAppDbProvision], app.GetId(), msg), ServerUrl: app.Host}
	}

	// Gateway conflict check: surface the conflict as WARN state and let the rest
	// of the monitoring checks run — local reachability is independent of gateway
	// route ownership.
	if app.AppConfig != nil {
		if conflicted, reason := cluster.IsAppGatewayConflicted(app.AppConfig.AppHost, app.AppConfig.AppPort); conflicted {
			errStates[ErrAppGatewayConflict] = state.State{
				ErrType:   "WARN",
				ErrKey:    ErrAppGatewayConflict,
				ErrDesc:   fmt.Sprintf(config.ClusterError[ErrAppGatewayConflict], app.GetId(), reason),
				ServerUrl: app.Host,
			}
		}
	}
	failureThreshold := appErrorDebounceThreshold(cluster.Conf)
	routeEndpoint := func(route config.Route) string {
		normalized := route
		normalized.Normalize()
		return config.BuildRouteStateKey(normalized)
	}
	debouncedRecordAppErr := func(routeKey string, states []state.State, routeErr error) {
		failCount := app.IncAppErrConsecutiveCnt(routeKey)
		if failCount < failureThreshold {
			cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModApp, config.LvlDbg,
				"Debounced app check failure for app %s endpoint %s: %s (fail count %d/%d)",
				app.Name,
				routeKey,
				routeErr,
				failCount,
				failureThreshold,
			)
			return
		}

		for _, st := range states {
			errStates[st.ErrKey] = st
		}
	}
	markSuccessfulRouteCheck := func(routeKey string) {
		app.ResetAppErrConsecutiveCnt(routeKey)
	}

	if len(routes) == 0 {
		// No route: the app lives on the cluster network only (a database, a cache). It
		// is up when its port answers, probed over TCP on the app host; a process that
		// listens on nothing (app-monitor-mode = ping, #1919) is up when its host answers
		// an ICMP echo; a web service (app-monitor-mode = http/https, #2209) when a GET
		// answers the expected status in time, https-cert also when its certificate is
		// valid and not about to expire (else AppWarning).
		app.ResetAppErrConsecutiveCntExcept("app-port") // routes gone: their debounce counters go with them
		_, product := app.appProductMonitorFor()
		sig := noRouteCheckSig(app.AppConfig, app.GetHost()) + "|product=" + strconv.FormatBool(product)
		res := app.runCheck("app-port", sig, appCheckInterval(app.AppConfig), time.Now(), func() appCheckResult {
			errKey, err := app.probeNoRoute(time.Duration(cluster.Conf.Timeout) * time.Second)
			return appCheckResult{err: err, errKey: errKey}
		})
		app.keepCheckResults(map[string]bool{"app-port": true})
		if res.err != nil {
			desc := app.noRouteProbeErrDesc(res.errKey, res.err)
			if ago, busy := app.productAnsweredRecently(time.Now()); busy && res.errKey == ErrAppProductCheck && !appProductGone(res.err) {
				// the product answered a few checks ago: a busy app (a load, a merge) whose check
				// timed out, a warning with the probe's error, never Failed (APPERR022)
				app.ResetAppErrConsecutiveCnt("app-port")
				errStates[ErrAppCheckSlow] = app.checkSlowState(ago, desc)
			} else {
				debouncedRecordAppErr("app-port", []state.State{{ErrType: "WARN", ErrKey: res.errKey, ErrDesc: desc, ServerUrl: app.Host}}, res.err)
			}
		} else {
			app.ResetAppErrConsecutiveCnt("app-port")
		}
		for _, key := range appErrKeys {
			if st, ok := errStates[key]; ok {
				app.RecordAppError(key, st)
			} else {
				app.ResetAppError(key)
			}
		}
		app.SetRouteStatuses(nil)
		// the product plugin's findings (persistence, replication, memory...): states of their
		// own domain; one of the HA view makes a running app warn, never fail
		var productHA bool
		if product {
			productHA = app.recordProductFindings(app.GetProductStatus())
		} else {
			app.recordProductFindings(nil)
			app.setProductStatus(nil)
		}
		return noRouteAppState(errStates, productHA)
	}

	// Run each unique local endpoint check exactly once.
	type localResult struct {
		err    error
		status int    // HTTP status code; 0 for TCP
		errKey string // error key for debounce reporting on HTTP failure
	}
	appHost := app.GetHost()
	localCache := make(map[string]*localResult)
	// Each check runs on its interval (#2362): a local endpoint shared by several routes
	// on the shortest of theirs.
	now := time.Now()
	checkKeys := make(map[string]bool)
	localInterval := make(map[string]time.Duration)
	for _, route := range routes {
		lKey := buildLocalCheckKey(appHost, route)
		iv := routeCheckInterval(app.AppConfig, route)
		if cur, seen := localInterval[lKey]; !seen || iv < cur {
			localInterval[lKey] = iv
		}
	}
	for _, route := range routes {
		lKey := buildLocalCheckKey(appHost, route)
		if _, seen := localCache[lKey]; seen {
			continue
		}
		checkKey := "local " + lKey
		switch route.Protocol {
		case "https", "http":
			checkKeys[checkKey] = true
			r := app.runCheck(checkKey, lKey, localInterval[lKey], now, func() appCheckResult {
				status, _, err := app.GetAppLocalHTTPStatus(route, false)
				res := appCheckResult{err: err, status: status, errKey: ErrAppConnectFailed}
				if isAppUnexpectedStatus(err) {
					res.errKey = ErrAppUnexpectedStatus
				}
				return res
			})
			localCache[lKey] = &localResult{err: r.err, status: r.status, errKey: r.errKey}
		case "tcp":
			checkKeys[checkKey] = true
			r := app.runCheck(checkKey, lKey, localInterval[lKey], now, func() appCheckResult {
				return appCheckResult{err: app.GetAppLocalTCPStatus(route), errKey: ErrAppTCPConnectFailed}
			})
			localCache[lKey] = &localResult{err: r.err, errKey: r.errKey}
		default:
			localCache[lKey] = &localResult{err: fmt.Errorf("unsupported protocol: %s", route.Protocol)}
		}
	}

	// Evaluate each route using cached local results; also run external checks.
	routeStatuses := make([]config.RouteStatus, 0, len(routes))
	for _, route := range routes {
		routeKey := routeEndpoint(route)
		routeStatus := config.RouteStatus{Route: route, Status: stateAppRunning}
		routeNorm := route
		routeNorm.Normalize()
		routeLabel := " on route " + routeNorm.Label()
		lKey := buildLocalCheckKey(appHost, route)

		// a route named in this instance's Cloud18 DNS zone while no gateway domain is set: its
		// DNS record is never created (BashScriptProvDNS refuses), its name never resolves. Its
		// external check would only say "no such host" forever: the cause is said instead
		// (APPERR025, config), the local check standing for the route
		if res := localCache[lKey]; res != nil && res.err == nil && cluster.routeNotPublishable(route) {
			errStates[ErrAppRouteNotPublished] = state.State{ErrType: "WARN", ErrKey: ErrAppRouteNotPublished, ErrFrom: "APP",
				ErrDesc: fmt.Sprintf(config.ClusterError[ErrAppRouteNotPublished], app.GetId(), routeNorm.Label()), ServerUrl: app.Host}
			app.ResetAppErrConsecutiveCnt(routeKey)
			routeStatuses = append(routeStatuses, routeStatus)
			continue
		}

		switch route.Protocol {
		case "https", "http":
			localRes := localCache[lKey]
			if localRes.err != nil {
				// The external check is not run while the local one fails, and its kept
				// result is dropped at the end of the pass: once the local check passes
				// again, the external one runs fresh (#2362).
				errDesc := fmt.Sprintf(config.ClusterError[ErrAppConnectFailed], app.GetId(), localRes.err)
				if localRes.errKey == ErrAppUnexpectedStatus {
					errDesc = fmt.Sprintf(config.ClusterError[ErrAppUnexpectedStatus], app.GetId(), localRes.status)
				}
				debouncedRecordAppErr(routeKey, []state.State{{ErrType: "WARN", ErrKey: localRes.errKey, ErrDesc: errDesc + routeLabel, ServerUrl: app.Host}}, localRes.err)
				routeStatus.Status = stateFailed
			} else {
				checkKey := "external " + routeKey
				checkKeys[checkKey] = true
				ext := app.runCheck(checkKey, externalCheckSig(route, lKey), routeCheckInterval(app.AppConfig, route), now, func() appCheckResult {
					status, _, err := app.GetAppHTTPStatus(route, false)
					return appCheckResult{err: err, status: status}
				})
				extStatus, extErr := ext.status, ext.err
				if extErr == nil {
					markSuccessfulRouteCheck(routeKey)
				} else {
					errKey := ErrAppConnectFailed
					errDesc := fmt.Sprintf(config.ClusterError[ErrAppConnectFailed], app.GetId(), extErr)
					if isAppUnexpectedStatus(extErr) {
						errKey = ErrAppUnexpectedStatus
						errDesc = fmt.Sprintf(config.ClusterError[ErrAppUnexpectedStatus], app.GetId(), extStatus)
					}
					debouncedRecordAppErr(routeKey, []state.State{{ErrType: "WARN", ErrKey: errKey, ErrDesc: errDesc + routeLabel, ServerUrl: app.Host}}, extErr)
					routeStatus.Status = stateAppWarning
				}
			}
		case "tcp":
			localRes := localCache[lKey]
			if localRes.err != nil {
				// Temporary compatibility: emit APPERR003 (canonical) and APPERR001 together.
				debouncedRecordAppErr(routeKey, []state.State{
					{ErrType: "WARN", ErrKey: ErrAppTCPConnectFailed, ErrDesc: fmt.Sprintf(config.ClusterError[ErrAppTCPConnectFailed], app.GetId(), localRes.err) + routeLabel, ServerUrl: app.Host},
					{ErrType: "WARN", ErrKey: ErrAppConnectFailed, ErrDesc: fmt.Sprintf(config.ClusterError[ErrAppConnectFailed], app.GetId(), localRes.err) + routeLabel, ServerUrl: app.Host},
				}, localRes.err)
				routeStatus.Status = stateFailed
			} else {
				checkKey := "external " + routeKey
				checkKeys[checkKey] = true
				ext := app.runCheck(checkKey, externalCheckSig(route, lKey), routeCheckInterval(app.AppConfig, route), now, func() appCheckResult {
					return appCheckResult{err: app.GetAppTCPStatus(route)}
				})
				if ext.err != nil {
					routeStatus.Status = stateAppWarning
				} else {
					markSuccessfulRouteCheck(routeKey)
				}
			}
		default:
			// Keep APPERR004 argument order aligned with config.ClusterError format string.
			errStates[ErrAppUnsupportedProto] = state.State{ErrType: "WARN", ErrKey: ErrAppUnsupportedProto, ErrDesc: fmt.Sprintf(config.ClusterError[ErrAppUnsupportedProto], route.Protocol, app.GetId()) + routeLabel, ServerUrl: app.Host}
			app.ResetAppErrConsecutiveCnt(routeKey)
			routeStatus.Status = stateFailed
		}

		routeStatuses = append(routeStatuses, routeStatus)
	}

	// Aggregate app status:
	//   Failed     – all deduped local endpoints are down (vacuously true when no local checks exist)
	//   AppWarning – at least one local endpoint succeeds but some route has an issue
	//   Running    – all checks pass
	//
	// Note: route.Primary is intentionally not used here. A primary route can be
	// locally down while a secondary route's local check keeps the app at
	// AppWarning; Failed is only reached when every unique local backend fails.
	allLocalFailed := true
	for _, res := range localCache {
		if res.err == nil {
			allLocalFailed = false
			break
		}
	}

	var primaryStatus string
	if allLocalFailed {
		primaryStatus = stateFailed
	} else {
		anyNotRunning := false
		for _, rs := range routeStatuses {
			if rs.Status != stateAppRunning {
				anyNotRunning = true
				break
			}
		}
		if anyNotRunning {
			primaryStatus = stateAppWarning
		} else {
			primaryStatus = stateAppRunning
		}
	}

	// An app with routes whose app-monitor-mode names a product (rabbitmq: its management UI is
	// a route) gets its product check too, on the app's interval: its values and findings, never a
	// second state machine. A failed product check warns (APPERR013, debounced like the routes'):
	// the routes say whether the app answers, the plugin what the product reports.
	if m, product := app.appProductMonitorFor(); product {
		checkKeys["product"] = true
		res := app.runCheck("product", "product="+m.Product(), appCheckInterval(app.AppConfig), now, func() appCheckResult {
			return appCheckResult{err: app.probeProduct(m, time.Duration(cluster.Conf.Timeout)*time.Second), errKey: ErrAppProductCheck}
		})
		if res.err != nil {
			debouncedRecordAppErr("product", []state.State{{ErrType: "WARN", ErrKey: ErrAppProductCheck, ErrDesc: app.noRouteProbeErrDesc(ErrAppProductCheck, res.err), ServerUrl: app.Host}}, res.err)
			if primaryStatus == stateAppRunning {
				primaryStatus = stateAppWarning
			}
		} else {
			app.ResetAppErrConsecutiveCnt("product")
		}
		if app.recordProductFindings(app.GetProductStatus()) && primaryStatus == stateAppRunning {
			primaryStatus = stateAppWarning
		}
	} else {
		app.recordProductFindings(nil)
		app.setProductStatus(nil)
	}
	for _, key := range appErrKeys {
		if st, ok := errStates[key]; ok {
			app.RecordAppError(key, st)
		} else {
			app.ResetAppError(key)
		}
	}
	app.SetRouteStatuses(routeStatuses)

	app.keepCheckResults(checkKeys)

	return primaryStatus
}

func (app *App) GetAppLocalHTTPStatus(route config.Route, getBody bool) (int, []byte, error) {
	port := route.DestinationPort
	if port == "" {
		port = route.Port
	}
	route.CName = app.GetHost() + ":" + port
	// Clear Mode so GetAppHTTPStatus doesn't re-append SourcePort on top of the
	// already-resolved host:destPort address.
	route.Mode = ""
	a, b, err := app.GetAppHTTPStatus(route, getBody)
	if err != nil {
		// TLS terminates at HAProxy for all gateway-hosted routes, so the
		// backend always speaks plain HTTP regardless of the external protocol
		// or any auth configuration.  Always fall back to HTTP so a healthy
		// backend is not misreported as down when the HTTPS check fails.
		fallback := route
		fallback.Protocol = "http"
		return app.GetAppHTTPStatus(fallback, getBody)
	}
	return a, b, nil
}

// GetDeploymentRoutesSnapshot returns a copy of the app's current deployment
// routes taken under the app lock.  Use this when reading routes outside the
// app's own goroutine to avoid racing with API route mutations.
func (app *App) GetDeploymentRoutesSnapshot() []config.Route {
	app.Lock()
	defer app.Unlock()
	if app.AppConfig == nil || app.AppConfig.Deployment == nil || len(app.AppConfig.Deployment.Routes) == 0 {
		return nil
	}
	cp := make([]config.Route, len(app.AppConfig.Deployment.Routes))
	copy(cp, app.AppConfig.Deployment.Routes)
	return cp
}

// appUnexpectedStatusError: the HTTP check got an answer outside the accepted codes
// (APPERR002), told from a failed connection (APPERR001) with errors.As, never by its text.
type appUnexpectedStatusError struct{ Code int }

func (e *appUnexpectedStatusError) Error() string {
	return fmt.Sprintf("unexpected status code %d", e.Code)
}

// isAppUnexpectedStatus: err is an answer outside the accepted codes.
func isAppUnexpectedStatus(err error) bool {
	var statusErr *appUnexpectedStatusError
	return errors.As(err, &statusErr)
}

// appHTTPCheckMaxBody: the most of a response body an HTTP check reads.
const appHTTPCheckMaxBody = 1 << 20

func (app *App) GetAppHTTPStatus(route config.Route, getBody bool) (int, []byte, error) {
	cluster := app.ClusterGroup

	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(cluster.Conf.Timeout)*time.Second)
	defer cancel()

	tr := &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}
	client := &http.Client{Transport: tr}
	// A fresh Transport is built per call, so its keep-alive connection (and the
	// persistConn.readLoop/writeLoop goroutines it spawns) would otherwise never
	// be closed once this function returns, leaking a socket + goroutines on
	// every successful check. Close it explicitly, matching the convention used
	// for the ephemeral arbitrator client in cluster_set.go.
	defer client.CloseIdleConnections()

	host := route.CName
	if route.Mode == "port" && route.SourcePort != "" {
		host = route.CName + ":" + route.SourcePort
	}

	monPath := "/"
	if route.Monitor != nil && route.Monitor.Path != "" {
		monPath = route.Monitor.Path
	}

	urlpost := "https://" + host + monPath
	if route.Protocol == "http" {
		urlpost = "http://" + host + monPath
		client.Transport = &http.Transport{} // Reset transport for HTTP
	}

	// Create a request with context
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, urlpost, nil)
	if err != nil {
		return -1, nil, fmt.Errorf("failed to create request to %s: %v", urlpost, err)
	}

	// Inject auth header when configured (HTTP/HTTPS only).
	if route.Monitor != nil {
		switch route.Monitor.AuthType {
		case "basic":
			if route.Monitor.AuthSecretVar != "" {
				secret, serr := cluster.GetAppDecryptedVariableValue(app, route.Monitor.AuthSecretVar)
				if serr != nil {
					return -1, nil, fmt.Errorf("monitor basic auth: cannot resolve secret var %q for app %s route %s: %v",
						route.Monitor.AuthSecretVar, app.Name, route.CName, serr)
				}
				req.SetBasicAuth(route.Monitor.AuthUser, secret)
			}
		case "bearer":
			if route.Monitor.AuthSecretVar != "" {
				secret, serr := cluster.GetAppDecryptedVariableValue(app, route.Monitor.AuthSecretVar)
				if serr != nil {
					return -1, nil, fmt.Errorf("monitor bearer auth: cannot resolve secret var %q for app %s route %s: %v",
						route.Monitor.AuthSecretVar, app.Name, route.CName, serr)
				}
				req.Header.Set("Authorization", "Bearer "+secret)
			}
		}
	}

	resp, err := client.Do(req)
	if err != nil {
		return -1, nil, fmt.Errorf("error connecting to %s: %v", urlpost, err)
	}
	defer resp.Body.Close()

	// The body is read up to appHTTPCheckMaxBody (F4): a check decides on the status, and
	// a service that runs elsewhere (#2209) may answer a page of any size on every tick.
	body, err := io.ReadAll(io.LimitReader(resp.Body, appHTTPCheckMaxBody))
	if err != nil {
		return resp.StatusCode, nil, fmt.Errorf("error reading response body from %s: %v", urlpost, err)
	}

	// Determine accepted status codes from the monitor config; default to 200.
	expectedCodes := []int{200}
	if route.Monitor != nil && route.Monitor.ExpectStatus != "" {
		if codes, perr := config.ParseExpectStatus(route.Monitor.ExpectStatus); perr == nil && len(codes) > 0 {
			expectedCodes = codes
		}
	}
	accepted := false
	for _, code := range expectedCodes {
		if resp.StatusCode == code {
			accepted = true
			break
		}
	}
	if !accepted {
		return resp.StatusCode, body, &appUnexpectedStatusError{Code: resp.StatusCode}
	}

	if !getBody {
		return resp.StatusCode, nil, nil
	}

	return resp.StatusCode, body, nil
}

func (app *App) GetAppLocalTCPStatus(route config.Route) error {
	port := route.DestinationPort
	if port == "" {
		port = route.Port
	}
	route.CName = app.GetHost()
	route.Port = port
	// Clear Mode so GetAppTCPStatus doesn't override Port with SourcePort.
	route.Mode = ""
	return app.GetAppTCPStatus(route)
}

func (app *App) GetAppTCPStatus(route config.Route) error {
	cluster := app.ClusterGroup
	dialer := net.Dialer{}
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(cluster.Conf.Timeout)*time.Second)
	defer cancel()

	// For external TCP checks use the source port (the gateway listener port).
	// For local checks the caller has already set route.Port to the destination port.
	port := route.Port
	if route.Mode == "port" && route.CName != "" && route.SourcePort != "" {
		port = route.SourcePort
	}
	if port == "" {
		port = route.DestinationPort
	}

	conn, err := dialer.DialContext(ctx, "tcp", fmt.Sprintf("%s:%s", route.CName, port))
	if err != nil {
		return fmt.Errorf("error connecting to %s:%s: %v", route.CName, port, err)
	}
	defer conn.Close()

	return nil
}

// CheckPrimaryRoute mutates app.AppConfig.Deployment.Routes/PrimaryRoute, so
// it must take app.Mutex: buildAppSubstitutionView (app_get.go) clones these
// same fields under the same lock to build a race-free copy for template
// substitution, and that only works if every writer shares the lock.
func (app *App) CheckPrimaryRoute() {
	cluster := app.ClusterGroup
	app.Lock()
	hasPrimaryRoute := false
	for _, route := range app.AppConfig.Deployment.Routes {
		if route.Primary {
			hasPrimaryRoute = true
			app.AppConfig.Deployment.PrimaryRoute = route
			break
		}
	}
	assignedFirstAsPrimary := false
	if !hasPrimaryRoute && len(app.AppConfig.Deployment.Routes) > 0 {
		app.AppConfig.Deployment.Routes[0].Primary = true
		app.AppConfig.Deployment.PrimaryRoute = app.AppConfig.Deployment.Routes[0]
		assignedFirstAsPrimary = true
	}
	app.Unlock()

	if assignedFirstAsPrimary {
		cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModApp, config.LvlInfo, "No primary route defined for app %s, setting first route as primary", app.Name)
	}
}

// noRouteAppState: the state of an app without a route, from the result of this tick's probe
// only: the probe's own failure (confirmed by its debounce) fails the app; every other open state
// of the app (a slow check of a busy app, a certificate to renew, a refused live resize or service
// definition, a gateway conflict) is a fact about a running app, a warning, as a finding of the
// product's HA view; a fact of the config domain (template drift, file conflict) leaves its state
// alone (T3/T4). A state recorded at any earlier time never fails a probe that answers now.
func noRouteAppState(errStates map[string]state.State, productHA bool) string {
	warn := productHA
	for key := range errStates {
		switch key {
		case ErrAppProductCheck, ErrAppTCPConnectFailed, ErrAppPingFailed, ErrAppConnectFailed, ErrAppUnexpectedStatus:
			return stateFailed
		case ErrAppTemplateDrift, ErrAppConfigFileConflict:
		default:
			warn = true
		}
	}
	if warn {
		return stateAppWarning
	}
	return stateAppRunning
}
