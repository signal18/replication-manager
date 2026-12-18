// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Authors: Guillaume Lefranc <guillaume@signal18.io>
//          Stephane Varoqui  <svaroqui@gmail.com>
// This source code is licensed under the GNU General Public License, version 3.
// Redistribution/Reuse of this code is permitted under the GNU v3 license, as
// an additional term, ALL code must carry the original Author(s) credit in comment form.
// See LICENSE in this directory for the integral text.

// Package server replication-manager
//
// Replication Manager Monitoring and CLI for MariaDB and MySQL
//
//	Schemes: https
//	Host: localhost
//	BasePath: /
//	Version: 0.0.1
//	License: GPL http://opensource.org/licenses/GPL
//	Contact: Stephane Varoqui  <svaroqui@gmail.com>
//
//	Consumes:
//	- application/json
//
//	Produces:
//	- application/json
//
//	Security:
//	  api_key:
//
// swagger:meta
package server

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httputil"
	_ "net/http/pprof"
	"net/url"
	"os"
	"strings"

	basiclog "log"

	"github.com/codegangsta/negroni"
	"github.com/gorilla/handlers"
	"github.com/gorilla/mux"
	"github.com/iu0v1/gelada"
	"github.com/iu0v1/gelada/authguard"
	"github.com/signal18/replication-manager/config"
	_ "github.com/signal18/replication-manager/docs"
	log "github.com/sirupsen/logrus"
	httpSwagger "github.com/swaggo/http-swagger"
	"golang.org/x/net/http2"
	"golang.org/x/net/http2/h2c"
)

type HandlerManager struct {
	Gelada    *gelada.Gelada
	AuthGuard *authguard.AuthGuard
}

func (repman *ReplicationManager) testFile(fn string) error {

	f, err := os.Open(repman.Conf.HttpRoot + "/" + fn)
	if err != nil {
		log.Printf("error no file %s", repman.Conf.HttpRoot+"/"+fn)
		return err
	}
	f.Close()
	return nil
}

// loopbackOnly serves h to callers whose TCP peer is a loopback address and answers 404 to
// anyone else, a gateway or proxy on the same host included only when it connects from a
// non-loopback address.
func loopbackOnly(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, _, err := net.SplitHostPort(r.RemoteAddr)
		if ip := net.ParseIP(host); err != nil || ip == nil || !ip.IsLoopback() {
			http.NotFound(w, r)
			return
		}
		h.ServeHTTP(w, r)
	})
}

