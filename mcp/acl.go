// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// Authors: Guillaume Lefranc <guillaume@signal18.io>
//          Stephane Varoqui  <svaroqui@gmail.com>
// This source code is licensed under the GNU General Public License, version 3.

package repmanmcp

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
)

// Per-user authorization of MCP tools (issue #1838).
//
// Every tool mirrors a REST endpoint. Before a tool runs, the caller's principal
// (resolved from the bearer by the server: an interactive login JWT or a
// user-issued API token, #1835) is checked against the cluster ACL for the REST
// URL the tool mirrors, through RepmanProvider.AuthorizeMCP. So a user, or a
// token narrowed to a subset of the user's grants and to some clusters, can do
// over MCP exactly what it can do over REST, nothing more, and every denial goes
// to the security log. There is no separate MCP permission model to keep in sync.
//
// Off-switch: mcp-auth-enabled=false runs every tool unrestricted, as before,
// with a startup warning; it is the only way to use the stdio transport, which
// carries no bearer.

// Principal is the authenticated caller of an MCP request.
type Principal struct {
	User       string // account name (the token owner for an API token)
	AuthMethod string // "password", "oidc" or "token"
	TokenID    string // API token id, when AuthMethod is "token"
	TokenLabel string
	Remote     string // client address, for the security log
	// Bearer is the credential the request came with (login JWT or API token): the
	// infrastructure tools call THIS instance's own API as the caller (loopback) when the
	// infrastructure is this instance. Never logged.
	Bearer string
	// Auth carries what the server needs to re-run the cluster ACL for this
	// principal (the login's password claim, or the token record). Opaque here.
	Auth any
	// Cloud18Token is the Cloud18 realm token the caller came with, and Cloud18Login the
	// encrypted refresh token of its Cloud18 login (#2182): what reaches another Cloud18
	// infrastructure instead of the password. Never logged.
	Cloud18Token string
	Cloud18Login string
}

// String renders the principal for logs.
func (p *Principal) String() string {
	if p == nil {
		return "anonymous"
	}
	if p.AuthMethod == "token" {
		return fmt.Sprintf("%s (token %s %q)", p.User, p.TokenID, p.TokenLabel)
	}
	return p.User
}

type principalKey struct{}

// withPrincipal stores the principal in the request context; the MCP library
// hands that context to every tool and resource handler of the request.
func withPrincipal(ctx context.Context, p *Principal) context.Context {
	return context.WithValue(ctx, principalKey{}, p)
}

// principalFrom returns the principal of a handler context, nil when none.
func principalFrom(ctx context.Context) *Principal {
	p, _ := ctx.Value(principalKey{}).(*Principal)
	return p
}

// injectPrincipal is the SSE context hook: it resolves the bearer of the HTTP
// request into a principal for the handlers. The auth middleware already
// rejected requests without a valid bearer, so a nil principal here only
// happens with mcp-auth-enabled=false.
func (s *MCPServer) injectPrincipal(ctx context.Context, r *http.Request) context.Context {
	if !s.conf.MCPAuthEnabled {
		return ctx
	}
	p, err := s.repman.AuthenticateMCP(r)
	if err != nil || p == nil {
		return ctx
	}
	return withPrincipal(ctx, p)
}

