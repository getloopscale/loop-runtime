package load

import (
	"os"
	"path/filepath"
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
