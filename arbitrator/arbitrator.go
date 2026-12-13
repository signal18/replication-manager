//go:build arbitrator
// +build arbitrator

// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Author: Stephane Varoqui  <svaroqui@gmail.com>
// License: GNU General Public License, version 3. Redistribution/Reuse of this code is permitted under the GNU v3 license, as an additional term ALL code must carry the original Author(s) credit in comment form.
// See LICENSE in this directory for the integral text.

package arbitrator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/mux"
	"github.com/jmoiron/sqlx"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/server"
	"github.com/signal18/replication-manager/utils/dbhelper"
	"github.com/signal18/replication-manager/utils/misc"
	log "github.com/sirupsen/logrus"
	"github.com/spf13/cobra"
	_ "modernc.org/sqlite"
)

var (
	RepMan     *server.ReplicationManager
	memprofile string
	// Version is the semantic version number, e.g. 1.0.1
	Version string
	// Provisoning to add flags for compile
	// FullVersion is the semantic version number + git commit hash
	FullVersion string
	// Build is the build date of replication-manager
	Build       string
	GoOS        string = "linux"
	GoArch      string = "amd64"
	conf        config.Config
	WithTarball string
)

type route struct {
	Name        string
	Method      string
	Pattern     string
	HandlerFunc http.HandlerFunc
}

type routes []route

func newRouter() *mux.Router {

	router := mux.NewRouter().StrictSlash(true)
	for _, r := range rs {
		handler := r.HandlerFunc
		if r.Pattern != "/health" && r.Pattern != "/status" && r.Pattern != "/stats" && r.Pattern != "/version" && RepMan.Confs["arbitrator"].ArbitratorURICheck {
			handler = uriCheckMiddleware(handler)
		}
		router.
			Methods(r.Method).
			Path(r.Pattern).
			Name(r.Name).
			Handler(handler)
	}

	return router
}

var (
	uriCacheMu  sync.RWMutex
	uriCache    = make(map[string]time.Time)
	uriCacheTTL = 5 * time.Minute
	crmClient   = &http.Client{Timeout: 5 * time.Second}
)

func uriCheckMiddleware(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		uri := r.URL.Query().Get("uri")
		if uri == "" {
			w.Header().Set("Content-Type", "application/json; charset=UTF-8")
			w.WriteHeader(http.StatusForbidden)
			json.NewEncoder(w).Encode(map[string]string{"error": "missing required uri parameter"})
			log.Warnf("Rejected request to %s: missing uri parameter", r.URL.Path)
			return
		}

		uriCacheMu.RLock()
		if t, ok := uriCache[uri]; ok && time.Since(t) < uriCacheTTL {
			uriCacheMu.RUnlock()
			next(w, r)
			return
		}
		uriCacheMu.RUnlock()

		checkURL := RepMan.Confs["arbitrator"].ArbitratorURICheckURL
		if checkURL == "" {
			log.Warn("arbitrator-uri-check enabled but arbitrator-uri-check-url not set, rejecting all requests")
			w.Header().Set("Content-Type", "application/json; charset=UTF-8")
			w.WriteHeader(http.StatusServiceUnavailable)
			json.NewEncoder(w).Encode(map[string]string{"error": "uri check not configured"})
			return
		}

		resp, err := crmClient.Get(checkURL + "?uri=" + uri)
		if err != nil {
			log.Warnf("CRM uri check failed for %s: %s", uri, err)
			w.Header().Set("Content-Type", "application/json; charset=UTF-8")
			w.WriteHeader(http.StatusServiceUnavailable)
			json.NewEncoder(w).Encode(map[string]string{"error": "uri check unavailable"})
			return
		}
		resp.Body.Close()

		if resp.StatusCode != http.StatusOK {
			log.Warnf("Rejected request to %s: CRM returned %d for uri %s", r.URL.Path, resp.StatusCode, uri)
			w.Header().Set("Content-Type", "application/json; charset=UTF-8")
			w.WriteHeader(http.StatusForbidden)
			json.NewEncoder(w).Encode(map[string]string{"error": "uri not registered"})
			return
		}

		uriCacheMu.Lock()
		uriCache[uri] = time.Now()
		uriCacheMu.Unlock()

		next(w, r)
	}
}

