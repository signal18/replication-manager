// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cluster

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/signal18/replication-manager/plugins/replication/wire"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/utils/releases"
	"github.com/signal18/replication-manager/utils/state"
	"github.com/signal18/replication-manager/utils/version"
)

// monitor_app (MONITOR_PLUGIN.md, "Apps behind the Monitor interface"): an app answers Monitor,
// and a product monitor plugin, chosen by the app's app-monitor-mode, does its check in place of
// the plain port probe of an app without a route. One check, one state: the product check is the
// app's check, never a second monitor next to it.

// MonitorKindApp is the kind of an app.
const MonitorKindApp = "monitor_app"

// The states a product monitor plugin opens (config.ClusterError), all at server level (the app
// host). appProductStateDomain says the domain of each (T3).
const (
	ErrAppProductCheck       = "APPERR013" // the product check failed (connect, AUTH, protocol): the app's failure
	ErrAppProductPersistence = "APPERR014" // the dataset is not saved (background save or AOF write failing)
	ErrAppProductReplication = "APPERR015" // a replica's link to its master is down
	ErrAppProductMemory      = "APPERR016" // memory near its limit while evicting (or refusing writes)
	ErrAppProductNoMaxMemory = "APPERR017" // no memory limit: the cache can grow to the node's memory
	ErrAppProductConnections = "APPERR018" // connections refused or at their limit
	ErrAppProductHealth      = "APPERR021" // the product's own health (an Elasticsearch cluster yellow or red, a Kafka partition offline or under-replicated)
	ErrAppCheckSlow          = "APPERR022" // the check timed out or outlived its tick while the product answered within appProductGraceChecks: busy, not down (a warning)
	ErrAppProductStatus      = "APPERR024" // the product answers but does not serve the status its monitor reads (a PHP-FPM pool status): a configuration to render
	ErrAppRouteNotPublished  = "APPERR025" // a route named in the instance's Cloud18 DNS zone on an instance without a gateway domain: its record cannot be created
)

// appProductGraceChecks: a check that fails within this many check intervals of the product's last
// answer is a slow check of a busy app (APPERR022, a warning), never its failure. Past it, the
// failure counts as before (APPERR013, Suspect then Failed).
const appProductGraceChecks = 5

// The domains of a finding (T3).
const (
	AppProductDomainHA       = "ha"
	AppProductDomainWorkload = "workload"
	AppProductDomainConfig   = "config"
)

// appProductFindingKeys: every key a finding may open, reset when absent.
var appProductFindingKeys = []string{ErrAppProductPersistence, ErrAppProductReplication, ErrAppProductMemory, ErrAppProductNoMaxMemory, ErrAppProductConnections, ErrAppProductHealth, ErrAppProductStatus}

// appProductStateDomain: the state machine an app state goes to (EmitAppErrors). Every other app
// state is the app's health, in the HA view.
func appProductStateDomain(key string) string {
	switch key {
	case ErrAppProductMemory, ErrAppProductConnections:
		return AppProductDomainWorkload
	case ErrAppProductNoMaxMemory, ErrAppTemplateDrift, ErrAppConfigFileConflict, ErrAppProductStatus, ErrAppRouteNotPublished, ErrAppSensorSilent:
		return AppProductDomainConfig
	}
	return AppProductDomainHA
}

// AppProductTarget is what a product plugin connects to. Password is read from the app's secrets
// at check time and never kept on the status nor written in a log or an error (F10). Prev is the
// previous status of the same app (nil the first time), for the counters read as deltas.
type AppProductTarget struct {
	Host     string
	Port     string
	User     string // the product's user when it has one (appProductUser), "" its default
	Password string
	Timeout  time.Duration
	Prev     *AppProductStatus
}

// appProductHTTP is the HTTP client of the product checks (Elasticsearch, ClickHouse, RabbitMQ,
// PHP): never through an HTTP proxy. A product check reads the app at its cluster-internal
// address; http.DefaultClient takes HTTP_PROXY / HTTPS_PROXY from repman's environment, and a
// proxy answers for an app that is gone (a 503 of the proxy while Elasticsearch restarted): the
// stopped app read as a product error instead of a refused port (appProductGone), and the
// restart gave up at its stop step. One shared transport: the checks run every interval.
var appProductHTTP = &http.Client{Transport: appProductTransport()}

