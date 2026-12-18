// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2021 SIGNAL18 CLOUD SAS
// Author: Guillaume Lefranc <guillaume@signal18.io>
// License: GNU General Public License, version 3.

package repmanmcp

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"time"

	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/signal18/replication-manager/cluster"
	"github.com/signal18/replication-manager/config"
	"github.com/signal18/replication-manager/peer"
	log "github.com/sirupsen/logrus"
)

// RepmanProvider is the interface that the MCP server uses to access replication-manager.
// It is implemented by *server.ReplicationManager. Defined here to avoid import cycles.
type RepmanProvider interface {
	GetClusters() map[string]*cluster.Cluster
	GetClusterByName(name string) *cluster.Cluster
	GetVersion() string
	GetFullVersion() string
	GetStatus() string
	GetConf() *config.Config
	// SetClusterSetting sets a named configuration key to a value for a cluster.
	SetClusterSetting(cl *cluster.Cluster, key, value string) error
	// SwitchClusterSetting toggles a boolean configuration key for a cluster.
	SwitchClusterSetting(cl *cluster.Cluster, key string) error
	// SetClusterSettingAs and SwitchClusterSettingAs are the two for a caller: an S3 CDC link
	// on the Cloud18 storage records the Cloud18 account it runs as and who started it (#2473): a Cloud18 user as itself, an instance admin as the registered account (its credential kept by repman)
	SetClusterSettingAs(p *Principal, cl *cluster.Cluster, key, value string) error
	SwitchClusterSettingAs(p *Principal, cl *cluster.Cluster, key string) error
	// CDCLinkActionAs sends start, stop or reset-stream to the replication-manager on the other
	// side of a CDC link, as the caller's own Cloud18 identity (its ACL decides).
	CDCLinkActionAs(p *Principal, cl *cluster.Cluster, linkID, action string) (any, error)
	// AuthenticateMCP resolves the bearer of an MCP HTTP request (interactive
	// login JWT or user-issued API token) into a Principal, or an error (#1838).
	AuthenticateMCP(r *http.Request) (*Principal, error)
	// AuthorizeMCP runs the cluster ACL for the principal on the REST URL a
	// tool mirrors, exactly as the REST API would; denials are logged there.
	AuthorizeMCP(p *Principal, clusterName string, url string) bool
	// LogSecurityEvent writes to the security log (same sink as the REST API).
	LogSecurityEvent(event, user, remoteAddr, msg string)
	// AuthorizeMCPGlobal: repman-global tools (no cluster) need a grant held on at
	// least one cluster, token narrowing and "*" scope applied; "" = any principal.
	AuthorizeMCPGlobal(p *Principal, grant string) bool
	// ListAppTemplates: the app templates this instance can deploy (repository cache +
	// the cluster's local files), names as template paths ("phpmyadmin/phpmyadmin").
	ListAppTemplates(cl *cluster.Cluster) []string
	// Cloud18 (registration, subscription, marketplace), see server_cloud18_mcp.go.
	Cloud18Status() map[string]any
	Cloud18RegisterStatus() map[string]any
	Cloud18Register(email, uri string) (map[string]any, error)
	Cloud18RegisterConfirm(email, uri string) (map[string]any, error)
	Cloud18Unregister() (map[string]any, error)
	Cloud18SubscriptionPlans() (json.RawMessage, error)
	Cloud18Subscription() (json.RawMessage, error)
	Cloud18ChangeSubscription(plan string) (map[string]any, error)
	Cloud18ClustersForSale() ([]*peer.PeerCluster, error)
	Cloud18Infrastructures() ([]Cloud18Infrastructure, error)
	// MarketplaceCatalogue: the partners' S3 storages and archive offers the back-office
	// pushes to every instance (server_git.go LoadMarketplaceCatalogue).
	MarketplaceCatalogue() config.MarketplaceCatalogue
	// Acting on an infrastructure AS THE PRINCIPAL: a Cloud18 (SSO) user is themselves on
	// every public instance and sponsors what they create there; a local admin acts as the
	// instance's registered identity; a local user or an API token is refused with the way
	// in. An empty infrastructure means this instance, reached as the caller. See
	// server_cloud18_infra.go.
	Cloud18InfrastructuresAccess(p *Principal) ([]Cloud18InfrastructureAccess, error)
	Cloud18CreateCluster(p *Principal, spec Cloud18ClusterSpec, confirm bool) (map[string]any, error)
	Cloud18ClusterQuote(p *Principal, spec Cloud18ClusterSpec) ([]map[string]any, error)
	Cloud18ClusterOptions(p *Principal, dimension, flavor, infra string) (map[string]any, error)
	Cloud18GetCluster(p *Principal, infra, clusterName string) (map[string]any, error)
	// Billing (resource manager month statement): local cluster, and a cluster on an infrastructure.
	ClusterPrice(clusterName string) (map[string]any, error)
	Cloud18GetClusterPrice(p *Principal, infra, clusterName string) (map[string]any, error)
	Cloud18CreateClusterToken(p *Principal, infra, clusterName, label, grants string, expireDays int) (map[string]any, error)
	// CreateChildClusterAs calls POST /api/clusters/{parent}/actions/create-{kind} (kind
	// staging or child) as the principal (loopback with its own credential, #1988,
	// #1997): the route's checks, cluster creation rights included, apply exactly as over
	// REST. Returns the HTTP status and the answer.
	CreateChildClusterAs(p *Principal, parent string, kind string, spec ChildClusterSpec) (int, string, error)
}

