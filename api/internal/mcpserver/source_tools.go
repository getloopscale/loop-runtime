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
	"fmt"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"path"
	"sort"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/getloopscale/loop-runtime/pkg/sourceupload"
)

// Limits of deploy_from_source. A tool call carries the whole source in one message, so
// it fits apps an agent writes in a conversation; a larger codebase deploys from GitHub.
// The SDK refuses a request body over 4 MiB (mcp.DefaultMaxRequestBodyBytes) before any
// tool runs, and base64 grows binary files by a third, so 2 MiB of decoded files leaves
// room for the encoding and the JSON around it.
const (
	maxSourceFiles = 500
	maxSourceBytes = 2 << 20
)

// manifestPath is where the CLI keeps services.json inside a project, and where the build
// reads it from the bundle.
const manifestPath = ".loopzero/services.json"

// Bounds of get_runtime_logs.
const (
	defaultLogWait  = 5
	maxLogWait      = 30
	defaultLogLines = 200
	maxLogLines     = 1000
	// maxLogLineBytes cuts each line; maxLogBytes bounds what one call keeps in memory and
	// returns, whatever the app writes to its log.
	maxLogLineBytes = 8 << 10
	maxLogBytes     = 512 << 10
)

type sourceFile struct {
	Path     string `json:"path" jsonschema:"path relative to the project root, with forward slashes"`
	Content  string `json:"content" jsonschema:"file content: text as is, or base64 when encoding is base64"`
	Encoding string `json:"encoding,omitempty" jsonschema:"utf8 (default) or base64 for binary files"`
}

type manifestService struct {
	Name    string `json:"name"`
	Type    string `json:"type"`
	Runtime string `json:"runtime"`
	Port    int    `json:"port"`
	Start   string `json:"start"`
	// Healthcheck is the path the platform probes; the build carries it (#404).
	Healthcheck string `json:"healthcheck"`
}

// bundleSource validates the files and writes a tar.gz of them with the manifest at
// manifestPath. Entries are sorted and carry no time or owner, so the same files give the
// same bytes and the API can reuse the image of a source it already built.
func bundleSource(files []sourceFile, manifest []byte) ([]byte, error) {
	decoded, err := decodeFiles(files, "per deploy", "deploy a larger project from GitHub")
	if err != nil {
		return nil, err
	}
	contents := map[string][]byte{}
	for _, f := range decoded {
		contents[f.path] = f.content
	}
	contents[manifestPath] = manifest

	names := make([]string, 0, len(contents))
	for name := range contents {
		names = append(names, name)
	}
	sort.Strings(names)
	var out bytes.Buffer
	gz, err := gzip.NewWriterLevel(&out, gzip.BestCompression)
	if err != nil {
		return nil, err
	}
	tw := tar.NewWriter(gz)
	for _, name := range names {
		data := contents[name]
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(data)), Typeflag: tar.TypeReg, Format: tar.FormatPAX}); err != nil {
			return nil, err
		}
		if _, err := tw.Write(data); err != nil {
			return nil, err
		}
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	if err := gz.Close(); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

type decodedFile struct {
	path    string
	content []byte
}

// decodeFiles checks and decodes the files of one tool call, in the order given: each
// path is relative, without "..", backslashes or a duplicate, and the files fit
// maxSourceFiles and maxSourceBytes. per and larger finish the messages of the two bounds.
func decodeFiles(files []sourceFile, per, larger string) ([]decodedFile, error) {
	if len(files) == 0 {
		return nil, errEmpty("files")
	}
	if len(files) > maxSourceFiles {
		return nil, fmt.Errorf("%d files; at most %d %s", len(files), maxSourceFiles, per)
	}
	seen := map[string]bool{}
	out := make([]decodedFile, 0, len(files))
	total := 0
	for _, f := range files {
		name := path.Clean(strings.TrimPrefix(f.Path, "./"))
		if f.Path == "" || strings.HasPrefix(f.Path, "/") || name == "." || name == ".." || strings.HasPrefix(name, "../") || strings.Contains(f.Path, "\\") {
			return nil, fmt.Errorf("file path %q must be relative to the root, without .. or backslashes", f.Path)
		}
		if seen[name] {
			return nil, fmt.Errorf("file %q appears twice", name)
		}
		seen[name] = true
		var data []byte
		switch f.Encoding {
		case "", "utf8":
			data = []byte(f.Content)
		case "base64":
			raw, err := base64.StdEncoding.DecodeString(f.Content)
			if err != nil {
				return nil, fmt.Errorf("file %q is not valid base64: %w", name, err)
			}
			data = raw
		default:
			return nil, fmt.Errorf("file %q: encoding %q is not utf8 or base64", name, f.Encoding)
		}
		total += len(data)
		if total > maxSourceBytes {
			return nil, fmt.Errorf("the files add up to more than %d bytes; %s", maxSourceBytes, larger)
		}
		out = append(out, decodedFile{path: name, content: data})
	}
	return out, nil
}

