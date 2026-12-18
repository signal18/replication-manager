// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Author: Stephane Varoqui  <svaroqui@gmail.com>
// License: GNU General Public License, version 3. Redistribution/Reuse of this code is permitted under the GNU v3 license, as an additional term ALL code must carry the original Author(s) credit in comment form.
// See LICENSE in this directory for the integral text.

package server

import (
	"bytes"
	"context"
	"crypto/md5"
	cryptorand "crypto/rand"
	"crypto/rsa"
	"crypto/subtle"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"runtime/debug"
	"slices"
	"strings"
	"time"

	"github.com/sirupsen/logrus"
	log "github.com/sirupsen/logrus"
	"github.com/tidwall/sjson"

	"github.com/codegangsta/negroni"
	jwt "github.com/golang-jwt/jwt/v5"
	"github.com/golang-jwt/jwt/v5/request"
	"github.com/gorilla/mux"
	"github.com/gorilla/websocket"
	"github.com/signal18/replication-manager/cert"
	"github.com/signal18/replication-manager/cluster"
	"github.com/signal18/replication-manager/config"
	_ "github.com/signal18/replication-manager/docs"
	"github.com/signal18/replication-manager/peer"
	"github.com/signal18/replication-manager/share"
	"github.com/signal18/replication-manager/utils/alert/mailer"
	"github.com/signal18/replication-manager/utils/githelper"
	"github.com/signal18/replication-manager/utils/meethelper"
	"github.com/signal18/replication-manager/utils/misc"
	"github.com/signal18/replication-manager/utils/tty"
	httpSwagger "github.com/swaggo/http-swagger"
)

//RSA KEYS AND INITIALISATION

var signingKey, verificationKey []byte

type AuthToken struct {
	Token string `json:"token"`
}

func (repman *ReplicationManager) initKeys() {
	repman.Lock()
	defer repman.Unlock()
	var (
		err         error
		privKey     *rsa.PrivateKey
		pubKey      *rsa.PublicKey
		pubKeyBytes []byte
	)

	privKey, err = rsa.GenerateKey(cryptorand.Reader, 2048)
	if err != nil {
		log.Fatal("Error generating private key")
	}
	pubKey = &privKey.PublicKey //hmm, this is stdlib manner...

	// Create signingKey from privKey
	// prepare PEM block
	var privPEMBlock = &pem.Block{
		Type:  "RSA PRIVATE KEY",
		Bytes: x509.MarshalPKCS1PrivateKey(privKey), // serialize private key bytes
	}
	// serialize pem
	privKeyPEMBuffer := new(bytes.Buffer)
	pem.Encode(privKeyPEMBuffer, privPEMBlock)
	//done
	signingKey = privKeyPEMBuffer.Bytes()

	//fmt.Println(string(signingKey))

	// create verificationKey from pubKey. Also in PEM-format
	pubKeyBytes, err = x509.MarshalPKIXPublicKey(pubKey) //serialize key bytes
	if err != nil {
		// heh, fatality
		log.Fatal("Error marshalling public key")
	}

	var pubPEMBlock = &pem.Block{
		Type:  "RSA PUBLIC KEY",
		Bytes: pubKeyBytes,
	}
	// serialize pem
	pubKeyPEMBuffer := new(bytes.Buffer)
	pem.Encode(pubKeyPEMBuffer, pubPEMBlock)
	// done
	verificationKey = pubKeyPEMBuffer.Bytes()

	//	fmt.Println(string(verificationKey))
}

//STRUCT DEFINITIONS

type userCredentials struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

type ApiResponse struct {
	Data    string `json:"data"`
	Success bool   `json:"success"`
}

type token struct {
	Token string `json:"token"`
}

// AuthTokenWithUpgrade is returned by loginHandler for non-admin Cloud18 users
// when local auth succeeds and an async SSO upgrade has been started.
// UpgradeID is omitted when no async upgrade is in progress.
type AuthTokenWithUpgrade struct {
	Token     string `json:"token"`
	UpgradeID string `json:"upgrade_id,omitempty"`
}

// issueJWT builds and signs an RS256 JWT with the supplied userInfo and GitLab
// token claims.  gitlabToken may be empty for local-only users.
func (repman *ReplicationManager) issueJWT(userInfo interface{}, gitlabToken string) (string, error) {
	return repman.issueJWTFor(userInfo, gitlabToken, time.Hour*time.Duration(repman.Conf.TokenTimeout))
}

// issueJWTFor is issueJWT with its lifetime: the service tokens are short (secretLoginTokenLifetime).
func (repman *ReplicationManager) issueJWTFor(userInfo interface{}, gitlabToken string, lifetime time.Duration) (string, error) {
	jti, err := newUpgradeID()
	if err != nil {
		return "", fmt.Errorf("issueJWT: failed to generate token ID: %w", err)
	}
	signer := jwt.New(jwt.SigningMethodRS256)
	claims := signer.Claims.(jwt.MapClaims)
	claims["iss"] = sessionIssuer
	claims["iat"] = time.Now().Unix()
	claims["exp"] = time.Now().Add(lifetime).Unix()
	claims["jti"] = jti
	claims["token"] = gitlabToken
	claims["CustomUserInfo"] = userInfo
	signer.Claims = claims
	sk, err := jwt.ParseRSAPrivateKeyFromPEM(signingKey)
	if err != nil {
		return "", fmt.Errorf("error parsing signing key: %w", err)
	}
	return signer.SignedString(sk)
}

// isAdminUser returns true when username has the global-admin-show grant in at
// least one cluster, identifying it as an administrative account that should
// authenticate via local credentials only (no SSO path).
func (repman *ReplicationManager) isAdminUser(username string) bool {
	for _, cl := range repman.clustersSnapshot() {
		if u, ok := cl.GetAPIUsers()[username]; ok {
			if u.Grants[config.GrantGlobalAdminShow] {
				return true
			}
		}
	}
	return false
}

// isAPIUser reports whether username is an API user, a local account: a password stored in
// repman on a cluster where it is loaded (cluster.IsLocalOnlyAccount, the auth model of
// doc/implementation/security/API_CREDENTIAL_AUTH_MODEL.md). It signs in with that password
// only, never through Cloud18. Every other account is a Cloud18 (SSO) user, validated by
// Cloud18 only. Grants and roles play no part. The registering user (cloud18-gitlab-user) is
// the model's one exception: an SSO account, never local, even if a list names it with a
// password.
func (repman *ReplicationManager) isAPIUser(username string) bool {
	if username == "" || (repman.Conf.Cloud18GitUser != "" && username == repman.Conf.Cloud18GitUser) {
		return false
	}
	for _, cl := range repman.clustersSnapshot() {
		if cl.IsLocalOnlyAccount(username) {
			return true
		}
	}
	return false
}

// isInstanceAdminSession reports whether a session's claims (GetJWTClaims, ParseWebSocketJWT)
// are the instance's own admin: a local login as `admin` whose password is the admin entry of
// the instance's list (api-credentials). A cluster section's own `admin` account with another
// password logs in on its clusters, never as the instance's admin on the instance-wide gates
// (host terminal, global settings, git import). Never an API token.
func (repman *ReplicationManager) isInstanceAdminSession(claims map[string]string) bool {
	if claims == nil || claims["User"] != "admin" || claims["AuthType"] != "Local" {
		return false
	}
	want, ok := config.APIUserListPassword(repman.Conf.DecryptedAPIUserList(), "admin")
	if !ok || want == "" {
		return false
	}
	got := repman.Conf.GetDecryptedPassword("api-credentials", claims["Password"])
	return subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
}

func (repman *ReplicationManager) SharedirHandler(folder string) http.Handler {
	sub, err := fs.Sub(share.EmbededDbModuleFS, folder)
	if err != nil {
		log.Printf("folder read error [%s]: %s", folder, err)
	}

	return http.FileServer(http.FS(sub))
}

func (repman *ReplicationManager) DashboardFSHandler() http.Handler {

	sub, err := fs.Sub(share.EmbededDbModuleFS, "dashboard")
	if err != nil {
		panic(err)
	}

	fileServer := http.FileServerFS(sub)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Check if the requested file is a .js file
		if strings.HasSuffix(r.URL.Path, ".js") {
			// Check if the corresponding .gz file exists
			gzPath := r.URL.Path + ".gz"
			fs.WalkDir(sub, ".", func(path string, d fs.DirEntry, err error) error {
				if err != nil {
					log.Println("WalkDir error:", err)
					return err
				}

				if "/"+path == gzPath {
					w.Header().Set("Content-Encoding", "gzip")
					w.Header().Set("Content-Type", "application/javascript")
					r.URL.Path = path
					return fs.SkipAll
				}
				return nil
			})

		}
		fileServer.ServeHTTP(w, r)
	})

}

func (repman *ReplicationManager) DashboardFSHandlerApp() http.Handler {
	sub, err := fs.Sub(share.EmbededDbModuleFS, "dashboard/index.html")
	if !repman.Conf.HttpUseReact {
		sub, err = fs.Sub(share.EmbededDbModuleFS, "dashboard/app.html")
	}
	if err != nil {
		panic(err)
	}

	return http.FileServer(http.FS(sub))
}

func (repman *ReplicationManager) rootHandler(w http.ResponseWriter, r *http.Request) {
	html, err := share.EmbededDbModuleFS.ReadFile("dashboard/index.html")
	if !repman.Conf.HttpUseReact {
		html, err = share.EmbededDbModuleFS.ReadFile("dashboard/app.html")
	}
	if err != nil {
		log.Printf("rootHandler read error : %s", err)
	}
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Write(html)
}

func (repman *ReplicationManager) apiserver() {
	var err error
	//PUBLIC ENDPOINTS
	router := mux.NewRouter()
	// No path cleaning: a setting value carried in the path may start with a slash
	// (an absolute script path), and cleaning turned ".../set/name//tmp/x.sh" into a
	// 301 to "/tmp" without its leading slash. A doubled slash or a ".." is now
	// matched as typed (404 when nothing matches) instead of redirected.
	router.SkipClean(true)
	// every API call goes to the Access Logs ring (off with log-api-access = false)
	router.Use(repman.apiAccessLogMiddleware)

	router.Use(repman.RecoveryMiddleware)
	router.Use(repman.cloud18TokenMiddleware)
	//router.HandleFunc("/", repman.handlerApp)
	// page to view which does not need authorization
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

	// Define the dynamic proxy route with Base64-encoded peer URL and arbitrary route
	router.HandleFunc("/peer/{encodedpeer}/{route:.*}", repman.DynamicPeerHandler)

	if repman.Conf.Test {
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
		router.PathPrefix("/static/configurator/bin/").Handler(repman.handlerStatic(repman.handlerStaticCli(repman.DashboardFSHandler())))
		router.PathPrefix("/static/").Handler(repman.handlerStatic(repman.DashboardFSHandler()))
		router.PathPrefix("/app/").Handler(repman.handlerStatic(repman.DashboardFSHandler()))
		router.PathPrefix("/images/").Handler(repman.handlerStatic(repman.DashboardFSHandler()))
		router.PathPrefix("/assets/").Handler(repman.handlerStatic(repman.DashboardFSHandler()))
		router.PathPrefix("/grafana/").Handler(http.StripPrefix("/grafana/", repman.SharedirHandler("grafana")))
	}

	router.PathPrefix("/api-docs/").Handler(negroni.New(
		negroni.HandlerFunc(repman.validateSwaggerMiddleware),
		negroni.Wrap(http.HandlerFunc(httpSwagger.Handler(httpSwagger.URL("/api-docs/doc.json")))),
	))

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

	router.Handle("/api/terminal/list", negroni.New(
		negroni.Wrap(http.HandlerFunc(repman.handlerGetTerminalSessionList)),
	))

	router.Handle("/api/terminal/connect", http.HandlerFunc(repman.handlerTerminal))

	router.HandleFunc(cloud18LoginPath, repman.loginHandler) // "/api/login": the realm-token middleware leaves this path to the handler (#2182)
	repman.registerCloud18SSORoutes(router)                  // Sign in with Cloud18 (#2185)
	router.HandleFunc("/api/login/upgrade", repman.upgradeHandler).Methods(http.MethodGet, http.MethodOptions)
	// Public auth routes are intentionally wired in both api.go and http.go because
	// replication-manager can run this API server path independently of httpserver().
	router.HandleFunc("/api/signup", repman.handlerSignup).Methods(http.MethodPost, http.MethodOptions)
	router.HandleFunc("/api/signup/promo", repman.handlerSignupPromo).Methods(http.MethodGet, http.MethodOptions)
	router.HandleFunc("/api/signup/status", repman.handlerSignupStatus).Methods(http.MethodGet, http.MethodOptions)
	router.HandleFunc(secretRevealPath, repman.handlerSecretReveal).Methods(http.MethodPost, http.MethodOptions) // one-time secret links: the code is the credential
	router.HandleFunc("/api/autologin", repman.autologinHandler)
	router.HandleFunc("/api/dashboard-token", repman.dashboardTokenHandler)
	router.HandleFunc("/api/version", repman.handlerVersion)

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

	router.Handle("/api/terms", negroni.New(
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxTerms)),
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
	router.Handle("/api/prometheus", negroni.New(
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxPrometheus)),
	))
	router.Handle("/api/status", negroni.New(
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxStatus)),
	))

	router.Handle("/api/health", negroni.New(
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxHealth)),
	))

	router.Handle("/api/timeout", negroni.New(
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxTimeout)),
	))
	router.Handle("/api/repocomp/current", negroni.New(
		negroni.Wrap(http.HandlerFunc(repman.handlerRepoComp)),
	))
	router.Handle("/api/configs/grafana", negroni.New(
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxGrafana)),
	))
	//UNPROTECTED ENDPOINTS FOR SETTINGS
	router.Handle("/api/monitor", negroni.New(
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxReplicationManager)),
	))
	//PROTECTED ENDPOINTS FOR SETTINGS
	router.Handle("/api/monitor", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxReplicationManager)),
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
	repman.apiMeetProtectedHandler(router)
	repman.apiDatabaseUnprotectedHandler(router)
	repman.apiDatabaseProtectedHandler(router)
	repman.apiClusterUnprotectedHandler(router)
	repman.apiClusterProtectedHandler(router)
	repman.apiMonitorRowHandlers(router)
	// Vigie, the assistant: on both API listeners
	repman.apiAssistantHandler(router)
	repman.apiAssistantStatusHandler(router)
	// the volume snapshot routes (#2443) on the HTTPS API too, as in http.go
	repman.apiVolumeSnapshotProtectedHandler(router)
	repman.apiReplicationPluginSettingsHandler(router)
	// User-issued API tokens (issue #1835): the HTTPS API router is built here,
	// separately from the dashboard router in http.go.
	repman.apiTokenRoutes(router)
	// MCP server for AI assistants (issue #1838), mounted on the HTTPS listener too.
	router.PathPrefix("/api/mcp/").HandlerFunc(repman.handlerMuxMCP)
	router.Handle("/api/cloud18/self-service", negroni.New(
		negroni.HandlerFunc(repman.validateTokenMiddleware),
		negroni.Wrap(http.HandlerFunc(repman.handlerMuxSelfServiceStatus)),
	))
	repman.apiProxyProtectedHandler(router)
	repman.apiAppProtectedHandler(router)

	tlsConfig := Repmanv3TLS{
		Enabled: false,
	}
	// Add default unsecure cert if not set
	if repman.Conf.MonitoringSSLCert == "" {
		host := repman.Conf.APIBind
		if host == "0.0.0.0" {
			host = "localhost," + host + ",127.0.0.1"
		}
		cert.Host = host
		cert.Organization = "Signal18 Replication-Manager"
		tmpKey, tmpCert, err := cert.GenerateTempKeyAndCert()
		if err != nil {
			log.Errorf("Cannot generate temporary Certificate and/or Key: %s", err)
		}
		log.Info("No TLS certificate provided using generated key (", tmpKey, ") and certificate (", tmpCert, ")")
		defer os.Remove(tmpKey)
		defer os.Remove(tmpCert)

		tlsConfig = Repmanv3TLS{
			Enabled:            true,
			CertificatePath:    tmpCert,
			CertificateKeyPath: tmpKey,
			SelfSigned:         true,
		}
	}

	if repman.Conf.MonitoringSSLCert != "" {
		log.Info("Starting HTTPS & JWT API on " + repman.Conf.APIBind + ":" + repman.Conf.APIPort)
		tlsConfig = Repmanv3TLS{
			Enabled:            true,
			CertificatePath:    repman.Conf.MonitoringSSLCert,
			CertificateKeyPath: repman.Conf.MonitoringSSLKey,
		}
	} else {
		log.Info("Starting HTTP & JWT API on " + repman.Conf.APIBind + ":" + repman.Conf.APIPort)
	}

	repman.SetV3Config(Repmanv3Config{
		Listen: Repmanv3ListenAddress{
			Address: repman.Conf.APIBind,
			Port:    repman.Conf.APIPort,
		},
		TLS: tlsConfig,
	})

	// pass the router to the V3 server that will multiplex the legacy API and the
	// new gRPC + JSON Gateway API.
	err = repman.StartServerV3(true, router)

	if err != nil {
		log.Errorf("JWT API can't start: %s", err)
	}
	repman.IsApiListenerReady = true
}