// ChildClusterSpec is a create-staging (#1988) or create-child (#1997) request, the body
// of POST /api/clusters/{parent}/actions/create-staging and create-child.
type ChildClusterSpec struct {
	Name    string `json:"name"`    // default <parent>-staging or <parent>-child
	DBImage string `json:"dbImage"` // default the parent's prov-db-image
	DBCount int    `json:"dbCount"` // default 3 (staging), 2 (child), 1 with topology columnstore
	// Topology: the child's topology-target, set before its bootstrap (#2012); "" the
	// default. columnstore: a ColumnStore child of an OLTP parent, its tables converted at
	// the seed (#2010), image signal18/mariadb-columnstore and 1 database (the UM) by default
	Topology string `json:"topology,omitempty"`
	// Destination: an analytic child (CDC_CORE.md), the destination plugin (replplugin-<name>)
	// that makes the copies of Tables (schema.table or schema.*, comma separated) at the seed
	// and feeds them; its manifest gives the default image and the tags
	Destination string `json:"destination,omitempty"`
	Tables      string `json:"tables,omitempty"`
	// S3Provider: child only, an S3 provider of the PARENT's library (list-cluster-s3-providers)
	// copied into the child's library, keys included (encrypted as every provider), and set as the
	// child's prov-db-s3-provider with the s3 db tag: the backend of its MariaDB S3 engine. A
	// destination whose plugin needs the s3 tag (the S3 CDC destination) requires it
	S3Provider string `json:"s3Provider,omitempty"`
	// Mode: an analytic child's mode, "table" (or empty): the Tables copied as they are; "index":
	// the named Indexes, each a denormalizing query and its destination (the keys of
	// replication-plugin-index: name, sql, slaveSchema, slaveTable, targetEngine, destination)
	Mode    string                          `json:"mode,omitempty"`
	Indexes []config.ReplicationPluginIndex `json:"indexes,omitempty"`
	// DBU: the DBU of each database of the new cluster; 0 the parent's (prov-db-dbu). An
	// analytic (DWH) child has at least AnalyticChildMinDBU, a ColumnStore child its minimum
	DBU     int  `json:"dbu,omitempty"`
	Confirm bool `json:"confirm"` // false: the plan only
}

// Cloud18ClusterSpec is a self-service cluster request on an infrastructure.
type Cloud18ClusterSpec struct {
	Infrastructure string   `json:"infrastructure"` // api-public-url from list-cloud18-infrastructures
	ClusterName    string   `json:"clusterName"`
	DBImage        string   `json:"dbImage"`    // default mariadb:lts
	DBCount        int      `json:"dbCount"`    // default 2
	Proxy          string   `json:"proxy"`      // haproxy (default), proxysql, none
	ProxyCount     int      `json:"proxyCount"` // number of proxies, default 1 (0 with proxy none), max 3
	Apps           []string `json:"apps"`       // app template names, e.g. phpmyadmin
	DBU            int      `json:"dbu"`        // DBU per database node; 0 = the infrastructure's default (prov-db-dbu)
	APU            int      `json:"apu"`        // APU of the cluster (proxy + apps); 0 = the infrastructure's default
	Topology       string   `json:"topology"`   // PostgreSQL: master-slave-pg-stream (default) or master-slave-pg-logical; one node = active-passive
	// OvercommitPct: the quote's over-commit cap, in % of the plan the database may borrow
	// (prov-db-overcommit-pct); nil = the infrastructure's default, 0 = no borrowing
	OvercommitPct *int `json:"overcommitPct,omitempty"`
}

// Cloud18Infrastructure is one provider infrastructure of the marketplace: a
// distinct api-public-url among the clusters for sale (defined here so the
// server package can return it without importing this package's types twice).
type Cloud18Infrastructure struct {
	ApiPublicUrl  string   `json:"apiPublicUrl"`
	Clusters      int      `json:"clustersForSale"`
	ClusterNames  []string `json:"clusterNames"`
	Orchestrators []string `json:"orchestrators"`
	ServicePlans  []string `json:"servicePlans"`
}