// projectManifest sets the manifest's project to project, since the API files a source
// under the project its manifest names, and reads the services the build deploys.
func projectManifest(manifest map[string]any, project string) ([]byte, []map[string]any, error) {
	if manifest == nil {
		return nil, nil, errEmpty("manifest")
	}
	manifest["project"] = project
	raw, err := json.Marshal(manifest)
	if err != nil {
		return nil, nil, fmt.Errorf("manifest: %w", err)
	}
	var parsed struct {
		Services []manifestService `json:"services"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, nil, fmt.Errorf("manifest services: %w", err)
	}
	if len(parsed.Services) == 0 {
		return nil, nil, fmt.Errorf("the manifest declares no services")
	}
	apps := make([]map[string]any, 0, len(parsed.Services))
	for i, svc := range parsed.Services {
		if svc.Name == "" {
			return nil, nil, fmt.Errorf("manifest service %d has no name", i)
		}
		app := map[string]any{"name": svc.Name}
		for key, value := range map[string]string{"type": svc.Type, "runtime": svc.Runtime, "start": svc.Start, "healthcheck": svc.Healthcheck} {
			if value != "" {
				app[key] = value
			}
		}
		if svc.Port > 0 {
			app["port"] = svc.Port
		}
		apps = append(apps, app)
	}
	return raw, apps, nil
}

func multipartSource(manifest, bundle []byte) (*bytes.Buffer, string, error) {
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	// The API reads services_json before the bundle and refuses another order.
	for _, part := range []struct {
		field, filename, contentType string
		data                         []byte
	}{
		{"services_json", "services.json", "application/json", manifest},
		{"bundle", "bundle.tar.gz", "application/octet-stream", bundle},
	} {
		header := textproto.MIMEHeader{}
		header.Set("Content-Disposition", fmt.Sprintf(`form-data; name=%q; filename=%q`, part.field, part.filename))
		header.Set("Content-Type", part.contentType)
		w, err := form.CreatePart(header)
		if err != nil {
			return nil, "", err
		}
		if _, err := w.Write(part.data); err != nil {
			return nil, "", err
		}
	}
	if err := form.Close(); err != nil {
		return nil, "", err
	}
	return &body, form.FormDataContentType(), nil
}

func registerSourceTools(s *mcp.Server, e *Engine) {
	type deployFromSource struct {
		Project     string         `json:"project" jsonschema:"project name; create it first with create_project"`
		Environment string         `json:"environment,omitempty" jsonschema:"environment name; defaults to production"`
		Manifest    map[string]any `json:"manifest" jsonschema:"the services.json of the project: {\"version\": 2, \"services\": [...]}; each service needs name, runtime (node or python), type (server, worker or frontend), port, start, dev (the local start command), proxy (a path such as /web), cors and passSetCookie (booleans) and healthcheck; its project is set to the project above"`
		Files       []sourceFile   `json:"files" jsonschema:"every file of the app; at most 500 files and 2 MiB"`
	}
	mcp.AddTool(s, &mcp.Tool{
		Name:  "deploy_from_source",
		Title: "Deploy from source",
		Description: "Uploads the app's files with its services.json, then builds and deploys them to an environment. " +
			"A server must answer GET on its healthcheck path (such as /health) with 200: the platform probes that path, and an app that does not answer it never becomes ready. " +
			"Returns the build id; follow it with get_build until it ends, then get_project_status for the public URL. " +
			"For a project connected to GitHub, pushing to its branch deploys instead.",
		Annotations: additive,
	}, func(ctx context.Context, req *mcp.CallToolRequest, in deployFromSource) (*mcp.CallToolResult, any, error) {
		p, denied := principalFor(req, scopeWrite)
		if denied != nil {
			return denied, nil, nil
		}
		if in.Project == "" {
			return toolError("%v", errEmpty("project")), nil, nil
		}
		environment := in.Environment
		if environment == "" {
			environment = "production"
		}
		manifest, apps, err := projectManifest(in.Manifest, in.Project)
		if err != nil {
			return toolError("%v", err), nil, nil
		}
		bundle, err := bundleSource(in.Files, manifest)
		if err != nil {
			return toolError("%v", err), nil, nil
		}
		body, contentType, err := multipartSource(manifest, bundle)
		if err != nil {
			return toolError("could not encode the upload: %v", err), nil, nil
		}
		upload, err := e.Do(ctx, p, engineRequest{Method: http.MethodPost, Path: "/api/v1/source/upload", RawBody: body, ContentType: contentType})
		if err != nil {
			return toolError("could not reach the LoopScale API: %v", err), nil, nil
		}
		if upload.Status < 200 || upload.Status > 299 {
			return engineResult(upload), nil, nil
		}
		// A build names only a source the answer pins: ch- and the digest of the
		// archive the API stored, with its size and apps.
		sourceID, err := sourceupload.CheckAnswer(upload.Body)
		if err != nil {
			return toolError("no build was submitted: %v", err), nil, nil
		}
		build, err := e.Do(ctx, p, engineRequest{
			Method: http.MethodPost, Path: "/api/v1/builds", IdempotencyKey: newIdempotencyKey(),
			Body: map[string]any{"project_id": in.Project, "environment": environment, "commit_sha": sourceID, "apps": apps},
		})
		if err != nil {
			return toolError("the source %s was uploaded, but the build could not be submitted: %v", sourceID, err), nil, nil
		}
		if build.Status < 200 || build.Status > 299 {
			return engineResult(build), nil, nil
		}
		var answer map[string]any
		if err := json.Unmarshal(build.Body, &answer); err != nil {
			return toolError("unreadable build answer: %v", err), nil, nil
		}
		answer["source_id"] = sourceID
		out, _ := json.Marshal(answer)
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(out)}}}, nil, nil
	})

	type runtimeLogs struct {
		Project     string `json:"project" jsonschema:"project name"`
		Environment string `json:"environment,omitempty" jsonschema:"environment name; defaults to production"`
		Since       string `json:"since,omitempty" jsonschema:"how far back to start, such as 5m or 1h; defaults to the API's own window"`
		Contains    string `json:"contains,omitempty" jsonschema:"return only lines that contain this text"`
		WaitSeconds int    `json:"wait_seconds,omitempty" jsonschema:"how long to wait for lines, 1 to 30; defaults to 5"`
		MaxLines    int    `json:"max_lines,omitempty" jsonschema:"stop after this many lines, 1 to 1000; defaults to 200"`
	}
	mcp.AddTool(s, &mcp.Tool{
		Name:        "get_runtime_logs",
		Title:       "Get runtime logs",
		Description: "Returns the log lines the running apps of a project environment wrote, reading the live stream for up to wait_seconds.",
		Annotations: readOnly,
	}, func(ctx context.Context, req *mcp.CallToolRequest, in runtimeLogs) (*mcp.CallToolResult, any, error) {
		p, denied := principalFor(req, scopeRead)
		if denied != nil {
			return denied, nil, nil
		}
		route, err := enginePath("projects", in.Project, "logs", "stream")
		if err != nil {
			return toolError("%v", err), nil, nil
		}
		q := url.Values{}
		env := in.Environment
		if env == "" {
			env = "production"
		}
		q.Set("env", env)
		setIf(q, "since", in.Since)
		wait := clamp(in.WaitSeconds, defaultLogWait, maxLogWait)
		limit := clamp(in.MaxLines, defaultLogLines, maxLogLines)
		readCtx, cancel := context.WithTimeout(ctx, time.Duration(wait)*time.Second)
		defer cancel()
		lines := []string{}
		kept, truncated := 0, false
		resp, err := e.Stream(readCtx, p, engineRequest{Path: route, Query: q}, func(data string) bool {
			if in.Contains != "" && !strings.Contains(data, in.Contains) {
				return true
			}
			if len(data) > maxLogLineBytes {
				data = strings.ToValidUTF8(data[:maxLogLineBytes], "") + fmt.Sprintf(" [line cut at %d bytes]", maxLogLineBytes)
			}
			if kept+len(data) > maxLogBytes {
				truncated = true
				return false
			}
			kept += len(data)
			lines = append(lines, data)
			return len(lines) < limit
		})
		if err != nil {
			return toolError("could not read the logs: %v", err), nil, nil
		}
		if resp.Status != http.StatusOK {
			return engineResult(resp), nil, nil
		}
		out, _ := json.Marshal(map[string]any{"lines": lines, "count": len(lines), "waited_seconds": wait, "truncated": truncated})
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(out)}}}, nil, nil
	})
}

// clamp returns v within 1..max, or def when v is not set.
func clamp(v, def, max int) int {
	switch {
	case v <= 0:
		return def
	case v > max:
		return max
	}
	return v
}