//////////////////////////////////////////
/////////////ENDPOINT HANDLERS////////////
/////////////////////////////////////////

func (repman *ReplicationManager) handleOriginValidator(origin string) bool {
	return repman.PeerManager.HasPeerURL(origin)
}

func (repman *ReplicationManager) isValidRequest(r *http.Request) (bool, error) {
	if _, ok := repman.parseAPITokenFromRequest(r); ok {
		return true, nil
	}

	_, err := request.ParseFromRequest(r, request.AuthorizationHeaderExtractor, func(token *jwt.Token) (interface{}, error) {
		vk, _ := jwt.ParseRSAPublicKeyFromPEM(verificationKey)
		return vk, nil
	})
	if err == nil {
		return true, nil
	}
	return false, err
}

// isTokenPrincipal: a JWT naming a token principal is a jobs token (secret-login); the
// package name is shadowed in IsValidClusterACL.
var isTokenPrincipal = cluster.IsTokenPrincipal

// isJobsPrincipal: a jobs token, bound to the server its secret-login named.
var isJobsPrincipal = cluster.IsJobsPrincipal

// jwtUserInfo is the CustomUserInfo of the request's signed JWT (a session or a service token),
// false without a valid one.
func jwtUserInfo(r *http.Request) (map[string]interface{}, bool) {
	token, err := request.ParseFromRequest(r, request.AuthorizationHeaderExtractor, func(token *jwt.Token) (interface{}, error) {
		vk, _ := jwt.ParseRSAPublicKeyFromPEM(verificationKey)
		return vk, nil
	})
	if err != nil {
		return nil, false
	}
	claims, ok := token.Claims.(jwt.MapClaims)
	if !ok {
		return nil, false
	}
	info, ok := claims["CustomUserInfo"].(map[string]interface{})
	if !ok {
		return nil, false
	}
	if _, ok := info["Name"].(string); !ok {
		return nil, false
	}
	return info, true
}

// jobsTokenForServer: the request carries a jobs token (secret-login, the one-time job body of
// the cluster's jobs key) minted for the very server the URL names (JobsTokenServerInScope). The
// init container's config download accepts it (handlerMuxServersPortConfig): only the server's
// own containers fetch its config, and no admin password is needed for it.
func (repman *ReplicationManager) jobsTokenForServer(r *http.Request, cl *cluster.Cluster) bool {
	info, ok := jwtUserInfo(r)
	if !ok || !isJobsPrincipal(info["Name"].(string)) {
		return false
	}
	server, _ := info["Server"].(string)
	clusterName, _ := info["Cluster"].(string)
	vars := mux.Vars(r)
	return clusterName == cl.Name && vars["serverPort"] != "" && cl.JobsTokenServerInScope(server, vars["serverName"], vars["serverPort"])
}

// jobsTokenClusterOK: a jobs token names the cluster it was minted on and acts there only (two
// clusters may monitor the same server URL). A token minted before the claim existed (at most
// api-secret-login-token-timeout old after an upgrade) names none and keeps its server check.
func jobsTokenClusterOK(info map[string]interface{}, cl *cluster.Cluster) bool {
	name, present := info["Cluster"].(string)
	return !present || name == cl.Name
}

func (repman *ReplicationManager) IsValidClusterACL(r *http.Request, cluster *cluster.Cluster) (bool, string) {
	// A user-issued API token (api_token.go): no password, the ACL runs under the
	// token principal so the grants are the token's ∩ the owner's, and the cluster
	// scope is applied to the URL.
	if t, ok := repman.parseAPITokenFromRequest(r); ok {
		if !tokenURLInScope(t, cluster, r.URL.Path) {
			repman.logSecurityEvent("api_token_denied", t.User, r.RemoteAddr,
				fmt.Sprintf("API token %s (%s) out of scope for %s on cluster %s", t.ID, t.Label, r.URL.Path, cluster.Name))
			return false, t.User
		}
		principal := repman.tokenPrincipalFor(t, cluster)
		ok := cluster.IsValidACL(principal, "", r.URL.Path, "token")
		if !ok {
			repman.logSecurityEvent("api_token_denied", t.User, r.RemoteAddr,
				fmt.Sprintf("API token %s (%s) denied on %s (grant not embedded or no longer held)", t.ID, t.Label, r.URL.Path))
		}
		return ok, t.User
	}

	if mycutinfo, ok := jwtUserInfo(r); ok {
		meuser := mycutinfo["Name"].(string)
		mepwd, _ := mycutinfo["Password"].(string)
		_, ok := mycutinfo["profile"]

		if ok {
			if strings.Contains(mycutinfo["profile"].(string), repman.Conf.OAuthProvider) /*&& strings.Contains(mycutinfo["email_verified"]*/ {
				meuser = mycutinfo["email"].(string)
				return cluster.IsValidACL(meuser, mepwd, r.URL.Path, "oidc"), meuser
			}
		}
		// a service token (secret-login, `system` login): its principal's grants only, on its
		// cluster; a jobs token on the endpoints of its own server only
		if isTokenPrincipal(meuser) {
			if isJobsPrincipal(meuser) {
				server, _ := mycutinfo["Server"].(string)
				vars := mux.Vars(r)
				if !jobsTokenClusterOK(mycutinfo, cluster) || !cluster.JobsTokenServerInScope(server, vars["serverName"], vars["serverPort"]) {
					return false, meuser
				}
			}
			return cluster.IsValidACL(meuser, "", r.URL.Path, "token"), meuser
		}
		// `system` holds the service grants for its principals only: no session acts as it
		// (a token issued before the sensor principal, or a forged name, is refused)
		if meuser == "system" {
			return false, meuser
		}
		return cluster.IsValidACL(meuser, mepwd, r.URL.Path, "password"), meuser
	}
	return false, ""
}

func (repman *ReplicationManager) DecryptJWTPassword(r *http.Request) (string, error) {
	if t, ok := repman.parseAPITokenFromRequest(r); ok {
		return "", fmt.Errorf("API token %s carries no password", t.ID)
	}

	token, err := request.ParseFromRequest(r, request.AuthorizationHeaderExtractor, func(token *jwt.Token) (interface{}, error) {
		vk, _ := jwt.ParseRSAPublicKeyFromPEM(verificationKey)
		return vk, nil
	})
	if err == nil {
		claims := token.Claims.(jwt.MapClaims)
		userinfo := claims["CustomUserInfo"]
		mycutinfo := userinfo.(map[string]interface{})
		mepwd := mycutinfo["Password"].(string)
		_, ok := mycutinfo["profile"]

		if ok && strings.Contains(mycutinfo["profile"].(string), repman.Conf.OAuthProvider) /*&& strings.Contains(mycutinfo["email_verified"]*/ {
			return repman.Conf.GetDecryptedPassword("api-credentials", mepwd), nil
		}
		return "", fmt.Errorf("No Gitlab Profile in JWT")
	}
	return "", err
}

func (repman *ReplicationManager) GetUserInfoMap(token *jwt.Token) (map[string]string, error) {
	claims := token.Claims.(jwt.MapClaims)
	userinfo := claims["CustomUserInfo"]
	mycutinfo := userinfo.(map[string]interface{})
	UserInfoMap := make(map[string]string)
	UserInfoMap["Name"] = mycutinfo["Name"].(string)
	UserInfoMap["Password"] = mycutinfo["Password"].(string)
	UserInfoMap["Role"] = mycutinfo["Role"].(string)
	UserInfoMap["Email"] = ""
	if dn, ok := mycutinfo["display_name"]; ok && dn != nil {
		UserInfoMap["DisplayName"] = dn.(string)
	}
	_, ok := mycutinfo["profile"]
	if ok {
		profile := mycutinfo["profile"].(string)
		_, ok = mycutinfo["meet_user_id"]
		if ok {
			UserInfoMap["MeetUserID"] = mycutinfo["meet_user_id"].(string)
		}
		if strings.Contains(profile, repman.Conf.OAuthProvider) {
			UserInfoMap["User"] = mycutinfo["email"].(string)
			UserInfoMap["Email"] = mycutinfo["email"].(string)
			UserInfoMap["profile"] = profile
			UserInfoMap["AuthType"] = "SSO"
			// the Cloud18 login (#2182): its encrypted refresh token, or the realm token the
			// session came with, both for the other Cloud18 instances
			UserInfoMap["Cloud18Login"], _ = mycutinfo["cloud18"].(string)
			UserInfoMap["Cloud18Token"], _ = mycutinfo["cloud18_token"].(string)
			UserInfoMap["Chat"], _ = mycutinfo["chat"].(string)
			return UserInfoMap, nil
		}
		return nil, fmt.Errorf("invalid oauth provider")
	}
	_, ok = mycutinfo["meet_user_id"]
	if ok {
		UserInfoMap["MeetUserID"] = mycutinfo["meet_user_id"].(string)
	}
	UserInfoMap["User"] = mycutinfo["Name"].(string)
	UserInfoMap["AuthType"] = "Local"
	return UserInfoMap, nil
}

func (repman *ReplicationManager) GetJWTClaims(r *http.Request) (map[string]string, error) {
	// An API token has no profile claims: the owner is the identity, AuthType marks it.
	if t, ok := repman.parseAPITokenFromRequest(r); ok {
		return map[string]string{"User": t.User, "AuthType": "Token", "OwnerAuthType": t.OwnerAuthType, "TokenID": t.ID, "TokenLabel": t.Label}, nil
	}

	token, err := request.ParseFromRequest(r, request.AuthorizationHeaderExtractor, func(token *jwt.Token) (interface{}, error) {
		vk, _ := jwt.ParseRSAPublicKeyFromPEM(verificationKey)
		return vk, nil
	})
	if err == nil {
		return repman.GetUserInfoMap(token)
	}
	return nil, err
}