// appProductHTTPNoRedirect is appProductHTTP returning a redirect as the answer (the PHP check:
// the site's own redirects, to https or a login, are answers, never followed).
var appProductHTTPNoRedirect = &http.Client{
	Transport:     appProductHTTP.Transport,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// appProductTransport is Go's default transport without its proxy.
func appProductTransport() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.Proxy = nil
	return t
}

// AppProductLink is a replication link the product reports (a Redis replica and its master),
// read only: repman shows it, it does not repoint it.
type AppProductLink struct {
	Role       string `json:"role"` // "master": the link to this app's master; "replica": a replica of this app
	Host       string `json:"host"`
	Port       string `json:"port"`
	Status     string `json:"status"`     // up, down, online, wait_bgsave...
	OffsetLag  int64  `json:"offsetLag"`  // bytes behind the master, -1 when unknown
	LagSeconds int64  `json:"lagSeconds"` // seconds since the last interaction, -1 when unknown
}

// AppProductFinding becomes a state of the app (Key one of appProductFindingKeys).
type AppProductFinding struct {
	Key      string `json:"key"`
	Severity string `json:"severity"` // ERROR or WARN
	Text     string `json:"text"`
}

// AppProductStatus is the result of one product check. It is replaced whole at each check, never
// mutated after it is published: readers take the pointer under the app lock.
type AppProductStatus struct {
	Kind      string              `json:"kind"`
	Product   string              `json:"product"` // the plugin: redis, memcached...
	Flavor    string              `json:"flavor"`  // what answered: valkey, redis, memcached
	Version   string              `json:"version"`
	Role      string              `json:"role"`   // primary, replica, standalone
	Values    map[string]string   `json:"values"` // a fixed list of keys per product (bounded, F4)
	Counters  map[string]int64    `json:"-"`      // the raw counters, for the next check's deltas
	Links     []AppProductLink    `json:"links,omitempty"`
	Findings  []AppProductFinding `json:"findings,omitempty"`
	Error     string              `json:"error,omitempty"`
	// Status, StatusLevel: the product's own status in one word and its level (StatusSummary),
	// set by the plugin when its product has a word of its own (an Elasticsearch health, a Valkey
	// loading its dataset, a ClickHouse read only), else derived from the findings (appStatusWord)
	// Internal: the GUI shows the app's state and its states (APPERR0xx with their message, where
	// the product's own term may appear); the word stays in Values["status"] (the raw key/values)
	Status      string    `json:"-"`
	StatusLevel string    `json:"-"`
	// Support: the release support of the version read (monitor_support.go), nil when unknown
	Support *releases.Support `json:"support,omitempty"`
	CheckedAt   time.Time `json:"checkedAt"`
	// LastOK: the last check that read the product, carried over by a failed one
	LastOK time.Time `json:"lastOk,omitempty"`
}

// AppProductMonitor is a product monitor plugin. Check connects to the target, reads what the
// product reports and returns it; it must return within the context's deadline.
type AppProductMonitor interface {
	Product() string
	// ConfiguratorType: the configurator type (moduleset) the product declares (the redis monitor:
	// valkey), "" none
	ConfiguratorType() string
	Check(ctx context.Context, t AppProductTarget) (*AppProductStatus, error)
	// Graphs: the keys of its status drawn on the Graphs page, with unit and counter or level
	// (monitor_graphs.go), a fixed list (F4)
	Graphs() []MonitorGraph
}

// AppProductMonitorTags is a product monitor that relies on tags of its configurator type: the
// cluster ensures them, claimed by "monitor:<product>", when an app of the monitor appears (the php
// monitor reads the pool status the php tag status renders). CONFIGURATOR_TYPES.md section 4.
type AppProductMonitorTags interface {
	ConfiguratorTags() []string
}

