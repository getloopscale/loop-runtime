// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// The three scopes a user can grant on the consent screen (#391).
const (
	scopeRead   = "platform.read"
	scopeWrite  = "platform.write"
	scopeDelete = "platform.delete"
)

func boolPtr(b bool) *bool { return &b }

// Annotations per kind of tool. Clients use them to decide when to ask the user.
var (
	readOnly    = &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: boolPtr(false)}
	additive    = &mcp.ToolAnnotations{DestructiveHint: boolPtr(false), OpenWorldHint: boolPtr(false)}
	idempotent  = &mcp.ToolAnnotations{DestructiveHint: boolPtr(false), IdempotentHint: true, OpenWorldHint: boolPtr(false)}
	destructive = &mcp.ToolAnnotations{DestructiveHint: boolPtr(true), OpenWorldHint: boolPtr(false)}
)

// toolError is a failure the model should see and can act on, reported as a tool
// result with isError set rather than as a protocol error.
func toolError(format string, args ...any) *mcp.CallToolResult {
	return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: fmt.Sprintf(format, args...)}}}
}

// principalFor returns who the call acts for, or a tool error when the token lacks scope.
func principalFor(req *mcp.CallToolRequest, scope string) (Principal, *mcp.CallToolResult) {
	var p Principal
	ok := false
	if req != nil && req.Extra != nil {
		p, ok = principalFromTokenInfo(req.Extra.TokenInfo)
	}
	if !ok {
		return Principal{}, toolError("this call carries no validated token")
	}
	if !p.HasScope(scope) {
		return Principal{}, toolError("access to LoopScale was granted without %s; reconnect and approve it on the consent screen to use this tool", scope)
	}
	return p, nil
}

// engineResult turns an API answer into a tool result: the JSON body as text, and an
// error result carrying the API's own message for any status outside 2xx, so a plan
// limit (402) or a conflict (409) reaches the model as the API phrased it.
func engineResult(resp *engineResponse) *mcp.CallToolResult {
	if resp.Status >= 200 && resp.Status < 300 {
		text := string(resp.Body)
		if text == "" {
			text = fmt.Sprintf(`{"status":%d}`, resp.Status)
		}
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}}
	}
	return toolError("LoopScale API answered %d: %s", resp.Status, apiErrorMessage(resp.Body))
}

// apiErrorMessage reads the API error envelope ({"error":{"code","message"}}) and falls
// back to the raw body.
func apiErrorMessage(body []byte) string {
	var env struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &env) == nil && env.Error.Message != "" {
		if env.Error.Code != "" {
			return env.Error.Code + ": " + env.Error.Message
		}
		return env.Error.Message
	}
	if len(body) > 2048 {
		body = body[:2048]
	}
	return string(body)
}

// call runs one engine request for a tool that needs scope.
func call(ctx context.Context, e *Engine, req *mcp.CallToolRequest, scope string, er engineRequest) (*mcp.CallToolResult, any, error) {
	p, denied := principalFor(req, scope)
	if denied != nil {
		return denied, nil, nil
	}
	resp, err := e.Do(ctx, p, er)
	if err != nil {
		return toolError("could not reach the LoopScale API: %v", err), nil, nil
	}
	return engineResult(resp), nil, nil
}

type noInput struct{}

func registerTools(s *mcp.Server, e *Engine) {
	mcp.AddTool(s, &mcp.Tool{
		Name:        "whoami",
		Title:       "Who am I",
		Description: "Returns the signed-in user, the team this connection acts in, the user's role in it, and the scopes granted on the consent screen.",
		Annotations: readOnly,
	}, func(ctx context.Context, req *mcp.CallToolRequest, _ noInput) (*mcp.CallToolResult, any, error) {
		p, denied := principalFor(req, scopeRead)
		if denied != nil {
			return denied, nil, nil
		}
		resp, err := e.Do(ctx, p, engineRequest{Method: http.MethodGet, Path: "/api/v1/auth/whoami"})
		if err != nil {
			return toolError("could not reach the LoopScale API: %v", err), nil, nil
		}
		if resp.Status != http.StatusOK {
			return engineResult(resp), nil, nil
		}
		var who map[string]any
		if err := json.Unmarshal(resp.Body, &who); err != nil {
			return toolError("unreadable whoami answer: %v", err), nil, nil
		}
		who["granted_scopes"] = p.Scopes
		who["client_id"] = p.ClientID
		out, _ := json.Marshal(who)
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(out)}}}, nil, nil
	})
	registerPlatformTools(s, e)
}

func errEmpty(field string) error { return fmt.Errorf("%s is required", field) }
