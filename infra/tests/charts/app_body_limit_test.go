// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package charts

// App routes cap the request body (getloopscale/loop-runtime#678). The cap is Traefik's
// buffering middleware, which until v3.8.0 also held the whole response, so a streamed answer
// (Server-Sent Events, an agent's tokens) reached the client only when it ended. v3.8.0 adds
// disableResponseBuffer (traefik/traefik#13029). These tests hold the three things that make
// the cap safe on app routes: the middleware streams the response, its cap is not below what
// the API accepts, and the cells run a Traefik and CRDs that know the field. A CRD without it
// drops the field without an error, and the middleware buffers again.

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

type bufferingMiddleware struct {
	Metadata struct {
		Name string `json:"name"`
	} `json:"metadata"`
	Spec struct {
		Buffering *struct {
			MaxRequestBodyBytes   int64 `json:"maxRequestBodyBytes"`
			MaxResponseBodyBytes  int64 `json:"maxResponseBodyBytes"`
			DisableResponseBuffer bool  `json:"disableResponseBuffer"`
			DisableRequestBuffer  bool  `json:"disableRequestBuffer"`
		} `json:"buffering"`
	} `json:"spec"`
}

func appBodyLimit(t *testing.T) bufferingMiddleware {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(repoRoot(t), "infra", "helm", "traefik", "middlewares.yaml"))
	if err != nil {
		t.Fatalf("read middlewares: %v", err)
	}
	for _, doc := range strings.Split(string(raw), "\n---") {
		var mw bufferingMiddleware
		if err := yaml.Unmarshal([]byte(doc), &mw); err != nil {
			t.Fatalf("decode a middleware: %v", err)
		}
		if mw.Metadata.Name == "app-body-limit" {
			return mw
		}
	}
	t.Fatal("infra/helm/traefik/middlewares.yaml has no app-body-limit middleware")
	return bufferingMiddleware{}
}

// sourceUploadLimit is SOURCE_MAX_BUNDLE_SIZE's default in api/internal/config/config.go.
func sourceUploadLimit(t *testing.T) int64 {
	t.Helper()
	cfg, err := os.ReadFile(filepath.Join(repoRoot(t), "api", "internal", "config", "config.go"))
	if err != nil {
		t.Fatalf("read config: %v", err)
	}
	m := regexp.MustCompile(`"SOURCE_MAX_BUNDLE_SIZE",\s*(\d+)\s*\*\s*(\d+)\s*\*\s*(\d+)`).FindStringSubmatch(string(cfg))
	if m == nil {
		t.Fatal("could not read the SOURCE_MAX_BUNDLE_SIZE default from config.go")
	}
	product := int64(1)
	for _, f := range m[1:] {
		n, _ := strconv.ParseInt(f, 10, 64)
		product *= n
	}
	return product
}

func TestAppBodyLimit_StreamsTheResponseAndCapsTheRequest(t *testing.T) {
	mw := appBodyLimit(t)
	b := mw.Spec.Buffering
	if b == nil {
		t.Fatal("app-body-limit is not a buffering middleware")
	}
	if !b.DisableResponseBuffer {
		t.Error("app-body-limit buffers the response: a streamed answer would reach the client only when it ends")
	}
	if b.DisableRequestBuffer {
		t.Error("app-body-limit streams the request, so a body over the cap is cut mid-way instead of refused with 413")
	}
	if b.MaxResponseBodyBytes != 0 {
		t.Errorf("app-body-limit caps responses at %d bytes; apps answer what they answer", b.MaxResponseBodyBytes)
	}
	if limit := sourceUploadLimit(t); b.MaxRequestBodyBytes < limit {
		t.Errorf("app-body-limit caps the body at %d bytes, below the %d the API accepts for a source upload", b.MaxRequestBodyBytes, limit)
	}
}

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