// AppProductMonitorApplication is a product monitor of an application (a site and its runtime: the
// php monitor), not of a data product (Redis/Valkey, Memcached, Manticore, Elasticsearch...): its
// app holds no data, is the target of no replication link (CanReplicate) and is no row of the
// database servers table; it keeps its place among the cluster's apps. A product monitor without
// this method is a data product's.
type AppProductMonitorApplication interface {
	IsApplication() bool
}

// maxAppProductLinks bounds the links of one status (F4).
const maxAppProductLinks = 32

var (
	appProductMonitorsMu sync.RWMutex
	appProductMonitors   = map[string]AppProductMonitor{}
)

// registerAppProductMonitor adds a plugin under its product name (the app-monitor-mode value);
// each plugin file registers itself in its init.
func registerAppProductMonitor(m AppProductMonitor) {
	appProductMonitorsMu.Lock()
	defer appProductMonitorsMu.Unlock()
	appProductMonitors[strings.ToLower(m.Product())] = m
}

// appProductMonitorByName: the plugin for an app-monitor-mode value, if one exists.
func appProductMonitorByName(name string) (AppProductMonitor, bool) {
	appProductMonitorsMu.RLock()
	defer appProductMonitorsMu.RUnlock()
	m, ok := appProductMonitors[strings.ToLower(strings.TrimSpace(name))]
	return m, ok
}

