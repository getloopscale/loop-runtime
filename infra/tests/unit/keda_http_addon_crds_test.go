// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// The KEDA HTTP add-on runs the 0.16.1 images from the newest published chart, 0.16.0, whose
// templates carry the 0.16.0 CRDs. The 0.16.1 InterceptorRoute CRD validates sizes and
// durations and accepts coldStart.maxPendingRequests 0, so the CRDs come from
// infra/helm/keda-http-addon-crds, vendored verbatim from config/crd/bases of
// kedacore/http-add-on at v0.16.1:
//
//	https://raw.githubusercontent.com/kedacore/http-add-on/v0.16.1/config/crd/bases/<file>
var vendoredKedaHTTPAddonCRDs = map[string]string{
	"http.keda.sh_httpscaledobjects.yaml": "16fc5eccf91293641a1e13426b62b3bd89d095fc71f149341b4b5161767db2a4",
	"http.keda.sh_interceptorroutes.yaml": "f3ac90a73444764d14e3c590418269d9984ab561e87ec37f70e7d75ba1f2a1a5",
}

// The CRDs and the images are of one add-on version: the CRD chart's appVersion is the tag the
// files came from, and the add-on release runs its images at that tag.
func TestKedaHTTPAddonCRDsAreThoseOfItsImageTag(t *testing.T) {
	dir := filepath.Join(repoRoot(), "infra", "helm", "keda-http-addon-crds")
	entries, err := os.ReadDir(filepath.Join(dir, "files"))
	if err != nil {
		t.Fatalf("read the vendored CRDs: %v", err)
	}
	if len(entries) != len(vendoredKedaHTTPAddonCRDs) {
		t.Errorf("%d files in files/, want the %d CRDs of the add-on", len(entries), len(vendoredKedaHTTPAddonCRDs))
	}
	for name, want := range vendoredKedaHTTPAddonCRDs {
		raw, err := os.ReadFile(filepath.Join(dir, "files", name))
		if err != nil {
			t.Errorf("read %s: %v", name, err)
			continue
		}
		sum := sha256.Sum256(raw)
		if got := hex.EncodeToString(sum[:]); got != want {
			t.Errorf("%s sha256 = %s, want %s (kedacore/http-add-on v0.16.1)", name, got, want)
		}
	}

	var chart struct {
		AppVersion string `yaml:"appVersion"`
	}
	if err := yaml.Unmarshal([]byte(readRepoFile(t, "infra", "helm", "keda-http-addon-crds", "Chart.yaml")), &chart); err != nil {
		t.Fatalf("parse the CRD chart: %v", err)
	}
	var values struct {
		Images struct {
			Tag string `yaml:"tag"`
		} `yaml:"images"`
		CRDs struct {
			Install *bool `yaml:"install"`
		} `yaml:"crds"`
	}
	if err := yaml.Unmarshal([]byte(readRepoFile(t, "infra", "helm", "keda-http-addon", "values.yaml")), &values); err != nil {
		t.Fatalf("parse the add-on values: %v", err)
	}
	if chart.AppVersion != "v0.16.1" {
		t.Errorf("the CRD chart's appVersion is %q, want v0.16.1, the tag the files came from", chart.AppVersion)
	}
	if "v"+values.Images.Tag != chart.AppVersion {
		t.Errorf("the add-on runs images %q and its CRDs are of %s", values.Images.Tag, chart.AppVersion)
	}
	if values.CRDs.Install == nil || *values.CRDs.Install {
		t.Error("the add-on values do not set crds.install false: the chart would install its own 0.16.0 CRDs over the vendored ones")
	}
}

// The CRD release goes first, adopts CRDs an earlier add-on release installed, and is
// installed exactly where the add-on is.
func TestTheCellInstallsTheAddonCRDsBeforeTheAddon(t *testing.T) {
	helmfile := readRepoFile(t, "infra", "helmfile", "cell.helmfile.yaml.gotmpl")
	crds := helmfileRelease(t, helmfile, "keda-http-addon-crds")
	addon := helmfileRelease(t, helmfile, "keda-http-addon")
	for _, want := range []string{"chart: ../helm/keda-http-addon-crds", "takeOwnership: true", "installed: {{ .Values.profile.kedaHttpAddon }}"} {
		if !strings.Contains(crds, want) {
			t.Errorf("the keda-http-addon-crds release lacks %q:\n%s", want, crds)
		}
	}
	for _, want := range []string{"- keda/keda-http-addon-crds", "installed: {{ .Values.profile.kedaHttpAddon }}"} {
		if !strings.Contains(addon, want) {
			t.Errorf("the keda-http-addon release lacks %q:\n%s", want, addon)
		}
	}
}