// Cloud18InfrastructureAccess is one marketplace infrastructure as the caller may reach
// it: the MCP server entry carrying the caller's SESSION there (the login the dashboard
// would get, nothing written on the infrastructure), and the caller's self-service status.
type Cloud18InfrastructureAccess struct {
	ApiPublicUrl    string         `json:"apiPublicUrl"`
	Identity        string         `json:"identity,omitempty"`
	MCPServerConfig map[string]any `json:"mcpServerConfig,omitempty"`
	SelfService     map[string]any `json:"selfService,omitempty"`
	// DefaultRequest is the cluster a request with every parameter empty gets on this
	// infrastructure, fully resolved (image, nodes, DBU per node, proxies, apps, APU, BKU).
	DefaultRequest map[string]any `json:"defaultRequest,omitempty"`
	Error          string         `json:"error,omitempty"`
}

// MCPServer encapsulates the MCP server and its configuration.
type MCPServer struct {
	repman     RepmanProvider
	conf       *config.Config
	mcp        *mcpserver.MCPServer
	sseServer  *mcpserver.SSEServer
	httpServer *http.Server
	cancelFunc context.CancelFunc
	logger     *log.Logger
	// apiHandler serves the SSE transport mounted on the API servers themselves
	// (transport "api", the default): /api/mcp/sse and /api/mcp/message on the
	// HTTP and HTTPS listeners, so TLS, the public URL and the bearer handling
	// are the API's own. Built once, on first use.
	apiHandler http.Handler
	// tools are the tools as registered, each with its own handler before the ACL wrapper: what
	// CallToolAs runs in process (Vigie), with the same ACL. Written at registration only.
	tools map[string]registeredTool
}

// APIBasePath is where the MCP endpoints live on the API servers.
const APIBasePath = "/api/mcp"

// Handler returns the http.Handler to mount on the API routers under
// APIBasePath. The message endpoint advertised in the SSE handshake is relative
// (/api/mcp/message?sessionId=…), so it is valid whatever host, port or scheme
// the client used.
func (s *MCPServer) Handler() http.Handler {
	if s.apiHandler != nil {
		return s.apiHandler
	}
	sse := mcpserver.NewSSEServer(s.mcp, s.sseOptions(
		mcpserver.WithStaticBasePath(APIBasePath),
		mcpserver.WithUseFullURLForMessageEndpoint(false),
	)...)
	s.apiHandler = s.buildHTTPHandler(sse)
	return s.apiHandler
}

// sseOptions are the options every SSE server of the MCP takes, after the transport's own:
// the caller's principal in the tool context, and a ping on the stream every
// mcp-keep-alive-interval seconds (0 = none). A tool sends nothing on the stream while it
// runs, and a reverse proxy closes a stream idle longer than its timeout (30 s on our
// gateways): a slow tool's result was then never delivered (#2386).
func (s *MCPServer) sseOptions(transport ...mcpserver.SSEOption) []mcpserver.SSEOption {
	opts := append(transport, mcpserver.WithSSEContextFunc(s.injectPrincipal))
	if s.conf.MCPKeepAliveInterval > 0 {
		opts = append(opts, mcpserver.WithKeepAliveInterval(time.Duration(s.conf.MCPKeepAliveInterval)*time.Second))
	}
	return opts
}

// serverOptions are the options of the MCP server: its capabilities, and the recovery of a
// tool or resource handler that panics, which answers an error to that call only. The SSE
// transport runs each call in a goroutine of its own.
func serverOptions() []mcpserver.ServerOption {
	return []mcpserver.ServerOption{
		mcpserver.WithRecovery(),
		mcpserver.WithResourceRecovery(),
		mcpserver.WithToolCapabilities(true),
		mcpserver.WithResourceCapabilities(true, true),
		mcpserver.WithPromptCapabilities(true),
		mcpserver.WithInstructions(serverInstructions),
	}
}

// NewMCPServer creates and configures a new MCPServer instance.
func NewMCPServer(repman RepmanProvider, conf *config.Config, logger *log.Logger) *MCPServer {
	s := &MCPServer{
		repman: repman,
		conf:   conf,
		logger: logger,
		tools:  map[string]registeredTool{},
	}

	s.mcp = mcpserver.NewMCPServer("replication-manager", conf.Version, serverOptions()...)

	s.registerResources()
	// Every tool is registered; whether a caller may run one is decided per user
	// by the cluster ACL (acl.go), never by a global switch: read-only versus
	// read-write is a property of the account or token, not of the server.
	s.registerReadOnlyTools()
	s.registerWriteTools()
	s.registerCloud18Tools()
	s.registerAppTools()
	s.registerAppLifecycleTools()
	s.registerPrompts()

	return s
}

