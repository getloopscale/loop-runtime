// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
)

// ignoredNote is the file of the probe app the bundle's .dockerignore leaves out of the
// build context: changing it changes the source, and with it the source id the API reuses
// images by, while the build context stays byte for byte the same.
const ignoredNote = "NOTES.txt"

// ProbeAppBundleWithIgnoredNote is ProbeAppBundle with a .dockerignore that leaves NOTES.txt
// out of the build context, and a NOTES.txt holding note. Two bundles with different notes
// are two sources for the API and one build context for BuildKit.
func ProbeAppBundleWithIgnoredNote(project, note string) ([]byte, error) {
	bundle, err := ProbeAppBundle(project)
	if err != nil {
		return nil, err
	}
	return addBundleFiles(bundle, map[string][]byte{
		".dockerignore": []byte(ignoredNote + "\n"),
		ignoredNote:     []byte(note + "\n"),
	})
}

// addBundleFiles returns bundle, a tar.gz, with files added. The entries stay sorted and
// carry no timestamp or owner, as ProbeAppBundle writes them. A file the bundle already has
// is an error.
func addBundleFiles(bundle []byte, files map[string][]byte) ([]byte, error) {
	gz, err := gzip.NewReader(bytes.NewReader(bundle))
	if err != nil {
		return nil, fmt.Errorf("read the bundle: %w", err)
	}
	entries := map[string][]byte{}
	in := tar.NewReader(gz)
	for {
		header, err := in.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("read the bundle: %w", err)
		}
		data, err := io.ReadAll(in)
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", header.Name, err)
		}
		entries[header.Name] = data
	}
	for name, data := range files {
		if _, exists := entries[name]; exists {
			return nil, fmt.Errorf("the bundle already has %s", name)
		}
		entries[name] = data
	}
	names := make([]string, 0, len(entries))
	for name := range entries {
		names = append(names, name)
	}
	sort.Strings(names)
	var out bytes.Buffer
	zw, err := gzip.NewWriterLevel(&out, gzip.BestCompression)
	if err != nil {
		return nil, err
	}
	tw := tar.NewWriter(zw)
	for _, name := range names {
		header := &tar.Header{Name: name, Mode: 0o644, Size: int64(len(entries[name])), Typeflag: tar.TypeReg, Format: tar.FormatPAX}
		if err := tw.WriteHeader(header); err != nil {
			return nil, fmt.Errorf("bundle %s: %w", name, err)
		}
		if _, err := tw.Write(entries[name]); err != nil {
			return nil, fmt.Errorf("bundle %s: %w", name, err)
		}
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// BuildKitStep is one vertex of a BuildKit build in its plain progress output: "#7 [build
// 3/4] RUN ..." names it, and "#7 CACHED" says it was answered from the cache.
type BuildKitStep struct {
	Number string
	Name   string
	Cached bool
}

var (
	buildKitStepName   = regexp.MustCompile(`#([0-9]+) (\[[^\]]+\] .*)$`)
	buildKitStepStatus = regexp.MustCompile(`#([0-9]+) (CACHED|DONE|ERROR|CANCELED)\b`)
	buildKitCacheFrom  = regexp.MustCompile(`#([0-9]+) importing cache manifest from (\S+)`)
	buildKitAnyLine    = regexp.MustCompile(`#([0-9]+) (.*)$`)
)

// lastAttempt is the part of a build's log BuildKit wrote in its last attempt. The workflow
// retries a failed build step, and BuildKit numbers the vertices of each attempt from #1
// again: a header of #1 after #1 has a status starts a new attempt.
func lastAttempt(lines []string) []string {
	start, firstDone := 0, false
	for i, line := range lines {
		if m := buildKitStepStatus.FindStringSubmatch(line); m != nil && m[1] == "1" {
			firstDone = true
			continue
		}
		if m := buildKitAnyLine.FindStringSubmatch(line); m != nil && m[1] == "1" && firstDone && buildKitStepName.MatchString(line) {
			start, firstDone = i, false
		}
	}
	return lines[start:]
}

// BuildKitSteps reads the steps of a build's last attempt from its log lines, in the order
// BuildKit named them. A step is cached when its last status is CACHED. A line may carry a
// prefix (a timestamp, a container name) before the "#".
func BuildKitSteps(lines []string) []BuildKitStep {
	var order []string
	steps := map[string]*BuildKitStep{}
	status := map[string]string{}
	for _, line := range lastAttempt(lines) {
		line = strings.TrimRight(line, "\r\n")
		if m := buildKitStepStatus.FindStringSubmatch(line); m != nil {
			status[m[1]] = m[2]
			continue
		}
		if m := buildKitStepName.FindStringSubmatch(line); m != nil {
			if _, seen := steps[m[1]]; !seen {
				steps[m[1]] = &BuildKitStep{Number: m[1], Name: strings.TrimSpace(m[2])}
				order = append(order, m[1])
			}
		}
	}
	out := make([]BuildKitStep, 0, len(order))
	for _, n := range order {
		step := *steps[n]
		step.Cached = status[n] == "CACHED"
		out = append(out, step)
	}
	return out
}

// BuildStageStep is the step at position i of the build stage ("[build i/n] ...").
func BuildStageStep(steps []BuildKitStep, i int) (BuildKitStep, bool) {
	prefix := fmt.Sprintf("[build %d/", i)
	for _, step := range steps {
		if strings.HasPrefix(step.Name, prefix) {
			return step, true
		}
	}
	return BuildKitStep{}, false
}

// BuildKitCacheImports is every cache reference BuildKit imported in the build's last
// attempt. BuildKit says it imports a cache before it resolves it, so an import counts only
// when its vertex's last status is DONE.
func BuildKitCacheImports(lines []string) []string {
	attempt := lastAttempt(lines)
	status := map[string]string{}
	for _, line := range attempt {
		if m := buildKitStepStatus.FindStringSubmatch(line); m != nil {
			status[m[1]] = m[2]
		}
	}
	var refs []string
	for _, line := range attempt {
		if m := buildKitCacheFrom.FindStringSubmatch(line); m != nil && status[m[1]] == "DONE" {
			refs = append(refs, m[2])
		}
	}
	return refs
}

// AdminBuildLog reads a build's unfiltered log, BuildKit's progress included, through the
// API's admin route at base, authenticated with the operator secret. The public route keeps
// only the pipeline's milestones. A refusal gives the status and the API's answer, never the
// secret.
func AdminBuildLog(ctx context.Context, client *http.Client, base, secret, tenantID, buildID string) ([]string, error) {
	path := "/api/v1/admin/tenants/" + url.PathEscape(tenantID) + "/builds/" + url.PathEscape(buildID) + "/logs?tail=5000"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(base, "/")+path, nil)
	if err != nil {
		return nil, fmt.Errorf("build GET %s: %w", path, err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Service-Auth", secret)
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("GET %s: %w", path, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return nil, fmt.Errorf("GET %s: read the answer: %w", path, err)
	}
	if resp.StatusCode != http.StatusOK {
		answer := strings.TrimSpace(string(raw))
		if secret != "" {
			answer = strings.ReplaceAll(answer, secret, "[redacted]")
		}
		return nil, fmt.Errorf("GET %s answered HTTP %d: %s", path, resp.StatusCode, truncate(answer, 400))
	}
	var answer struct {
		Entries []BuildLogLine `json:"entries"`
	}
	if err := json.Unmarshal(raw, &answer); err != nil {
		return nil, fmt.Errorf("GET %s: the answer is not JSON: %w", path, err)
	}
	lines := make([]string, 0, len(answer.Entries))
	for _, entry := range answer.Entries {
		lines = append(lines, entry.Content)
	}
	return lines, nil
}
