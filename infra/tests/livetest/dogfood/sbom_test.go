// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package dogfood

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

func TestSBOMOfAppFindsTheApp(t *testing.T) {
	sboms := []AppSBOM{{AppName: "api", Status: "ready"}, {AppName: "worker", Status: "pending"}}
	if got, ok := SBOMOfApp(sboms, "worker"); !ok || got.Status != "pending" {
		t.Errorf("SBOMOfApp(worker) = %+v, %v", got, ok)
	}
	if _, ok := SBOMOfApp(sboms, "ghost"); ok {
		t.Error("SBOMOfApp found an app the build does not have")
	}
}

// A download path that is not the builds API's is refused before any request: the engine
// sends its token with every request.
func TestDownloadSBOMRefusesAPathOutsideTheBuildsAPI(t *testing.T) {
	e := &Engine{base: "http://127.0.0.1:1/engine"}
	if _, err := e.DownloadSBOM(context.Background(), "https://elsewhere.test/x"); err == nil {
		t.Error("DownloadSBOM accepted a path outside the builds API")
	}
}

// cycloneDXOfSize is a CycloneDX document of n components that is at least size bytes long.
func cycloneDXOfSize(size, n int) string {
	pad := strings.Repeat("x", size/n+1)
	components := make([]string, n)
	for i := range components {
		components[i] = `{"type":"library","name":"` + pad + `"}`
	}
	return `{"bomFormat":"CycloneDX","components":[` + strings.Join(components, ",") + `]}`
}

// The SBOM of an app built from a full base image, such as node:22, passes the 4 MiB the
// engine reads of an API answer: it downloads whole, so the journey reads every component.
func TestDownloadSBOMReadsADocumentPastTheAnswerLimit(t *testing.T) {
	stub, env := newEngineStub(t)
	const path = "/api/v1/builds/build-1/sbom/app/download"
	stub.answers["GET /engine"+path] = stubAnswer{200, cycloneDXOfSize(6<<20, 1000)}

	bom, err := NewEngine(env, "token-1").DownloadSBOM(context.Background(), path)

	if err != nil || bom.BOMFormat != "CycloneDX" || len(bom.Components) != 1000 {
		t.Fatalf("DownloadSBOM of a 6 MiB SBOM = %s with %d components, %v; want CycloneDX with 1000", bom.BOMFormat, len(bom.Components), err)
	}
	if bom.Size < 6<<20 {
		t.Fatalf("DownloadSBOM reports %d bytes, want the document's at least %d", bom.Size, 6<<20)
	}
}

// An answer past the limit fails naming the limit, never as JSON cut at it.
func TestAnAnswerPastTheLimitFailsNamingIt(t *testing.T) {
	stub, env := newEngineStub(t)
	const path = "/api/v1/builds/build-1/sbom/app/download"
	stub.answers["GET /engine"+path] = stubAnswer{200, cycloneDXOfSize(sbomDownloadLimit+1, 1000)}
	stub.answers["GET /engine/api/v1/builds/build-1/sbom"] = stubAnswer{200, `{"apps":[{"app_name":"` + strings.Repeat("a", answerLimit) + `"}]}`}
	engine := NewEngine(env, "token-1")

	_, err := engine.DownloadSBOM(context.Background(), path)
	if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("body exceeds %d bytes", sbomDownloadLimit)) {
		t.Fatalf("DownloadSBOM of an SBOM past its limit = %v, want it refused naming %d bytes", err, sbomDownloadLimit)
	}
	_, err = engine.BuildSBOMs(context.Background(), "build-1")
	if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("body exceeds %d bytes", answerLimit)) {
		t.Fatalf("an API answer past the engine's limit = %v, want it refused naming %d bytes", err, answerLimit)
	}
}