func (repman *ReplicationManager) httpserver() {
	//PUBLIC ENDPOINTS
	router := mux.NewRouter()
	// every API call goes to the Access Logs ring (off with log-api-access = false)
	router.Use(repman.apiAccessLogMiddleware)
	// Same as the API router: no path cleaning, a setting value in the path may start
	// with a slash (this router serves the API too when the dashboard port is used).
	router.SkipClean(true)
	router.Use(repman.RecoveryMiddleware)
	router.Use(repman.cloud18TokenMiddleware)
	// the profiler shows the process's goroutines, arguments and memory: callers on the
	// loopback only (curl from inside the host or container), whatever http-bind-address
	router.PathPrefix("/debug/pprof/").Handler(loopbackOnly(http.DefaultServeMux))

	graphiteHost := repman.Conf.GraphiteCarbonHost
	if repman.Conf.GraphiteEmbedded {
		graphiteHost = "127.0.0.1"
	}

	graphiteURL, err := url.Parse(fmt.Sprintf("http://%s:%d", graphiteHost, repman.Conf.GraphiteCarbonApiPort))
	if err == nil {
		// Set up the reverse proxy target for Graphite API
		graphiteProxy := httputil.NewSingleHostReverseProxy(graphiteURL)
		// Set up a route that forwards the request to the Graphite API
		router.PathPrefix("/graphite/").Handler(http.StripPrefix("/graphite/", graphiteProxy))
	}

	//	router.PathPrefix("/meet/").Handler(http.StripPrefix("/meet/", repman.proxyToURL("https://meet.signal18.io/api/v4")))

	// Define the dynamic proxy route with Base64-encoded peer URL and arbitrary route
	router.HandleFunc("/peer/{encodedpeer}/{route:.*}", repman.DynamicPeerHandler)

	//router.HandleFunc("/", repman.handlerApp)
	// page to view which does not need authorization
	if repman.Conf.Test {
		// before starting the http server, check that the dashboard is present
		file2test := "index.html"
		if !repman.Conf.HttpUseReact {
			file2test = "app.html"
		}
		if err := repman.testFile(file2test); err != nil {
			log.Printf("ERROR: Dashboard app.html file missing - will not start http server %s\n", err)
			repman.IsHttpListenerReady = true
			return
		}
		router.HandleFunc("/", repman.handlerApp)
		router.PathPrefix("/terminal/").HandlerFunc(repman.handlerApp)
		router.HandleFunc("/login", repman.handlerApp)
		router.HandleFunc("/signup", repman.handlerApp)
		router.HandleFunc("/reveal", repman.handlerApp)
		router.HandleFunc("/dashboard", repman.handlerApp)
		router.HandleFunc("/slideshow", repman.handlerApp)
		router.PathPrefix("/images/").Handler(http.FileServer(http.Dir(repman.Conf.HttpRoot)))
		router.PathPrefix("/assets/").Handler(http.FileServer(http.Dir(repman.Conf.HttpRoot)))
		router.PathPrefix("/static/").Handler(http.FileServer(http.Dir(repman.Conf.HttpRoot)))
		router.PathPrefix("/app/").Handler(http.FileServer(http.Dir(repman.Conf.HttpRoot)))
		router.PathPrefix("/grafana/").Handler(http.StripPrefix("/grafana/", http.FileServer(http.Dir(repman.Conf.ShareDir+"/grafana"))))
	} else {
		router.HandleFunc("/", repman.rootHandler)
		router.PathPrefix("/terminal/").HandlerFunc(repman.rootHandler)
		router.HandleFunc("/login", repman.rootHandler)
		router.HandleFunc("/signup", repman.rootHandler)
		router.HandleFunc("/reveal", repman.rootHandler)
		router.HandleFunc("/dashboard", repman.rootHandler)
		router.HandleFunc("/slideshow", repman.rootHandler)
		router.PathPrefix("/images/").Handler(repman.handlerStatic(repman.DashboardFSHandler()))
		router.PathPrefix("/assets/").Handler(repman.handlerStatic(repman.DashboardFSHandler()))
		router.PathPrefix("/static/configurator/bin/").Handler(repman.handlerStatic(repman.handlerStaticCli(repman.DashboardFSHandler())))
		router.PathPrefix("/static/").Handler(repman.handlerStatic(repman.DashboardFSHandler()))
		router.PathPrefix("/app/").Handler(repman.handlerStatic(repman.DashboardFSHandler()))
		router.PathPrefix("/grafana/").Handler(http.StripPrefix("/grafana/", repman.SharedirHandler("grafana")))
	}

	router.NotFoundHandler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if redispatchLeadingSlashes(router, w, r) {
			return
		}
		// Check if the path starts with "/api"
		if len(r.URL.Path) >= 4 && r.URL.Path[:4] == "/api" {
			// Return 404 for /api paths
			http.NotFound(w, r)
		} else {
			// Redirect non /api paths to "/"
			http.Redirect(w, r, "/", http.StatusFound)
		}
	})

	router.HandleFunc(cloud18LoginPath, repman.loginHandler) // "/api/login": the realm-token middleware leaves this path to the handler (#2182)
	repman.registerCloud18SSORoutes(router)                  // Sign in with Cloud18 (#2185)
	router.HandleFunc("/api/login/upgrade", repman.upgradeHandler).Methods(http.MethodGet, http.MethodOptions)
	// Public auth routes are intentionally wired in both http.go and api.go because
	// replication-manager can run either HTTP API path depending on runtime flags.
	router.HandleFunc("/api/signup", repman.handlerSignup).Methods(http.MethodPost, http.MethodOptions)
	router.HandleFunc("/api/signup/promo", repman.handlerSignupPromo).Methods(http.MethodGet, http.MethodOptions)
	router.HandleFunc("/api/signup/status", repman.handlerSignupStatus).Methods(http.MethodGet, http.MethodOptions)
	router.HandleFunc(secretRevealPath, repman.handlerSecretReveal).Methods(http.MethodPost, http.MethodOptions) // one-time secret links: the code is the credential
	router.HandleFunc("/api/autologin", repman.autologinHandler)
	router.HandleFunc("/api/dashboard-token", repman.dashboardTokenHandler)
	// User-issued API tokens (issue #1835): list/create/revoke, admin list per cluster.
	repman.apiTokenRoutes(router)
	// MCP server for AI assistants (issue #1838), mounted on this listener.
	router.PathPrefix("/api/mcp/").HandlerFunc(repman.handlerMuxMCP)
	router.Handle("/api/cloud18/self-service", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxSelfServiceStatus)),
	))

	router.Handle("/api/register", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerRegister)),
	))

	router.Handle("/api/register/confirm", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerRegisterConfirm)),
	))

	router.Handle("/api/register/status", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerRegisterStatus)),
	))

	router.Handle("/api/register/unregister", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerUnregister)),
	))

	router.Handle("/api/register/subscription/plans", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerGetSubscriptionPlans)),
	))

	router.Handle("/api/register/subscription", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerGetSubscription)),
	)).Methods(http.MethodGet)
	router.Handle("/api/register/subscription", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerChangeSubscription)),
	)).Methods(http.MethodPost)
	router.HandleFunc("/api/register/subscription", repman.handlerSubscriptionPreflight).Methods(http.MethodOptions)

	router.HandleFunc("/api/version", repman.handlerVersion)

	router.Handle("/api/terms", negroni.New(
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxTerms)),
	))

	router.Handle("/api/terminal/connect", http.HandlerFunc(repman.handlerTerminal))

	router.Handle("/api/clusters", negroni.New(
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxClusters)),
	))
	router.Handle("/api/clusters/for-sale", negroni.New(
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxPeerClustersForSale)),
	))
	router.Handle("/api/clusters/peers", negroni.New(
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxPeerClusters)),
	))
	router.Handle("/api/peers", negroni.New(
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxPeerNodes)),
	))
	router.Handle("/api/status", negroni.New(
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxStatus)),
	))

	router.Handle("/api/health", negroni.New(
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxHealth)),
	))

	router.Handle("/api/whoami", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxWhoAmI)),
	))
	// the News panel of the cluster list, for every signed-in user (server_news.go)
	router.Handle("/api/news", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxNews)),
	)).Methods(http.MethodGet)
	router.Handle("/api/news/views", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxNewsViews)),
	)).Methods(http.MethodPost)

	router.Handle("/api/billing/personal", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerBillingPersonal)),
	))

	router.Handle("/api/billing/subscription", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerBillingSubscription)),
	))

	router.Handle("/api/billing/subscription/plans", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerBillingSubscriptionPlans)),
	))

	router.Handle("/api/billing/subscription/change", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerBillingSubscriptionChange)),
	))

	router.Handle("/api/billing/transactions", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerBillingTransactions)),
	))

	router.Handle("/api/billing/profile", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerBillingProfile)),
	)).Methods(http.MethodGet, http.MethodPut)

	router.HandleFunc("/api/billing/profile", repman.handlerBillingProfilePreflight).Methods(http.MethodOptions)

	router.Handle("/api/prometheus", negroni.New(
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxPrometheus)),
	))

	router.Handle("/api/configs/grafana", negroni.New(
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxGrafana)),
	))

	router.Handle("/api/timeout", negroni.New(
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxTimeout)),
	))
	router.Handle("/api/heartbeat", negroni.New(
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxMonitorHeartbeat)),
	))

	router.Handle("/api/clusters/{clusterName}/status", negroni.New(
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxClusterStatus)),
	))

	router.Handle("/api/clusters/{clusterName}/actions/master-physical-backup", negroni.New(
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxClusterMasterPhysicalBackup)),
	))

	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/master-status", negroni.New(
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServerMasterStatus)),
	))
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/is-master", negroni.New(
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServersIsMasterStatus)),
	))
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/is-slave", negroni.New(
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServersIsSlaveStatus)),
	))
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/{serverPort}/is-master", negroni.New(
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServersPortIsMasterStatus)),
	))
	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/{serverPort}/is-slave", negroni.New(
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServersPortIsSlaveStatus)),
	))
	// handle API 2.0 compatibility for external checks
	router.Handle("/clusters/{clusterName}/servers/{serverName}/master-status", negroni.New(
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServersIsMasterStatus)),
	))
	router.Handle("/clusters/{clusterName}/servers/{serverName}/slave-status", negroni.New(
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServersIsSlaveStatus)),
	))
	// reader-status (bug #6 fix): a single NEW route, deliberately not a
	// change to is-slave/slave-status above -- see
	// handlerMuxServersPortIsReaderStatus's doc comment. Only master-status/
	// slave-status get an /api/-prefixed alias (legacy); this one doesn't need
	// one since nothing outside the checkslave script this branch also
	// controls calls it yet.
	router.Handle("/clusters/{clusterName}/servers/{serverName}/{serverPort}/reader-status", negroni.New(
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServersPortIsReaderStatus)),
	))
	router.Handle("/clusters/{clusterName}/servers/{serverName}/{serverPort}/master-status", negroni.New(
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServersPortIsMasterStatus)),
	))
	router.Handle("/clusters/{clusterName}/servers/{serverName}/{serverPort}/slave-status", negroni.New(
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServersPortIsSlaveStatus)),
	))

	router.Handle("/clusters/{clusterName}/sphinx-indexes", negroni.New(
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxSphinxIndexes)),
	))

	router.Handle("/api/clusters/{clusterName}/sphinx-indexes", negroni.New(
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxSphinxIndexes)),
	))

	router.Handle("/api/clusters/{clusterName}/servers/{serverName}/{serverPort}/backup", negroni.New(
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxServersPortBackup)),
	))

	//USER PROTECTED ENDPOINTS

	repman.apiClusterUnprotectedHandler(router)
	repman.apiDatabaseUnprotectedHandler(router)
	if !repman.Conf.APIHttpsBind {
		router.Handle("/api/monitor", negroni.New(
			negroni.Wrap(http.HandlerFunc(repman.handlerMuxReplicationManager)),
		))
		router.PathPrefix("/api-docs/").Handler(negroni.New(
			negroni.HandlerFunc(repman.validateSwaggerMiddleware),
			negroni.Wrap(http.HandlerFunc(httpSwagger.Handler(httpSwagger.URL("/api-docs/doc.json")))),
		))
		router.Handle("/api/actions/intervention-start", negroni.New(
			negroni.HandlerFunc(repman.validateTokenMiddleware),
			negroni.Wrap(http.HandlerFunc(repman.handlerMuxGlobalInterventionStart)),
		))
		router.Handle("/api/actions/intervention-end", negroni.New(
			negroni.HandlerFunc(repman.validateTokenMiddleware),
			negroni.Wrap(http.HandlerFunc(repman.handlerMuxGlobalInterventionEnd)),
		))
		router.Handle("/api/actions/set-active-status", negroni.New(
			negroni.HandlerFunc(repman.validateTokenMiddleware),
			negroni.Wrap(http.HandlerFunc(repman.handlerMuxSetServerActiveStatus)),
		))
		router.Handle("/api/actions/forget-arbitration", negroni.New(
			negroni.HandlerFunc(repman.validateTokenMiddleware),
			negroni.Wrap(http.HandlerFunc(repman.handlerMuxForgetArbitration)),
		))
		router.Handle("/api/email/send", negroni.New(
			negroni.HandlerFunc(repman.validateTokenMiddleware),
			negroni.Wrap(http.HandlerFunc(repman.handlerMuxSendEmail)),
		))
		router.Handle("/api/global/alerts", negroni.New(
			negroni.HandlerFunc(repman.validateTokenMiddleware),
			negroni.Wrap(http.HandlerFunc(repman.handlerMuxGlobalAlerts)),
		))
		router.Handle("/api/global/metrics", negroni.New(
			negroni.HandlerFunc(repman.validateTokenMiddleware),
			negroni.Wrap(http.HandlerFunc(repman.handlerMuxGlobalMetrics)),
		))
		router.Handle("/api/global/resources", negroni.New(
			negroni.HandlerFunc(repman.validateTokenMiddleware),
			negroni.Wrap(http.HandlerFunc(repman.handlerMuxGlobalResources)),
		))
		router.Handle("/api/global/inventory", negroni.New(
			negroni.HandlerFunc(repman.validateTokenMiddleware),
			negroni.Wrap(http.HandlerFunc(repman.handlerMuxGlobalInventory)),
		))
		router.Handle("/api/global/price", negroni.New(
			negroni.HandlerFunc(repman.validateTokenMiddleware),
			negroni.Wrap(http.HandlerFunc(repman.handlerMuxGlobalPrice)),
		))
		router.Handle("/api/global/price/{month}", negroni.New(
			negroni.HandlerFunc(repman.validateTokenMiddleware),
			negroni.Wrap(http.HandlerFunc(repman.handlerMuxGlobalPrice)),
		))
		router.Handle("/api/me/units", negroni.New(
			negroni.HandlerFunc(repman.validateTokenMiddleware),
			negroni.Wrap(http.HandlerFunc(repman.handlerMuxMyUnits)),
		))
		router.Handle("/api/global/http-logs", negroni.New(
			negroni.HandlerFunc(repman.validateTokenMiddleware),
			negroni.Wrap(http.HandlerFunc(repman.handlerMuxGlobalLogs)),
		))
		// the instance Security Logs and Access Logs tabs (server/server_instance_logs.go)
		router.Handle("/api/global/security-logs", negroni.New(
			negroni.HandlerFunc(repman.validateTokenMiddleware),
			negroni.Wrap(http.HandlerFunc(repman.handlerMuxGlobalSecurityLogs)),
		))
		router.Handle("/api/global/access-logs", negroni.New(
			negroni.HandlerFunc(repman.validateTokenMiddleware),
			negroni.Wrap(http.HandlerFunc(repman.handlerMuxGlobalAccessLogs)),
		))
		router.Handle("/api/global/jobs", negroni.New(
			negroni.HandlerFunc(repman.validateTokenMiddleware),
			negroni.Wrap(http.HandlerFunc(repman.handlerMuxGlobalJobs)),
		))
		repman.apiMeetProtectedHandler(router)
		repman.apiClusterProtectedHandler(router)
		// Vigie, the assistant: on both API listeners
		repman.apiAssistantHandler(router)
		repman.apiAssistantStatusHandler(router)
		// the rows of the servers table and their actions: on this router too, the one the
		// dashboard and the gateway reach (registered on the HTTPS API router only, topology/rows
		// answered 404 to the browser)
		repman.apiMonitorRowHandlers(router)
		repman.apiVolumeSnapshotProtectedHandler(router)
		repman.apiReplicationPluginSettingsHandler(router)
		repman.apiDatabaseProtectedHandler(router)
		repman.apiProxyProtectedHandler(router)
		repman.apiAppProtectedHandler(router)
	}
	// create mux router
	router.HandleFunc("/repocomp/current", repman.handlerRepoComp)
	router.HandleFunc("/heartbeat", repman.handlerHeartbeat)

	if repman.Conf.Verbose {
		log.Printf("Starting HTTP server on %s:%s", repman.Conf.BindAddr, repman.Conf.HttpPort)
	}

	repman.IsHttpListenerReady = true

	corsHandler := handlers.CORS(
		handlers.AllowCredentials(),
		handlers.AllowedHeaders([]string{"X-Requested-With", "Content-Type", "Authorization"}),
		handlers.AllowedMethods([]string{"GET", "POST", "PUT", "HEAD", "OPTIONS"}),
		handlers.AllowedOriginValidator(repman.handleOriginValidator),
	)(router)

	// Middleware: translate h2 Extended CONNECT (RFC 8441) into h1-style
	// WebSocket upgrade headers so gorilla/websocket can handle it.
	// Debug logging gated on Verbose level >= 4.
	wsH2Adapter := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if repman.Conf.Verbose && repman.Conf.LogLevel >= 4 && strings.Contains(r.URL.Path, "/terminal/") {
			repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGeneral, config.LvlDbg, "TERMINAL: method=%s proto=%s url=%s headers=%v", r.Method, r.Proto, r.URL.String(), r.Header)
		}
		if r.Method == "CONNECT" && r.Header.Get(":protocol") == "websocket" {
			if repman.Conf.Verbose && repman.Conf.LogLevel >= 4 {
				repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGeneral, config.LvlDbg, "TERMINAL: h2 Extended CONNECT detected, rewriting to GET+Upgrade")
			}
			r2 := r.Clone(r.Context())
			r2.Method = "GET"
			r2.Header.Set("Connection", "Upgrade")
			r2.Header.Set("Upgrade", "websocket")
			if r2.Header.Get("Sec-WebSocket-Version") == "" {
				r2.Header.Set("Sec-WebSocket-Version", "13")
			}
			corsHandler.ServeHTTP(w, r2)
			return
		}
		corsHandler.ServeHTTP(w, r)
	})

	// Wrap with h2c for HTTP/2 over plain TCP (reverse proxy use case)
	h2cHandler := h2c.NewHandler(wsH2Adapter, &http2.Server{})

	server := &http.Server{
		Addr:     repman.Conf.BindAddr + ":" + repman.Conf.HttpPort,
		Handler:  h2cHandler,
		ErrorLog: basiclog.New(repman.ApiLogAdapter, "", 0),
	}
	repman.httpServer = server

	if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatal(err)
	}
}