// toolACLPaths maps every tool to the REST path it mirrors, relative to
// /api/clusters/{cluster}. Placeholders: {server}, {proxy}, {setting}, {value},
// {snapshot}, {task}, filled (path-escaped) from the tool arguments. A tool absent
// from this map is refused when authentication is on (fail closed), so adding a
// tool means adding its line here.
var toolACLPaths = map[string]string{
	// cluster, read. The REST topology endpoints (/topology/servers, alerts,
	// logs, crashes, proxies) are served by the unprotected handler group: any
	// account with access to the cluster reads them. "" mirrors that: the
	// cluster's own public URL, which still applies account membership and token
	// scope.
	"list-clusters": globalPrefix, // repman-global: any authenticated principal, filtered per cluster in the handler
	// cloud18 (repman-global): reads for any principal, actions for global-admin-show
	"get-cloud18-status":                globalPrefix,
	"get-cloud18-register-status":       globalPrefix,
	"get-cloud18-subscription":          globalPrefix,
	"list-cloud18-subscription-plans":   globalPrefix,
	"list-cloud18-archive-offers":       globalPrefix,
	"list-cloud18-infrastructures":      globalPrefix,
	"get-cloud18-infrastructures":       globalPrefix,
	"get-cloud18-cluster-quote":         globalPrefix,
	"list-cloud18-cluster-options":      globalPrefix,
	"list-cloud18-clusters-for-sale":    globalPrefix,
	"cloud18-register":                  globalPrefix + "global-admin-show",
	"cloud18-register-confirm":          globalPrefix + "global-admin-show",
	"cloud18-change-subscription":       globalPrefix + "global-admin-show",
	"cloud18-unregister":                globalPrefix + "global-admin-show",
	"cloud18-create-cluster":            globalPrefix,
	"get-cloud18-cluster":               globalPrefix,
	"get-cloud18-cluster-price":         globalPrefix,
	"cloud18-create-cluster-token":      globalPrefix,
	"get-cluster-health":                "",
	"get-cluster-tools":                 "/tools",
	"get-cluster-topology":              "",
	"get-cluster-settings":              "/settings", // the REST settings rule; the config it sends is masked
	"get-cluster-price":                 "/price",
	"list-cluster-s3-providers":         "/s3providers", // the REST list's rule (cluster settings); no key in the answer
	"get-cluster-alerts":                "",
	"list-cluster-logs":                 "",
	"list-cluster-crashes":              "",
	"check-cluster-error-state":         "",
	"get-cluster-last-crash-lost-event": "", // REST /servers/{s}/lost-events is served without a specific grant
	// cluster, write
	"cluster-failover":       "/actions/failover",
	"cluster-switchover":     "/actions/switchover",
	"cluster-create-staging": "/actions/create-staging",
	"cluster-create-child":   "/actions/create-child",
	// analytic child (a DuckDB child): the indexes of its denormalize mode
	"list-cluster-analytic-indexes":         "/replication-plugin-index-list",
	"get-cluster-replication-plugin-status": "/replication-plugin-stream",
	"cluster-set-analytic-index":            "/replication-plugin-index-actions/put",
	"cluster-remove-analytic-index":         "/replication-plugin-index-actions/remove/{index}",
	"cluster-reset-replication-stream":      "/replication-plugin-actions/reset-stream/{stream}",
	"cluster-cdc-link-action":               "/cdc-links/{link}/actions/{action}",
	"cluster-alter-engine":                  "/actions/alter-engine",
	"cluster-alter-table-engine":            "/schema/{schema}/{table}/actions/alter-engine/{engine}",
	"cluster-rebalance-columnstore":         "/actions/columnstore-rebalance",
	"cluster-rebalance-columnstore-table":   "/schema/{schema}/{table}/actions/columnstore-rebalance",
	"cluster-rolling-restart":               "/actions/rolling/restart",
	"cluster-start":                         "/services/actions/start",
	"cluster-stop":                          "/services/actions/stop",
	"get-cluster-services":                  "/services/actions/start",
	"cluster-rolling-reprov":                "/actions/rolling/reprov",
	"cluster-rolling-upgrade":               "/actions/rolling/upgrade",
	"cluster-rolling-jobs-upgrade":          "/actions/rolling/jobs-upgrade",
	"cluster-optimize":                      "/actions/optimize",
	"cluster-rotate-passwords":              "/actions/rotate-passwords",
	"cluster-reset-failover-control":        "/actions/reset-failover-control",
	"cluster-reset-sla":                     "/actions/reset-sla",
	"cluster-start-traffic":                 "/actions/start-traffic",
	"cluster-stop-traffic":                  "/actions/stop-traffic",
	"cluster-physical-backup":               "/actions/master-physical-backup",
	"cluster-checksum-tables":               "/actions/checksum-all-tables",
	"cluster-sysbench-run":                  "/actions/sysbench",
	"cluster-sysbench-cleanup":              "/actions/cluster-sysbench-cleanup",
	"cluster-sysbench-stop":                 "/actions/sysbench-stop",
	"cluster-set-setting":                   "/settings/actions/set/{setting}/{value}",
	"cluster-switch-setting":                "/settings/actions/switch/{setting}",
	"cluster-bootstrap-replication":         "/actions/replication/bootstrap",
	"cluster-cleanup-replication":           "/actions/replication/cleanup",
	// database, read
	"get-database-status":        "/servers/{server}/status",
	"get-database-replication":   "/servers/{server}/all-slaves-status",
	"get-database-version":       "/servers/{server}",
	"get-database-variables":     "/servers/{server}/variables",
	"list-database-processes":    "/servers/{server}/processlist",
	"list-database-slow-queries": "/servers/{server}/slow-queries",
	"list-database-error-log":    "/servers/{server}/errorlog",
	"list-database-tables":       "/servers/{server}/tables",
	"check-database-is-master":   "/servers/{server}/is-master",
	"check-database-is-slave":    "/servers/{server}/is-slave",
	"check-database-is-late":     "/servers/{server}/is-slave-late",
	// database, write
	"database-start":                    "/servers/{server}/actions/start",
	"database-stop":                     "/servers/{server}/actions/stop",
	"database-restart":                  "/servers/{server}/actions/restart",
	"database-backup-physical":          "/servers/{server}/actions/backup-physical",
	"database-backup-logical":           "/servers/{server}/actions/backup-logical",
	"database-logical-backup-splitdump": "/servers/{server}/actions/backup-logical",
	"database-restore-logical-backup":   "/servers/{server}/actions/reseed/logicalbackup",
	"database-restore-physical-backup":  "/servers/{server}/actions/reseed/physicalbackup",
	"database-optimize":                 "/servers/{server}/actions/optimize",
	"database-set-maintenance":          "/servers/{server}/actions/maintenance",
	"database-set-read-only":            "/servers/{server}/actions/toggle-read-only",
	"database-set-prefered-master":      "/servers/{server}/actions/set-prefered",
	"database-set-ignored-master":       "/servers/{server}/actions/set-ignored",
	"database-set-unrated-master":       "/servers/{server}/actions/set-unrated",
	"database-set-read-write":           "/servers/{server}/actions/toggle-read-only",
	"database-kill-query":               "/servers/{server}/actions/kill-query",
	// backup, read
	"list-cluster-local-backups":     "/backups",
	"get-cluster-local-backup-stats": "/backups/stats",
	"list-cluster-archive-backups":   "/restic/snapshots",
	"get-cluster-archive-stats":      "/restic/stats",
	"list-cluster-archive-tasks":     "/restic/task-queue",
	// backup, write
	"cluster-archive-init":              "/restic/init",
	"cluster-archive-fetch":             "/restic/fetch",
	"cluster-archive-purge":             "/restic/purge/{snapshot}",
	"cluster-archive-unlock":            "/restic/unlock",
	"cluster-archive-task-queue-pause":  "/restic/task-queue/pause",
	"cluster-archive-task-queue-resume": "/restic/task-queue/resume",
	"cluster-archive-task-cancel":       "/restic/task-queue/cancel/{task}",
	// proxy
	"list-proxies": "",
	"get-proxy":    "/proxies/{proxy}",
	// apps (generic app deployment from a template, #1827)
	"list-app-templates": "/templates/apps",
	"list-cluster-apps":  "/topology/apps",
	"app-add":            "/actions/addserver/{name}/{port}/app/{template}",
	"app-provision":      "/apps/{app}/actions/provision",
	"app-unprovision":    "/apps/{app}/actions/unprovision",
	"app-start":          "/apps/{app}/actions/start",
	"app-stop":           "/apps/{app}/actions/stop",
	"app-restart":        "/apps/{app}/actions/restart",
	"app-resize":         "/apps/{app}/settings/actions/set/prov-app-units/{units}",
	"proxy-start":        "/proxies/{proxy}/actions/start",
	"proxy-stop":         "/proxies/{proxy}/actions/stop",
	"proxy-provision":    "/proxies/{proxy}/actions/provision",
	"proxy-unprovision":  "/proxies/{proxy}/actions/unprovision",
}