// GetJWTGitLabToken extracts the GitLab OAuth token embedded in JWT claims.
func (repman *ReplicationManager) GetJWTGitLabToken(r *http.Request) (string, error) {
	token, err := request.ParseFromRequest(r, request.AuthorizationHeaderExtractor, func(token *jwt.Token) (interface{}, error) {
		vk, _ := jwt.ParseRSAPublicKeyFromPEM(verificationKey)
		return vk, nil
	})
	if err != nil {
		return "", err
	}

	claims := token.Claims.(jwt.MapClaims)
	rawToken, ok := claims["token"]
	if !ok {
		return "", fmt.Errorf("gitlab token missing from jwt")
	}

	gitlabToken, _ := rawToken.(string)
	gitlabToken = strings.TrimSpace(gitlabToken)
	if gitlabToken == "" {
		return "", fmt.Errorf("gitlab token missing from jwt")
	}

	return gitlabToken, nil
}

func (repman *ReplicationManager) GetUserFromRequest(r *http.Request) string {
	if t, ok := repman.parseAPITokenFromRequest(r); ok {
		return t.User
	}

	token, err := request.ParseFromRequest(r, request.AuthorizationHeaderExtractor, func(token *jwt.Token) (interface{}, error) {
		vk, _ := jwt.ParseRSAPublicKeyFromPEM(verificationKey)
		return vk, nil
	})

	if err == nil {
		claims := token.Claims.(jwt.MapClaims)
		userinfo := claims["CustomUserInfo"]
		mycutinfo := userinfo.(map[string]interface{})
		meuser := mycutinfo["Name"].(string)
		_, ok := mycutinfo["profile"]

		if ok {
			if strings.Contains(mycutinfo["profile"].(string), repman.Conf.OAuthProvider) /*&& strings.Contains(mycutinfo["email_verified"]*/ {
				return mycutinfo["email"].(string)
			}
		}
		return meuser
	}

	return ""
}

// UserHasGlobalGrant returns true if the user extracted from the JWT has the
// given grant enabled in at least one cluster.  Global grants (global-admin-show,
// global-settings, …) are resolved per cluster, so we accept any cluster hit.
func (repman *ReplicationManager) UserHasGlobalGrant(r *http.Request, grant string) bool {
	username := repman.GetUserFromRequest(r)
	if username == "" {
		return false
	}
	for _, cl := range repman.Clusters {
		// requestACLUser applies an API token's narrowed grants and scope.
		if u, ok := repman.requestACLUser(r, cl); ok {
			if u.Grants[grant] {
				return true
			}
		}
	}
	return false
}

// loginHandler handles user login requests.
// @Summary User login
// @Description Authenticates a user and returns a JWT token upon successful login. A local account,
// @Description then (Cloud18 instance) the Cloud18 account (email and Cloud18 password); GitLab's
// @Description password grant is no longer tried. On a registered Cloud18
// @Description instance, a Cloud18 realm token as bearer with an empty body ({}) logs its person in
// @Description (another Cloud18 instance acting for its user, #2182).
// @Tags Auth
// @Accept  json
// @Produce  json
// @Param Authorization header string false "Bearer <Cloud18 realm token> (optional, with an empty body)"
// @Param userCredentials body userCredentials true "User credentials ({} with a Cloud18 realm token)"
// @Success 200 {object} AuthTokenWithUpgrade "JWT token (upgrade_id present when async SSO upgrade started)"
// @Failure 403 {string} string "Error in request"
// @Failure 429 {string} string "Too many requests"
// @Failure 401 {string} string "Invalid credentials"
// @Failure 500 {string} string "Error signing token"
// @Router /api/login [post]
func (repman *ReplicationManager) loginHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	var user userCredentials

	if err := json.NewDecoder(r.Body).Decode(&user); err != nil {
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprintf(w, "Error in request")
		return
	}

	// Not ready: the clusters and their ACL users are still loading (the listener starts
	// before them). A login now cannot be judged, so it must not be counted as a bad
	// password by anyone: 503 with Retry-After, never 401.
	if !repman.clustersReady.Load() {
		w.Header().Set("Retry-After", "5")
		http.Error(w, "replication-manager is starting, authentication not ready: retry in a few seconds", http.StatusServiceUnavailable)
		return
	}

	// A realm token and no password: another Cloud18 instance acting for its user, or a client of
	// the Cloud18 realm (#2182). The token is verified here, no password involved.
	if raw := bearerOf(r); user.Password == "" && repman.acceptsCloud18Tokens(raw) {
		repman.cloud18TokenLogin(w, r, raw)
		return
	}

	// Rate-limit: lock account after 3 failures within 3 minutes.
	if v, ok := repman.UserAuthTry.Load(user.Username); ok {
		authT := v.(authTry)
		if authT.Try == 3 {
			if time.Now().Before(authT.Time.Add(3 * time.Minute)) {
				repman.logSecurityEvent("api_account_locked", user.Username, r.RemoteAddr, "API account locked for 3 min after repeated authentication failures")
				http.Error(w, "3 authentication errors for the user "+user.Username+", please try again in 3 minutes", http.StatusTooManyRequests)
				return
			}
			authT.Try = 1
			authT.Time = time.Now()
			repman.UserAuthTry.Store(user.Username, authT)
		} else {
			authT.Try++
			repman.UserAuthTry.Store(user.Username, authT)
		}
	} else {
		repman.UserAuthTry.Store(user.Username, authTry{User: user.Username, Try: 1, Time: time.Now()})
	}

	resetAuthTry := func() {
		repman.UserAuthTry.Store(user.Username, authTry{User: user.Username, Try: 0, Time: time.Now()})
	}
	// Cloud18 logins only (Cloud18LoginRequired, #2262): the login page goes to Cloud18; API
	// users (a password stored in repman) and `system` sign in with their password through the
	// admin zone. Every refusal there is one answer: never an oracle of the local password or of
	// which accounts are API users.
	cloud18Only := repman.Conf.Cloud18LoginRequired()
	invalid := "Error logging in: Invalid credentials"
	if cloud18Only {
		invalid += ". This replication-manager takes Cloud18 logins only: sign in with Cloud18 (accounts with a local password sign in through the admin zone only)"
	}
	authFail := func() {
		repman.logSecurityEvent("api_auth_failure", user.Username, r.RemoteAddr, "API authentication failure: invalid credentials")
		http.Error(w, invalid, http.StatusUnauthorized)
	}

	// tryLocalAuth validates credentials against cluster ACLs and returns
	// the matching userInfo struct, or (nil, false) on failure.
	tryLocalAuth := func() (interface{}, bool) {
		// the instance's Cloud18 identity signs in with Cloud18 only (cluster.IsCloud18Identity)
		if repman.Conf.Cloud18GitUser != "" && user.Username == repman.Conf.Cloud18GitUser {
			return nil, false
		}
		for _, cl := range repman.clustersSnapshot() {
			if cl.IsValidACL(user.Username, user.Password, r.URL.Path, cluster.AuthMethodSubmittedPassword) {
				ui := struct {
					Name     string
					Role     string
					Password string
				}{user.Username, "Member", repman.Conf.GetEncryptedString(user.Password)}
				return ui, true
			}
		}
		return nil, false
	}

	sendToken := func(tokenString string, upgradeID string) {
		if repman.Conf.MonitoringLogAPILogin && !repman.isAPILoginSilenced(user.Username) {
			repman.logSecurityEvent("api_login_success", user.Username, r.RemoteAddr, "API login successful")
		}
		if strings.Contains(r.Header.Get("Accept"), "text/html") {
			w.Write([]byte(tokenString))
			return
		}
		repman.jsonResponse(AuthTokenWithUpgrade{Token: tokenString, UpgradeID: upgradeID}, w)
	}

	// ── Non-Cloud18, and the `system` service account: local auth only ─────────
	// `system` (the compute sensor's derived API key) is a repman account, never an
	// SSO identity: it stays out of the Cloud18 SSO login flow (#2147).
	if !repman.Conf.Cloud18 || user.Username == "system" {
		userInfo, ok := tryLocalAuth()
		if !ok {
			authFail()
			return
		}
		resetAuthTry()
		lifetime := time.Hour * time.Duration(repman.Conf.TokenTimeout)
		if user.Username == "system" {
			// `system` never gets a session of its own: its key (repman-wide, in the sensor's
			// secret) gets a short token naming the sensor principal, the usage push only
			// (cluster.SensorPrincipalName). The jobs log in with secret-login.
			for _, cl := range repman.Clusters {
				cl.EnsureJobsPrincipal()
			}
			userInfo = struct {
				Name     string
				Role     string
				Password string
			}{cluster.SensorPrincipalName(), "Member", ""}
			lifetime = repman.secretLoginTokenLifetime()
		}
		tokenString, err := repman.issueJWTFor(userInfo, "", lifetime)
		if err != nil {
			http.Error(w, "Error signing token: "+err.Error(), http.StatusInternalServerError)
			return
		}
		sendToken(tokenString, "")
		return
	}

	// ── Cloud18 ───────────────────────────────────────────────────────────────

	// An API user (a password stored in repman, admin included) authenticates with that
	// password only, never through Cloud18. Every other account is a Cloud18 user and goes
	// to the Cloud18 path below, whatever grant or role it holds: the login never reads
	// grants or roles. The registering user (Cloud18GitUser) is a Cloud18 user (isAPIUser).
	if repman.isAPIUser(user.Username) {
		userInfo, ok := tryLocalAuth()
		if !ok {
			authFail()
			return
		}
		resetAuthTry()
		// The support chat opens for an admin account only: an API user that is not an admin
		// (a script, an automation account) never logs in to Meet.
		meetUserID := ""
		if repman.isAdminUser(user.Username) {
			meetUserID = repman.instanceMeetUser()
		}
		finalInfo := struct {
			Name       string
			Role       string
			Password   string
			MeetUserID string `json:"meet_user_id"`
		}{user.Username, "Member", repman.Conf.GetEncryptedString(user.Password), meetUserID}
		_ = userInfo // replaced by finalInfo with MeetUserID
		tokenString, err := repman.issueJWT(finalInfo, "")
		if err != nil {
			http.Error(w, "Error signing token: "+err.Error(), http.StatusInternalServerError)
			return
		}
		sendToken(tokenString, "")
		return
	}

	// Non-admin Cloud18 path: try local auth first.
	localInfo, localOK := tryLocalAuth()
	if localOK && !cloud18Only {
		// Local auth succeeded: issue local JWT immediately, then start async SSO upgrade.
		resetAuthTry()
		tokenString, err := repman.issueJWT(localInfo, "")
		if err != nil {
			http.Error(w, "Error signing token: "+err.Error(), http.StatusInternalServerError)
			return
		}
		if repman.ensureLoginUpgradeInfra() {
			repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModSupport, config.LvlWarn,
				"LoginHandler: lazily initialized LoginUpgradeStore for user %s", user.Username)
		}
		upgradeID, job, err := repman.LoginUpgradeStore.createJob(user.Username, r.RemoteAddr)
		if err != nil {
			repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModSupport, config.LvlErr,
				"loginHandler: failed to create SSO upgrade job for user %s: %v", user.Username, err)
			http.Error(w, "Internal server error", http.StatusInternalServerError)
			return
		}
		go repman.runAsyncSSOUpgrade(user.Username, user.Password, r.RemoteAddr, job)
		repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModSupport, config.LvlDbg,
			"LoginHandler: started async SSO upgrade %s for user %s", upgradeID, user.Username)
		sendToken(tokenString, upgradeID)
		return
	}

	// Local auth failed: synchronous SSO fallback, the Cloud18 account (#2182), then GitLab's
	// password grant while it is on.
	sso, ssoErr := repman.ssoPasswordLogin(user.Username, user.Password)
	if ssoErr != nil {
		// Retry only for transient failures (same policy as async path).
		backoff := []time.Duration{250 * time.Millisecond, 750 * time.Millisecond}
		for attempt := 0; attempt < len(backoff) && ssoErr != nil &&
			classifySSOAuthError(ssoErr) == "transient"; attempt++ {
			time.Sleep(backoff[attempt])
			sso, ssoErr = repman.ssoPasswordLogin(user.Username, user.Password)
		}
	}

	if ssoErr != nil {
		if cloud18Only {
			// one answer whether the local password was right or not: never an oracle of it;
			// the reason is in the security log only
			reason := "API authentication failure: invalid credentials"
			if localOK {
				reason = "API login refused: a local account other than an admin account, on an instance that takes Cloud18 logins only (mcp-server-auth)"
			}
			repman.logSecurityEvent("api_auth_failure", user.Username, r.RemoteAddr, reason)
			http.Error(w, invalid, http.StatusUnauthorized)
			return
		}
		authFail()
		return
	}
	tok := sso.token

	// SSO fallback succeeded: build SSO JWT and return without upgrade_id.
	resetAuthTry()
	repman.ensureCRMSessionBootstrappedAsync(tok)
	// Fetch full profile (name + email) from GitLab
	var email, displayName string
	if profile, profileErr := githelper.GetGitLabUserProfile(tok); profileErr == nil {
		email = profile.Email
		displayName = profile.Name
	} else {
		repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModSupport, config.LvlErr, "Error retrieving profile from gitlab: %v", profileErr)
		// Fallback to email-only endpoint
		var emailErr error
		email, emailErr = githelper.GetGitLabUserEmail(tok, true)
		if emailErr != nil {
			repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModSupport, config.LvlErr, "Error retrieving email from gitlab: %v", emailErr)
		}
	}
	meetUser := email
	if meetUser == "" {
		meetUser = user.Username
	}
	meetUserID, logIt, err := repman.ssoMeetUser(meetUser, user.Password, sso)
	if err != nil {
		if logIt && repman.Conf.LogSupport {
			repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModSupport, config.LvlErr, "Error retrieving meet token: %v", err)
		}
	} else {
		repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModSupport, config.LvlInfo, "Meet token is retrieved")
	}

	var ssoUserInfo interface{}
	if email != "" {
		repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModSupport, config.LvlInfo, "Switch from gitlab user to email: %s", email)
		ssoUserInfo = struct {
			Name        string
			DisplayName string `json:"display_name"`
			Role        string
			Password    string
			Email       string `json:"email"`
			Profile     string `json:"profile"`
			MeetUserID  string `json:"meet_user_id"`
			Cloud18     string `json:"cloud18,omitempty"`
		}{user.Username, displayName, "Member", repman.Conf.GetEncryptedString(user.Password), email, repman.Conf.OAuthProvider, meetUserID, sso.cloud18Claim(repman.Conf)}
	} else {
		ssoUserInfo = struct {
			Name        string
			DisplayName string `json:"display_name"`
			Role        string
			Password    string
			MeetUserID  string `json:"meet_user_id"`
		}{user.Username, displayName, "Member", repman.Conf.GetEncryptedString(user.Password), meetUserID}
	}

	repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModSupport, config.LvlDbg, "LoginHandler: meet userID %s", meetUserID)

	tokenString, err := repman.issueCloud18Session(ssoUserInfo, tok, sso.cloud18Refresh())
	if err != nil {
		http.Error(w, "Error signing token: "+err.Error(), http.StatusInternalServerError)
		return
	}
	sendToken(tokenString, "")
}

