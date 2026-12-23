// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package sourceupload is the client side of the source upload and build
// submission contract of the API (POST /api/v1/source/upload, then
// POST /api/v1/builds), for the clients that live outside the API module: the
// load and capacity benches. The API's own tests run it against the real
// handlers, so a change of the contract breaks them there first.
package sourceupload

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"regexp"
)

// Service is one service of a project, as services.json declares it and as
// the build of that project names it.
type Service struct {
	Name    string
	Runtime string // "node" or "python"
	Type    string // "server" or "worker"; empty means server
	Port    int
	Start   string // the command the canonical image runs
	Path    string // the app's directory in a monorepo; empty for the root
	// Build is the build mode ("dockerfile", "buildpack" or "custom"), as
	// services.json and the build request name it; empty leaves it to the API.
	Build string
	// Health is the path the pods probe; empty means /health.
	Health string
}

func (s Service) health() string {
	if s.Health == "" {
		return "/health"
	}
	return s.Health
}

// ServicesJSON renders the services.json (version 2) of project.
func ServicesJSON(project string, services []Service) ([]byte, error) {
	type entry struct {
		Name          string `json:"name"`
		Runtime       string `json:"runtime"`
		Type          string `json:"type,omitempty"`
		Port          int    `json:"port"`
		Proxy         string `json:"proxy"`
		Dev           string `json:"dev"`
		Build         string `json:"build,omitempty"`
		Start         string `json:"start"`
		Healthcheck   string `json:"healthcheck"`
		CORS          bool   `json:"cors"`
		PassSetCookie bool   `json:"passSetCookie"`
	}
	entries := make([]entry, 0, len(services))
	for _, s := range services {
		entries = append(entries, entry{
			Name: s.Name, Runtime: s.Runtime, Type: s.Type, Port: s.Port,
			Proxy: "/" + s.Name, Dev: s.Start, Build: s.Build, Start: s.Start, Healthcheck: s.health(),
		})
	}
	return json.Marshal(struct {
		Version  int     `json:"version"`
		Project  string  `json:"project"`
		Services []entry `json:"services"`
	}{2, project, entries})
}

// BuildApps renders the apps of a build request for services.
func BuildApps(services []Service) []map[string]any {
	apps := make([]map[string]any, 0, len(services))
	for _, s := range services {
		app := map[string]any{"name": s.Name, "runtime": s.Runtime, "start": s.Start, "healthcheck": s.health()}
		if s.Type != "" {
			app["type"] = s.Type
		}
		if s.Port != 0 {
			app["port"] = s.Port
		}
		if s.Build != "" {
			app["build"] = s.Build
		}
		if s.Path != "" {
			app["path"] = s.Path
		}
		apps = append(apps, app)
	}
	return apps
}

// Upload posts services.json and then the tar.gz bundle, in that order, to
// POST /api/v1/source/upload, with auth applied to the request, and returns
// the commit SHA the API recorded the source under. Any answer but 200 is an
// error that carries the API's body.
func Upload(ctx context.Context, client *http.Client, apiURL string, auth func(*http.Request), servicesJSON, bundle []byte) (string, error) {
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	if err := writer.WriteField("services_json", string(servicesJSON)); err != nil {
		return "", fmt.Errorf("write services_json: %w", err)
	}
	part, err := writer.CreateFormFile("bundle", "source.tar.gz")
	if err != nil {
		return "", fmt.Errorf("create bundle part: %w", err)
	}
	if _, err := part.Write(bundle); err != nil {
		return "", fmt.Errorf("write bundle part: %w", err)
	}
	if err := writer.Close(); err != nil {
		return "", fmt.Errorf("close multipart body: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, apiURL+"/api/v1/source/upload", &body)
	if err != nil {
		return "", err
	}
	auth(req)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("upload: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", fmt.Errorf("read upload response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("upload HTTP %d: %s", resp.StatusCode, raw)
	}
	return CheckAnswer(raw)
}

// CheckAnswer returns the source id of an upload answer that describes the
// archive the API stored: commit_sha is "ch-" and source_digest, the digest 64
// lowercase hex, source_size a positive integer and apps a list of names. Any
// other answer is an error, so no build names a source the answer does not
// pin: an API from before source archives answers with a commit_sha alone.
func CheckAnswer(raw []byte) (string, error) {
	var out struct {
		CommitSHA    string     `json:"commit_sha"`
		SourceDigest string     `json:"source_digest"`
		SourceSize   *int64     `json:"source_size"`
		Apps         *[]*string `json:"apps"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", fmt.Errorf("upload answer %q is not the stored archive's description: %w", raw, err)
	}
	switch {
	case out.CommitSHA == "":
		return "", fmt.Errorf("upload answered no commit_sha: %q", raw)
	case !sha256Hex.MatchString(out.SourceDigest):
		return "", fmt.Errorf("upload answer %q names no archive digest: the API does not take source archives", raw)
	case out.CommitSHA != "ch-"+out.SourceDigest:
		return "", fmt.Errorf("upload answer %q: commit_sha is not ch-<source_digest>", raw)
	case out.SourceSize == nil || *out.SourceSize <= 0:
		return "", fmt.Errorf("upload answer %q: source_size is not a positive size", raw)
	case out.Apps == nil:
		return "", fmt.Errorf("upload answer %q lists no apps", raw)
	}
	// encoding/json reads a null item as the empty string: a pointer tells
	// the two apart.
	for _, app := range *out.Apps {
		if app == nil {
			return "", fmt.Errorf("upload answer %q lists an app that is not a name", raw)
		}
	}
	return out.CommitSHA, nil
}

var sha256Hex = regexp.MustCompile(`^[0-9a-f]{64}$`)