// The CRD chart adds the tag to each CRD, which is what a cluster is checked by.
func TestTheAddonCRDChartAnnotatesEachCRDWithItsTag(t *testing.T) {
	if _, err := exec.LookPath("helm"); err != nil {
		t.Fatalf("helm is needed on PATH to render infra/helm/keda-http-addon-crds: %v", err)
	}
	out, err := exec.Command("helm", "template", "crds", filepath.Join(repoRoot(), "infra", "helm", "keda-http-addon-crds")).Output()
	if err != nil {
		t.Fatalf("helm template: %v", err)
	}
	dec := yaml.NewDecoder(strings.NewReader(string(out)))
	seen := map[string]bool{}
	for {
		var doc struct {
			Kind     string `yaml:"kind"`
			Metadata struct {
				Name        string            `yaml:"name"`
				Annotations map[string]string `yaml:"annotations"`
			} `yaml:"metadata"`
		}
		if err := dec.Decode(&doc); err != nil {
			break
		}
		if doc.Kind != "CustomResourceDefinition" {
			continue
		}
		seen[doc.Metadata.Name] = true
		if got := doc.Metadata.Annotations["loopscale.dev/keda-http-addon-version"]; got != "v0.16.1" {
			t.Errorf("CRD %s is annotated with add-on version %q, want v0.16.1", doc.Metadata.Name, got)
		}
	}
	for _, name := range []string{"interceptorroutes.http.keda.sh", "httpscaledobjects.http.keda.sh"} {
		if !seen[name] {
			t.Errorf("the chart renders no CRD %s", name)
		}
	}
}

// runAddonCRDCheck runs infra/staging/keda-http-addon-crd-check.sh against a kubectl stub
// whose cluster has the add-on images at imageTag (none when empty) and the CRDs annotated
// with crdVersion, holding the HTTPScaledObjects named in httpScaledObjects ("<namespace>/<name>"
// lines).
func runAddonCRDCheck(t *testing.T, imageTag, crdVersion string, httpScaledObjects ...string) (string, error) {
	t.Helper()
	bin := t.TempDir()
	writeStub(t, bin, "kubectl", `case "$*" in
  *"get deployment "*) [[ -n "$IMAGE_TAG" ]] && printf 'ghcr.io/kedacore/http-add-on-x:%s' "$IMAGE_TAG" ;;
  *"get crd "*) printf '%s' "$CRD_VERSION" ;;
  *"get httpscaledobjects.http.keda.sh "*) [[ -n "$HTTP_SCALED_OBJECTS" ]] && printf '%s\n' "$HTTP_SCALED_OBJECTS" ;;
esac
exit 0
`)
	cmd := exec.Command("bash", "infra/staging/keda-http-addon-crd-check.sh", "cell-0")
	cmd.Dir = repoRoot()
	cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "IMAGE_TAG="+imageTag, "CRD_VERSION="+crdVersion,
		"HTTP_SCALED_OBJECTS="+strings.Join(httpScaledObjects, "\n"))
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func TestAddonCRDCheckPassesWhenTheCRDsAreOfTheImageTag(t *testing.T) {
	if out, err := runAddonCRDCheck(t, "0.16.1", "v0.16.1"); err != nil {
		t.Fatalf("CRDs of v0.16.1 with images 0.16.1 failed the check: %v\n%s", err, out)
	}
}

func TestAddonCRDCheckFailsWhenTheCRDsAreOfAnotherTag(t *testing.T) {
	out, err := runAddonCRDCheck(t, "0.16.1", "v0.16.0")
	if err == nil || !strings.Contains(out, "cell-0") || !strings.Contains(out, "v0.16.0") || !strings.Contains(out, "0.16.1") {
		t.Fatalf("CRDs of v0.16.0 with images 0.16.1 must fail and name the cluster and both versions, got err %v:\n%s", err, out)
	}
}

func TestAddonCRDCheckFailsWhenACRDDoesNotSayItsTag(t *testing.T) {
	out, err := runAddonCRDCheck(t, "0.16.1", "")
	if err == nil || !strings.Contains(out, "keda-http-addon-crds") {
		t.Fatalf("a CRD without the version annotation must fail and point at the CRD chart, got err %v:\n%s", err, out)
	}
}

func TestAddonCRDCheckPassesAClusterWithoutTheAddon(t *testing.T) {
	if out, err := runAddonCRDCheck(t, "", ""); err != nil {
		t.Fatalf("a cluster without the add-on failed the check: %v\n%s", err, out)
	}
}

// The add-on 0.16.1 still routes by HTTPScaledObjects, and a route with hosts wins over the
// header routes; loop-runtime-no-httpscaledobjects refuses new ones, and the check finds one
// written before the policy.
func TestAddonCRDCheckFailsWhenAnHTTPScaledObjectExists(t *testing.T) {
	out, err := runAddonCRDCheck(t, "0.16.1", "v0.16.1", "shop-production/shop-api")
	if err == nil || !strings.Contains(out, "cell-0") || !strings.Contains(out, "shop-production/shop-api") {
		t.Fatalf("a cluster holding an HTTPScaledObject must fail and name it, got err %v:\n%s", err, out)
	}
}