func (repman *ReplicationManager) handlerApp(w http.ResponseWriter, r *http.Request) {
	if repman.Conf.HttpUseReact {
		http.ServeFile(w, r, repman.Conf.HttpRoot+"/index.html")
	} else {
		http.ServeFile(w, r, repman.Conf.HttpRoot+"/app.html")
	}
}

// handlerRepoComp handles the HTTP request for retrieving the current repository component.
// @Summary Retrieve current repository component
// @Description Reads the current repository component from the specified directory and returns its content.
// @Tags Public
// @Produce plain
// @Success 200 {string} string "Current repository component content"
// @Failure 404 {string} string "404 Something went wrong - Not Found"
// @Router /api/repocomp/current [get]
func (repman *ReplicationManager) handlerRepoComp(w http.ResponseWriter, r *http.Request) {

	data, err := os.ReadFile(string(repman.Conf.ShareDir + "/opensvc/current"))

	if err != nil {
		w.WriteHeader(404)
		w.Write([]byte("404 Something went wrong - " + http.StatusText(404)))
		return
	}
	w.Write(data)

}

func (repman *ReplicationManager) handlerHeartbeat(w http.ResponseWriter, r *http.Request) {
	repman.Lock()
	send := repman.heartbeatAnswer(r)
	w.Header().Set("Content-Type", "application/json; charset=UTF-8")
	if err := json.NewEncoder(w).Encode(send); err != nil {
		http.Error(w, "Encoding error", http.StatusInternalServerError)
	}
	repman.Unlock()
}
