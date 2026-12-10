// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package mcpserver

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Bounds of the sandbox tools. A command runs inside the client's 60 second timeout, and a
// file or a command's output travels whole through one tool result.
const (
	defaultCommandSeconds  = 30
	maxCommandSeconds      = 50
	maxCommandOutputBytes  = 256 << 10
	maxSandboxFileBytes    = 1 << 20
	defaultSandboxPageSize = 20
	maxSandboxPageSize     = 100
)

// runsCode marks run_command: it changes what is inside the sandbox, and the sandbox can
// reach the network.
var runsCode = &mcp.ToolAnnotations{DestructiveHint: boolPtr(true), OpenWorldHint: boolPtr(true)}

type sandboxInput struct {
	SandboxID string `json:"sandbox_id" jsonschema:"sandbox id, as create_sandbox or list_sandboxes return it"`
}

type sandboxListInput struct {
	Limit int `json:"limit,omitempty" jsonschema:"how many sandboxes to return, 1 to 100 (default 20)"`
}

type createSandboxInput struct {
	Template   string            `json:"template,omitempty" jsonschema:"template id to start from"`
	Image      string            `json:"image,omitempty" jsonschema:"container image to start from, when no template is given"`
	TTLSeconds int64             `json:"ttl_seconds,omitempty" jsonschema:"seconds until the sandbox is removed; the plan's default when absent"`
	Env        map[string]string `json:"env,omitempty" jsonschema:"environment variables of every command run in the sandbox"`
	Metadata   map[string]string `json:"metadata,omitempty" jsonschema:"labels returned as given"`
}

type runCommandInput struct {
	SandboxID      string            `json:"sandbox_id" jsonschema:"sandbox id"`
	Command        []string          `json:"command" jsonschema:"the program and its arguments, for example [\"python\", \"main.py\"]; use [\"sh\", \"-c\", \"...\"] for a shell line"`
	WorkDir        string            `json:"workdir,omitempty" jsonschema:"working directory, a path under /workspace"`
	Env            map[string]string `json:"env,omitempty" jsonschema:"extra environment variables for this command"`
	TimeoutSeconds int               `json:"timeout_seconds,omitempty" jsonschema:"seconds before the command is stopped, 1 to 50 (default 30)"`
}

type sandboxFileInput struct {
	SandboxID string `json:"sandbox_id" jsonschema:"sandbox id"`
	Path      string `json:"path" jsonschema:"absolute path under /workspace, the only place the sandbox keeps files, for example /workspace/main.py"`
}

type writeFileInput struct {
	SandboxID string `json:"sandbox_id" jsonschema:"sandbox id"`
	Path      string `json:"path" jsonschema:"absolute path under /workspace, for example /workspace/main.py; missing directories are created"`
	Content   string `json:"content" jsonschema:"file content: text as is, or base64 when encoding is base64"`
	Encoding  string `json:"encoding,omitempty" jsonschema:"utf8 (default) or base64"`
}

// sandboxIDPattern is the shape of a sandbox id (sbx_ followed by letters and digits); the
// check keeps a crafted id from being sent at all.
var sandboxIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// sandboxRoute builds a route under /v1/sandboxes/{id}.
func sandboxRoute(id string, rest ...string) (string, error) {
	if !sandboxIDPattern.MatchString(id) {
		return "", fmt.Errorf("sandbox_id %q is not a sandbox id", id)
	}
	return sandboxPath(append([]string{"sandboxes", id}, rest...)...)
}

// sandboxFilePath turns an absolute path inside the sandbox into the route of the files API.
func sandboxFilePath(id, path string) (string, error) {
	if !strings.HasPrefix(path, "/") {
		return "", fmt.Errorf("path %q must be absolute", path)
	}
	return sandboxRoute(id, append([]string{"files"}, strings.Split(strings.TrimPrefix(path, "/"), "/")...)...)
}

