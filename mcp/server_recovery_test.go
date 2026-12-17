// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package repmanmcp

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
)

// callServer sends one JSON-RPC message to a server built with serverOptions and returns
// its answer as JSON.
func callServer(t *testing.T, srv *mcpserver.MCPServer, message string) string {
	t.Helper()
	answer, err := json.Marshal(srv.HandleMessage(context.Background(), json.RawMessage(message)))
	if err != nil {
		t.Fatal(err)
	}
	return string(answer)
}

// A tool or resource handler that panics answers an error to that call; the server, and
// the test process, go on and serve the next call.
func TestServerOptionsRecoverHandlerPanics(t *testing.T) {
	srv := mcpserver.NewMCPServer("replication-manager", "test", serverOptions()...)
	srv.AddTool(mcp.NewTool("failing_tool"), func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		panic("tool failure")
	})
	srv.AddTool(mcp.NewTool("working_tool"), func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText("ok"), nil
	})
	srv.AddResource(mcp.NewResource("test://failing", "failing"), func(ctx context.Context, req mcp.ReadResourceRequest) ([]mcp.ResourceContents, error) {
		panic("resource failure")
	})

	answer := callServer(t, srv, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"failing_tool","arguments":{}}}`)
	if !strings.Contains(answer, `"error"`) || !strings.Contains(answer, "tool failure") {
		t.Errorf("tool handler that panics: got %s, want an error answer", answer)
	}
	answer = callServer(t, srv, `{"jsonrpc":"2.0","id":2,"method":"resources/read","params":{"uri":"test://failing"}}`)
	if !strings.Contains(answer, `"error"`) || !strings.Contains(answer, "resource failure") {
		t.Errorf("resource handler that panics: got %s, want an error answer", answer)
	}
	answer = callServer(t, srv, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"working_tool","arguments":{}}}`)
	if strings.Contains(answer, `"error"`) || !strings.Contains(answer, `"ok"`) {
		t.Errorf("the next call: got %s, want the tool's result", answer)
	}
}