var rs = routes{
	route{
		"Health",
		"GET",
		"/health",
		handlerHealth,
	},
	route{
		"Status",
		"GET",
		"/status",
		handlerHealth,
	},
	route{
		"Stats",
		"GET",
		"/stats",
		handlerStats,
	},
	route{
		"Version",
		"GET",
		"/version",
		handlerVersion,
	},
	route{
		"Log",
		"GET",
		"/log",
		handlerLog,
	},
	route{
		"Heartbeat",
		"POST",
		"/heartbeat",
		handlerHeartbeat,
	},
	route{
		"Arbitrator",
		"POST",
		"/arbitrator",
		handlerArbitrator,
	},
	route{
		"Forget",
		"POST",
		"/forget/",
		handlerForget,
	},
}

type response struct {
	Arbitration   string `json:"arbitration"`
	ElectedMaster string `json:"master"`
}

var (
	arbitratorDB   *sqlx.DB
	arbitratorDBMu sync.Mutex

	lastGoodHostMu sync.Mutex
	lastGoodHost   string

	lastReconnectAttempt time.Time
	reconnectCooldown    = 2 * time.Second
)

// defaultArbitratorConnectTimeoutSeconds is both the flag default and the
// fallback used whenever arbitrator-connect-timeout is non-positive.
const defaultArbitratorConnectTimeoutSeconds = 3

// arbitratorConnectTimeoutSeconds returns the configured connect/ping
// timeout, clamping non-positive values to the default. Passing 0 through
// unclamped would flip this flag's two use sites to opposite failure modes:
// context.WithTimeout(ctx, 0) expires immediately (every liveness ping on an
// otherwise-healthy connection would fail, forcing a reconnect on every
// request), while the MySQL DSN's "timeout=0s" means unbounded on the dial
// side — exactly backwards from what a operator typing 0 for "no timeout"
// would expect from either.
func arbitratorConnectTimeoutSeconds() int {
	t := RepMan.Confs["arbitrator"].ArbitratorConnectTimeout
	if t <= 0 {
		return defaultArbitratorConnectTimeoutSeconds
	}
	return t
}

func init() {
	cobra.OnInitialize()
	rootCmd.AddCommand(arbitratorCmd)
	arbitratorCmd.Flags().StringVar(&conf.ArbitratorAddress, "arbitrator-bind-address", "0.0.0.0:10001", "Arbitrator API port")
	arbitratorCmd.Flags().StringVar(&conf.ArbitratorDriver, "arbitrator-driver", "sqlite", "sqlite|mysql, use a local sqllite or use a mysql backend")
	arbitratorCmd.Flags().BoolVar(&conf.ArbitratorURICheck, "arbitrator-uri-check", false, "When true, validate client URI against CRM before accepting requests")
	arbitratorCmd.Flags().StringVar(&conf.ArbitratorURICheckURL, "arbitrator-uri-check-url", "", "CRM health endpoint URL for URI validation (e.g. https://crm.cloud18.io/api/health)")
	arbitratorCmd.Flags().IntVar(&conf.ArbitratorConnectTimeout, "arbitrator-connect-timeout", defaultArbitratorConnectTimeoutSeconds, "MySQL connect timeout in seconds per backend host when the arbitrator connects or reconnects, and the bound on liveness-checking an existing connection, kept short so a down host doesn't stall the whole arbitrator. Non-positive values fall back to the default rather than meaning \"no timeout\"")

}

var arbitratorCmd = &cobra.Command{
	Use:   "arbitrator",
	Short: "Arbitrator environment",
	Long:  `The arbitrator is used for false positive detection`,
	Run: func(cmd *cobra.Command, args []string) {
		RepMan = new(server.ReplicationManager)
		RepMan.InitConfig(conf, false)

		if _, ok := RepMan.Confs["arbitrator"]; !ok {
			log.Fatal("Could not find [arbitrator] configuration section. Provide a config file with an [arbitrator] section or use the Docker env-backed entrypoint configuration.")
		}

		if _, err := getArbitratorDB(); err != nil {
			log.WithError(err).Error("Arbitrator database unavailable at startup, will keep retrying on incoming requests")
		}

		router := newRouter()
		log.Infof("Arbitrator listening on %s", RepMan.Confs["arbitrator"].ArbitratorAddress)
		log.Fatal(http.ListenAndServe(RepMan.Confs["arbitrator"].ArbitratorAddress, router))
	},
}

func getArbitratorBackendStorageConnection() (*sqlx.DB, error) {
	switch RepMan.Confs["arbitrator"].ArbitratorDriver {
	case "sqlite":
		return dbhelper.SQLiteConnect(conf.WorkingDir)
	case "mysql":
		return connectArbitratorMySQL()
	default:
		return nil, fmt.Errorf("unsupported arbitrator-driver %q", RepMan.Confs["arbitrator"].ArbitratorDriver)
	}
}