func registerSandboxTools(s *mcp.Server, e *Engine) {
	get(s, e, "list_sandboxes", "List sandboxes", "Lists the team's sandboxes with their state.",
		func(in sandboxListInput) (string, url.Values, error) {
			q := url.Values{}
			q.Set("limit", fmt.Sprint(clamp(in.Limit, defaultSandboxPageSize, maxSandboxPageSize)))
			p, err := sandboxPath("sandboxes")
			return p, q, err
		})
	get(s, e, "get_sandbox", "Get sandbox", "Returns one sandbox: state, template or image, expiry and environment.",
		func(in sandboxInput) (string, url.Values, error) {
			p, err := sandboxRoute(in.SandboxID)
			return p, nil, err
		})
	mutate(s, e, "create_sandbox", "Create sandbox", "Starts an isolated sandbox to run code in, from a template or an image. Remove it with delete_sandbox when done.", scopeWrite, additive,
		func(in createSandboxInput) (engineRequest, error) {
			p, err := sandboxPath("sandboxes")
			body := map[string]any{"template": in.Template, "image": in.Image}
			if in.TTLSeconds > 0 {
				body["ttl_seconds"] = in.TTLSeconds
			}
			if len(in.Env) > 0 {
				body["env"] = in.Env
			}
			if len(in.Metadata) > 0 {
				body["metadata"] = in.Metadata
			}
			return engineRequest{Method: http.MethodPost, Path: p, Body: body}, err
		})
	mutate(s, e, "delete_sandbox", "Delete sandbox", "Stops a sandbox and removes it with its files. Cannot be undone.", scopeDelete, destructive,
		func(in sandboxInput) (engineRequest, error) {
			p, err := sandboxRoute(in.SandboxID)
			return engineRequest{Method: http.MethodDelete, Path: p}, err
		})

	mcp.AddTool(s, &mcp.Tool{Name: "run_command", Title: "Run command",
		Description: "Runs a command in a sandbox and waits for it: returns the exit code, stdout and stderr. A non-zero exit code is a result, not an error.",
		Annotations: runsCode},
		func(ctx context.Context, req *mcp.CallToolRequest, in runCommandInput) (*mcp.CallToolResult, any, error) {
			route, err := sandboxRoute(in.SandboxID, "executions")
			if err != nil {
				return toolError("%v", err), nil, nil
			}
			if len(in.Command) == 0 || in.Command[0] == "" {
				return toolError("command is required"), nil, nil
			}
			p, denied := principalFor(req, scopeWrite)
			if denied != nil {
				return denied, nil, nil
			}
			body := map[string]any{"cmd": in.Command, "timeout_ms": clamp(in.TimeoutSeconds, defaultCommandSeconds, maxCommandSeconds) * 1000}
			if in.WorkDir != "" {
				body["workdir"] = in.WorkDir
			}
			if len(in.Env) > 0 {
				body["env"] = in.Env
			}
			resp, err := e.Do(ctx, p, engineRequest{Method: http.MethodPost, Path: route, Body: body})
			if err != nil {
				return toolError("could not reach the sandbox service: %v", err), nil, nil
			}
			if resp.Status != http.StatusOK {
				return sandboxError(resp), nil, nil
			}
			var out struct {
				ExitCode int    `json:"exit_code"`
				Stdout   string `json:"stdout"`
				Stderr   string `json:"stderr"`
			}
			if err := json.Unmarshal(resp.Body, &out); err != nil {
				return toolError("the sandbox service answered something that is not a command result"), nil, nil
			}
			stdout, stdoutCut := cutText(out.Stdout, maxCommandOutputBytes)
			stderr, stderrCut := cutText(out.Stderr, maxCommandOutputBytes)
			text, _ := json.Marshal(map[string]any{
				"exit_code": out.ExitCode, "stdout": stdout, "stderr": stderr,
				"stdout_truncated": stdoutCut, "stderr_truncated": stderrCut,
			})
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(text)}}}, nil, nil
		})

	mcp.AddTool(s, &mcp.Tool{Name: "read_file", Title: "Read file",
		Description: "Returns a file of a sandbox, as text when it is UTF-8 and as base64 otherwise. Files over 1 MiB are refused; read parts of them with run_command.",
		Annotations: readOnly},
		func(ctx context.Context, req *mcp.CallToolRequest, in sandboxFileInput) (*mcp.CallToolResult, any, error) {
			route, err := sandboxFilePath(in.SandboxID, in.Path)
			if err != nil {
				return toolError("%v", err), nil, nil
			}
			p, denied := principalFor(req, scopeRead)
			if denied != nil {
				return denied, nil, nil
			}
			resp, err := e.Do(ctx, p, engineRequest{Method: http.MethodGet, Path: route})
			if err != nil {
				return toolError("could not reach the sandbox service: %v", err), nil, nil
			}
			if resp.Status != http.StatusOK {
				return sandboxError(resp), nil, nil
			}
			if len(resp.Body) > maxSandboxFileBytes {
				return toolError("%s has more than %d bytes; read parts of it with run_command (head, tail, sed -n)", in.Path, maxSandboxFileBytes), nil, nil
			}
			result := map[string]any{"path": in.Path, "size": len(resp.Body), "encoding": "utf8", "content": string(resp.Body)}
			if !utf8.Valid(resp.Body) {
				result["encoding"], result["content"] = "base64", base64.StdEncoding.EncodeToString(resp.Body)
			}
			text, _ := json.Marshal(result)
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(text)}}}, nil, nil
		})

	mutate(s, e, "write_file", "Write file", "Creates or replaces a file in a sandbox. At most 1 MiB.", scopeWrite, idempotent,
		func(in writeFileInput) (engineRequest, error) {
			route, err := sandboxFilePath(in.SandboxID, in.Path)
			if err != nil {
				return engineRequest{}, err
			}
			content := []byte(in.Content)
			switch in.Encoding {
			case "", "utf8":
			case "base64":
				if content, err = base64.StdEncoding.DecodeString(in.Content); err != nil {
					return engineRequest{}, fmt.Errorf("content is not valid base64: %w", err)
				}
			default:
				return engineRequest{}, fmt.Errorf("encoding %q: want utf8 or base64", in.Encoding)
			}
			if len(content) > maxSandboxFileBytes {
				return engineRequest{}, fmt.Errorf("the file has %d bytes, more than the %d a tool call writes", len(content), maxSandboxFileBytes)
			}
			return engineRequest{Method: http.MethodPut, Path: route, RawBody: bytes.NewReader(content), ContentType: "application/octet-stream"}, nil
		})
}

// sandboxError reports a refusal of the sandbox service with its own message.
func sandboxError(resp *engineResponse) *mcp.CallToolResult {
	return toolError("the sandbox service answered %d: %s", resp.Status, apiErrorMessage(resp.Body))
}

// cutText keeps at most max bytes of s, on a rune boundary, and reports whether it cut.
func cutText(s string, max int) (string, bool) {
	if len(s) <= max {
		return s, false
	}
	return strings.ToValidUTF8(s[:max], ""), true
}
