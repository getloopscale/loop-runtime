//go:build helm_render

package chartrender

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// offline points helm at a proxy that refuses every connection and at empty helm homes, so any
// chart or index helm tried to download fails instead of being read from a cache.
func offline(t *testing.T) {
	t.Helper()
	dead := "http://127.0.0.1:1"
	for _, name := range []string{"HTTPS_PROXY", "HTTP_PROXY", "https_proxy", "http_proxy"} {
		t.Setenv(name, dead)
	}
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")
	home := t.TempDir()
	for name, dir := range map[string]string{"HELM_CACHE_HOME": "cache", "HELM_CONFIG_HOME": "config", "HELM_DATA_HOME": "data"} {
		t.Setenv(name, filepath.Join(home, dir))
	}
}

// A chart with third-party dependencies renders with no network: the dependencies are in the
// repository, checked against their recorded sha256, and nothing is downloaded. An upstream
// chart repository answering 503 must never fail a render test.
func TestAChartWithThirdPartyDependenciesRendersWithoutTheNetwork(t *testing.T) {
	offline(t)
	chartPath, err := ChartPath("chaos-mesh")
	if err != nil {
		t.Fatal(err)
	}
	if err := resolveDependencies(chartPath); err != nil {
		t.Fatalf("the dependencies of chaos-mesh did not resolve without the network: %v", err)
	}
	opts, err := NewOptions(chartPath, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := RenderTemplateE(t, opts, chartPath, "cm", nil); err != nil {
		t.Fatalf("chaos-mesh did not render without the network: %v", err)
	}
}

// fixtureChart writes a chart under root/infra/helm/fixture that depends on dep 1.0.0, the package
// of that dependency when pkg is not nil, and root's sums file with sums.
func fixtureChart(t *testing.T, pkg []byte, sums string) (root, chart string) {
	t.Helper()
	root = t.TempDir()
	chart = filepath.Join(root, "infra", "helm", "fixture")
	if err := os.MkdirAll(filepath.Join(chart, "charts"), 0o755); err != nil {
		t.Fatal(err)
	}
	chartYAML := "apiVersion: v2\nname: fixture\nversion: 0.1.0\ndependencies:\n  - name: dep\n    version: 1.0.0\n    repository: https://charts.example.org\n"
	if err := os.WriteFile(filepath.Join(chart, "Chart.yaml"), []byte(chartYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	if pkg != nil {
		if err := os.WriteFile(filepath.Join(chart, "charts", "dep-1.0.0.tgz"), pkg, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, thirdPartySums), []byte(sums), 0o644); err != nil {
		t.Fatal(err)
	}
	return root, chart
}

func sumOf(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func TestAVendoredDependencyWithItsRecordedSumResolves(t *testing.T) {
	pkg := []byte("package")
	root, chart := fixtureChart(t, pkg, sumOf(pkg)+"  infra/helm/fixture/charts/dep-1.0.0.tgz\n")
	if err := resolveDependenciesIn(root, chart); err != nil {
		t.Fatalf("a vendored dependency with its recorded sha256 was refused: %v", err)
	}
}

func TestADependencyThatIsNotVendoredIsRefusedAndNeverDownloaded(t *testing.T) {
	pkg := []byte("package")
	for name, tc := range map[string]struct {
		pkg  []byte
		sums string
	}{
		"no package":      {nil, sumOf(pkg) + "  infra/helm/fixture/charts/dep-1.0.0.tgz\n"},
		"no recorded sum": {pkg, sumOf(pkg) + "  infra/helm/other/charts/dep-1.0.0.tgz\n"},
	} {
		t.Run(name, func(t *testing.T) {
			root, chart := fixtureChart(t, tc.pkg, tc.sums)
			err := resolveDependenciesIn(root, chart)
			if err == nil || !strings.Contains(err.Error(), "not vendored") || !strings.Contains(err.Error(), "https://charts.example.org") {
				t.Fatalf("got %v, want the refusal of a dependency that is not vendored, naming its repository", err)
			}
		})
	}
}

func TestAVendoredPackageThatDiffersFromItsRecordedSumIsRefused(t *testing.T) {
	root, chart := fixtureChart(t, []byte("tampered"), sumOf([]byte("package"))+"  infra/helm/fixture/charts/dep-1.0.0.tgz\n")
	err := resolveDependenciesIn(root, chart)
	if err == nil || !strings.Contains(err.Error(), "records") {
		t.Fatalf("got %v, want the refusal of a package whose sha256 differs from the recorded one", err)
	}
}