// arbitratorMySQLHosts returns the configured MySQL backend hosts in
// configured order.
func arbitratorMySQLHosts() ([]string, error) {
	var hosts []string
	for _, h := range strings.Split(RepMan.Confs["arbitrator"].Hosts, ",") {
		h = strings.TrimSpace(h)
		if h != "" {
			hosts = append(hosts, h)
		}
	}
	if len(hosts) == 0 {
		return nil, fmt.Errorf("arbitrator mysql backend requires [arbitrator].db-servers-hosts (example: \"127.0.0.1:3306\")")
	}
	return hosts, nil
}

// arbitratorHostTrialOrder puts the last-known-good host first (if any),
// followed by the remaining configured hosts in their configured order, so
// reconnects prefer the backend that was last reachable.
func arbitratorHostTrialOrder(hosts []string) []string {
	lastGoodHostMu.Lock()
	good := lastGoodHost
	lastGoodHostMu.Unlock()

	if good == "" {
		return hosts
	}
	ordered := make([]string, 0, len(hosts))
	ordered = append(ordered, good)
	for _, h := range hosts {
		if h != good {
			ordered = append(ordered, h)
		}
	}
	return ordered
}

func setLastGoodHost(h string) {
	lastGoodHostMu.Lock()
	lastGoodHost = h
	lastGoodHostMu.Unlock()
}

// connectArbitratorMySQL tries the configured MySQL backend hosts, last-known-
// good host first, and returns the first one that accepts a connection.
func connectArbitratorMySQL() (*sqlx.DB, error) {
	hosts, err := arbitratorMySQLHosts()
	if err != nil {
		return nil, err
	}

	arbConf := RepMan.Confs["arbitrator"]
	credential := arbConf.DecryptSecretValue("db-servers-credential", arbConf.User)
	if !strings.Contains(credential, ":") {
		return nil, fmt.Errorf("arbitrator mysql backend requires [arbitrator].db-servers-credential in \"user:password\" format")
	}
	user, pass := misc.SplitPair(credential)

	var lastErr error
	for _, h := range arbitratorHostTrialOrder(hosts) {
		host, port := misc.SplitHostPort(h)
		// dbhelper.MySQLConnect uses sqlx.Connect, which already opens and
		// pings the connection, so err == nil here implies a verified connection.
		db, err := dbhelper.MySQLConnect(user, pass, dbhelper.GetAddress(host, port, ""), fmt.Sprintf("timeout=%ds", arbitratorConnectTimeoutSeconds()))
		if err != nil {
			lastErr = err
			log.Warnf("Arbitrator failed to connect to MySQL backend %s: %s", h, err)
			continue
		}
		log.Infof("Arbitrator connected to MySQL backend %s", h)
		setLastGoodHost(h)
		return db, nil
	}
	return nil, fmt.Errorf("arbitrator could not connect to any MySQL backend from: %s (last error: %v)", RepMan.Confs["arbitrator"].Hosts, lastErr)
}

// prepareNewArbitratorConnection finishes setting up a connection freshly
// opened by getArbitratorBackendStorageConnection (pool limits, schema)
// before it is published as the active handle. The caller only publishes the
// connection if this succeeds. db is already a verified connection: both
// SQLiteConnect and MySQLConnect go through sqlx.Connect, which pings before
// returning, so no extra Ping() is needed here.
// Schema creation is best-effort: a least-privilege MySQL account (DML-only
// against a pre-provisioned schema) lacks CREATE and would otherwise never
// be allowed to reconnect even though the existing table works fine.
func prepareNewArbitratorConnection(db *sqlx.DB) {
	if RepMan.Confs["arbitrator"].ArbitratorDriver == "sqlite" {
		db.SetMaxOpenConns(1)
		db.SetMaxIdleConns(1)
		// WAL is asked for (SQLiteConnect); a file system without shared memory (a network mount)
		// keeps the rollback journal: say which mode the store runs in
		var mode string
		if err := db.QueryRowx("PRAGMA journal_mode").Scan(&mode); err == nil {
			log.Infof("Arbitrator SQLite store opened, journal mode %s", mode)
		}
	}
	if err := dbhelper.SetHeartbeatTable(db); err != nil {
		log.WithError(err).Warn("Error creating arbitrator heartbeat table, continuing with existing schema")
	}
}