// AppProductMonitorNames: the registered products, sorted (the app-monitor-mode values they add).
func AppProductMonitorNames() []string {
	appProductMonitorsMu.RLock()
	defer appProductMonitorsMu.RUnlock()
	out := make([]string, 0, len(appProductMonitors))
	for n := range appProductMonitors {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// appProductMonitorFor: the plugin of the app, when its app-monitor-mode names one and the
// cluster has not switched product monitoring off (monitor-app-product, T14).
func (app *App) appProductMonitorFor() (AppProductMonitor, bool) {
	if app.AppConfig == nil {
		return nil, false
	}
	if app.ClusterGroup != nil && app.ClusterGroup.Conf != nil && !app.ClusterGroup.Conf.MonitorAppProduct {
		return nil, false
	}
	return appProductMonitorByName(app.AppConfig.AppMonitorMode)
}

// appProductPasswordKeys: the app secret holding the product's password, first found wins.
var appProductPasswordKeys = []string{"VALKEY_PASSWORD", "REDIS_PASSWORD", "REQUIREPASS", "MEMCACHED_PASSWORD", "ELASTIC_PASSWORD", "RABBITMQ_DEFAULT_PASS", "CLICKHOUSE_PASSWORD"}

// appProductPassword reads the product's password from the app's secrets (decrypted), "" when the
// app has none.
func (app *App) appProductPassword() string {
	if app.ClusterGroup == nil {
		return ""
	}
	values := app.ClusterGroup.appSecretValues(app)
	for _, k := range appProductPasswordKeys {
		if v := values[k]; v != "" {
			return v
		}
	}
	return ""
}

// appProductUserKeys: the app variable holding the product's user, first found wins.
var appProductUserKeys = []string{"RABBITMQ_DEFAULT_USER", "CLICKHOUSE_USER"}

// appProductUser is the product's user from the app's variables, "" when the app sets none.
func (app *App) appProductUser() string {
	if app.AppConfig == nil || app.AppConfig.Deployment == nil {
		return ""
	}
	for _, k := range appProductUserKeys {
		for _, v := range app.AppConfig.Deployment.Variables {
			if v.Name == k && v.Type != config.VariableTypeSecret && v.Value != "" {
				return v.Value
			}
		}
	}
	return ""
}

// rabbitMQManagementPort, rabbitMQAMQPPort: the ports of the rabbitmq template (its app-port is the
// management API's, which the monitor reads; the CDC publishes on AMQP).
const (
	rabbitMQManagementPort = 15672
	rabbitMQAMQPPort       = 5672
)

// cdcEndpoint is where a CDC index of target engine writes into the app: its product host and
// port, and for RabbitMQ the AMQP port when the app's port is the management one, with its user;
// for ClickHouse its user (CLICKHOUSE_USER, "" the plugin's default).
func (app *App) cdcEndpoint(engine string) wire.Endpoint {
	port, _ := strconv.Atoi(app.GetPort())
	e := wire.Endpoint{Host: app.productHost(), Port: port}
	switch strings.ToLower(strings.TrimSpace(engine)) {
	case "rabbitmq":
		if port == rabbitMQManagementPort {
			e.Port = rabbitMQAMQPPort
		}
		e.User = app.appProductUser()
	case "clickhouse":
		e.User = app.appProductUser()
	}
	return e
}

// probeProduct runs the product check of the app and publishes its status. The returned error is
// the app's failure (APPERR013), with the password masked in its text.
func (app *App) probeProduct(m AppProductMonitor, timeout time.Duration) error {
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	password := app.appProductPassword()
	prev := app.GetProductStatus()
	t := AppProductTarget{Host: app.productHost(), Port: app.AppConfig.AppPort, User: app.appProductUser(), Password: password, Timeout: timeout, Prev: prev}
	st, err := m.Check(ctx, t)
	now := time.Now()
	if err != nil {
		msg := maskSecret(err.Error(), password)
		failed := &AppProductStatus{Kind: MonitorKindApp, Product: m.Product(), Error: msg, Status: "DOWN", StatusLevel: MonitorStatusError, CheckedAt: now}
		if prev != nil {
			failed.LastOK = prev.LastOK
		}
		app.setProductStatus(failed)
		return fmt.Errorf("%s", msg)
	}
	if st == nil {
		st = &AppProductStatus{}
	}
	st.Kind, st.Product, st.CheckedAt, st.LastOK = MonitorKindApp, m.Product(), now, now
	if len(st.Links) > maxAppProductLinks {
		st.Links = append([]AppProductLink(nil), st.Links[:maxAppProductLinks]...)
	}
	for i := range st.Findings {
		st.Findings[i].Text = maskSecret(st.Findings[i].Text, password)
	}
	appStatusWord(st)
	app.setProductStatus(st)
	if app.ClusterGroup != nil {
		// after the publish: the support reads the version just read (GetVersion)
		if s := app.ClusterGroup.monitorSupport(app); s != nil {
			withSupport := *st
			withSupport.Support = s
			app.setProductStatus(&withSupport)
		}
	}
	app.sendProductMetrics(m, prev, st)
	return nil
}

// productHost: the host the product check connects to. As the http check
// (appMonitorHTTPRoute), a full app-host name (with a dot: a service that lives elsewhere, a
// monitor-only app) is called as is, a short one on the app's cluster address.
func (app *App) productHost() string {
	if app.AppConfig != nil && strings.Contains(app.AppConfig.AppHost, ".") {
		return app.AppConfig.AppHost
	}
	return app.GetHost()
}

// maskSecret removes a secret from a text (F10).
func maskSecret(text, secret string) string {
	if secret == "" {
		return text
	}
	return strings.ReplaceAll(text, secret, "****")
}

func (app *App) setProductStatus(st *AppProductStatus) {
	app.Lock()
	app.MonitorStatus = st
	app.Unlock()
}

// GetProductStatus: the last product status of the app, nil without a product plugin.
func (app *App) GetProductStatus() *AppProductStatus {
	app.Lock()
	defer app.Unlock()
	return app.MonitorStatus
}

// recordProductFindings turns the findings of the last product status into the app's states,
// each key reset when its finding is gone (or the product is not checked any more). Flap-free
// (T5): a finding becomes a state once appErrorDebounceThreshold consecutive product checks
// reported it (a check is counted once, by its time: this runs at every refresh, a check at its
// own interval), and its state goes at the first check without it. It returns whether one of the
// states recorded belongs to the HA view (the app then warns).
func (app *App) recordProductFindings(st *AppProductStatus) bool {
	open := map[string]AppProductFinding{}
	if st != nil && st.Error == "" {
		for _, f := range st.Findings {
			open[f.Key] = f
		}
	}
	threshold := appErrFailureThreshold
	if app.ClusterGroup != nil && app.ClusterGroup.Conf != nil {
		threshold = appErrorDebounceThreshold(app.ClusterGroup.Conf)
	}
	ha := false
	for _, key := range appProductFindingKeys {
		f, ok := open[key]
		if !ok {
			app.countProductFinding(key, time.Time{}, false)
			app.ResetAppError(key)
			continue
		}
		if app.countProductFinding(key, st.CheckedAt, true) < threshold {
			continue
		}
		errType := "WARN"
		if f.Severity == "ERROR" {
			errType = "ERROR"
		}
		app.RecordAppError(key, state.State{ErrType: errType, ErrKey: key, ErrFrom: "APP", ErrDesc: fmt.Sprintf(config.ClusterError[key], app.GetId(), f.Text), ServerUrl: app.Host})
		if appProductStateDomain(key) == AppProductDomainHA {
			ha = true
		}
	}
	return ha
}

// countProductFinding counts the consecutive product checks that reported a finding key, each
// check once (its CheckedAt), and returns the count; seen false resets it.
func (app *App) countProductFinding(key string, at time.Time, seen bool) int {
	app.Lock()
	defer app.Unlock()
	if app.findingChecks == nil {
		app.findingChecks, app.findingSeenAt = map[string]int{}, map[string]time.Time{}
	}
	if !seen {
		delete(app.findingChecks, key)
		delete(app.findingSeenAt, key)
		return 0
	}
	if !app.findingSeenAt[key].Equal(at) {
		app.findingSeenAt[key] = at
		app.findingChecks[key]++
	}
	return app.findingChecks[key]
}

// sendProductMetrics queues the values the app's product monitor graphs (Graphs) on the cluster's
// bounded metrics queue (T18), as app.<cluster>.<app>.<key>: the declared keys only, a fixed count
// per app (F4), carbon only (never the config git, T17); a counter as its rate since prev.
func (app *App) sendProductMetrics(m AppProductMonitor, prev, st *AppProductStatus) {
	cluster := app.ClusterGroup
	if cluster == nil || cluster.Conf == nil || !cluster.CanSendGraphiteMetrics() || cluster.ClusterGraphite == nil || st == nil {
		return
	}
	if metrics := productGraphMetrics(appGraphitePath(cluster.Name, app.Name), productGraphs(m), prev, st); len(metrics) > 0 {
		cluster.AddMetrics(metrics)
	}
}

// The Monitor interface of an app: kind monitor_app, its check its Refresh, its version, role and
// values from its product plugin when it has one.
var _ Monitor = (*App)(nil)

func (app *App) Kind() string { return MonitorKindApp }

// ConfiguratorType: the configurator type the app's monitor declares: the database server it runs
// (an engine app: db or postgres), else its monitor mode's (appConfiguratorTypeOf: rdbms, postgres,
// a product monitor, whatever the product monitoring switch), "" none.
func (app *App) ConfiguratorType() string {
	if app == nil || app.AppConfig == nil {
		return ""
	}
	if app.ClusterGroup != nil {
		if s := app.ClusterGroup.engineServerOfApp(app); s != nil {
			return s.ConfiguratorType()
		}
	}
	return appConfiguratorTypeOf(app.AppConfig)
}

// Check is the per-tick check of an app: its Refresh (the product check inside, when it has one).
func (app *App) Check(wg *sync.WaitGroup) {
	if wg != nil {
		defer wg.Done()
	}
	app.Refresh()
}

// CheckLate: the app's check is still running after its deadline (the cluster tick's scheduler,
// monitor_subscription.go): counted as a failed check, debounced like one, and alerted from the
// same place. An rdbms-mode app has no check of its own: nothing to count.
func (app *App) CheckLate(running time.Duration) {
	cluster := app.ClusterGroup
	if cluster == nil || cluster.Conf == nil || cluster.appMonitorServer(app) != nil {
		return
	}
	cluster.LogModulePrintf(cluster.Conf.Verbose, config.ConstLogModApp, config.LvlDbg,
		"app %s: its check is still running after %s, counted as a failed check", app.Name, running.Round(time.Second))
	// never wait here (called from the tick): a check applying its own observation holds the
	// lock, maybe across an orchestrator call; its observation stands for this tick
	if !app.stateApplyMu.TryLock() {
		return
	}
	defer app.stateApplyMu.Unlock()
	if app.GetState() == stateMaintenance {
		return
	}
	why := fmt.Sprintf("its check is still running after %s", running.Round(time.Second))
	if ago, busy := app.productAnsweredRecently(time.Now()); busy {
		// a busy app (its product answered a few checks ago): a slow check, not a failure
		app.RecordAppError(ErrAppCheckSlow, app.checkSlowState(ago, why))
		return
	}
	if _, product := app.appProductMonitorFor(); product {
		// the failure says why (its state, its alert); the check's own result replaces it
		app.RecordAppError(ErrAppProductCheck, state.State{ErrType: "WARN", ErrKey: ErrAppProductCheck, ErrDesc: app.noRouteProbeErrDesc(ErrAppProductCheck, errors.New(why)), ServerUrl: app.Host})
	}
	app.applyFailedObservation()
	app.commitStateTransitionAlert()
}

// appProductGone: the product check failed because nothing is there any more (its name no longer
// resolves, its port refuses), not because a busy product answered late: such a failure is never
// "slow" (APPERR022), it counts as a failure. A stopped OpenSVC service drops its DNS name at once;
// counted as slow, the app stayed AppWarning, never Failed, and an apply-config waiting for it to be
// down timed out at its stop step (valkey1 and memcache1, 08/12). probeProduct returns the error as
// text (masked), so the causes are read from it.
func appProductGone(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	for _, gone := range []string{"no such host", "connection refused", "no route to host", "host is unreachable", "network is unreachable"} {
		if strings.Contains(msg, gone) {
			return true
		}
	}
	return false
}

// productAnsweredRecently: how long ago the product monitor last read the product, and whether
// that is within appProductGraceChecks check intervals of now (the app is busy, not down).
func (app *App) productAnsweredRecently(now time.Time) (time.Duration, bool) {
	if _, product := app.appProductMonitorFor(); !product {
		return 0, false
	}
	st := app.GetProductStatus()
	if st == nil || st.LastOK.IsZero() {
		return 0, false
	}
	ago := now.Sub(st.LastOK)
	return ago, ago <= time.Duration(appProductGraceChecks)*appCheckInterval(app.AppConfig)
}

// checkSlowState: the warning of a slow check of a busy app (APPERR022), with why it failed.
func (app *App) checkSlowState(ago time.Duration, why string) state.State {
	return state.State{ErrType: "WARN", ErrKey: ErrAppCheckSlow, ErrDesc: fmt.Sprintf(config.ClusterError[ErrAppCheckSlow], app.GetId(), ago.Round(time.Second), why), ServerUrl: app.Host}
}

// CheckPending: a failure of the app is still being confirmed or still stands (a failed check,
// a fail count, a debounce below its threshold): the app is due at every tick, as runCheck runs
// such a check at every tick, so a failure is confirmed and a recovery seen in a few ticks.
func (app *App) CheckPending() bool {
	threshold := appErrFailureThreshold
	if app.ClusterGroup != nil && app.ClusterGroup.Conf != nil {
		threshold = appErrorDebounceThreshold(app.ClusterGroup.Conf)
	}
	app.Lock()
	defer app.Unlock()
	if app.FailCount > 0 || app.WarnCount > 0 {
		return true
	}
	for _, r := range app.CheckResults {
		if r.err != nil {
			return true
		}
	}
	for _, n := range app.AppErrConsecutiveMap {
		if n > 0 && n < threshold {
			return true
		}
	}
	return false
}

// subscriptionInterval: the interval of the app's subscription, the shortest of its checks'
// (app-monitor-interval, a route's monitor.interval); runCheck keeps each check on its own.
func (app *App) subscriptionInterval() time.Duration {
	cnf := app.GetAppConfig()
	iv := appCheckInterval(cnf)
	if cnf != nil && cnf.Deployment != nil {
		for _, r := range cnf.Deployment.Routes {
			if riv := routeCheckInterval(cnf, r); riv < iv {
				iv = riv
			}
		}
	}
	return iv
}

// appStatusWord completes the one-word status of a product check: the level follows the findings
// (an ERROR finding: error, a WARN one: warn), and a plugin that set no word of its own gets the
// level's (OK, WARNING, ERROR). The word is also a key of the status values (the generic view).
func appStatusWord(st *AppProductStatus) {
	if st == nil {
		return
	}
	level := MonitorStatusOK
	for _, f := range st.Findings {
		if f.Severity == "ERROR" {
			level = MonitorStatusError
			break
		}
		level = MonitorStatusWarn
	}
	if st.StatusLevel == "" || appStatusLevelRank(level) > appStatusLevelRank(st.StatusLevel) {
		st.StatusLevel = level
	}
	if st.Status == "" {
		st.Status = map[string]string{MonitorStatusOK: "OK", MonitorStatusWarn: "WARNING", MonitorStatusError: "ERROR"}[st.StatusLevel]
	}
	if st.Values != nil {
		st.Values["status"] = st.Status
	}
}

func appStatusLevelRank(level string) int {
	switch level {
	case MonitorStatusError:
		return 2
	case MonitorStatusWarn:
		return 1
	}
	return 0
}

// StatusSummary: the product's status in one word and its level from its last check; "" for an
// app no product monitor checks (its state says it).
func (app *App) StatusSummary() (string, string) {
	st := app.GetProductStatus()
	if st == nil {
		return "", ""
	}
	return st.Status, st.StatusLevel
}

// DisplayVersion: the product's version as it writes it, its first word (ClickHouse 26.8.57.3,
// Manticore 32.1.3 without its build and modules), "" when unknown.
func (app *App) DisplayVersion() string {
	st := app.GetProductStatus()
	if st == nil {
		return ""
	}
	if f := strings.Fields(st.Version); len(f) > 0 {
		return f[0]
	}
	return ""
}

// GetVersion: the product's version, nil when unknown.
func (app *App) GetVersion() *version.Version {
	st := app.GetProductStatus()
	if st == nil || st.Version == "" {
		return nil
	}
	v, _ := version.NewVersionFromString(st.Flavor, st.Version)
	return v
}

// Role: a product-monitored app is a primary in its own right (its product's own replication
// role, a Redis role:slave, is product information in its status); "" for an app without one.
func (app *App) Role() string {
	if _, ok := app.appProductMonitorFor(); ok {
		return MonitorRolePrimary
	}
	return ""
}

// StatusValues: the product's values (a copy).
func (app *App) StatusValues() map[string]string {
	out := map[string]string{}
	if st := app.GetProductStatus(); st != nil {
		for k, v := range st.Values {
			out[k] = v
		}
	}
	return out
}

// VariableValues: the app's variables (a copy).
func (app *App) VariableValues() map[string]string {
	app.Lock()
	defer app.Unlock()
	out := make(map[string]string, len(app.Variables))
	for k, v := range app.Variables {
		out[k] = v
	}
	return out
}

// ProvisionSections: an app's service is rendered from its template (OpenSVCProvisionAppV3), not
// from a section map yet.
func (app *App) ProvisionSections() map[string]map[string]string { return nil }

// productPct: part of total in percent, "" when total is unknown or zero.
func productPct(part, total int64) string {
	if total <= 0 {
		return ""
	}
	return strconv.FormatFloat(float64(part)*100/float64(total), 'f', 1, 64)
}

// productDelta: the growth of a counter since the previous check, 0 the first time or after a
// restart (the counter went back).
func productDelta(prev *AppProductStatus, key string, cur int64) int64 {
	if prev == nil || prev.Counters == nil {
		return 0
	}
	p, ok := prev.Counters[key]
	if !ok || cur < p {
		return 0
	}
	return cur - p
}

// productHumanBytes renders a byte count for a state's text.
func productHumanBytes(b int64) string {
	const unit = 1024
	if b < unit {
		return fmt.Sprintf("%d B", b)
	}
	div, exp := int64(unit), 0
	for n := b / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(b)/float64(div), "KMGTPE"[exp])
}
