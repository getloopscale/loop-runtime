package load

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestFixtureServicesOfAMonorepo(t *testing.T) {
	apps, err := FixtureServices("../../e2e/fixtures/dogfood-monorepo")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	wantNames := []string{"api", "gateway", "web", "worker"}
	if len(apps) != len(wantNames) {
		t.Fatalf("got %d apps, want %d (names=%+v)", len(apps), len(wantNames), apps)
	}
	for i, want := range wantNames {
		if apps[i].Name != want {
			t.Errorf("apps[%d].Name = %q, want %q", i, apps[i].Name, want)
		}
	}
	api := apps[0]
	if api.Runtime != "node" || api.Start != "node dist/main.js" || api.Path != "apps/api" || api.Port != 3000 {
		t.Errorf("api = %+v, want node, node dist/main.js from apps/api/package.json, port 3000", api)
	}
	if worker := apps[3]; worker.Type != "worker" || worker.Start != "node dist/index.js" {
		t.Errorf("worker = %+v, want a worker that starts with node dist/index.js", worker)
	}
}

func TestFixtureServicesOfOneServer(t *testing.T) {
	apps, err := FixtureServices("../../e2e/fixtures/hello-server")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(apps) != 1 || apps[0].Name != "api" {
		t.Fatalf("got %+v, want 1 app named 'api'", apps)
	}
	if apps[0].Port != 3000 || apps[0].Runtime != "node" || apps[0].Start != "node index.js" {
		t.Errorf("apps[0] = %+v, want node on port 3000 started with node index.js", apps[0])
	}
}

func TestFixtureServicesRefusesAnAppTheAPICannotBuild(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "loopzero.yaml"), []byte("apps:\n  api:\n    framework: axum\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := FixtureServices(dir); err == nil || !strings.Contains(err.Error(), "axum") {
		t.Fatalf("err = %v, want the axum app refused", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "loopzero.yaml"), []byte("apps:\n  api:\n    framework: fastapi\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := FixtureServices(dir); err == nil || !strings.Contains(err.Error(), "start") {
		t.Fatalf("err = %v, want a python app without start refused", err)
	}
}
