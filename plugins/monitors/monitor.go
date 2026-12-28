// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

// Package monitors is the common interface of the product monitors (plugins/monitors/<product>),
// derived from the database monitor's (plugins/monitors/rdbms, RDBMS_SEAM.md): a monitor's Refresh
// reads the product under the context's deadline (F1, F2) and returns what it read, its Checks
// return the findings of that read, and the cluster opens each finding as the app's state (T3,
// T5 stay in one place). It imports no cluster package: a product monitor registers itself at
// init (Register) and the binary links them through plugins/monitors/builtin, which the server
// package imports.
package monitors

import (
	"context"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/signal18/replication-manager/graphite"
	"github.com/signal18/replication-manager/utils/releases"
)

// The states a product monitor's findings open (config.ClusterError), all at server level (the
// app host). The cluster says the domain of each (T3).
const (
	ErrCheck       = "APPERR013" // the product check failed (connect, AUTH, protocol): the app's failure
	ErrPersistence = "APPERR014" // the dataset is not saved (background save or AOF write failing)
	ErrReplication = "APPERR015" // a replica's link to its master is down
	ErrMemory      = "APPERR016" // memory near its limit while evicting (or refusing writes)
	ErrNoMaxMemory = "APPERR017" // no memory limit: the cache can grow to the node's memory
	ErrConnections = "APPERR018" // connections refused or at their limit
	ErrHealth      = "APPERR021" // the product's own health (an Elasticsearch cluster yellow or red, a Kafka partition offline or under-replicated)
	ErrStatus      = "APPERR024" // the product answers but does not serve the status its monitor reads (a PHP-FPM pool status): a configuration to render
)

// The levels of a monitor's status summary.
const (
	StatusOK    = "ok"
	StatusWarn  = "warn"
	StatusError = "error"
)

// The roles of a monitored object.
const (
	RolePrimary    = "primary"
	RoleReplica    = "replica"
	RoleStandalone = "standalone"
)

// Graph is one value a monitor draws on the Graphs page (graphite/graphs.go).
type Graph = graphite.MonitorGraph

// The units of a graph.
const (
	GraphUnitBytes   = graphite.GraphUnitBytes
	GraphUnitPercent = graphite.GraphUnitPercent
	GraphUnitSeconds = graphite.GraphUnitSeconds
	GraphUnitBool    = graphite.GraphUnitBool
)

// MaxLinks bounds the links of one status (F4).
const MaxLinks = 32

// Target is what a product monitor connects to. Password is read from the app's secrets at check
// time and never kept on the status nor written in a log or an error (F10). Prev is the previous
// status of the same app (nil the first time), for the counters read as deltas.
type Target struct {
	Host     string
	Port     string
	User     string // the product's user when it has one, "" its default
	Password string
	Timeout  time.Duration
	Prev     *Status
}

// Link is a replication link the product reports (a Redis replica and its master), read only:
// repman shows it, it does not repoint it.
type Link struct {
	Role       string `json:"role"` // "master": the link to this app's master; "replica": a replica of this app
	Host       string `json:"host"`
	Port       string `json:"port"`
	Status     string `json:"status"`     // up, down, online, wait_bgsave...
	OffsetLag  int64  `json:"offsetLag"`  // bytes behind the master, -1 when unknown
	LagSeconds int64  `json:"lagSeconds"` // seconds since the last interaction, -1 when unknown
}

// Finding is one check's result: the app's state the cluster opens (Key one of the Err* keys).
type Finding struct {
	Key      string `json:"key"`
	Severity string `json:"severity"` // ERROR or WARN
	Text     string `json:"text"`
}

// Status is what one Refresh read of the product, with the findings of its Checks. It is
// replaced whole at each check, never mutated after it is published: readers take the pointer
// under the app lock.
type Status struct {
	Kind     string            `json:"kind"`
	Product  string            `json:"product"` // the monitor: redis, memcached...
	Flavor   string            `json:"flavor"`  // what answered: valkey, redis, memcached
	Version  string            `json:"version"`
	Role     string            `json:"role"`   // primary, replica, standalone
	Values   map[string]string `json:"values"` // a fixed list of keys per product (bounded, F4)
	Counters map[string]int64  `json:"-"`      // the raw counters, for the next check's deltas
	Links    []Link            `json:"links,omitempty"`
	Findings []Finding         `json:"findings,omitempty"`
	Error    string            `json:"error,omitempty"`
	// Status, StatusLevel: the product's own status in one word and its level, set by the monitor
	// when its product has a word of its own (an Elasticsearch health, a Valkey loading its
	// dataset, a ClickHouse read only), else derived from the findings by the cluster
	Status      string `json:"-"`
	StatusLevel string `json:"-"`
	// Support: the release support of the version read, nil when unknown
	Support   *releases.Support `json:"support,omitempty"`
	CheckedAt time.Time         `json:"checkedAt"`
	// LastOK: the last check that read the product, carried over by a failed one
	LastOK time.Time `json:"lastOk,omitempty"`
	// Observed: what the Refresh read that its Checks need and the status does not show (the
	// monitor's own type); the cluster drops it once the checks ran, never published (F4)
	Observed interface{} `json:"-"`
}