// Start starts the MCP server based on the configured transport.
func (s *MCPServer) Start(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	s.cancelFunc = cancel

	transport := s.conf.MCPTransport
	// addr is what the TCP listener binds to (may be 0.0.0.0).
	// baseURL is advertised to clients in the SSE handshake; it must match the
	// address clients actually use to reach the server.
	// Priority: mcp-advertise-address > mcp-bind-address (normalized) > localhost.
	addr := fmt.Sprintf("%s:%s", s.conf.MCPBindAddr, s.conf.MCPPort)
	baseURL := s.conf.MCPAdvertiseAddr
	if baseURL == "" {
		baseHost := s.conf.MCPBindAddr
		if baseHost == "" || baseHost == "0.0.0.0" {
			baseHost = "localhost"
		}
		baseURL = fmt.Sprintf("http://%s:%s", baseHost, s.conf.MCPPort)
	}

	writeMode := "per-user ACL"

	authMode := "off"
	if s.conf.MCPAuthEnabled {
		authMode = "on"
	}

	switch transport {
	case "api", "":
		// Mounted on the API servers (server/http.go, server/api.go): nothing to
		// listen on here. Block until stopped so the caller's goroutine matches
		// the other transports.
		s.logger.Infof("MCP server started: transport=api endpoint=%s/sse on the HTTP and HTTPS API listeners version=%s mode=%s auth=%s", APIBasePath, s.conf.Version, writeMode, authMode)
		<-ctx.Done()
		return nil
	case "stdio":
		if s.conf.MCPAuthEnabled {
			return fmt.Errorf("MCP stdio transport carries no bearer: set mcp-auth-enabled=false to run it unrestricted, or use the sse transport")
		}
		s.logger.Infof("MCP server started: transport=stdio version=%s mode=%s auth=off", s.conf.Version, writeMode)
		return mcpserver.NewStdioServer(s.mcp).Listen(ctx, os.Stdin, os.Stdout)
	case "sse":
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			return fmt.Errorf("MCP server failed to bind %s: %w", addr, err)
		}
		s.sseServer = mcpserver.NewSSEServer(s.mcp, s.sseOptions(mcpserver.WithBaseURL(baseURL))...)
		handler := s.buildHTTPHandler(s.sseServer)
		s.httpServer = &http.Server{Addr: addr, Handler: handler}
		s.logger.Infof("MCP server started: transport=sse listen=%s version=%s mode=%s auth=%s", ln.Addr(), s.conf.Version, writeMode, authMode)
		s.logger.Infof("MCP SSE endpoint: %s/sse  (use this URL with 'claude mcp add')", baseURL)
		return s.httpServer.Serve(ln)
	case "both":
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			return fmt.Errorf("MCP server failed to bind %s: %w", addr, err)
		}
		s.sseServer = mcpserver.NewSSEServer(s.mcp, s.sseOptions(mcpserver.WithBaseURL(baseURL))...)
		handler := s.buildHTTPHandler(s.sseServer)
		s.httpServer = &http.Server{Addr: addr, Handler: handler}
		s.logger.Infof("MCP server started: transport=both listen=%s version=%s mode=%s auth=%s", ln.Addr(), s.conf.Version, writeMode, authMode)
		s.logger.Infof("MCP SSE endpoint: %s/sse  (use this URL with 'claude mcp add')", baseURL)
		go func() {
			if err := s.httpServer.Serve(ln); err != nil && err != http.ErrServerClosed {
				s.logger.Errorf("MCP SSE server error: %v", err)
			}
		}()
		// Serve stdio in foreground: same precondition as the stdio transport,
		// no bearer travels on stdio.
		if s.conf.MCPAuthEnabled {
			return fmt.Errorf("MCP transport both serves stdio, which carries no bearer: set mcp-auth-enabled=false or use the api/sse transport")
		}
		return mcpserver.NewStdioServer(s.mcp).Listen(ctx, os.Stdin, os.Stdout)
	default:
		return fmt.Errorf("unknown MCP transport: %s", transport)
	}
}

// buildHTTPHandler returns the http.Handler used for the SSE/message TCP
// endpoints, wrapping the SSE server with a JWT auth middleware when
// MCPAuthEnabled is set. When auth is disabled, a startup WARN is
// emitted because the endpoint is exposed without credentials.
func (s *MCPServer) buildHTTPHandler(sse *mcpserver.SSEServer) http.Handler {
	if !s.conf.MCPAuthEnabled {
		s.logger.Warnf("MCP server: --mcp-auth-enabled=false; /sse and /message are exposed without authentication and every tool runs unrestricted")
		return sse
	}
	return authMiddleware(sse, s.repman, s.logger)
}

// Stop shuts down the MCP server.
func (s *MCPServer) Stop() {
	if s.cancelFunc != nil {
		s.cancelFunc()
	}
	if s.httpServer != nil {
		s.httpServer.Shutdown(context.Background())
	}
}