// getArbitratorDB is the single recovery path for the arbitrator's database
// handle: it returns the existing connection if healthy, or transparently
// reconnects (last-known-good host first for MySQL) if not. A short cooldown
// avoids hammering an unreachable backend on every request.
func getArbitratorDB() (*sqlx.DB, error) {
	arbitratorDBMu.Lock()
	defer arbitratorDBMu.Unlock()

	if arbitratorDB != nil {
		// SQLite: a local file and a single connection (prepareNewArbitratorConnection).
		// A connection in use is the store working, never a lost one: the ping would
		// wait behind that request, and closing the handle on a ping past its
		// deadline answered "database is closed" to the requests still using it and
		// SQLITE_BUSY to the handle opened next to it (the old connection still held
		// the file), HTTP 500 for half a minute during a failover.
		sqlite := RepMan.Confs["arbitrator"].ArbitratorDriver == "sqlite"
		if sqlite && arbitratorDB.Stats().InUse > 0 {
			return arbitratorDB, nil
		}
		// Bounded: a plain Ping() has no deadline and can block on the OS-level
		// TCP timeout (minutes) against a backend that silently drops packets
		// (network partition) instead of refusing the connection. Since this
		// runs under arbitratorDBMu on every request, an unbounded ping here
		// would stall the whole arbitrator for every cluster, not just the one
		// hitting the dead connection — exactly the failure mode this reconnect
		// path exists to avoid.
		pingTimeout := time.Duration(arbitratorConnectTimeoutSeconds()) * time.Second
		ctx, cancel := context.WithTimeout(context.Background(), pingTimeout)
		err := arbitratorDB.PingContext(ctx)
		cancel()
		if err == nil {
			return arbitratorDB, nil
		}
		if sqlite && errors.Is(err, context.DeadlineExceeded) {
			// the single connection was taken by a request between the check and the ping: busy, not lost
			return arbitratorDB, nil
		}
		log.WithError(err).Warn("Arbitrator database connection lost, attempting to reconnect")
		arbitratorDB.Close()
		arbitratorDB = nil
	}

	if !lastReconnectAttempt.IsZero() && time.Since(lastReconnectAttempt) < reconnectCooldown {
		return nil, fmt.Errorf("arbitrator database is unavailable, retrying shortly")
	}
	lastReconnectAttempt = time.Now()

	newDB, err := getArbitratorBackendStorageConnection()
	if err != nil {
		return nil, fmt.Errorf("arbitrator database is unavailable: %w", err)
	}

	prepareNewArbitratorConnection(newDB)

	arbitratorDB = newDB
	lastReconnectAttempt = time.Time{}
	return arbitratorDB, nil
}

// handlerVersion reports the running build so operators can verify what is
// deployed — election semantics changed across builds and an unversioned
// arbitrator made that impossible to diagnose.
func handlerVersion(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json; charset=UTF-8")
	json.NewEncoder(w).Encode(map[string]string{"version": Version, "fullVersion": FullVersion})
}

func handlerHealth(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json; charset=UTF-8")

	// getArbitratorDB already validates the handle with a bounded PingContext
	// before returning it — a second, unbounded db.Ping() here would be both
	// redundant on the healthy path and, in the narrow window where the
	// connection dies between the two calls, exactly the unbounded-block
	// hazard the bounded ping was added to eliminate.
	if _, err := getArbitratorDB(); err != nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		_ = json.NewEncoder(w).Encode(map[string]string{"status": "failed"})
		return
	}

	w.WriteHeader(http.StatusOK)
	if err := json.NewEncoder(w).Encode(map[string]string{"status": "ok"}); err != nil {
		log.Errorln(err)
	}
}

// arbLogBuf is a small in-memory ring buffer of recent arbitration decisions,
// exposed at GET /log for debugging (safe to hide or remove later).
var (
	arbLogMu  sync.Mutex
	arbLogBuf []string
)

func arbLogf(format string, args ...interface{}) {
	arbLogMu.Lock()
	defer arbLogMu.Unlock()
	arbLogBuf = append(arbLogBuf, time.Now().Format("15:04:05")+" "+fmt.Sprintf(format, args...))
	if len(arbLogBuf) > 2000 {
		arbLogBuf = arbLogBuf[len(arbLogBuf)-2000:]
	}
}

// handlerLog dumps the recent arbitration decision log. Optional ?cluster=NAME filter.
func handlerLog(w http.ResponseWriter, r *http.Request) {
	cl := r.URL.Query().Get("cluster")
	arbLogMu.Lock()
	defer arbLogMu.Unlock()
	w.Header().Set("Content-Type", "text/plain; charset=UTF-8")
	for _, line := range arbLogBuf {
		if cl == "" || strings.Contains(line, "cluster="+cl+" ") {
			fmt.Fprintln(w, line)
		}
	}
}

