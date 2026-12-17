// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

// App routes cap the request body (getloopscale/loop-runtime#678) with a buffering middleware
// the API renders beside each route (api/internal/manifests). Until v3.8.0 Traefik's
// buffering also held the whole response, so a streamed answer (Server-Sent Events, an
// agent's tokens) reached the client only when it ended; v3.8.0 adds disableResponseBuffer.
// These tests hold what makes the field work on the cells: a Traefik that knows it, and CRDs
// that know it. A CRD without it drops the field without an error, and the middleware
// buffers the response again.

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// Traefik chart 43.0.0 is the first to ship Traefik v3.8.0 (its Chart.yaml appVersion).
const firstChartWithUnbufferedResponses = 43

var traefikRelease = regexp.MustCompile(`(?m)^  - name: traefik\n(?:    .*\n)*?    chart: traefik/traefik\n    version: (\d+)\.`)

func TestTraefikRunsAReleaseThatStreamsBufferedResponses(t *testing.T) {
	for _, file := range []string{"cell.helmfile.yaml.gotmpl", "core.helmfile.yaml.gotmpl"} {
		raw, err := os.ReadFile(filepath.Join(repoRoot(t), "infra", "helmfile", file))
		if err != nil {
			t.Fatalf("read %s: %v", file, err)
		}
		m := traefikRelease.FindStringSubmatch(string(raw))
		if m == nil {
			t.Fatalf("%s: no traefik release on traefik/traefik", file)
		}
		if major, _ := strconv.Atoi(m[1]); major < firstChartWithUnbufferedResponses {
			t.Errorf("%s: traefik chart %s.x runs a Traefik older than v3.8.0, which buffers every response of app-body-limit", file, m[1])
		}
		release := string(raw)[strings.Index(string(raw), m[0]):]
		if end := strings.Index(release[len(m[0]):], "\n  - name: "); end >= 0 {
			release = release[:len(m[0])+end]
		}
		if !strings.Contains(release, "- kube-system/traefik-crds") {
			t.Errorf("%s: the traefik release does not need kube-system/traefik-crds; Helm never upgrades the CRDs a chart ships, so the middleware CRD would not know disableResponseBuffer", file)
		}
	}
}

// The CRDs are vendored verbatim from the crds/ directory of traefik chart 43.3.0
// (https://traefik.github.io/charts/traefik/traefik-43.3.0.tgz, sha256
// a63ec2d7ab0668a5b1b40271e7e9cf33ff873ab67f3f32f708ccf1165cf84ef0, as the chart index
// lists it). traefik/traefik-crds 1.18.0, the newest separate CRD chart on 2026-12-17, still
// lacks disableResponseBuffer.
var vendoredTraefikCRDs = map[string]string{
	"traefik.io_ingressroutes.yaml":        "f81686702d035ffb472a102cd7a04c61fce510429ae5ebd83fb8c8d00d4ac261",
	"traefik.io_ingressroutetcps.yaml":     "fedb144897fcaf6163ccf8b9f4fe5528ecc39c57dcdbac9feb9c153218e785a0",
	"traefik.io_ingressrouteudps.yaml":     "5cb9ba0bea7555528dc8505f6500180b119aacd5c1e1d91986d4b123e788c565",
	"traefik.io_middlewares.yaml":          "74e5a59b03ab51915e22f7c7476e08612e0b58400193704cc9d0baa3c5fa286e",
	"traefik.io_middlewaretcps.yaml":       "e78d1824cd4a4b491496364bd2bb047b4cb57e653ef9ebb65e3ba51be0bba0ae",
	"traefik.io_serverstransports.yaml":    "3694ae76f4c9dcf9d845b9f19ecc8ba5d781a76f177ae608f71cb94b82d07297",
	"traefik.io_serverstransporttcps.yaml": "17b0ef92b2940390e64f3d6a356a0591f86401afa9ae9831e3e14e2f7f84d445",
	"traefik.io_tlsoptions.yaml":           "edbb6a887961767afa897fbf520877142fe616d65642f8637f90cc381eb85966",
	"traefik.io_tlsstores.yaml":            "3ddff6a866756e159cdeb579827721a44503e236df38c27c0c47ea33de13e09d",
	"traefik.io_traefikservices.yaml":      "b573f0ea4ce8004e571803b6553600bc418c8a27fa4054250d3733f5f8f850bc",
}

func TestTraefikCRDs_AreTheChartsOwnAndKnowUnbufferedResponses(t *testing.T) {
	dir := filepath.Join(repoRoot(t), "infra", "helm", "traefik-crds", "files")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read the vendored CRDs: %v", err)
	}
	if len(entries) != len(vendoredTraefikCRDs) {
		t.Errorf("%d files in %s, want the %d CRDs of the chart", len(entries), dir, len(vendoredTraefikCRDs))
	}
	for name, want := range vendoredTraefikCRDs {
		raw, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Errorf("read %s: %v", name, err)
			continue
		}
		sum := sha256.Sum256(raw)
		if got := hex.EncodeToString(sum[:]); got != want {
			t.Errorf("%s sha256 = %s, want %s (traefik chart 43.3.0)", name, got, want)
		}
		if name == "traefik.io_middlewares.yaml" && !strings.Contains(string(raw), "disableResponseBuffer") {
			t.Error("the Middleware CRD does not know disableResponseBuffer")
		}
	}
}
