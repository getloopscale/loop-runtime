// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package mcpserver

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"strings"
	"testing"
	"time"

	goJWT "github.com/golang-jwt/jwt/v5"
)

var probeManifest = map[string]any{
	"version": 2,
	"project": "someone-elses-name",
	"services": []any{map[string]any{
		"name": "app", "runtime": "node", "type": "server", "port": 3000,
		"start": "node server.js", "healthcheck": "/",
	}},
}

// uploadedParts reads the multipart body the tool sent to POST /api/v1/source/upload.
func uploadedParts(t *testing.T, call recordedCall) (manifest map[string]any, files map[string]string, order []string) {
	t.Helper()
	_, params, err := mime.ParseMediaType(call.Header.Get("Content-Type"))
	if err != nil {
		t.Fatalf("upload Content-Type %q: %v", call.Header.Get("Content-Type"), err)
	}
	mr := multipart.NewReader(bytes.NewReader(call.Body), params["boundary"])
	files = map[string]string{}
	for {
		part, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		order = append(order, part.FormName())
		raw, _ := io.ReadAll(part)
		switch part.FormName() {
		case "services_json":
			if err := json.Unmarshal(raw, &manifest); err != nil {
				t.Fatalf("services_json is not JSON: %s", raw)
			}
		case "bundle":
			gz, err := gzip.NewReader(bytes.NewReader(raw))
			if err != nil {
				t.Fatalf("bundle is not gzip: %v", err)
			}
			tr := tar.NewReader(gz)
			for {
				h, err := tr.Next()
				if err == io.EOF {
					break
				}
				if err != nil {
					t.Fatal(err)
				}
				data, _ := io.ReadAll(tr)
				files[h.Name] = string(data)
			}
		}
	}
	return manifest, files, order
}

// The answer of an API that takes source archives: the source id is ch- and the
// digest of the archive it stored.
var (
	sourceID     = "ch-" + strings.Repeat("ab", 32)
	uploadAnswer = `{"commit_sha":"` + sourceID + `","source_digest":"` + strings.Repeat("ab", 32) + `","source_size":42,"apps":["app"]}`
)

// The tool submits no build from an upload answer that does not describe the
// archive the API stored: one from an API before source archives, a reference
// that is not ch-<source_digest>, no size or no apps.
func TestDeployFromSourceSubmitsNoBuildFromAnAnswerThatDoesNotPinTheArchive(t *testing.T) {
	digest := strings.Repeat("ab", 32)
	for name, answer := range map[string]string{
		"a commit_sha alone":            `{"commit_sha":"src-123"}`,
		"a reference of another digest": `{"commit_sha":"ch-` + strings.Repeat("cd", 32) + `","source_digest":"` + digest + `","source_size":42,"apps":["app"]}`,
		"no size":                       `{"commit_sha":"ch-` + digest + `","source_digest":"` + digest + `","apps":["app"]}`,
		"no apps":                       `{"commit_sha":"ch-` + digest + `","source_digest":"` + digest + `","source_size":42}`,
		"an app that is null":           `{"commit_sha":"ch-` + digest + `","source_digest":"` + digest + `","source_size":42,"apps":[null]}`,
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			h.engine.on(http.MethodPost, "/api/v1/source/upload", http.StatusOK, answer)
			h.engine.on(http.MethodPost, "/api/v1/builds", http.StatusAccepted, `{"build_id":"b-9"}`)
			cs := h.connect(t, h.issuer.token(t, nil))

			res, text := callTool(t, cs, "deploy_from_source", map[string]any{
				"project": "web", "environment": "production", "manifest": probeManifest,
				"files": []any{map[string]any{"path": "server.js", "content": "console.log('hi')"}},
			})

			if !res.IsError {
				t.Fatalf("deploy_from_source accepted %s: %s", answer, text)
			}
			if calls := h.engine.all(); len(calls) != 1 {
				t.Fatalf("engine calls = %v, want the upload alone", calls)
			}
		})
	}
}

