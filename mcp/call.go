// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package repmanmcp

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/signal18/replication-manager/config"
)

// The tools called in process (Vigie, the GUI's assistant, ASSISTANT_PLUGIN.md § Actions through
// MCP): the same tools, the same handlers, the same ACL as an MCP client's call. What Vigie can
// do, an MCP client can do, with the same rules.

// registeredTool is a tool as registered: its definition and its own handler.
type registeredTool struct {
	tool    mcp.Tool
	handler mcpserver.ToolHandlerFunc
}

type forcedACLKey struct{}

// forcedACL: the call runs the ACL whatever mcp-auth-enabled says (a call in process is a GUI
// user's, never the unauthenticated stdio transport's).
func forcedACL(ctx context.Context) bool {
	forced, _ := ctx.Value(forcedACLKey{}).(bool)
	return forced
}

// ToolInfo is a tool as a caller in process sees it.
type ToolInfo struct {
	Name        string
	Description string
	// Params: each argument and its description; Required: the ones the tool needs.
	Params   map[string]string
	Required []string
	// Destructive and ReadOnly: the tool's MCP hints (annotate).
	Destructive bool
	ReadOnly    bool
}

// Tool is a registered tool, false when there is none of that name.
func (s *MCPServer) Tool(name string) (ToolInfo, bool) {
	t, ok := s.tools[name]
	if !ok {
		return ToolInfo{}, false
	}
	info := ToolInfo{Name: name, Description: t.tool.Description, Params: map[string]string{},
		Required: append([]string(nil), t.tool.InputSchema.Required...)}
	for arg, def := range t.tool.InputSchema.Properties {
		if m, ok := def.(map[string]any); ok {
			info.Params[arg], _ = m["description"].(string)
		} else {
			info.Params[arg] = ""
		}
	}
	sort.Strings(info.Required)
	if h := t.tool.Annotations.DestructiveHint; h != nil {
		info.Destructive = *h
	}
	if h := t.tool.Annotations.ReadOnlyHint; h != nil {
		info.ReadOnly = *h
	}
	return info, true
}

// CallToolAs runs a tool in process as the principal: its ACL always checked (checkTool, whatever
// mcp-auth-enabled says), the call logged (logCall), its own handler. The result is the tool's,
// a refusal included (IsError).
func (s *MCPServer) CallToolAs(ctx context.Context, p *Principal, name string, args map[string]any) (*mcp.CallToolResult, error) {
	t, ok := s.tools[name]
	if !ok {
		return nil, fmt.Errorf("no tool %s", name)
	}
	if p == nil {
		return mcp.NewToolResultError("unauthenticated: no principal"), nil
	}
	ctx = context.WithValue(withPrincipal(ctx, p), forcedACLKey{}, true)
	var req mcp.CallToolRequest
	req.Params.Name = name
	req.Params.Arguments = args
	if refused := s.checkTool(ctx, name, req); refused != nil {
		return refused, nil
	}
	s.logCall(ctx, name, req)
	return t.handler(ctx, req)
}

// ToolURL is the REST URL a cluster tool's call mirrors with these arguments (its ACL), false for an
// unknown tool or a global one.
func ToolURL(name, clusterName string, args map[string]string) (string, bool) {
	template, ok := toolACLPaths[name]
	if !ok || strings.HasPrefix(template, globalPrefix) {
		return "", false
	}
	m := make(map[string]any, len(args))
	for k, v := range args {
		m[k] = v
	}
	var req mcp.CallToolRequest
	req.Params.Arguments = m
	return aclURL(clusterName, template, req), true
}

// ResultText is a tool result's text: its text contents, joined.
func ResultText(res *mcp.CallToolResult) string {
	if res == nil {
		return ""
	}
	var parts []string
	for _, c := range res.Content {
		if t, ok := c.(mcp.TextContent); ok {
			parts = append(parts, t.Text)
		}
	}
	return strings.Join(parts, "\n")
}

// secretArgumentWords: an argument whose name holds one of them carries a secret (F10), whatever
// its case or spelling (password, passwd, passphrase, pwd, api_key, ssh_key, credential,
// authorization, bearer): over-masking a log line is the safe side.
var secretArgumentWords = []string{"pass", "pwd", "secret", "token", "credential", "auth", "bearer", "key"}

// secretArgument: the tool argument named k carries a secret: masked in the call's log line.
func secretArgument(k string) bool {
	k = strings.ToLower(k)
	for _, w := range secretArgumentWords {
		if strings.Contains(k, w) {
			return true
		}
	}
	return false
}

// logValue is an argument's value as the call's log line writes it: the credentials of a URL or DSN
// masked (scheme://user:password@host: everything from :// to its last @, a password holding an @
// or a / included; over-masking is the safe side), on one line (a newline would write a line of its
// own), at most 200 bytes, cut at a character's boundary.
func logValue(v string) string {
	if i := strings.Index(v, "://"); i >= 0 {
		if j := strings.LastIndex(v, "@"); j > i+3 {
			v = v[:i+3] + "****@" + v[j+1:]
		}
	}
	v = strings.NewReplacer("\n", `\n`, "\r", `\r`).Replace(v)
	if len(v) > 200 {
		n := 200
		for n > 0 && !utf8.RuneStart(v[n]) {
			n--
		}
		v = fmt.Sprintf("%s...(%d bytes)", v[:n], len(v))
	}
	return v
}

// logCall writes an acting tool's call in its cluster's log (F11: what, on which target, by whom,
// with which arguments; a secret setting's value masked, F10); a read tool's is not logged.
func (s *MCPServer) logCall(ctx context.Context, name string, req mcp.CallToolRequest) {
	if readTool(name) {
		return
	}
	args := req.GetArguments()
	keys := make([]string, 0, len(args))
	for k := range args {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var parts []string
	for _, k := range keys {
		v := fmt.Sprint(args[k])
		if k == "setting_value" && secretSettingName(req.GetString("setting_name", "")) || secretArgument(k) {
			v = "****"
		}
		parts = append(parts, k+"="+logValue(v))
	}
	line := fmt.Sprintf("MCP %s by %s: %s", name, principalFrom(ctx).String(), strings.Join(parts, " "))
	if cl := s.repman.GetClusterByName(req.GetString("cluster_name", "")); cl != nil && cl.Conf != nil {
		cl.LogModulePrintf(cl.Conf.Verbose, config.ConstLogModGeneral, config.LvlInfo, "%s", line)
		return
	}
	if s.logger != nil {
		s.logger.Info(line)
	}
}