// contestWindow is how long a challenger must keep asking against a SILENT
// lease holder before the election runs and the lease can transfer. Matched
// to the row-freshness window: a transient peer blip on the challenger's
// side heals well within it, so coordination cannot be stolen by one lost
// poll; a real incident sustains the challenge and transfers cleanly.
const contestWindow = 10 * time.Second

type contest struct {
	since   time.Time
	lastAsk time.Time
}

var (
	contestMu sync.Mutex
	contests  = make(map[string]contest)
)

// challengerPersisted records an ask from uid against the silent holder of
// cluster's lease and reports whether the challenge has now persisted for a
// full contest window. Abandoned contests (no ask for 60s) reset.
func challengerPersisted(secret string, clusterName string, uid int) bool {
	key := fmt.Sprintf("%s|%s|%d", secret, clusterName, uid)
	now := time.Now()
	contestMu.Lock()
	defer contestMu.Unlock()
	c, ok := contests[key]
	if !ok || now.Sub(c.lastAsk) > 60*time.Second {
		contests[key] = contest{since: now, lastAsk: now}
		return false
	}
	c.lastAsk = now
	contests[key] = c
	return now.Sub(c.since) >= contestWindow
}

func clearContest(secret string, clusterName string, uid int) {
	contestMu.Lock()
	delete(contests, fmt.Sprintf("%s|%s|%d", secret, clusterName, uid))
	contestMu.Unlock()
}

// decideArbitration applies the lease semantics documented at the call site.
// decideArbitration returns the verdict, or an error when the store could not be read or
// written: an instance whose database is gone must not answer "looser" (on 2026-10-08
// one instance of three, cut from its store, answered looser while the others answered
// winner, and the active repman flipped every cluster on each turn, #1929).
func decideArbitration(db *sqlx.DB, h *server.Heartbeat) (bool, error) {
	holder, fresh, found, err := dbhelper.GetElectedAnyErr(db, h.Secret, h.Cluster)
	if err != nil {
		return false, err
	}
	if found {
		if holder == h.UID {
			clearContest(h.Secret, h.Cluster, h.UID)
			return true, nil
		}
		if fresh {
			return false, nil
		}
		// Silent holder: the challenge must persist a full contest window.
		if !challengerPersisted(h.Secret, h.Cluster, h.UID) {
			arbLogf("/arbitrator cluster=%s uid=%d contesting silent lease holder %d (window %s)", h.Cluster, h.UID, holder, contestWindow)
			return false, nil
		}
		won, err := dbhelper.RequestArbitrationErr(db, h.UUID, h.Secret, h.Cluster, h.Master, h.UID, h.Hosts, h.Failed)
		if err != nil {
			return false, err
		}
		if won {
			if err := dbhelper.DemoteOtherElected(db, h.Secret, h.Cluster, h.UID); err != nil {
				log.Error("Error demoting previous lease holder: ", err)
			}
			arbLogf("/arbitrator cluster=%s uid=%d WON contest against silent holder %d — lease transferred", h.Cluster, h.UID, holder)
			clearContest(h.Secret, h.Cluster, h.UID)
			return true, nil
		}
		return false, nil
	}
	// No lease at all: plain election, freshness-filtered rules.
	return dbhelper.RequestArbitrationErr(db, h.UUID, h.Secret, h.Cluster, h.Master, h.UID, h.Hosts, h.Failed)
}