// Monitor is a product monitor: the interface of the database monitor (Refresh, Checks) for a
// product an app runs.
type Monitor interface {
	// Product: its name, the app-monitor-mode value that chooses it
	Product() string
	// ConfiguratorType: the configurator type (moduleset) the product declares (the redis
	// monitor: valkey), "" none
	ConfiguratorType() string
	// Refresh connects to the target and reads what the product reports, within the context's
	// deadline; it makes no decision on what it read (F1: read only)
	Refresh(ctx context.Context, t Target) (*Status, error)
	// Checks: the findings of the checks on what a Refresh read (prev: the previous status, nil
	// the first time), in the order the cluster opens them
	Checks(st *Status, prev *Status) []Finding
	// Graphs: the keys of its status drawn on the Graphs page, with unit and counter or level, a
	// fixed list (F4)
	Graphs() []Graph
}

// Tags is a product monitor that relies on tags of its configurator type: the cluster ensures
// them, claimed by "monitor:<product>", when an app of the monitor appears (the php monitor reads
// the pool status the php tag status renders). CONFIGURATOR_TYPES.md section 4.
type Tags interface {
	ConfiguratorTags() []string
}

// Application is a product monitor of an application (a site and its runtime: the php monitor),
// not of a data product (Redis/Valkey, Memcached, Manticore, Elasticsearch...): its app holds no
// data, is the target of no replication link and is no row of the database servers table. A
// product monitor without this method is a data product's.
type Application interface {
	IsApplication() bool
}

// Check is one whole check of a monitor: its Refresh, then its Checks on what it read, the
// observation dropped (the status the cluster publishes).
func Check(ctx context.Context, m Monitor, t Target) (*Status, error) {
	st, err := m.Refresh(ctx, t)
	if err != nil || st == nil {
		return st, err
	}
	st.Findings = m.Checks(st, t.Prev)
	st.Observed = nil
	return st, nil
}

var (
	registryMu sync.RWMutex
	registry   = map[string]Monitor{}
)

// Register adds a monitor under its product name (the app-monitor-mode value); each monitor
// package registers itself in its init.
func Register(m Monitor) {
	registryMu.Lock()
	defer registryMu.Unlock()
	registry[strings.ToLower(m.Product())] = m
}

// ByName: the monitor of an app-monitor-mode value, if one is registered.
func ByName(name string) (Monitor, bool) {
	registryMu.RLock()
	defer registryMu.RUnlock()
	m, ok := registry[strings.ToLower(strings.TrimSpace(name))]
	return m, ok
}

// Names: the registered products, sorted (the app-monitor-mode values they add).
func Names() []string {
	registryMu.RLock()
	defer registryMu.RUnlock()
	out := make([]string, 0, len(registry))
	for n := range registry {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// HTTP is the HTTP client of the product monitors (Elasticsearch, ClickHouse, RabbitMQ, PHP):
// never through an HTTP proxy. A product check reads the app at its cluster-internal address;
// http.DefaultClient takes HTTP_PROXY / HTTPS_PROXY from repman's environment, and a proxy
// answers for an app that is gone (a 503 of the proxy while Elasticsearch restarted): the stopped
// app read as a product error instead of a refused port, and the restart gave up at its stop
// step. One shared transport: the checks run every interval.
var HTTP = &http.Client{Transport: transport()}

// HTTPNoRedirect is HTTP returning a redirect as the answer (the PHP check: the site's own
// redirects, to https or a login, are answers, never followed).
var HTTPNoRedirect = &http.Client{
	Transport:     HTTP.Transport,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// transport is Go's default transport without its proxy.
func transport() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.Proxy = nil
	return t
}

// Pct: part of total in percent, "" when total is unknown or zero.
func Pct(part, total int64) string {
	if total <= 0 {
		return ""
	}
	return strconv.FormatFloat(float64(part)*100/float64(total), 'f', 1, 64)
}

// Delta: the growth of a counter since the previous check, 0 the first time or after a restart
// (the counter went back).
func Delta(prev *Status, key string, cur int64) int64 {
	if prev == nil || prev.Counters == nil {
		return 0
	}
	p, ok := prev.Counters[key]
	if !ok || cur < p {
		return 0
	}
	return cur - p
}

// HumanBytes renders a byte count for a state's text.
func HumanBytes(b int64) string {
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

// InfoInt: the integer value of key k of a read (0 when absent or not a number).
func InfoInt(m map[string]string, k string) int64 {
	v, _ := strconv.ParseInt(strings.TrimSpace(m[k]), 10, 64)
	return v
}

// FirstN: the first n elements of s (all of them when fewer).
func FirstN(s []string, n int) []string {
	if len(s) > n {
		return s[:n]
	}
	return s
}
