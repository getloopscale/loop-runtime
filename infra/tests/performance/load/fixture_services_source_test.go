package load

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func writeFixture(t *testing.T, dir, descriptor string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "loopzero.yaml"), []byte(descriptor), 0o644); err != nil {
		t.Fatal(err)
	}
}

// The services the bench declares come from the archive it uploads: a
// descriptor changed on disk after the fixture was packed must not reach the
// build, or the build would declare apps the source does not hold.
func TestTheHarnessDeclaresTheServicesOfTheArchiveItUploads(t *testing.T) {
	dir := t.TempDir()
	writeFixture(t, dir, "apps:\n  api:\n    runtime: node\n    start: node index.js\n")
	t.Cleanup(func() { fixturePacked = func(string) {} })
	fixturePacked = func(string) {
		writeFixture(t, dir, "apps:\n  other:\n    runtime: node\n    start: node other.js\n")
	}

	h, err := NewRealDeployHarness(RealDeployConfig{FixturePath: dir})
	if err != nil {
		t.Fatalf("NewRealDeployHarness: %v", err)
	}

	if len(h.apps) != 1 || h.apps[0].Name != "api" || h.apps[0].Start != "node index.js" {
		t.Fatalf("services = %+v, want the api app of the packed descriptor", h.apps)
	}
}

// The health path and the build mode a fixture declares reach services.json
// and the build; without them every app was probed on /health and built with
// the API's default mode. A build written as an object is no mode.
func TestFixtureServicesCarryTheDeclaredHealthcheck(t *testing.T) {
	dir := t.TempDir()
	writeFixture(t, dir, "apps:\n  api:\n    runtime: node\n    start: node index.js\n    healthcheck: /ready\n    build: dockerfile\n  web:\n    runtime: node\n    start: node web.js\n    build:\n      command: npm run build\n")

	apps, err := FixtureServices(dir)
	if err != nil {
		t.Fatalf("FixtureServices: %v", err)
	}

	if len(apps) != 2 || apps[0].Health != "/ready" || apps[0].Build != "dockerfile" || apps[1].Build != "" {
		t.Fatalf("services = %+v, want api probed on /ready and built from its dockerfile, web with no mode", apps)
	}
}

// A simulated deploy packs its fixture once: the services it declares to the
// upload and to the build are those of the archive it uploads, even when the
// fixture changes on disk between the two.
func TestTheSimulatorPacksTheFixtureOnceForTheUploadAndTheBuild(t *testing.T) {
	dir := t.TempDir()
	writeFixture(t, dir, "apps:\n  api:\n    runtime: node\n    start: node index.js\n")
	var built []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/source/upload":
			_, _ = io.WriteString(w, `{"commit_sha":"ch-`+strings.Repeat("d", 64)+`","source_digest":"`+strings.Repeat("d", 64)+`","source_size":10,"apps":["api"]}`)
		case "/api/v1/builds":
			built, _ = io.ReadAll(r.Body)
			w.WriteHeader(http.StatusAccepted)
			_, _ = io.WriteString(w, `{"build_id":"bld-1"}`)
		}
	}))
	defer srv.Close()
	sim := NewServiceAuthSimulator(srv.URL, "secret", "u", "tn", "e@x")
	sim.fixturePath = dir

	sha, _, err := sim.UploadBundle(context.Background(), "proj")
	if err != nil {
		t.Fatalf("UploadBundle: %v", err)
	}
	writeFixture(t, dir, "apps:\n  other:\n    runtime: node\n    start: node other.js\n")
	if _, err := sim.CreateBuild(context.Background(), "proj", "production", sha); err != nil {
		t.Fatalf("CreateBuild: %v", err)
	}

	if !strings.Contains(string(built), `"name":"api"`) || strings.Contains(string(built), `"other"`) {
		t.Fatalf("the build declared %s, want the api app of the archive uploaded", built)
	}
}

// The services are read from loopzero.yaml and the package.json files they
// need; the rest of the archive is not held in memory.
func TestArchiveServicesReadsOnlyTheFilesItNeeds(t *testing.T) {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	add := func(name string, body []byte) {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(body)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(body); err != nil {
			t.Fatal(err)
		}
	}
	add("loopzero.yaml", []byte("apps:\n  api:\n    runtime: node\n    path: api\n"))
	add("api/package.json", []byte(`{"scripts":{"start":"node index.js"}}`))
	add("assets/large.bin", make([]byte, 64<<20))
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	archive := buf.Bytes()

	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	apps, err := ArchiveServices(archive)
	runtime.ReadMemStats(&after)

	if err != nil || len(apps) != 1 || apps[0].Start != "node index.js" {
		t.Fatalf("ArchiveServices = %+v, %v", apps, err)
	}
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated > 16<<20 {
		t.Fatalf("ArchiveServices allocated %d bytes for an archive whose needed files are a few bytes", allocated)
	}
}