func handlerArbitrator(w http.ResponseWriter, r *http.Request) {
	var h server.Heartbeat
	body, err := io.ReadAll(io.LimitReader(r.Body, 1048576))
	if err != nil {
		log.Errorln(err)
		w.WriteHeader(500)
		return
	}
	if err := r.Body.Close(); err != nil {
		log.Errorln(err)
		w.WriteHeader(500)
		return
	}
	if err := json.Unmarshal(body, &h); err != nil {
		log.Infof("Arbitration request received: not a JSON request (%d bytes)", len(body))
		w.Header().Set("Content-Type", "application/json; charset=UTF-8")
		w.WriteHeader(422) // unprocessable entity
		if err = json.NewEncoder(w).Encode(err); err != nil {
			w.WriteHeader(500)
			log.Errorln(err)
			return
		}
		return
	}
	// the request's fields, not its raw body
	log.Infof("Arbitration request received: cluster=%q uid=%d status=%q hosts=%d failed=%d master=%q", h.Cluster, h.UID, h.Status, h.Hosts, h.Failed, h.Master)
	var send response

	db, err := getArbitratorDB()
	if err != nil {
		log.Errorf("Error opening arbitrator database: %s", err)
		w.WriteHeader(500)
		return
	}
	// /arbitrator decides against the authority LEASE (the Elected row,
	// persistent — maintained by transition reports on /heartbeat: claimed on
	// Active, released on Standby, minted by won elections):
	//   1. I hold the lease           -> winner (whatever my row's age).
	//   2. Another holds it, FRESH    -> looser (the incumbent is actively
	//      reporting: base-cut split — first holder keeps driving).
	//   3. Another holds it, STALE    -> CONTEST: a challenger must persist
	//      for a full contest window against the silent holder before the
	//      election runs and the lease transfers. A transient peer blip on
	//      the challenger's side heals long before the window closes — the
	//      coordination cannot be stolen by one lost poll.
	//   4. No lease at all           -> plain election (freshness-filtered).
	res, decideErr := decideArbitration(db, &h)
	if decideErr != nil {
		// The store is gone: say so with an error, never with a verdict (#1929).
		arbLogf("/arbitrator cluster=%s uid=%d store error: %s", h.Cluster, h.UID, decideErr)
		log.Errorf("arbitration store error for cluster %s uid %d: %s", h.Cluster, h.UID, decideErr)
		w.Header().Set("Content-Type", "application/json; charset=UTF-8")
		w.WriteHeader(http.StatusServiceUnavailable)
		// a generic message: driver errors carry hosts and DSN details
		_ = json.NewEncoder(w).Encode(map[string]string{"arbitration": "error", "error": "arbitration store unavailable"})
		return
	}
	send.ElectedMaster = dbhelper.GetArbitrationMaster(db, h.Secret, h.Cluster)
	if res {
		send.Arbitration = "winner"
	} else {
		send.Arbitration = "looser"
	}
	arbLogf("/arbitrator cluster=%s uid=%d status=%s hosts=%d failed=%d master=%s -> %s (elected=%s)",
		h.Cluster, h.UID, h.Status, h.Hosts, h.Failed, h.Master, send.Arbitration, send.ElectedMaster)
	w.Header().Set("Content-Type", "application/json; charset=UTF-8")
	w.WriteHeader(http.StatusCreated)

	if err := json.NewEncoder(w).Encode(send); err != nil {
		log.Errorln(err)
		return
	}

}
func handlerHeartbeat(w http.ResponseWriter, r *http.Request) {
	var h server.Heartbeat
	body, err := io.ReadAll(io.LimitReader(r.Body, 1048576))

	if err != nil {
		log.Errorln(err)
		w.WriteHeader(500)
		return
	}
	//log.Printf("INFO: Hearbeat receive:%s", string(body))
	if err = r.Body.Close(); err != nil {
		w.WriteHeader(500)
		log.Errorln(err)
		return
	}
	if err = json.Unmarshal(body, &h); err != nil {
		w.Header().Set("Content-Type", "application/json; charset=UTF-8")
		w.WriteHeader(422) // unprocessable entity
		if err = json.NewEncoder(w).Encode(err); err != nil {
			w.WriteHeader(500)
			log.Errorln(err)
			return
		}
		return
	}

	var send string
	db, err := getArbitratorDB()
	if err != nil {
		log.Errorf("Error opening arbitrator database: %s", err)
		w.WriteHeader(500)
		return
	}
	res := dbhelper.WriteHeartbeat(db, h.UUID, h.Secret, h.Cluster, h.Master, h.UID, h.Hosts, h.Failed)
	arbLogf("/heartbeat cluster=%s uid=%d status=%s hosts=%d failed=%d master=%s", h.Cluster, h.UID, h.Status, h.Hosts, h.Failed, h.Master)
	// LEASE MAINTENANCE from the reported status: an instance declaring
	// itself Active claims the Elected lease, one declaring Standby releases
	// its own. Old clients that omit the status field change nothing.
	if res == nil {
		switch h.Status {
		case "A":
			if err := dbhelper.ClaimElected(db, h.Secret, h.Cluster, h.UID); err != nil {
				log.Error("Error claiming lease: ", err)
			}
		case "S":
			if err := dbhelper.ReleaseElected(db, h.Secret, h.Cluster, h.UID); err != nil {
				log.Error("Error releasing lease: ", err)
			}
		}
	}
	if res == nil {
		send = `{"heartbeat":"succed"}`
	} else {
		log.Error("Error writing heartbeat, reason: ", res)
		send = `{"heartbeat":"failed"}`
	}
	w.Header().Set("Content-Type", "application/json; charset=UTF-8")

	if err := json.NewEncoder(w).Encode(send); err != nil {
		w.WriteHeader(500)
		log.Errorln(err)
		return
	}

}