// resolveUserPassword returns the plaintext password for username by looking it up in
// the already-decrypted cluster.APIUsers map. Returns "" if the user is not found.
func (repman *ReplicationManager) resolveUserPassword(username string) string {
	for _, cl := range repman.Clusters {
		if user, ok := cl.GetAPIUsers()[username]; ok {
			return user.Password
		}
	}
	return ""
}

// autologinHandler returns a JWT token for the configured auto-login user without requiring credentials.
// Only active when api-autologin = true. Should only be exposed on trusted networks.
func (repman *ReplicationManager) autologinHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	if !repman.Conf.APIAutologin {
		http.Error(w, "Auto-login not enabled", http.StatusNotFound)
		return
	}
	if !repman.fromTrustedNetwork(r) {
		repman.logSecurityEvent("api_autologin_denied", "", r.RemoteAddr, "auto-login refused: caller outside api-trusted-networks")
		http.Error(w, "Auto-login is not available from this address", http.StatusForbidden)
		return
	}

	username := repman.Conf.APIAutologinUser
	if username == "" {
		username = "admin"
	}

	// Resolve plaintext password from cluster APIUsers (already decrypted there).
	// The JWT must carry the encrypted password so IsValidClusterACL can authenticate it.
	// the instance's Cloud18 identity signs in with Cloud18 only: never a session without login
	if repman.Conf.Cloud18GitUser != "" && username == repman.Conf.Cloud18GitUser {
		repman.logSecurityEvent("api_autologin_denied", username, r.RemoteAddr, "session without login refused: the configured user is the instance's Cloud18 identity")
		http.Error(w, "The configured user signs in with Cloud18 only", http.StatusForbidden)
		return
	}
	password := repman.resolveUserPassword(username)

	userInfo := struct {
		Name     string
		Role     string
		Password string
	}{username, "Member", repman.Conf.GetEncryptedString(password)}

	jti, err := newUpgradeID()
	if err != nil {
		http.Error(w, "Internal server error", http.StatusInternalServerError)
		return
	}
	signer := jwt.New(jwt.SigningMethodRS256)
	claims := signer.Claims.(jwt.MapClaims)
	claims["iss"] = "https://api.replication-manager.signal18.io"
	claims["iat"] = time.Now().Unix()
	claims["exp"] = time.Now().Add(time.Hour * time.Duration(repman.Conf.TokenTimeout)).Unix()
	claims["jti"] = jti
	claims["token"] = ""
	claims["CustomUserInfo"] = userInfo
	signer.Claims = claims
	sk, _ := jwt.ParseRSAPrivateKeyFromPEM(signingKey)

	tokenString, err := signer.SignedString(sk)
	if err != nil {
		http.Error(w, "Error signing token: "+err.Error(), http.StatusInternalServerError)
		return
	}

	repman.jsonResponse(struct {
		Token    string `json:"token"`
		Username string `json:"username"`
	}{Token: tokenString, Username: username}, w)
}

// dashboardTokenHandler issues a read-only JWT for the /dashboard public endpoint.
// Active whenever api-dashboard-user is set — no separate enable flag needed.
// fromTrustedNetwork reports whether the direct caller of r (the TCP peer, never a
// forwarded header a client can write) is in api-trusted-networks. A gateway relaying the
// public is the peer of every request it forwards: listing it opens the endpoint to all.
func (repman *ReplicationManager) fromTrustedNetwork(r *http.Request) bool {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	for _, c := range strings.Split(repman.Conf.APITrustedNetworks, ",") {
		_, n, err := net.ParseCIDR(strings.TrimSpace(c))
		if err == nil && n.Contains(ip) {
			return true
		}
	}
	return false
}

func (repman *ReplicationManager) dashboardTokenHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")

	username := repman.Conf.APIDashboardUser
	if username == "" {
		http.Error(w, "Dashboard endpoint not configured", http.StatusNotFound)
		return
	}
	// a session without credentials: only for a screen on a trusted network, never the public
	if !repman.fromTrustedNetwork(r) {
		repman.logSecurityEvent("api_dashboard_token_denied", username, r.RemoteAddr, "dashboard token refused: caller outside api-trusted-networks")
		http.Error(w, "The dashboard is not available from this address", http.StatusForbidden)
		return
	}

	// Resolve plaintext password from cluster APIUsers (already decrypted there).
	// The JWT must carry the encrypted password so IsValidClusterACL can authenticate it.
	// the instance's Cloud18 identity signs in with Cloud18 only: never a session without login
	if repman.Conf.Cloud18GitUser != "" && username == repman.Conf.Cloud18GitUser {
		repman.logSecurityEvent("api_autologin_denied", username, r.RemoteAddr, "session without login refused: the configured user is the instance's Cloud18 identity")
		http.Error(w, "The configured user signs in with Cloud18 only", http.StatusForbidden)
		return
	}
	password := repman.resolveUserPassword(username)

	userInfo := struct {
		Name     string
		Role     string
		Password string
	}{username, "Member", repman.Conf.GetEncryptedString(password)}

	dashJTI, err := newUpgradeID()
	if err != nil {
		http.Error(w, "Internal server error", http.StatusInternalServerError)
		return
	}
	signer := jwt.New(jwt.SigningMethodRS256)
	claims := signer.Claims.(jwt.MapClaims)
	claims["iss"] = "https://api.replication-manager.signal18.io"
	claims["iat"] = time.Now().Unix()
	claims["exp"] = time.Now().Add(time.Hour * time.Duration(repman.Conf.TokenTimeout)).Unix()
	claims["jti"] = dashJTI
	claims["token"] = ""
	claims["CustomUserInfo"] = userInfo
	signer.Claims = claims
	sk, _ := jwt.ParseRSAPrivateKeyFromPEM(signingKey)

	tokenString, err := signer.SignedString(sk)
	if err != nil {
		http.Error(w, "Error signing token: "+err.Error(), http.StatusInternalServerError)
		return
	}

	repman.jsonResponse(struct {
		Token    string `json:"token"`
		Username string `json:"username"`
	}{Token: tokenString, Username: username}, w)
}

//AUTH TOKEN VALIDATION

// handlerMuxReplicationManager handles the HTTP request for the replication manager.
// @Summary Handles replication manager requests
// @Description This endpoint processes the replication manager requests, validates cluster ACLs, and returns the cluster list in JSON format.
// @Tags Public
// @Accept  json
// @Produce  json
// @Param Authorization header string false "Insert your access token" default(Bearer <Add access token here>)
// @Success 200 {object} map[string]interface{} "Replication manager runtime state (dynamic); immutableSettings: the global settings set in the configuration file, the command line or the environment, with their value there, secrets masked (logged-in callers only); catalogPartners: the other partners of the Cloud18 catalogue (their cloud18-domain), the choices of cloud18-hidden-partners, and partnerPlanActive: the partner plan is active, which those settings need (logged-in callers only)"
// @Failure 500 {string} string "Internal Server Error"
// @Router /api/monitor [get]
// GetToolsVersions returns the command line tools found on this replication-manager host
// with their versions. The detection runs per cluster (the binaries are the same for every
// cluster of the host; a cluster may only point sysbench elsewhere with sysbench-binary-path),
// so the union over the clusters is the host's view.
func (repman *ReplicationManager) GetToolsVersions() map[string]string {
	out := map[string]string{}
	for _, cl := range repman.Clusters {
		for tool, v := range cl.GetToolsVersions() {
			if _, seen := out[tool]; !seen {
				out[tool] = v
			}
		}
	}
	return out
}

func (repman *ReplicationManager) handlerMuxReplicationManager(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	repman.RefreshGlobalInterventionState()

	var cl []string
	for _, cluster := range repman.Clusters {
		if valid, _ := repman.IsValidClusterACL(r, cluster); valid {
			cl = append(cl, cluster.Name)
		}
	}
	repman.ToolsVersions = repman.GetToolsVersions()

	res, err := json.Marshal(repman)
	if err != nil {
		log.Errorf("handlerMuxReplicationManager marshal error: %v", err)
		http.Error(w, "Error Marshal: "+err.Error(), http.StatusInternalServerError)
		return
	}

	res, err = sjson.SetBytes(res, "clusters", cl)
	if err != nil {
		http.Error(w, "Encoding error", http.StatusInternalServerError)
		return
	}

	// the global settings the GUI shows locked (#2268): set in the configuration file, the command
	// line or the environment, refused by the API (immutableGlobalSetting). Each with its value in
	// the system config, secrets masked, and only to a logged-in caller: the route also answers
	// without a token.
	if claims, cerr := repman.GetJWTClaims(r); cerr == nil {
		res, err = sjson.SetBytes(res, "immutableSettings", repman.Conf.ImmuableFlagValues())
		// the choices of cloud18-hidden-partners and whether the partner plan enables them
		if err == nil {
			res, err = sjson.SetBytes(res, "catalogPartners", repman.CatalogPartners())
		}
		if err == nil {
			res, err = sjson.SetBytes(res, "partnerPlanActive", repman.cloud18PartnerPlanActive())
		}
		// the instance's account names (api-credentials) for the global settings, to the local
		// admin only: names, never a password (the value itself is masked below)
		if err == nil && repman.isInstanceAdminSession(claims) {
			res, err = sjson.SetBytes(res, "apiCredentialsUsers", config.APIUserListNames(repman.Conf.GetDecryptedValue("api-credentials")))
		}
	}

	if err == nil {
		res, err = repman.Conf.MaskSecretsJSON(res, "config.")
	}

	if err != nil {
		http.Error(w, "Encoding error", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.Write(res)
}

// handlerVersion handles the HTTP request for the replication manager version.
// @Summary Handles replication manager version requests
// @Description This endpoint processes the replication manager version requests and returns the version in JSON format.
// @Tags Public
// @Produce text/plain
// @Success 200 {string} string "Version"
// @Router /api/version [get]
func (repman *ReplicationManager) handlerVersion(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Write([]byte(repman.Fullversion))
}

// handlerMuxTerms handles HTTP requests for retrieving terms.
// @Summary Retrieves terms
// @Tags Cloud18
// @Description This endpoint returns the terms managed by the replication manager.
// @Produce text/plain
// @Success 200 {string} string "Terms"
// @Router /api/terms [get]
func (repman *ReplicationManager) handlerMuxTerms(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Write(repman.Terms)
}

// handlerMuxWhoAmI handles the HTTP request to identify the user making the request.
// @Summary Identify the user
// @Description Returns information about the user making the request based on the provided JWT token.
// @Tags User
// @Accept json
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Success 200 {object} map[string]string "User information"
// @Failure 500 {string} string "Error retrieving user info from token" or "Error Marshal"
// @Router /api/whoami [get]
func (repman *ReplicationManager) handlerMuxWhoAmI(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	user, err := repman.GetJWTClaims(r)
	if err != nil {
		http.Error(w, "Error retrieving user info from token: "+err.Error(), http.StatusInternalServerError)
		return
	}

	res, err := json.Marshal(user)
	if err != nil {
		http.Error(w, "Error Marshal", http.StatusInternalServerError)
		return
	}

	res, err = sjson.SetBytes(res, "Password", "*****")
	if err != nil {
		http.Error(w, "Encoding error", http.StatusInternalServerError)
		return
	}

	// Add per-cluster grants and roles to the response.
	// user["User"] is the canonical username; user["Name"] is the fallback
	// for local users where GetUserInfoMap sets User = Name (SSO sets User = email).
	username := user["User"]
	if username == "" {
		username = user["Name"]
	}
	clusterGrants, clusterRoles := repman.resolveUserClusterGrantsAndRoles(username)
	if clusterGrants != nil {
		if res, err = sjson.SetBytes(res, "grants", clusterGrants); err != nil {
			log.Errorf("handlerMuxWhoAmI sjson grants error: %v", err)
		}
	}
	if clusterRoles != nil {
		if res, err = sjson.SetBytes(res, "roles", clusterRoles); err != nil {
			log.Errorf("handlerMuxWhoAmI sjson roles error: %v", err)
		}
	}
	// For registered instances, set admin email from Cloud18 registration (userEmail: the same
	// address the rotation and credentials mails go to)
	if email := repman.userEmail(username); email != username {
		if res, err = sjson.SetBytes(res, "Email", email); err != nil {
			log.Errorf("handlerMuxWhoAmI sjson email error: %v", err)
		}
	}

	w.Header().Set("Content-Type", "application/json")
	w.Write(res)
}

// resolveUserClusterGrantsAndRoles returns per-cluster grant and role maps for the given user.
// Returns shallow copies of the grant/role maps to avoid data races with the monitoring loop.
func (repman *ReplicationManager) resolveUserClusterGrantsAndRoles(username string) (map[string]map[string]bool, map[string]map[string]bool) {
	if username == "" {
		return nil, nil
	}
	grants := make(map[string]map[string]bool)
	roles := make(map[string]map[string]bool)
	for _, cl := range repman.Clusters {
		if apiUser, ok := cl.GetAPIUsers()[username]; ok {
			grantsCopy := make(map[string]bool, len(apiUser.Grants))
			for k, v := range apiUser.Grants {
				grantsCopy[k] = v
			}
			grants[cl.Name] = grantsCopy

			rolesCopy := make(map[string]bool, len(apiUser.Roles))
			for k, v := range apiUser.Roles {
				rolesCopy[k] = v
			}
			roles[cl.Name] = rolesCopy
		}
	}
	if len(grants) == 0 && len(roles) == 0 {
		return nil, nil
	}
	return grants, roles
}

// handlerMuxAddClusterUser handles the addition of a new user to a cluster.
//
// @Summary Add a new user to a cluster
// @Description Adds a new user to the specified cluster if the request is valid and the user has the necessary permissions.
// @Tags User
// @Accept json
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param userform body cluster.UserForm true "User Form"
// @Success 200 {string} string "User added successfully"
// @Failure 400 {string} string "Error in request"
// @Failure 403 {string} string "No Valid ACL"
// @Failure 500 {string} string "Error adding new user" or "No valid cluster"
// @Router /api/clusters/{clusterName}/users/add [post]
func (repman *ReplicationManager) handlerMuxAddClusterUser(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)

	var userform cluster.UserForm
	//decode request into UserCredentials struct
	err := json.NewDecoder(r.Body).Decode(&userform)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprintf(w, "Error in request")
		return
	}

	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, delegator := repman.IsValidClusterACL(r, mycluster); valid {
			err := mycluster.AddAPIUser(userform, delegator, true)
			if err != nil {
				http.Error(w, "Error adding new user: "+err.Error(), http.StatusInternalServerError)
				return
			}
		} else {
			http.Error(w, "No Valid ACL", http.StatusForbidden)
			return
		}
	} else {
		http.Error(w, "No valid cluster", http.StatusInternalServerError)
		return
	}
}