// An agent publishes code it holds in the conversation: the tool bundles the files with
// the manifest, uploads them and builds the services the manifest declares.
func TestDeployFromSourceUploadsTheFilesAndBuildsTheManifestsServices(t *testing.T) {
	h := newHarness(t)
	h.engine.on(http.MethodPost, "/api/v1/source/upload", http.StatusOK, uploadAnswer)
	h.engine.on(http.MethodPost, "/api/v1/builds", http.StatusAccepted, `{"build_id":"b-9","stream_url":"/api/v1/builds/b-9/stream"}`)
	cs := h.connect(t, h.issuer.token(t, nil))

	res, text := callTool(t, cs, "deploy_from_source", map[string]any{
		"project": "web", "environment": "production", "manifest": probeManifest,
		"files": []any{
			map[string]any{"path": "server.js", "content": "console.log('hi')"},
			map[string]any{"path": "public/logo.bin", "content": base64.StdEncoding.EncodeToString([]byte{0, 1, 2}), "encoding": "base64"},
		},
	})
	if res.IsError {
		t.Fatalf("deploy_from_source failed: %s", text)
	}
	if !strings.Contains(text, `"build_id":"b-9"`) || !strings.Contains(text, sourceID) {
		t.Errorf("result = %s, want the build id and the source id", text)
	}

	calls := h.engine.all()
	if len(calls) != 2 || calls[0].Path != "/api/v1/source/upload" || calls[1].Path != "/api/v1/builds" {
		t.Fatalf("engine calls = %v", calls)
	}
	manifest, files, order := uploadedParts(t, calls[0])
	if strings.Join(order, ",") != "services_json,bundle" {
		t.Errorf("parts = %v, want services_json before bundle (the API refuses another order)", order)
	}
	if manifest["project"] != "web" {
		t.Errorf("manifest project = %v, want the tool's project: the API files the source under it", manifest["project"])
	}
	if files["server.js"] != "console.log('hi')" || files["public/logo.bin"] != "\x00\x01\x02" {
		t.Errorf("bundle files = %q", files)
	}
	if files[".loopzero/services.json"] == "" {
		t.Error("the bundle carries no .loopzero/services.json")
	}

	var build map[string]any
	if err := json.Unmarshal(calls[1].Body, &build); err != nil {
		t.Fatal(err)
	}
	if build["project_id"] != "web" || build["environment"] != "production" || build["commit_sha"] != sourceID {
		t.Errorf("build request = %v", build)
	}
	apps, _ := build["apps"].([]any)
	if len(apps) != 1 {
		t.Fatalf("build apps = %v, want the manifest's one service", build["apps"])
	}
	app := apps[0].(map[string]any)
	if app["name"] != "app" || app["runtime"] != "node" || app["type"] != "server" || app["port"] != float64(3000) || app["start"] != "node server.js" {
		t.Errorf("build app = %v", app)
	}
	// The platform probes the path the manifest declares (#404); a build app
	// without it would be probed on /health.
	if app["healthcheck"] != "/" {
		t.Errorf("build app healthcheck = %v, want the manifest's /", app["healthcheck"])
	}
	if calls[1].Header.Get("Idempotency-Key") == "" {
		t.Error("the build was submitted without an Idempotency-Key")
	}
}

func TestDeployFromSourceRefusesWhatItCannotBundle(t *testing.T) {
	h := newHarness(t)
	cs := h.connect(t, h.issuer.token(t, nil))
	big := strings.Repeat("a", maxSourceBytes+1)
	cases := map[string]map[string]any{
		"parent path":          {"files": []any{map[string]any{"path": "../etc/passwd", "content": "x"}}},
		"absolute path":        {"files": []any{map[string]any{"path": "/etc/passwd", "content": "x"}}},
		"duplicate path":       {"files": []any{map[string]any{"path": "a.js", "content": "x"}, map[string]any{"path": "./a.js", "content": "y"}}},
		"bad base64":           {"files": []any{map[string]any{"path": "a.bin", "content": "%%%", "encoding": "base64"}}},
		"unknown encoding":     {"files": []any{map[string]any{"path": "a.js", "content": "x", "encoding": "hex"}}},
		"too large":            {"files": []any{map[string]any{"path": "a.js", "content": big}}},
		"no files":             {"files": []any{}},
		"no services":          {"files": []any{map[string]any{"path": "a.js", "content": "x"}}, "manifest": map[string]any{"version": 2, "services": []any{}}},
		"service without name": {"files": []any{map[string]any{"path": "a.js", "content": "x"}}, "manifest": map[string]any{"version": 2, "services": []any{map[string]any{"runtime": "node"}}}},
	}
	for name, args := range cases {
		t.Run(name, func(t *testing.T) {
			full := map[string]any{"project": "web", "manifest": probeManifest}
			for k, v := range args {
				full[k] = v
			}
			res, text := callTool(t, cs, "deploy_from_source", full)
			if !res.IsError {
				t.Errorf("accepted: %s", text)
			}
		})
	}
	if h.engine.count() != 0 {
		t.Errorf("the engine was called %d times for refused input", h.engine.count())
	}
}