// globalPrefix marks a repman-global tool (no cluster): the value after it is the
// grant the caller must hold somewhere ("" = any authenticated principal).
const globalPrefix = "global:"

// ClusterActionTools are the tools that change something on a cluster (not a get-, list- or
// check- tool, not a repman-global one), each with the REST path it mirrors, relative to
// /api/clusters/{cluster} (placeholders left as they are): the assistant offers those a user may
// run on a cluster (the REST rule of that path, as AuthorizeMCP checks it) as the page or window to
// open for them, and the model may only name one of them (doc/implementation/cluster/ASSISTANT_PLUGIN.md).
func ClusterActionTools() map[string]string {
	out := map[string]string{}
	for name, path := range toolACLPaths {
		if strings.HasPrefix(path, globalPrefix) || readTool(name) {
			continue
		}
		out[name] = path
	}
	return out
}

// readTool: the tool reads, never acts (get-, list-, check-).
func readTool(name string) bool {
	return strings.HasPrefix(name, "get-") || strings.HasPrefix(name, "list-") || strings.HasPrefix(name, "check-")
}

// toolNotDestructive are the acting tools that neither stop, remove, overwrite, rewire nor charge
// anything: a start, a backup, a setting the settings page changes, a creation. MCP's
// destructiveHint is false for them, readOnlyHint is true for a read tool (readTool); every
// other tool keeps the protocol's default, destructive: a client confirms it, Vigie asks for
// the target's name (ASSISTANT_PLUGIN.md § Actions through MCP).
var toolNotDestructive = map[string]bool{
	"cluster-start":                     true,
	"cluster-create-staging":            true,
	"cluster-create-child":              true,
	"cluster-set-analytic-index":        true,
	"cluster-reset-failover-control":    true,
	"cluster-reset-sla":                 true,
	"cluster-start-traffic":             true,
	"cluster-physical-backup":           true,
	"cluster-checksum-tables":           true,
	"cluster-sysbench-stop":             true,
	"cluster-set-setting":               true,
	"cluster-switch-setting":            true,
	"cluster-archive-init":              true,
	"cluster-archive-fetch":             true,
	"cluster-archive-task-queue-pause":  true,
	"cluster-archive-task-queue-resume": true,
	"database-start":                    true,
	"database-backup-physical":          true,
	"database-backup-logical":           true,
	"database-logical-backup-splitdump": true,
	"database-set-prefered-master":      true,
	"database-set-ignored-master":       true,
	"database-set-unrated-master":       true,
	"app-add":                           true,
	"app-provision":                     true,
	"app-start":                         true,
	"proxy-start":                       true,
	"proxy-provision":                   true,
	"cloud18-register":                  true,
	"cloud18-register-confirm":          true,
}