// handlerMuxUpdateClusterUser handles the HTTP request to update a user in a cluster.
//
// @Summary Update a cluster user
// @Description Updates the user information for a specified cluster.
// @Tags User
// @Accept json
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param userform body cluster.UserForm true "User Form"
// @Success 200 {string} string "User updated successfully"
// @Failure 400 {string} string "Error in request"
// @Failure 403 {string} string "No Valid ACL"
// @Failure 500 {string} string "Error updating user" or "No valid cluster"
// @Router /api/clusters/{clusterName}/users/update [post]
func (repman *ReplicationManager) handlerMuxUpdateClusterUser(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)

	var userform cluster.UserForm
	//decode request into UserCredentials struct
	err := json.NewDecoder(r.Body).Decode(&userform)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprintf(w, "Error in request")
		return
	}

	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, delegator := repman.IsValidClusterACL(r, mycluster); valid {
			err := mycluster.UpdateUser(userform, delegator, true)
			if err != nil {
				http.Error(w, "Error updating user: "+err.Error(), http.StatusInternalServerError)
				return
			}
		} else {
			http.Error(w, "No Valid ACL", http.StatusForbidden)
			return
		}
	} else {
		http.Error(w, "No valid cluster", http.StatusInternalServerError)
		return
	}
}

// handlerMuxDropClusterUser handles the HTTP request to drop a user from a cluster.
//
// @Summary Drop a cluster user
// @Description Drops a user from the specified cluster.
// @Tags User
// @Accept json
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param userform body cluster.UserForm true "User Form"
// @Success 200 {string} string "User dropped successfully"
// @Failure 400 {string} string "Error in request"
// @Failure 403 {string} string "No Valid ACL"
// @Failure 500 {string} string "Error dropping user" or "No valid cluster"
// @Router /api/clusters/{clusterName}/users/drop [post]
func (repman *ReplicationManager) handlerMuxDropClusterUser(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)

	var userform cluster.UserForm
	//decode request into UserCredentials struct
	err := json.NewDecoder(r.Body).Decode(&userform)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprintf(w, "Error in request")
		return
	}

	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster != nil {
		if valid, _ := repman.IsValidClusterACL(r, mycluster); valid {
			err := mycluster.DropUser(userform, true)
			if err != nil {
				http.Error(w, "Error dropping user: "+err.Error(), http.StatusInternalServerError)
				return
			}
		} else {
			http.Error(w, "No Valid ACL", http.StatusForbidden)
			return
		}
	} else {
		http.Error(w, "No valid cluster", http.StatusInternalServerError)
		return
	}
}

// handlerMuxClusters handles the HTTP request for fetching clusters.
// @Summary Fetch clusters
// @Description Fetches the list of clusters that the user has access to based on ACL.
// @Tags Cluster
// @Produce application/json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Success 200 {array} map[string]interface{} "List of clusters"
// @Failure 401 {string} string "Unauthenticated resource"
// @Failure 500 {string} string "Internal server error"
// @Router /api/clusters [get]
func (repman *ReplicationManager) handlerMuxClusters(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	if ok, err := repman.isValidRequest(r); ok {

		var clusters []*cluster.Cluster

		for _, cluster := range repman.Clusters {
			if valid, _ := repman.IsValidClusterACL(r, cluster); valid {
				clusters = append(clusters, cluster)
			}
		}

		misc.SortByKey(clusters, func(c *cluster.Cluster) string { return c.Name })

		var cl = []byte("[")

		for i, cluster := range clusters {
			cj, err := cluster.GetCompactJson()
			if err != nil {
				http.Error(w, "Error getting compact JSON: "+err.Error(), http.StatusInternalServerError)
				return
			}
			cl = append(cl, cj...)
			if i < len(clusters)-1 {
				cl = append(cl, ',')
			}
		}
		cl = append(cl, ']')

		w.Header().Set("Content-Type", "application/json")
		w.Write(cl)

	} else {
		http.Error(w, "Unauthenticated resource: "+err.Error(), http.StatusUnauthorized)
		return
	}
}

// handlerMuxPeerNodes handles the request to retrieve all peer nodes status.
// @Summary Retrieve peer nodes status
// @Description This endpoint retrieves the status of all peer nodes.
// @Tags Cloud18
// @Produce application/json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Success 200 {array} peer.PeerNodeStatus "List of peer nodes"
// @Failure 401 {string} string "Unauthenticated resource"
// @Failure 500 {string} string "Failed to get token claims or Error Marshal"
// @Router /api/peers [get]
func (repman *ReplicationManager) handlerMuxPeerNodes(w http.ResponseWriter, r *http.Request) {
	ok, err := repman.isValidRequest(r)
	if !ok {
		http.Error(w, "Unauthenticated resource: "+err.Error(), http.StatusUnauthorized)
		return
	}

	_, err = repman.GetJWTClaims(r)
	if err != nil {
		http.Error(w, "Failed to get token claims: "+err.Error(), http.StatusInternalServerError)
		return
	}

	cl, err := repman.PeerManager.GetPeerNodesJSON()
	if err != nil {
		http.Error(w, "Error Marshal", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.Write(cl)
}

// localClusterNames returns the set of cluster names this instance manages locally
// (its live ClusterList). Used to exclude own clusters from the peer / for-sale views
// so they are not listed twice (they already appear in the local cluster list). On a
// DR standby with no active local clusters this is empty, so nothing is excluded —
// which is correct: a DR shares its primary's api-public-url but does not run its
// clusters, so those must still be visible as peers.
func (repman *ReplicationManager) localClusterNames() map[string]bool {
	names := make(map[string]bool, len(repman.ClusterList))
	for _, n := range repman.ClusterList {
		if n != "" {
			names[n] = true
		}
	}
	return names
}

// handlerMuxPeerClusters handles the request to retrieve peer clusters for a user.
// @Summary Retrieve peer clusters for a user
// @Description This endpoint retrieves the peer clusters that a user has access to.
// @Tags Cloud18
// @Produce application/json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Success 200 {array} peer.PeerCluster "List of peer clusters"
// @Failure 401 {string} string "Unauthenticated resource"
// @Failure 500 {string} string "Failed to get token claims or Error Marshal"
// @Router /api/clusters/peers [get]
func (repman *ReplicationManager) handlerMuxPeerClusters(w http.ResponseWriter, r *http.Request) {
	ok, err := repman.isValidRequest(r)
	if !ok {
		http.Error(w, "Unauthenticated resource: "+err.Error(), http.StatusUnauthorized)
		return
	}

	if repman.Conf.Cloud18DisablePeers {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte("[]"))
		return
	}

	uinfo, err := repman.GetJWTClaims(r)
	if err != nil {
		http.Error(w, "Failed to get token claims: "+err.Error(), http.StatusInternalServerError)
		return
	}

	requester := uinfo["User"]
	peerUser := requester
	if peerUser == "admin" {
		peerUser = repman.Conf.Cloud18GitUser
	}

	// Exclude this instance's own local clusters ONLY for the admin / registering user,
	// who already sees them in the local cluster dashboard (so they'd be duplicated).
	// Any other SSO user has no local dashboard, so a local cluster the admin shared
	// with them must stay visible here — pass a nil set (excludes nothing).
	var localNames map[string]bool
	if requester == "admin" || requester == repman.Conf.Cloud18GitUser {
		localNames = repman.localClusterNames()
	}

	cl, err := repman.PeerManager.GetUserClustersJSON(peerUser, localNames)
	if err != nil {
		http.Error(w, "Error Marshal", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.Write(cl)
}

// handlerMuxPeerClustersForSale handles the HTTP request to retrieve the list of peer clusters available for sale.
// @Summary Retrieve peer clusters for sale
// @Description This endpoint returns a list of peer clusters that are available for sale, excluding those that are booked by the requesting user.
// @Tags Cloud18
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Produce application/json
// @Success 200 {array} peer.PeerCluster "List of peer clusters available for sale"
// @Failure 401 {string} string "Unauthenticated resource"
// @Failure 500 {string} string "Failed to get token claims or Error Marshal"
// @Router /api/clusters/for-sale [get]
func (repman *ReplicationManager) handlerMuxPeerClustersForSale(w http.ResponseWriter, r *http.Request) {
	ok, err := repman.isValidRequest(r)
	if !ok {
		http.Error(w, "Unauthenticated resource: "+err.Error(), http.StatusUnauthorized)
		return
	}

	// A paying customer (a Support plan or a licence) may hide the clusters for sale; any other
	// plan sees them: marketplace visibility is the trade-off (Cloud18ForSaleOptOutAllowed).
	if repman.Conf.Cloud18DisableForSale && repman.Conf.Cloud18ForSaleOptOutAllowed() {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte("[]"))
		return
	}

	cl, err := repman.PeerManager.GetSaleClustersJSON()
	if err != nil {
		http.Error(w, "Error Marshal", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.Write(cl)
}

// handlerMuxClusterSubscribe handles the subscription of a user to a cluster.
// @Summary Subscribe a user to a cluster
// @Description This endpoint allows a user to subscribe to a specified cluster.
// @Tags Cloud18
// @Accept json
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param userform body cluster.UserForm true "User Form"
// @Success 200 {string} string "Email sent to admin!"
// @Failure 400 {string} string "Error in request"
// @Failure 403 {string} string "Error parsing JWT" / "Current user is not logged in via Gitlab!"
// @Failure 409 {string} string "User already subscribed on peer cluster!" / "Another user already subscribed on peer cluster!"
// @Failure 500 {string} string "No valid cluster" / "Peer does not have cloud18 setup!" / "Error sending email"
// @Failure 401 {string} string "Error logging in to gitlab: Token credentials is not valid"
// @Router /api/clusters/{clusterName}/subscribe [post]
func (repman *ReplicationManager) handlerMuxClusterSubscribe(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)

	var userform cluster.UserForm

	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster == nil {
		http.Error(w, "No valid cluster", http.StatusInternalServerError)
		return
	}

	uinfomap, err := repman.GetJWTClaims(r)
	if err != nil {
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprintf(w, "Error parsing JWT: %s", err.Error())
		return
	}

	if _, ok := uinfomap["profile"]; !ok {
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprintf(w, "Current user is not logged in via Gitlab!")
		return
	}

	userform.Username = uinfomap["User"]
	if !isCloud18LoginSession(uinfomap) {
		userform.Password = repman.Conf.GetDecryptedPassword("peer-login", uinfomap["Password"])
		if sso, _ := repman.ssoPasswordLogin(userform.Username, userform.Password); sso.token == "" {
			http.Error(w, "Error logging in to Cloud18: the credentials are not valid", http.StatusUnauthorized)
			return
		}
	}

	if repman.Conf.Cloud18GitUser == "" || repman.Conf.Cloud18GitPassword == "" || !repman.Conf.Cloud18 || repman.Conf.Cloud18PasswordRealmOnly() {
		http.Error(w, "Peer does not have cloud18 setup!", http.StatusInternalServerError)
		return
	}

	for _, auser := range mycluster.GetAPIUsers() {
		v, ok := auser.Grants["pending"]
		v2, ok2 := auser.Grants["sponsor"]
		if (ok && v) || (ok2 && v2) {
			if auser.User == userform.Username {
				http.Error(w, "User already subscribed on peer cluster!", http.StatusConflict)
			} else {
				http.Error(w, "Another user already subscribed on peer cluster!", http.StatusConflict)
			}
			return
		}
	}

	roles := []string{"pending"}
	grants := []string{}
	auser, ok := mycluster.GetAPIUsers()[userform.Username]
	if ok {
		for role, v := range auser.Roles {
			if v {
				roles = append(roles, role)
			}
		}
		userform.Roles = strings.Join(roles, " ")

		for grant, v := range auser.Grants {
			if v {
				grants = append(grants, grant)
			}
		}
		userform.Grants = strings.Join(grants, " ")
		mycluster.UpdateUser(userform, repman.Conf.Cloud18GitUser, true)
	} else {
		userform.Roles = strings.Join(roles, " ")
		userform.Grants = strings.Join(grants, " ")
		if userform.Password == "" {
			// a Cloud18 login (#2182): an SSO-only account, never a generated local password
			// that would make it local-only and refuse the person's SSO login
			mycluster.AddSSOOnlyUser(userform, repman.Conf.Cloud18GitUser, true)
		} else {
			mycluster.AddUser(userform, repman.Conf.Cloud18GitUser, true)
		}
	}

	// User already listed as pending
	mycluster.LogModulePrintf(mycluster.Conf.Verbose, config.ConstLogModGeneral, "ALERT", "User %s has subscribed to cluster %s", userform.Username, mycluster.Name)

	if repman.Conf.Cloud18SalesSubscriptionScript != "" {
		repman.BashScriptSalesSubscribe(mycluster, userform.Username)
	}

	err = repman.SendCloud18ClusterSubscriptionMail(mycluster.Name, userform)
	if err != nil {
		http.Error(w, "Error sending email :"+err.Error(), http.StatusInternalServerError)
		return
	}

	w.WriteHeader(http.StatusOK)
	w.Write([]byte("Email sent to admin!"))
}

func (repman *ReplicationManager) validateTokenMiddleware(w http.ResponseWriter, r *http.Request, next http.HandlerFunc) {
	// A user-issued API token (signature, expiry and store record checked there).
	// A bearer that is HMAC-signed but rejected is an API token that is invalid,
	// revoked, expired or disabled: say so, do not fall through to the RSA parser.
	if _, isAPIToken, ok := repman.apiTokenFromRequest(r); ok {
		next(w, r)
		return
	} else if isAPIToken {
		w.WriteHeader(http.StatusUnauthorized)
		fmt.Fprint(w, "API token invalid, revoked, expired or disabled")
		return
	}
	w.Header().Set("Access-Control-Allow-Origin", "*")
	// (a Cloud18 realm token was turned into its person's session by cloud18TokenMiddleware)
	//validate token
	token, err := request.ParseFromRequest(r, request.AuthorizationHeaderExtractor,
		func(token *jwt.Token) (interface{}, error) {
			vk, _ := jwt.ParseRSAPublicKeyFromPEM(verificationKey)
			return vk, nil
		})

	if err == nil {
		if token.Valid {
			next(w, r)
		} else {
			w.WriteHeader(http.StatusUnauthorized)
			fmt.Fprint(w, "Token is not valid")
		}
	} else {
		w.WriteHeader(http.StatusUnauthorized)
		fmt.Fprint(w, "Unauthorised access to this resource: "+err.Error())
	}
}

func (repman *ReplicationManager) validateSwaggerMiddleware(w http.ResponseWriter, r *http.Request, next http.HandlerFunc) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	//validate token

	if !repman.Conf.ApiSwaggerEnabled {
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, "Swagger is not enabled")
		return
	}
	next(w, r)
}

//HELPER FUNCTIONS

func (repman *ReplicationManager) jsonResponse(apiresponse interface{}, w http.ResponseWriter) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	json, err := json.Marshal(apiresponse)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	w.WriteHeader(http.StatusOK)
	w.Header().Set("Content-Type", "application/json")
	w.Write(json)
}