func TestDeployFromSourceNeedsTheWriteScope(t *testing.T) {
	h := newHarness(t)
	cs := h.connect(t, h.issuer.token(t, func(c goJWT.MapClaims) { c["scp"] = []string{"platform.read"} }))
	res, text := callTool(t, cs, "deploy_from_source", map[string]any{
		"project": "web", "manifest": probeManifest,
		"files": []any{map[string]any{"path": "a.js", "content": "x"}},
	})
	if !res.IsError || !strings.Contains(text, "platform.write") {
		t.Errorf("isError=%v text=%q", res.IsError, text)
	}
	if h.engine.count() != 0 {
		t.Error("the engine was called without the scope")
	}
}

// The API serves runtime logs only as a server-sent event stream that does not end. The
// tool reads it for a bounded time and returns the lines that arrived.
func TestRuntimeLogsReturnTheLinesOfABoundedRead(t *testing.T) {
	h := newHarness(t)
	h.engine.onStream(http.MethodGet, "/api/v1/projects/web/logs/stream",
		"event: log\ndata: {\"line\":\"GET /health marker=one\"}\n\n"+
			"event: log\ndata: {\"line\":\"GET /other\"}\n\n"+
			": keepalive\n\n"+
			"event: log\ndata: {\"line\":\"GET /health marker=two\"}\n\n")
	cs := h.connect(t, h.issuer.token(t, nil))

	start := time.Now()
	res, text := callTool(t, cs, "get_runtime_logs", map[string]any{
		"project": "web", "environment": "production", "since": "10m", "wait_seconds": 1, "contains": "marker=",
	})
	if res.IsError {
		t.Fatalf("get_runtime_logs failed: %s", text)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("the call took %v; the read must stop at wait_seconds", elapsed)
	}
	if !strings.Contains(text, "marker=one") || !strings.Contains(text, "marker=two") || strings.Contains(text, "/other") || strings.Contains(text, "keepalive") {
		t.Errorf("logs = %s", text)
	}
	call := h.engine.last(t)
	if !strings.Contains(call.RawQuery, "env=production") || !strings.Contains(call.RawQuery, "since=10m") {
		t.Errorf("query = %s", call.RawQuery)
	}
	if call.Header.Get("X-Loop-Runtime-Signature") == "" {
		t.Error("the stream request was not signed")
	}
}

func TestRuntimeLogsStopAtMaxLines(t *testing.T) {
	h := newHarness(t)
	var body strings.Builder
	for i := 0; i < 50; i++ {
		body.WriteString("data: {\"line\":\"line\"}\n\n")
	}
	h.engine.onStream(http.MethodGet, "/api/v1/projects/web/logs/stream", body.String())
	cs := h.connect(t, h.issuer.token(t, nil))
	res, text := callTool(t, cs, "get_runtime_logs", map[string]any{"project": "web", "max_lines": 3, "wait_seconds": 10})
	if res.IsError {
		t.Fatalf("failed: %s", text)
	}
	var out struct {
		Lines []string `json:"lines"`
	}
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatalf("result is not JSON: %s", text)
	}
	if len(out.Lines) != 3 {
		t.Errorf("%d lines, want 3", len(out.Lines))
	}
}

func TestRuntimeLogsPassTheAPIsRefusalThrough(t *testing.T) {
	h := newHarness(t)
	h.engine.on(http.MethodGet, "/api/v1/projects/web/logs/stream", http.StatusNotFound, `{"error":{"code":"NOT_FOUND","message":"project web not found"}}`)
	cs := h.connect(t, h.issuer.token(t, nil))
	res, text := callTool(t, cs, "get_runtime_logs", map[string]any{"project": "web", "wait_seconds": 1})
	if !res.IsError || !strings.Contains(text, "404") || !strings.Contains(text, "project web not found") {
		t.Errorf("isError=%v text=%q", res.IsError, text)
	}
}