func handlerForget(w http.ResponseWriter, r *http.Request) {
	var h server.Heartbeat
	body, err := io.ReadAll(io.LimitReader(r.Body, 1048576))

	if err != nil {
		w.WriteHeader(500)
		log.Errorln(err)
		return
	}
	//log.Printf("INFO: Hearbeat receive:%s", string(body))
	if err = r.Body.Close(); err != nil {
		w.WriteHeader(500)
		log.Errorln(err)
		return
	}
	if err = json.Unmarshal(body, &h); err != nil {
		w.Header().Set("Content-Type", "application/json; charset=UTF-8")
		w.WriteHeader(422) // unprocessable entity
		if err = json.NewEncoder(w).Encode(err); err != nil {
			w.WriteHeader(500)
			log.Errorln(err)
			return
		}
		return
	}

	//	currentCluster := new(cluster.Cluster)
	var send string
	db, err := getArbitratorDB()
	if err != nil {
		log.Errorf("Error opening arbitrator database: %s", err)
		w.WriteHeader(500)
		return
	}
	res := dbhelper.ForgetArbitration(db, h.Secret)
	if res == nil {
		send = `{"heartbeat":"succed"}`
	} else {
		send = `{"heartbeat":"failed"}`
	}
	w.Header().Set("Content-Type", "application/json; charset=UTF-8")

	if err := json.NewEncoder(w).Encode(send); err != nil {
		w.WriteHeader(500)
		log.Errorln(err)
		return
	}

}

type clusterStats struct {
	Cluster   string          `json:"cluster"`
	Instances []instanceStats `json:"instances"`
}

type instanceStats struct {
	UID             int    `json:"uid"`
	Status          string `json:"status"`
	Date            string `json:"last_heartbeat"`
	ArbitrationDate string `json:"arbitration_date"`
	Hosts           int    `json:"hosts"`
	Failed          int    `json:"failed"`
	Master          string `json:"master"`
}