// handlerMuxClusterAdd handles the addition of a new cluster.
//
// @Summary Add a new cluster
// @Description Adds a new cluster to the replication manager. If the cluster already exists, it returns an error.
// @Tags Cluster
// @Accept json
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param cluster body cluster.ClusterForm true "Cluster Form"
// @Success 200 {object} map[string]interface{} "Cluster added successfully"
// @Failure 400 {string} string "Error in request or Cluster already exists"
// @Failure 500 {string} string "User is not valid"
// @Router /api/clusters/actions/add/{clusterName} [post]
func (repman *ReplicationManager) handlerMuxClusterAdd(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)

	// Authorization (issue #1838): a principal with cluster-create or
	// prov-cluster creates as before; an SSO identity without them goes through
	// the self-service rules (switch, orchestrator, per-user limit).
	username, sso, selfService, status, reason := repman.clusterAddAuthorize(r)
	if status != 0 {
		http.Error(w, reason, status)
		return
	}

	var cForm cluster.ClusterForm

	//decode request into UserCredentials struct
	err := json.NewDecoder(r.Body).Decode(&cForm)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprintf(w, "Error in request")
		return
	}

	if cname, ok := vars["clusterName"]; !ok || cname == "" {
		vars["clusterName"] = cForm.ClusterName
	}

	cl := repman.getClusterByName(vars["clusterName"])
	if cl != nil {
		http.Error(w, "Cluster already exists", http.StatusBadRequest)
		return
	}

	// AddCluster's only error is a concurrent creation of the same name: refused like
	// the check above (it used to be ignored and the ACL of that cluster rewritten).
	if _, err := repman.createCluster(vars["clusterName"], cForm, username, sso, selfService, r.RemoteAddr); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
	}
}

// dropInheritedExternalUsers starts a new cluster from the instance's accounts only: the external
// accounts (api-credentials-external) it inherited from the default section are dropped with their
// ACL, so the ones createCluster adds get a fresh entry (with the ACL blanked but the credentials
// kept, the Cloud18 git user used to end up a visitor with every grant discarded). The `system`
// service account initCluster created goes with them and is created again by createCluster.
// The instance's accounts (api-credentials) and their ACL (api-credentials-acl-allow and
// -discard, global settings) are never touched: an account declared there, with its roles and
// grants, is on a new cluster exactly as on the clusters loaded at start.
func (repman *ReplicationManager) dropInheritedExternalUsers(cl *cluster.Cluster) {
	cl.Conf.APIUsersExternal = ""
	cl.Conf.APIUsersACLAllowExternal = ""
	cl.Conf.APIUsersACLDiscardExternal = ""
	// through the credential chain (#2075): a reread keeps the cleared value
	if err := cl.CredentialChain().Set("api-credentials-external", ""); err != nil {
		repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn, "Cluster %s: the inherited external API users are not cleared: %s", cl.Name, err)
	}
	cl.LoadAPIUsers()
}

// createCluster creates a cluster the way POST /api/clusters/actions/add does, for a
// creator already authorised by clusterAddAuthorize: the cluster's own ACL (local
// admin, Cloud18 git user, the system service account), the orchestrator and plan of
// the form, and for an SSO creator the sponsor and the self-service rules. Shared by
// the add route and create-staging (#1988).
func (repman *ReplicationManager) createCluster(name string, cForm cluster.ClusterForm, username string, sso bool, selfService bool, remoteAddr string) (*cluster.Cluster, error) {
	if err := repman.AddCluster(name, ""); err != nil {
		return nil, err
	}
	// Create user and grant for new cluster
	cl := repman.getClusterByName(name)
	if cl == nil {
		return nil, fmt.Errorf("cluster %s not found after its creation", name)
	}
	repman.dropInheritedExternalUsers(cl)

	repman.AddLocalAdminUserACL(cl, false)

	if repman.Conf.Cloud18GitUser != "" {
		repman.AddCloud18GitUser(cl, false)
	}

	// Without it, the first dbjob secret-login re-created `system` with a
	// random password and without cluster-resource-sensor.
	cl.EnsureSystemServiceUser()
	cl.EnsureJobsPrincipal()

	cl.LoadAPIUsers()
	cl.SaveAcls()

	// Adjust cluster based on selected orchestrator; without a choice (the API, the marketplace,
	// a child cluster), the instance's default (#2657)
	cForm.Orchestrator = repman.newClusterOrchestrator(cForm.Orchestrator)
	if cForm.Orchestrator != "" && cForm.Orchestrator != cl.Conf.ConfiguredOrchestrator() {
		if err := cl.SetProvOrchestrator(cForm.Orchestrator); err != nil {
			cl.LogModulePrintf(cl.Conf.Verbose, config.ConstLogModOrchestrator, config.LvlErr, "%s: the cluster keeps %s", err, cl.Conf.ConfiguredOrchestrator())
		}
	}
	// on OpenSVC with the ZFS storage template, the split path layout (never on an existing cluster)
	if cl.SplitPathAtCreation() {
		cl.Save()
	}

	// Cluster will auto set service when plan is not empty
	if cForm.Plan != "" && !selfService {
		cl.SetServicePlan(cForm.Plan)
	}
	if sso {
		// An SSO creator sponsors their cluster (a local creator is covered by
		// the admin ACL copied above); self-service ones start on the default
		// unit plan and the partner is informed.
		if err := repman.attachSelfServiceSponsor(cl, username); err != nil {
			repman.Logrus.Warnf("self-service: cannot attach sponsor %s to %s: %v", username, cl.Name, err)
		}
		if selfService {
			repman.selfServiceBornDynamic(cl)
			repman.notifySelfServiceCluster(cl, username, remoteAddr)
		}
	}

	cl.Save()
	return cl, nil
}

// handlerMuxClusterDelete handles the deletion of a cluster.
// @Summary Delete a cluster
// @Description Deletes a cluster identified by its name.
// @Tags Cluster
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Success 200 {string} string "Cluster deleted successfully"
// @Failure 409 {string} string "The cluster is defined in /etc: remove its file first"
// @Failure 500 {string} string "Invalid cluster name" or "No Valid ACL"
// @Router /api/clusters/actions/delete/{clusterName} [delete]
func (repman *ReplicationManager) handlerMuxClusterDelete(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)

	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster == nil {
		http.Error(w, "Invalid cluster name", http.StatusInternalServerError)
		return
	}

	valid, _ := repman.IsValidClusterACL(r, mycluster)
	if !valid {
		http.Error(w, "No Valid ACL", http.StatusInternalServerError)
		return
	}

	// a cluster defined in /etc comes back at the next start: repman never writes /etc (T16),
	// so the delete is refused until the operator removes its definition there
	if path := repman.clusterDefinedInEtc(vars["clusterName"]); path != "" {
		http.Error(w, fmt.Sprintf("Cluster %s is defined in %s, which replication-manager never writes: remove the file first (or its [%s] section), then delete the cluster", vars["clusterName"], path, vars["clusterName"]), http.StatusConflict)
		return
	}

	repman.DeleteCluster(vars["clusterName"])
}

// handlerMuxClusterRename handles the HTTP request to rename a cluster.
// @Summary Rename a cluster
// @Description Renames a cluster identified by its name.
// @Tags Cluster
// @Accept json
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string true "Cluster Name"
// @Param newClusterName path string true "New Cluster Name"
// @Success 200 {string} string "Cluster renamed successfully"
// @Failure 500 {string} string "Invalid cluster name" or "Cluster name already exists" or "No Valid ACL"
// @Router /api/clusters/actions/rename/{clusterName}/{newClusterName} [post]
func (repman *ReplicationManager) handlerMuxClusterRename(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	vars := mux.Vars(r)

	mycluster := repman.getClusterByName(vars["clusterName"])
	if mycluster == nil {
		http.Error(w, "Invalid cluster name", http.StatusInternalServerError)
		return
	}

	if slices.Contains(repman.ImmutableClusterList, mycluster.Name) {
		http.Error(w, "Cluster is not dynamic", http.StatusInternalServerError)
		return
	}

	valid, _ := repman.IsValidClusterACL(r, mycluster)
	if !valid {
		http.Error(w, "No Valid ACL", http.StatusInternalServerError)
		return
	}

	// Check if new cluster name is already exist
	if newcluster := repman.getClusterByName(vars["newClusterName"]); newcluster != nil {
		http.Error(w, "Cluster name already exists", http.StatusInternalServerError)
		return
	}

	err := mycluster.RenameCluster(vars["newClusterName"])
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	w.WriteHeader(http.StatusOK)
	w.Write([]byte("Cluster renamed successfully"))
}

// handlerMuxPrometheus handles HTTP requests to fetch Prometheus metrics for all servers in all clusters.
// @Summary Fetch Prometheus metrics
// @Description Fetches Prometheus metrics for all servers in all clusters managed by the replication manager.
// @Tags Public
// @Produce plain
// @Success 200 {string} string "Prometheus metrics"
// @Failure 500 {string} string "Internal Server Error"
// @Router /api/prometheus [get]
func (repman *ReplicationManager) handlerMuxPrometheus(w http.ResponseWriter, r *http.Request) {

	w.Header().Set("Access-Control-Allow-Origin", "*")
	for _, cluster := range repman.Clusters {
		for _, server := range cluster.Servers {
			res := server.GetPrometheusMetrics()
			w.Write([]byte(res))
		}
		w.Write([]byte(cluster.GetPrometheusMetrics()))
	}
}

// handlerMuxStatus handles the HTTP request to check the status of the replication manager.
// @Summary Get Replication Manager Status
// @Description Returns the status of the replication manager indicating whether it is running or starting.
// @Tags Public
// @Produce json
// @Success 200 {object} map[string]string "{"alive": "running"} or {"alive": "starting"}"
// @Router /api/status [get]
func (repman *ReplicationManager) handlerMuxStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.WriteHeader(http.StatusOK)
	w.Header().Set("Content-Type", "application/json")
	if repman.isStarted {
		io.WriteString(w, `{"alive": "running"}`)
	} else {
		io.WriteString(w, `{"alive": "starting"}`)
	}
}