// An app writes what it wants to its log, so a read keeps a bounded number of bytes whatever
// the lines are: the pod has 128Mi, and any token with platform.read can call the tool.
func TestRuntimeLogsBoundTheBytesTheyKeep(t *testing.T) {
	h := newHarness(t)
	// 100 lines of 20 KiB: each is cut to maxLogLineBytes, and the cut lines still pass maxLogBytes.
	long := strings.Repeat("x", 20<<10)
	var body strings.Builder
	for i := 0; i < 100; i++ {
		body.WriteString("data: " + long + "\n\n")
	}
	h.engine.onStream(http.MethodGet, "/api/v1/projects/web/logs/stream", body.String())
	cs := h.connect(t, h.issuer.token(t, nil))
	res, text := callTool(t, cs, "get_runtime_logs", map[string]any{"project": "web", "max_lines": 1000, "wait_seconds": 10})
	if res.IsError {
		t.Fatalf("failed: %s", text)
	}
	if len(text) > maxLogBytes+64<<10 {
		t.Errorf("the result has %d bytes, want at most about %d", len(text), maxLogBytes)
	}
	var out struct {
		Lines     []string `json:"lines"`
		Truncated bool     `json:"truncated"`
	}
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatalf("result is not JSON: %.200s", text)
	}
	if !out.Truncated || len(out.Lines) == 0 {
		t.Errorf("truncated=%v with %d lines, want a truncated non-empty read", out.Truncated, len(out.Lines))
	}
	for _, line := range out.Lines {
		if len(line) > maxLogLineBytes+64 {
			t.Errorf("a line kept %d bytes, want at most about %d", len(line), maxLogLineBytes)
		}
	}
}

// A line longer than the stream reader's buffer is cut, not an error that loses the read.
func TestRuntimeLogsSurviveALineLongerThanTheReadBuffer(t *testing.T) {
	h := newHarness(t)
	h.engine.onStream(http.MethodGet, "/api/v1/projects/web/logs/stream",
		"data: "+strings.Repeat("y", 3<<20)+"\n\n"+"data: after marker=ok\n\n")
	cs := h.connect(t, h.issuer.token(t, nil))
	res, text := callTool(t, cs, "get_runtime_logs", map[string]any{"project": "web", "wait_seconds": 2})
	if res.IsError {
		t.Fatalf("failed: %.300s", text)
	}
	if !strings.Contains(text, "marker=ok") {
		t.Errorf("the line after the long one was lost: %.300s", text)
	}
}

// The schema promises production when environment is left out, and the API's log stream
// refuses a request without env, so the tool fills it in.
func TestRuntimeLogsDefaultToProduction(t *testing.T) {
	h := newHarness(t)
	h.engine.onStream(http.MethodGet, "/api/v1/projects/web/logs/stream", "data: hello\n\n")
	cs := h.connect(t, h.issuer.token(t, nil))
	if res, text := callTool(t, cs, "get_runtime_logs", map[string]any{"project": "web", "wait_seconds": 1}); res.IsError {
		t.Fatalf("get_runtime_logs: %s", text)
	}
	if q := h.engine.last(t).RawQuery; !strings.Contains(q, "env=production") {
		t.Errorf("query = %q, want env=production", q)
	}
}

// An agent reads only the tool description before its first deploy. It must learn the
// manifest fields the API requires and that healthcheck is the path the platform probes (#404).
func TestDeployFromSourceTellsTheAgentWhatTheAPIRequires(t *testing.T) {
	h := newHarness(t)
	cs := h.connect(t, h.issuer.token(t, nil))
	res, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var text string
	for _, tool := range res.Tools {
		if tool.Name == "deploy_from_source" {
			raw, _ := json.Marshal(tool)
			text = string(raw)
		}
	}
	for _, want := range []string{"healthcheck", "proxy", "dev", "cors", "passSetCookie"} {
		if !strings.Contains(text, want) {
			t.Errorf("deploy_from_source never mentions %q", want)
		}
	}
	// Before #404 the description told agents the platform ignored healthcheck.
	if strings.Contains(text, "whatever healthcheck says") {
		t.Error("deploy_from_source still says the platform ignores healthcheck")
	}
}