func handlerStats(w http.ResponseWriter, r *http.Request) {
	db, err := getArbitratorDB()
	if err != nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		fmt.Fprint(w, "Database unavailable")
		return
	}

	statsQuery := "SELECT cluster, uid, status, date, hosts, failed, master, arbitration_date FROM heartbeat ORDER BY cluster, uid"
	if db.DriverName() == "mysql" {
		statsQuery = "SELECT cluster, uid, status, date, hosts, failed, master, arbitration_date FROM replication_manager_schema.heartbeat ORDER BY cluster, uid"
	}
	rows, err := db.Queryx(statsQuery)
	if err != nil {
		w.WriteHeader(500)
		fmt.Fprint(w, "Query error")
		return
	}
	defer rows.Close()

	clusters := make(map[string]*clusterStats)
	var order []string
	for rows.Next() {
		var cluster, status, date, master, arbDate string
		var uid, hosts, failed int
		if err := rows.Scan(&cluster, &uid, &status, &date, &hosts, &failed, &master, &arbDate); err != nil {
			continue
		}
		statusLabel := "Standby"
		if status == "E" {
			statusLabel = "Active"
		}
		if _, ok := clusters[cluster]; !ok {
			clusters[cluster] = &clusterStats{Cluster: cluster}
			order = append(order, cluster)
		}
		clusters[cluster].Instances = append(clusters[cluster].Instances, instanceStats{
			UID:             uid,
			Status:          statusLabel,
			Date:            date,
			ArbitrationDate: arbDate,
			Hosts:           hosts,
			Failed:          failed,
			Master:          master,
		})
	}

	crmStatus := ""
	crmOK := false
	if RepMan.Confs["arbitrator"].ArbitratorURICheck {
		checkURL := RepMan.Confs["arbitrator"].ArbitratorURICheckURL
		if checkURL == "" {
			crmStatus = "Not configured"
		} else {
			resp, err := crmClient.Get(checkURL)
			if err != nil {
				crmStatus = "Unreachable"
			} else {
				resp.Body.Close()
				if resp.StatusCode == http.StatusOK {
					crmStatus = "OK"
					crmOK = true
				} else {
					crmStatus = fmt.Sprintf("HTTP %d", resp.StatusCode)
				}
			}
		}
	}

	if r.URL.Query().Get("format") == "json" {
		w.Header().Set("Content-Type", "application/json; charset=UTF-8")
		result := map[string]interface{}{}
		var clusterList []clusterStats
		for _, name := range order {
			clusterList = append(clusterList, *clusters[name])
		}
		result["clusters"] = clusterList
		if RepMan.Confs["arbitrator"].ArbitratorURICheck {
			result["crm"] = map[string]interface{}{"status": crmStatus, "ok": crmOK}
		}
		json.NewEncoder(w).Encode(result)
		return
	}

	w.Header().Set("Content-Type", "text/html; charset=UTF-8")
	fmt.Fprint(w, `<!DOCTYPE html>
<html><head><title>Arbitrator Stats</title>
<meta http-equiv="refresh" content="10">
<style>
body{font-family:sans-serif;margin:20px;background:#1a1a2e;color:#e0e0e0}
h1{color:#00d4aa}
table{border-collapse:collapse;margin-bottom:20px;width:100%;max-width:800px}
th{background:#16213e;color:#00d4aa;padding:8px 12px;text-align:left;border:1px solid #0f3460}
td{padding:6px 12px;border:1px solid #0f3460}
tr:nth-child(even){background:#16213e}
.active{color:#00d4aa;font-weight:bold}
.standby{color:#e94560}
.failed{color:#e94560;font-weight:bold}
.ok{color:#00d4aa}
.err{color:#e94560}
.winner{background:#0a3a2a;border-left:3px solid #00d4aa}
h2{color:#e0e0e0;margin-top:30px}
.footer{color:#666;font-size:12px;margin-top:40px}
.info{margin-bottom:20px}
</style></head><body>
<h1>Arbitrator Statistics</h1>`)

	if RepMan.Confs["arbitrator"].ArbitratorURICheck {
		crmClass := "err"
		if crmOK {
			crmClass = "ok"
		}
		fmt.Fprintf(w, `<div class="info">URI Check: enabled · CRM: <span class="%s">%s</span></div>`, crmClass, crmStatus)
	} else {
		fmt.Fprint(w, `<div class="info">URI Check: disabled</div>`)
	}

	if len(order) == 0 {
		fmt.Fprint(w, "<p>No clusters registered.</p>")
	}

	for _, name := range order {
		cs := clusters[name]
		sameMaster := true
		if len(cs.Instances) > 1 {
			for i := 1; i < len(cs.Instances); i++ {
				if cs.Instances[i].Master != cs.Instances[0].Master {
					sameMaster = false
					break
				}
			}
		}
		masterClass := "ok"
		masterLabel := "Yes"
		if !sameMaster {
			masterClass = "err"
			masterLabel = "No"
		}
		winnerLabel := "None"
		winnerUID := -1
		staleThreshold := time.Now().UTC().Add(-10 * time.Second)
		for _, inst := range cs.Instances {
			t, err := time.Parse("2006-01-02 15:04:05", inst.Date)
			if err != nil || t.Before(staleThreshold) {
				continue
			}
			if inst.Status == "Active" {
				if winnerUID == -1 {
					winnerUID = inst.UID
				}
			}
		}
		if winnerUID == -1 {
			// No elected non-stale instance: apply the algorithm —
			// winner would be the non-stale instance with fewest failures
			minFailed := -1
			for _, inst := range cs.Instances {
				t, err := time.Parse("2006-01-02 15:04:05", inst.Date)
				if err != nil || t.Before(staleThreshold) {
					continue
				}
				if minFailed == -1 || inst.Failed < minFailed {
					minFailed = inst.Failed
					winnerUID = inst.UID
				}
			}
		}
		if winnerUID >= 0 {
			winnerLabel = fmt.Sprintf("UID %d", winnerUID)
		}
		fmt.Fprintf(w, `<h2>%s <span style="font-size:14px;margin-left:10px">Same Master: <span class="%s">%s</span> · Winner: <span class="active">%s</span></span></h2>
<table>
<tr><th>Instance</th><th>Status</th><th>Last Heartbeat</th><th>Hosts</th><th>Failed</th></tr>`, cs.Cluster, masterClass, masterLabel, winnerLabel)
		for _, inst := range cs.Instances {
			statusClass := "standby"
			statusDisplay := "Looser"
			rowClass := ""
			if inst.UID == winnerUID {
				statusClass = "active"
				statusDisplay = "Winner"
				rowClass = ` class="winner"`
			}
			failedClass := ""
			if inst.Failed > 0 {
				failedClass = ` class="failed"`
			}
			fmt.Fprintf(w, `<tr%s><td>%d</td><td class="%s">%s</td><td>%s</td><td>%d</td><td%s>%d</td></tr>`,
				rowClass, inst.UID, statusClass, statusDisplay, inst.Date, inst.Hosts, failedClass, inst.Failed)
		}
		fmt.Fprint(w, "</table>")
	}

	fmt.Fprint(w, `<div class="footer">Auto-refresh every 10s · <a href="/stats?format=json" style="color:#00d4aa">JSON</a></div></body></html>`)
}