// handlerMuxTimeout handles HTTP requests and responds with a JSON indicating the service is running.
//
// @Summary Check if the replication manager is running
// @Description This endpoint is used to check if the replication manager is running. It will respond with a JSON object after a delay of 1200 seconds.
// @Tags Public
// @Produce application/json
// @Success 200 {object} map[string]string
// @Router /api/timeout [get]
func (repman *ReplicationManager) handlerMuxTimeout(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.WriteHeader(http.StatusOK)
	w.Header().Set("Content-Type", "application/json")
	time.Sleep(1200 * time.Second)
	io.WriteString(w, `{"alive": "running"}`)
}

// handlerMuxMonitorHeartbeat handles the HTTP request for monitoring the heartbeat of the replication manager.
// @Summary Monitor Heartbeat
// @Description Returns the heartbeat status of the replication manager.
// @Tags Public
// @Accept json
// @Produce json
// @Success 200 {object} Heartbeat
// @Failure 500 {object} map[string]string
// @Router /api/heartbeat [get]
func (repman *ReplicationManager) handlerMuxMonitorHeartbeat(w http.ResponseWriter, r *http.Request) {
	// Split-brain simulator: peer heartbeat severed — simulate a real network loss, not a
	// fast error. Hang past the caller's timeout (HeartbeatPeerSplitBrain
	// waits MonitoringTicker*4s) so the peer polling us experiences a genuine
	// network timeout, delay and all. Bounded so the goroutine can't hang
	// forever. Arm the cut on both peers for a bidirectional partition.
	if repman.IsHeartbeatFailureSimulated() {
		hang := time.Duration(repman.Conf.MonitoringTicker*6) * time.Second
		if hang > 60*time.Second {
			hang = 60 * time.Second
		}
		select {
		case <-time.After(hang):
		case <-r.Context().Done():
		}
		return
	}
	send := repman.heartbeatAnswer(r)
	w.Header().Set("Content-Type", "application/json; charset=UTF-8")
	if err := json.NewEncoder(w).Encode(send); err != nil {
		panic(err)
	}
}

// staticCliPath is the public URL the database init containers, the K8s init and the app jobs
// download replication-manager-cli from.
const staticCliPath = "/static/configurator/bin/replication-manager-cli"

// handlerStaticCli serves replication-manager-cli from disk when /static comes from the embedded
// dashboard. A release image builds the server before the CLI is copied into share/dashboard, so
// its embed has no CLI: the embedded file server answered 404 and every init that logs in with
// the jobs key failed. A source build (make cli pro) embeds a copy: when no binary is found on
// disk, the request falls back to the embedded handler. Any other path under
// /static/configurator/bin/ is 404, like a missing file.
func (repman *ReplicationManager) handlerStaticCli(embedded http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != staticCliPath {
			http.NotFound(w, r)
			return
		}
		path := repman.Conf.GetReplicationManagerCliPath()
		fi, err := os.Stat(path)
		if err != nil || !fi.Mode().IsRegular() {
			log.Printf("static: replication-manager-cli not found on disk (looked for %q: replication-manager-cli-path, beside the executable, PATH): %s served from the embedded dashboard, 404 if it has none", path, staticCliPath)
			embedded.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		http.ServeFile(w, r, path)
	})
}

func (repman *ReplicationManager) handlerStatic(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {

		w.Header().Set("Cache-Control", fmt.Sprintf("max-age=%d", repman.Conf.CacheStaticMaxAge))
		w.Header().Set("Etag", repman.Fullversion)

		h.ServeHTTP(w, r)
	})
}

// handlerMuxGrafana handles HTTP requests to list Grafana files.
// @Summary List Grafana files
// @Description Returns a list of Grafana files from the specified directory.
// @Tags Public
// @Produce json
// @Success 200 {array} string "List of Grafana files"
// @Failure 500 {string} string "Internal Server Error"
// @Router /api/configs/grafana [get]
func (repman *ReplicationManager) handlerMuxGrafana(w http.ResponseWriter, r *http.Request) {
	var entries []fs.DirEntry
	var list = make([]string, 0)
	var err error
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Content-Type", "application/json; charset=UTF-8")
	if repman.Conf.Test {
		entries, err = os.ReadDir(conf.ShareDir + "/grafana")
	} else {
		entries, err = share.EmbededDbModuleFS.ReadDir("grafana")
	}
	if err != nil {
		http.Error(w, "Encoding reading directory", http.StatusInternalServerError)
		return
	}
	for _, b := range entries {
		if !b.IsDir() {
			list = append(list, b.Name())
		}
	}

	err = json.NewEncoder(w).Encode(list)
	if err != nil {
		http.Error(w, "Encoding error", http.StatusInternalServerError)
		return
	}
}

func (repman *ReplicationManager) RecoveryMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if err := recover(); err != nil {
				// Capture error and stack trace
				repman.Logrus.WithFields(logrus.Fields{
					"error":      err,
					"stacktrace": string(debug.Stack()),
					"url":        r.URL.String(),
				}).Print("Recovered from panic")

				http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			}
		}()
		next.ServeHTTP(w, r)
	})
}

// isAllowedPeer checks if a given peer URL is in the allowed list
func (repman *ReplicationManager) IsAllowedPeer(peerURL string) bool {
	return repman.PeerManager.HasPeerURL(peerURL)
}

// isAllowedPeer checks if a given peer URL is in the allowed list
func (repman *ReplicationManager) IsAllowedPeerRoute(route string) bool {
	prefixes := []string{"api"}
	for _, prefix := range prefixes {
		if strings.HasPrefix(route, prefix) {
			return true
		}
	}
	return false
}

// DynamicPeerHandler forwards requests to the specified peer URL
func (repman *ReplicationManager) DynamicPeerHandler(w http.ResponseWriter, r *http.Request) {
	// Extract the Base64-encoded peer URL and the route from the path
	vars := mux.Vars(r)
	encodedPeer := vars["encodedpeer"]
	route := vars["route"]

	// logRequest(r)

	// Decode the Base64-encoded peer URL
	peer, err := base64.StdEncoding.DecodeString(encodedPeer)
	if err != nil {
		http.Error(w, "Invalid peer URL encoding", http.StatusBadRequest)
		log.Printf("Error decoding peer URL: %v", err)
		return
	}

	// Convert the decoded URL to string
	peerURL := string(peer)

	// Validate the peer URL
	if !repman.IsAllowedPeer(peerURL) {
		http.Error(w, "Peer URL not allowed", http.StatusForbidden)
		log.Printf("Blocked forwarding to disallowed peer: %s", peerURL)
		return
	}

	// Parse the peer URL
	parsedPeerURL, err := url.Parse(peerURL)
	if err != nil {
		http.Error(w, "Invalid peer URL", http.StatusBadRequest)
		log.Printf("Error parsing peer URL: %v", err)
		return
	}

	// Attach the specific route from the URL to the peer URL
	parsedPeerURL.Path = parsedPeerURL.Path + "/" + route

	var user userCredentials
	var status int
	var body []byte
	if route == "api/login" {
		//decode request into UserCredentials struct
		err = json.NewDecoder(r.Body).Decode(&user)
		if err != nil {
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprintf(w, "Error in request")
			return
		}

		uinfomap, err := repman.GetJWTClaims(r)
		if err != nil {
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprintf(w, "Error parsing JWT: %s", err.Error())
			return
		}

		if _, ok := uinfomap["profile"]; ok {
			// SSO session: its Cloud18 realm token (#2182), the password only for a peer on an
			// older release.
			id := peerIdentity{user: user.Username, bearer: repman.cloud18TokenFor(uinfomap["Cloud18Token"], uinfomap["Cloud18Login"])}
			if uinfomap["Password"] != "" {
				id.password = repman.Conf.GetDecryptedPassword("peer-login", uinfomap["Password"])
			}
			status, body = repman.peerLoginAsIdentity(parsedPeerURL, id)
			w.WriteHeader(status)
			w.Write(body)
			return
		} else if repman.isAdminUser(uinfomap["User"]) && repman.Conf.Cloud18GitUser != "" {
			// Local admin on a registered instance: peers don't know our local 'admin'
			// identity, so authenticate AS the registered user (Cloud18GitUser): with its
			// realm token (#2327), which a peer verifies by itself, the password only for a
			// peer that refuses the token (an older release). (Fixes: admin Enter refused with
			// "not logged in via Gitlab".)
			id := peerIdentity{user: repman.Conf.Cloud18GitUser, instance: true}
			var sendPassword bool
			id.bearer, sendPassword = repman.instancePeerLogin()
			if sendPassword {
				id.password = repman.instancePeerPassword()
			}
			if id.bearer == "" && id.password == "" {
				w.WriteHeader(http.StatusUnauthorized)
				fmt.Fprintf(w, "No credential of this instance for another instance: Cloud18 refused its account, or it has no Cloud18 password (cloud18-gitlab-password)")
				return
			}
			status, body = repman.peerLoginAsIdentity(parsedPeerURL, id)
		} else {
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprintf(w, "Current user is not logged in via Gitlab!")
			return
		}
	} else {
		// Forward the request to the peer URL
		status, body = repman.PeerRequestForwarder(parsedPeerURL, r)
	}

	w.WriteHeader(status)
	w.Write(body)
}

/*
// logRequest logs details of the incoming HTTP request
func logRequest(r *http.Request) {
	log.Printf("Incoming Request -> Method: %s, URL: %s", r.Method, r.URL.String())
	log.Printf("Incoming Headers: %v", r.Header)
	if r.Body != nil {
		body, _ := io.ReadAll(r.Body)
		log.Printf("Incoming Body: %s", string(body))
		r.Body = io.NopCloser(bytes.NewReader(body)) // Reset the body for further use
	}
}

// logForwardedRequest logs details of the request sent to GoApp 2
func logForwardedRequest(req *http.Request) {
	log.Printf("Forwarding Request -> Method: %s, URL: %s", req.Method, req.URL.String())
	log.Printf("Forwarding Headers: %v", req.Header)
	if req.Body != nil {
		body, _ := io.ReadAll(req.Body)
		log.Printf("Forwarding Body: %s", string(body))
		req.Body = io.NopCloser(bytes.NewReader(body)) // Reset the body for sending
	}
}

// logResponse logs details of the HTTP response received from GoApp 2
func logResponse(resp *http.Response) {
	log.Printf("Response Status: %s", resp.Status)
	log.Printf("Response Headers: %v", resp.Header)
	if resp.Body != nil {
		body, _ := io.ReadAll(resp.Body)
		log.Printf("Response Body: %s", string(body))
		resp.Body = io.NopCloser(bytes.NewReader(body)) // Reset the body for further use
	}
}*/