// annotate sets the tool's MCP hints from what it does (readTool, toolNotDestructive).
func annotate(tool *mcp.Tool) {
	switch {
	case readTool(tool.Name):
		tool.Annotations.ReadOnlyHint, tool.Annotations.DestructiveHint = mcp.ToBoolPtr(true), mcp.ToBoolPtr(false)
	case toolNotDestructive[tool.Name]:
		tool.Annotations.DestructiveHint = mcp.ToBoolPtr(false)
	}
}

// aclURL builds the REST URL a tool call mirrors, from its arguments.
// templateArgs maps a template placeholder to the tool argument that fills it.
var templateArgs = map[string]string{
	"{server}":   "server_name",
	"{proxy}":    "proxy_name",
	"{setting}":  "setting_name",
	"{value}":    "setting_value",
	"{snapshot}": "snapshot_id",
	"{task}":     "task_id",
	"{app}":      "app_name",
	"{name}":     "name",
	"{port}":     "port",
	"{template}": "template",
	"{units}":    "units", // app-resize: the plan in whole units (prov-app-units)
	"{schema}":   "schema_name",
	"{table}":    "table_name",
	"{engine}":   "engine_to",
	"{index}":    "index_name",
	"{stream}":   "stream_name",
	"{link}":     "link_id",
	"{action}":   "action",
}

// aclArg is one substituted argument: path-escaped, so a value can never
// carry a "/" (or anything else) that would make the ACL URL contain another
// rule's pattern. matchACLRules matches rule patterns as substrings, so an
// unescaped setting_value of "x/actions/rotate-passwords" would otherwise
// authorize a settings write with the rotate-passwords grant.
func aclArg(req mcp.CallToolRequest, name string) string {
	return url.PathEscape(req.GetString(name, ""))
}

func aclURL(clusterName string, template string, req mcp.CallToolRequest) string {
	out := "/api/clusters/" + url.PathEscape(clusterName) + template
	pairs := make([]string, 0, 2*len(templateArgs))
	for placeholder, arg := range templateArgs {
		pairs = append(pairs, placeholder, aclArg(req, arg))
	}
	return strings.NewReplacer(pairs...).Replace(out)
}

// authorize runs the cluster ACL for a principal on a REST URL. With
// authentication off it always passes, except for a call in process (CallToolAs: forcedACL).
func (s *MCPServer) authorize(ctx context.Context, clusterName string, url string) (bool, string) {
	if !s.conf.MCPAuthEnabled && !forcedACL(ctx) {
		return true, ""
	}
	p := principalFrom(ctx)
	if p == nil {
		return false, "unauthenticated: no principal on this request (stdio transport needs mcp-auth-enabled=false)"
	}
	if s.repman.AuthorizeMCP(p, clusterName, url) {
		return true, ""
	}
	return false, fmt.Sprintf("forbidden: %s may not %s", p.String(), url)
}

// addTool registers a tool behind the ACL of the REST path it mirrors, its MCP hints set
// (annotate); an acting tool's call is logged in its cluster's log (logCall, F11).
func (s *MCPServer) addTool(tool mcp.Tool, handler mcpserver.ToolHandlerFunc) {
	annotate(&tool)
	s.tools[tool.Name] = registeredTool{tool: tool, handler: handler}
	s.mcp.AddTool(tool, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		if refused := s.checkTool(ctx, tool.Name, req); refused != nil {
			return refused, nil
		}
		s.logCall(ctx, tool.Name, req)
		return handler(ctx, req)
	})
}

// checkTool is the refusal of a tool's call by its ACL (the REST rule of the path it mirrors, or
// its global grant), nil when the principal of ctx may make it. With authentication off it
// passes, except for a call in process (forcedACL).
func (s *MCPServer) checkTool(ctx context.Context, name string, req mcp.CallToolRequest) *mcp.CallToolResult {
	if !s.conf.MCPAuthEnabled && !forcedACL(ctx) {
		return nil
	}
	template, mapped := toolACLPaths[name]
	if !mapped {
		return mcp.NewToolResultErrorf("forbidden: tool %s has no ACL mapping", name)
	}
	if strings.HasPrefix(template, globalPrefix) {
		p := principalFrom(ctx)
		if p == nil {
			return mcp.NewToolResultError("unauthenticated: no principal on this request")
		}
		if grant := strings.TrimPrefix(template, globalPrefix); !s.repman.AuthorizeMCPGlobal(p, grant) {
			return mcp.NewToolResultErrorf("forbidden: %s needs the %s grant (a token also needs the every-cluster scope)", p.String(), grant)
		}
		return nil
	}
	// Every other tool is cluster-scoped by declaration: cluster-less tools
	// carry the global: form above, so an empty cluster_name is a refusal,
	// never a bypass.
	clusterName := req.GetString("cluster_name", "")
	if clusterName == "" {
		return mcp.NewToolResultErrorf("forbidden: tool %s needs cluster_name", name)
	}
	if ok, reason := s.authorize(ctx, clusterName, aclURL(clusterName, template, req)); !ok {
		return mcp.NewToolResultError(reason)
	}
	return nil
}

// clusterVisible reports whether the caller may see a cluster at all (the
// cluster's own public REST endpoint, which still applies account and token scope).
func (s *MCPServer) clusterVisible(ctx context.Context, clusterName string) bool {
	ok, _ := s.authorize(ctx, clusterName, "/api/clusters/"+clusterName)
	return ok
}

// visibleClusterNames lists the clusters the caller may see.
func (s *MCPServer) visibleClusterNames(ctx context.Context) []string {
	names := make([]string, 0)
	for name := range s.repman.GetClusters() {
		if s.clusterVisible(ctx, name) {
			names = append(names, name)
		}
	}
	return names
}

// addResourceTemplate registers a cluster resource template behind the cluster's
// visibility check: resources expose the same read data as the public cluster
// endpoint, so that is the gate.
func (s *MCPServer) addResourceTemplate(tpl mcp.ResourceTemplate, handler mcpserver.ResourceTemplateHandlerFunc) {
	s.mcp.AddResourceTemplate(tpl, func(ctx context.Context, req mcp.ReadResourceRequest) ([]mcp.ResourceContents, error) {
		if s.conf.MCPAuthEnabled {
			clusterName := extractClusterFromURI(req.Params.URI)
			if clusterName == "" {
				return nil, fmt.Errorf("forbidden: cannot resolve the cluster of %s", req.Params.URI)
			}
			if ok, reason := s.authorize(ctx, clusterName, "/api/clusters/"+clusterName); !ok {
				return nil, fmt.Errorf("%s", reason)
			}
		}
		return handler(ctx, req)
	})
}