// handlerTerminal handles the WebSocket connection for a terminal session.
// @Summary Terminal
// @Description	Establishes a WebSocket connection for a terminal session.
// @Tags Terminal
// @Accept json
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string false "Cluster Name"
// @Param serverName path string false "Server Name"
// @Param rid query string false "OpenSVC bash terminal container RID (server allowed: container#db, container#jobs; app allowed: container#app)"
// @Success 200 {string} string "Connected successfully"
// @Failure 400 {string} string "No user provided"
// @Failure 500 {string} string "No valid terminal target" or "No valid cluster"
// @Router /api/terminal/connect [get]
// @Router /api/terminal/connect/clusters/{clusterName}/servers/{serverName} [get]
// @Router /api/terminal/connect/clusters/{clusterName}/proxies/{serverName} [get]
// @Router /api/terminal/connect/clusters/{clusterName}/apps/{appName} [get]
// @Router /api/terminal/connect/clusters/{clusterName}/servers/{serverName}/{command} [get]
// @Router /api/terminal/connect/clusters/{clusterName}/proxies/{serverName}/{command} [get]
// @Router /api/terminal/connect/clusters/{clusterName}/apps/{appName}/{command} [get]
func (repman *ReplicationManager) handlerTerminal(w http.ResponseWriter, r *http.Request) {
	defer repman.LogPanicToFile()

	var err error
	var mycluster *cluster.Cluster
	var node *cluster.ServerMonitor
	var proxy cluster.DatabaseProxy
	var appTarget *cluster.App

	vars := mux.Vars(r)
	path := r.URL.Path

	if !repman.Conf.TerminalSessionEnabled {
		http.Error(w, "Terminal session is disabled", http.StatusForbidden)
		return
	}

	upgrader := websocket.Upgrader{
		CheckOrigin: func(r *http.Request) bool {
			return true
		},
	}

	// Upgrade the HTTP connection to a WebSocket.
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Error upgrading connection: %v", err)
		http.Error(w, "Failed to upgrade connection", http.StatusInternalServerError)
		return
	}
	defer conn.Close()

	session := repman.SessionManager.CreateSession(conn)

	// Upgrade successful, create a new session
	repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Socket upgraded successfully for url %s", r.URL.String())
	session.SafeWriteMessage(websocket.TextMessage, []byte("Connected. Waiting for token...\n"))

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Handle the message
	token := session.HandleWebToken(ctx)
	if ctx.Err() == context.DeadlineExceeded {
		session.SafeWriteMessage(websocket.TextMessage, []byte("Timeout waiting for token\n"))
		return
	}

	if token == "" {
		session.SafeWriteMessage(websocket.TextMessage, []byte("No valid token received\n"))
		return
	}

	session.SafeWriteMessage(websocket.TextMessage, []byte("Token received. Validating...\n"))

	// Validate the token
	uinfomap, err := repman.ParseWebSocketJWT(token)
	if err != nil {
		session.SafeWriteMessage(websocket.TextMessage, []byte("Invalid token\n"))
		return
	}

	// uinfo, err := json.Marshal(uinfomap)
	// if err != nil {
	// 	session.SafeWriteMessage(websocket.TextMessage, []byte("Error encoding JSON"))
	// 	return
	// }

	// Send uinfomap to the client
	// session.SafeWriteMessage(websocket.TextMessage, bytes.Join([][]byte{[]byte("User info:"), uinfo}, []byte(" ")))

	// Only the logins terminal-session-auth names open a shell (#2262): a local account by default.
	if err := repman.Conf.TerminalAuthAllows(uinfomap["AuthType"], uinfomap["Cloud18Login"] != "" || uinfomap["Cloud18Token"] != ""); err != nil {
		repman.logSecurityEvent("terminal_denied", uinfomap["User"], r.RemoteAddr, "Terminal refused: "+err.Error())
		session.SafeWriteMessage(websocket.TextMessage, []byte("Terminal refused: "+err.Error()+"\n"))
		return
	}

	plainuser := uinfomap["User"]
	username := plainuser
	md5h := md5.New()
	md5h.Write([]byte(username))
	username = string(md5h.Sum(nil))

	sessionID := "global"

	if vars["clusterName"] == "" {
		// the shell on the repman host: the local admin account only
		if !repman.isInstanceAdminSession(uinfomap) {
			session.SafeWriteMessage(websocket.TextMessage, []byte("No valid ACL\n"))
			return
		}

		repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Terminal session started for user %s", plainuser)
	} else {
		mycluster = repman.getClusterByName(vars["clusterName"])
		if mycluster == nil {
			session.SafeWriteMessage(websocket.TextMessage, []byte("No valid cluster\n"))
			return
		}

		method := "password"
		if _, ok := uinfomap["profile"]; ok {
			method = "oidc"
		}

		if !mycluster.IsValidACL(uinfomap["User"], uinfomap["Password"], path, method) {
			session.SafeWriteMessage(websocket.TextMessage, []byte("No valid ACL\n"))
			return
		}

		targetName := vars["serverName"]
		if targetName == "" {
			targetName = vars["appName"]
		}

		node = mycluster.GetServerFromName(targetName)
		proxy = mycluster.GetProxyFromName(targetName)
		if node != nil {
			sessionID = mycluster.Name + "-" + node.Name
		} else if proxy != nil {
			sessionID = mycluster.Name + "-" + proxy.GetName()
		} else {
			appTarget = mycluster.GetAppFromName(targetName)
			if appTarget != nil {
				sessionID = mycluster.Name + "-" + appTarget.GetName()
			}
		}
		if node == nil && proxy == nil && appTarget == nil {
			session.SafeWriteMessage(websocket.TextMessage, []byte("No valid terminal target\n"))
			return
		}
		repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Terminal session started for user %s on cluster %s", plainuser, mycluster.Name)

	}

	finalID := username + "-" + sessionID

	session.Owner = uinfomap["User"]
	session.ID = finalID
	session.AllowResume = repman.Conf.TerminalSessionResume
	session.TerminalMgr = repman.GetTerminalManager()

	if sessionID == "global" {
		session.WorkingDir = repman.OsUser.HomeDir
		// Create a new session or resume the existing session by ID
		err = repman.SessionManager.RunSession(session)
		if err != nil {
			repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Error creating or resuming session: %v", err)
			session.SafeWriteMessage(websocket.TextMessage, []byte("Failed to create or resume session\n"))
			return
		}
	} else {
		cmdstring, ok := vars["command"]
		if ok {
			session.CmdType, err = tty.GetTerminalCommandType(cmdstring)
			if err != nil {
				session.SafeWriteMessage(websocket.TextMessage, []byte("Invalid command\n"))
				return
			}

			if cmdstring == "" {
				cmdstring = "SSH"
			}
		}

		if node != nil {
			err = repman.SetSessionValuesFromNode(session, node)
		} else if proxy != nil {
			err = repman.SetSessionValuesFromProxy(session, proxy)
		} else if appTarget != nil {
			err = repman.SetSessionValuesFromApp(session, appTarget)
		}
		if err != nil {
			repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Error setting session values from terminal target: %v", err)
			session.SafeWriteMessage(websocket.TextMessage, []byte("Failed to set session values from terminal target\n"))
			return
		}

		targetKind := terminalTargetProxy
		if node != nil {
			targetKind = terminalTargetServer
		} else if appTarget != nil {
			targetKind = terminalTargetApp
		}

		selectedRID, shouldSetRID, err := resolveTerminalContainerRIDForSession(targetKind, session.CmdType, session.Orchestrator, r.URL.Query().Get("rid"))
		if err != nil {
			repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGeneral, config.LvlWarn, "Terminal session rid validation failed: %v", err)
			session.SafeWriteMessage(websocket.TextMessage, []byte("Invalid rid parameter: "+err.Error()+"\n"))
			return
		}
		if shouldSetRID {
			session.ServiceContainerName = selectedRID
		}

		if session.CmdType == tty.TerminalBash {
			if session.Orchestrator == config.ConstOrchestratorOpenSVC {
				url, node, ver := mycluster.GetGottyServer(session.ServiceName, session.ServiceContainerName, session.ServiceAgentName)
				if ver == "v2" {
					session.ServiceTtyUrl = strings.Replace(url, node, node+".signal18.io", 1)
					// repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Terminal session OpenSVC Service Gotty Url  %s on cluster %s", session.ServiceTtyUrl, mycluster.Name)
					session.Arguments = append(session.Arguments, "--v2")
					session.Arguments = append(session.Arguments, "--skip-tls-verify")
					session.Arguments = append(session.Arguments, session.ServiceTtyUrl)

					session.CmdType = tty.TerminalGottyClient
					session.Command = mycluster.GetGottyClientPath()
				} else {
					session.ServiceTtyUrl = url
					// repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Terminal session OpenSVC Service TTY Share Url  %s on cluster %s", session.ServiceTtyUrl, mycluster.Name)
					session.Arguments = append(session.Arguments, session.ServiceTtyUrl)
					session.CmdType = tty.TerminalTtyShare
					session.Command = mycluster.GetTtyShareClientPath()
				}
				err = repman.SessionManager.RunSession(session)
			} else {
				err = repman.SessionManager.RunSSHSession(session)
			}
		} else if session.CmdType == tty.TerminalMySQL {
			session.Command = mycluster.GetMysqlclientPath()
			session.Arguments = append(session.Arguments, "-p")
			err = repman.SessionManager.RunSession(session)
		} else if session.CmdType == tty.TerminalMyTop {
			session.Command = mycluster.GetMytopPath()
			session.Arguments = append(session.Arguments, "--prompt")
			err = repman.SessionManager.RunSession(session)
		} else {
			session.SafeWriteMessage(websocket.TextMessage, []byte("Invalid command\n"))
			return
		}

		if err != nil {
			repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "Error creating or resuming SSH session: %v", err)
			session.SafeWriteMessage(websocket.TextMessage, []byte("Failed to create or resume '"+cmdstring+"' session\n"))
			return
		}
	}
}

// handlerGetTerminalSessionList handles the HTTP request to retrieve a list of terminal sessions.
// @Summary Get Terminal Session List
// @Description Returns a list of terminal sessions for a user.
// @Tags Terminal
// @Accept json
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string false "Cluster Name"
// @Success 200 {array} string "List of terminal sessions"
// @Failure 403 {string} string "Terminal session is disabled"
// @Failure 500 {string} string "Error getting JWT claims" or "Error encoding JSON"
// @Router /api/terminal/list [get]
// @Router /api/terminal/list/clusters/{clusterName} [get]
func (repman *ReplicationManager) handlerGetTerminalSessionList(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)

	claims, err := repman.GetJWTClaims(r)
	if err != nil {
		http.Error(w, "Error getting JWT claims", http.StatusInternalServerError)
		return
	}

	if !repman.Conf.TerminalSessionEnabled {
		http.Error(w, "Terminal session is disabled", http.StatusForbidden)
		return
	}

	username := claims["User"]
	md5h := md5.New()
	md5h.Write([]byte(username))
	username = string(md5h.Sum(nil))

	sessionID := "global"

	if vars["clusterName"] != "" {
		sessionID = vars["clusterName"]
	}

	finalID := username + "-" + sessionID

	sessions := repman.SessionManager.GetSessions(finalID)

	// Return the list of sessions as JSON
	jsonSessions, err := json.Marshal(sessions)
	if err != nil {
		http.Error(w, "Error encoding JSON", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.Write(jsonSessions)
}

// handlerMuxSendEmail handles the HTTP request to send an email.
// @Summary Send Email
// @Description Sends an email to the specified recipient.
// @Tags AlertMailer
// @Accept json
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Param clusterName path string false "Cluster Name"
// @Param email body mailer.Email true "Email details"
// @Success 200 {string} string "Email sent successfully"
// @Failure 400 {string} string "Error in request"
// @Failure 500 {string} string "Error sending email"
// @Router /api/email/send [post]
// @Router /api/clusters/{clusterName}/actions/send-email [post]
func (repman *ReplicationManager) handlerMuxSendEmail(w http.ResponseWriter, r *http.Request) {
	var email mailer.Email
	vars := mux.Vars(r)

	uinfomap, err := repman.GetJWTClaims(r)
	if err != nil {
		http.Error(w, "Error getting JWT claims", http.StatusInternalServerError)
		return
	}

	// Decode the request body into the Email struct
	err = json.NewDecoder(r.Body).Decode(&email)
	if err != nil {
		http.Error(w, "Error in request", http.StatusBadRequest)
		return
	}

	clusterName := vars["clusterName"]
	if clusterName != "" {
		mycluster := repman.getClusterByName(clusterName)
		if mycluster == nil {
			http.Error(w, "Invalid cluster name", http.StatusInternalServerError)
			return
		}

		if !mycluster.IsValidACL(uinfomap["User"], uinfomap["Password"], r.URL.Path, "oidc") {
			http.Error(w, "No valid ACL", http.StatusInternalServerError)
			return
		}

		// Send the email in the cluster scope
		err = mycluster.SendMail(email)
		if err != nil {
			http.Error(w, "Error sending email: "+err.Error(), http.StatusInternalServerError)
			return
		}

	} else {
		if uinfomap["User"] != "admin" && uinfomap["User"] != repman.Conf.Cloud18GitUser {
			http.Error(w, "No valid ACL", http.StatusInternalServerError)
			return
		}

		// Send the email in global scope
		err = repman.SendMail(email)
		if err != nil {
			http.Error(w, "Error sending email: "+err.Error(), http.StatusInternalServerError)
			return
		}
	}

	w.WriteHeader(http.StatusOK)
	w.Write([]byte("Email sent successfully"))
}

// handlerMuxHealth handles the HTTP request to retrieve the status of all privileged clusters.
// @Summary Get Cluster Health
// @Description Returns the health status of all privileged clusters.
// @Tags Cluster
// @Accept json
// @Produce json
// @Param Authorization header string true "Insert your access token" default(Bearer <Add access token here>)
// @Success 200 {object} map[string]peer.PeerHealth "List of cluster health statuses"
// @Failure 500 {string} string "Error getting JWT claims"
// @Router /api/health [get]
func (repman *ReplicationManager) handlerMuxHealth(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")

	healths := make(map[string]peer.PeerHealth)
	for _, mycluster := range repman.Clusters {
		healths[mycluster.Name] = mycluster.GetPeerHealth()
	}

	w.WriteHeader(http.StatusOK)
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(healths)
}

// instanceMeetUser opens the support chat with the instance's own GitLab account
// (cloud18-gitlab-user): the chat of a local login. Empty when the chat cannot be opened
// (logged under the support module).
func (repman *ReplicationManager) instanceMeetUser() string {
	if repman.Conf.Cloud18GitUser == "" {
		return "" // not registered: no instance account to open the chat with
	}
	meetPassword := repman.Conf.GetDecryptedPassword("cloud18-gitlab-password", repman.Conf.Cloud18GitPassword)
	if repman.Conf.Cloud18PasswordRealmOnly() {
		meetPassword = "" // the kept Cloud18 password goes to the realm only, never to GitLab's sign-in
	}
	if repman.meetAuthRequired.heldRecently(repman.Conf.Cloud18GitUser) {
		return "" // GitLab holds this account (GWARN028): not asked again at each API login
	}
	logs := repman.Conf.IsEligibleForPrinting(config.ConstLogModSupport, "ERROR")
	var meetUserID string
	var err error
	if repman.Conf.Cloud18PasswordRealmOnly() {
		// registered through Cloud18: GitLab's password form never gets the kept password (and a
		// GitLab user the back office created has none anyone knows), so GitLab's sign-in page came
		// back (GWARN028, fresh-install test 2026-12-13). The meet login goes through the realm's
		// sign-in instead, as a person's Cloud18 login does (ssoMeetUser).
		// the chat already open: skip the realm and GitLab sign-in walk (createMeetUserClient checks
		// the same, but only after the walk)
		if meethelper.IsMeetUserExist(repman.Conf.Cloud18GitUser) && meethelper.IsMeetClientExist(meethelper.GetUserID(repman.Conf.Cloud18GitUser)) {
			return meethelper.GetUserID(repman.Conf.Cloud18GitUser)
		}
		user, realmPassword, ok := repman.Conf.Cloud18RegisteredAccount()
		if !ok {
			return "" // no kept account: no chat until the instance is registered again
		}
		web, werr := repman.Conf.Cloud18GitLabWeb(user, realmPassword)
		if werr != nil {
			err = fmt.Errorf("Cloud18 sign-in to GitLab for meet: %w", werr)
		} else {
			meetUserID, err = meethelper.CreateMeetUserClientWeb(user, web, logs)
		}
	} else {
		meetUserID, err = meethelper.CreateMeetUserClient(repman.Conf.Cloud18GitUser, meetPassword, logs)
	}
	if repman.meetAuthRequired.track(repman.Conf.Cloud18GitUser, err) && repman.Conf.LogSupport {
		repman.LogModulePrintf(repman.Conf.Verbose, config.ConstLogModSupport, config.LvlErr, "Error retrieving meet token: %v", err)
	}
	return meetUserID
}
