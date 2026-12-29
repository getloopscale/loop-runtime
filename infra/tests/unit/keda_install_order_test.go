// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"bufio"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// The KEDA releases of a cell, as the cell helmfile and the kind cell's install.sh both name them.
var kedaReleases = []string{"keda-crds", "keda-http-addon-crds", "keda", "keda-http-addon"}

// kedaNeeds returns, for each KEDA release of the cell helmfile, the KEDA releases its needs
// name, without the namespace.
func kedaNeeds(t *testing.T) map[string][]string {
	t.Helper()
	helmfile := readRepoFile(t, "infra", "helmfile", "cell.helmfile.yaml.gotmpl")
	needs := map[string][]string{}
	for _, release := range kedaReleases {
		inNeeds := false
		needs[release] = []string{}
		for _, line := range strings.Split(helmfileRelease(t, helmfile, release), "\n") {
			switch {
			case strings.TrimSpace(line) == "needs:":
				inNeeds = true
			case inNeeds && strings.HasPrefix(line, "      - "):
				if need, ok := strings.CutPrefix(strings.TrimSpace(strings.TrimPrefix(line, "      - ")), "keda/"); ok {
					needs[release] = append(needs[release], need)
				}
			case inNeeds && strings.TrimSpace(line) != "" && !strings.HasPrefix(strings.TrimSpace(line), "#"):
				inNeeds = false
			}
		}
	}
	return needs
}

// The add-on chart creates a keda.sh ScaledObject and its operator watches ScaledObjects, so it
// needs the keda.sh CRDs; it does not need KEDA ready, which kept it waiting on KEDA's own
// certificate bootstrap. KEDA needs its CRDs, and the CRD releases need nothing of KEDA.
func TestTheCellInstallsKedaAndItsHTTPAddonOnTheirCRDs(t *testing.T) {
	want := map[string][]string{
		"keda-crds":            {},
		"keda-http-addon-crds": {},
		"keda":                 {"keda-crds"},
		"keda-http-addon":      {"keda-crds", "keda-http-addon-crds"},
	}
	got := kedaNeeds(t)
	for _, release := range kedaReleases {
		if strings.Join(got[release], ",") != strings.Join(want[release], ",") {
			t.Errorf("the cell helmfile's %s needs %v of the KEDA releases, want %v", release, got[release], want[release])
		}
	}

	helmfile := readRepoFile(t, "infra", "helmfile", "cell.helmfile.yaml.gotmpl")
	for _, want := range []string{"chart: ../helm/keda-crds", "takeOwnership: true"} {
		if !strings.Contains(helmfileRelease(t, helmfile, "keda-crds"), want) {
			t.Errorf("the keda-crds release lacks %q: it must adopt the CRDs the keda release installed", want)
		}
	}
	var values struct {
		CRDs struct {
			Install *bool `yaml:"install"`
		} `yaml:"crds"`
	}
	if err := yaml.Unmarshal([]byte(readRepoFile(t, "infra", "helm", "keda", "values.yaml")), &values); err != nil {
		t.Fatalf("parse the KEDA values: %v", err)
	}
	if values.CRDs.Install == nil || *values.CRDs.Install {
		t.Error("the KEDA values do not set crds.install false: two releases would own the keda.sh CRDs")
	}
}

// The keda-crds chart is rendered from the KEDA chart the cell installs, so its version is that
// chart's: a KEDA bump that leaves the CRDs behind fails here, before the kind cell's
// keda-crds-check.sh compares the files with the package.
func TestTheKedaCRDChartIsOfTheKedaVersionTheCellInstalls(t *testing.T) {
	var chart struct {
		Version    string `yaml:"version"`
		AppVersion string `yaml:"appVersion"`
	}
	if err := yaml.Unmarshal([]byte(readRepoFile(t, "infra", "helm", "keda-crds", "Chart.yaml")), &chart); err != nil {
		t.Fatalf("parse the keda-crds chart: %v", err)
	}
	keda := helmfileRelease(t, readRepoFile(t, "infra", "helmfile", "cell.helmfile.yaml.gotmpl"), "keda")
	want := "version: " + chart.Version + "{{"
	if !strings.Contains(keda, want) || chart.AppVersion != chart.Version {
		t.Errorf("the keda-crds chart is of KEDA %s (appVersion %s), and the cell installs:\n%s", chart.Version, chart.AppVersion, keda)
	}
}

type kedaInstallEvent struct {
	what    string
	release string
	at      int64
}

// runKindKedaInstall runs install_keda of the kind cell's keda.sh with helm and kubectl replaced
// by recorders. The fake `helm install keda` does not return until the add-on install has
// started, or 10 s have passed: KEDA is slow to be ready, and an add-on that waits for it is
// what this order removes.
func runKindKedaInstall(t *testing.T) []kedaInstallEvent {
	t.Helper()
	if _, err := exec.LookPath("yq"); err != nil {
		t.Fatalf("yq is needed on PATH to read the add-on values: %v", err)
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	work := filepath.Join(dir, "work")
	events := filepath.Join(dir, "events")
	for _, d := range []string{bin, work} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	fakeHelm := `#!/usr/bin/env bash
set -euo pipefail
[ "$1" = install ] || { echo "unexpected helm $*" >&2; exit 2; }
echo "start $2 $(date +%s%N)" >>"$EVENTS"
if [ "$2" = keda ]; then
  for _ in $(seq 100); do grep -q '^start keda-http-addon ' "$EVENTS" && break; sleep 0.1; done
else
  sleep 0.3
fi
echo "end $2 $(date +%s%N)" >>"$EVENTS"
`
	fakeKubectl := `#!/usr/bin/env bash
echo "kubectl $* $(date +%s%N)" >>"$EVENTS"
`
	for name, body := range map[string]string{"helm": fakeHelm, "kubectl": fakeKubectl} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	here := filepath.Join(repoRoot(), "infra", "tests", "kind", "operator-apply")
	script := `set -euo pipefail
work=$1 here=$2 repo=$3
phase() { :; }
chart_version() { echo 0.0.0; }
locked_sha() { echo 0; }
fetch() { : >"$work/$1"; }
addon_tag=$(yq -e '.images.tag' "$repo/infra/helm/keda-http-addon/values.yaml")
pinned() { case $1 in *http-add-on-*) echo "$addon_tag@sha256:0" ;; *) echo "0@sha256:0" ;; esac; }
. "$here/parallel.sh"
. "$here/keda.sh"
check_keda_crds() { echo "check keda-crds $(date +%s%N)" >>"$EVENTS"; }
install_keda
`
	cmd := exec.Command("bash", "-c", script, "keda-order-test", work, here, repoRoot())
	cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "EVENTS="+events)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("install_keda: %v\n%s", err, out)
	}
	f, err := os.Open(events)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var got []kedaInstallEvent
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		at, err := strconv.ParseInt(fields[len(fields)-1], 10, 64)
		if err != nil {
			t.Fatalf("event %q: %v", scanner.Text(), err)
		}
		got = append(got, kedaInstallEvent{what: fields[0], release: strings.Join(fields[1:len(fields)-1], " "), at: at})
	}
	return got
}

// The kind cell installs the KEDA releases in the cell helmfile's order: each one only after
// every release its needs name, and KEDA and the add-on side by side, so the add-on does not
// wait for KEDA, as it does not on a cell.
func TestTheKindCellInstallsKedaInTheCellHelmfileOrder(t *testing.T) {
	events := runKindKedaInstall(t)
	start, end := map[string]int64{}, map[string]int64{}
	var namespaceAt, checkAt int64
	for _, e := range events {
		switch {
		case e.what == "start":
			start[e.release] = e.at
		case e.what == "end":
			end[e.release] = e.at
		case e.what == "kubectl" && e.release == "create namespace keda":
			namespaceAt = e.at
		case e.what == "check":
			checkAt = e.at
		}
	}
	for _, release := range kedaReleases {
		if start[release] == 0 || end[release] == 0 {
			t.Fatalf("install_keda did not install %s: %v", release, events)
		}
		if namespaceAt == 0 || start[release] < namespaceAt {
			t.Errorf("%s was installed before the keda namespace was created: %v", release, events)
		}
	}
	for release, needs := range kedaNeeds(t) {
		for _, need := range needs {
			if start[release] < end[need] {
				t.Errorf("the kind cell starts %s before %s, which the cell helmfile has it need, is installed", release, need)
			}
		}
	}
	if start["keda-http-addon"] >= end["keda"] {
		t.Error("the kind cell installs the add-on after KEDA is ready; the cell helmfile has it need only the CRDs")
	}
	if checkAt == 0 || checkAt > start["keda-crds"] {
		t.Error("the vendored keda.sh CRDs were not checked against the KEDA package before they were installed")
	}
}

// Helm deletes what an upgrade no longer renders, even after another release took it over, unless
// the live object says keep (Observado with helm v3.22.1: the keda upgrade with crds.install false
// deleted the CRDs keda-crds had adopted, and the ScaledObjects in them). Every CRD the keda-crds
// chart renders says keep, and it renders every vendored file.
func TestTheKedaCRDsSurviveTheKedaUpgradeThatStopsRenderingThem(t *testing.T) {
	if _, err := exec.LookPath("helm"); err != nil {
		t.Fatalf("helm is needed on PATH to render infra/helm/keda-crds: %v", err)
	}
	chart := filepath.Join(repoRoot(), "infra", "helm", "keda-crds")
	out, err := exec.Command("helm", "template", "keda-crds", chart).Output()
	if err != nil {
		t.Fatalf("helm template keda-crds: %v", err)
	}
	files, err := filepath.Glob(filepath.Join(chart, "files", "*.yaml"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no vendored CRDs in %s (%v)", chart, err)
	}
	rendered := 0
	decoder := yaml.NewDecoder(strings.NewReader(string(out)))
	for {
		var crd struct {
			Kind     string `yaml:"kind"`
			Metadata struct {
				Name        string            `yaml:"name"`
				Annotations map[string]string `yaml:"annotations"`
			} `yaml:"metadata"`
		}
		if err := decoder.Decode(&crd); err != nil {
			break
		}
		if crd.Kind != "CustomResourceDefinition" {
			continue
		}
		rendered++
		if crd.Metadata.Annotations["helm.sh/resource-policy"] != "keep" {
			t.Errorf("%s does not say helm.sh/resource-policy keep: a keda upgrade would delete it", crd.Metadata.Name)
		}
	}
	if rendered != len(files) {
		t.Errorf("the chart renders %d CRDs of the %d vendored files", rendered, len(files))
	}
}

// keda-crds-check.sh against a package built here: it passes when the vendored files are what the
// package renders, and fails, naming the file, when one differs, is missing or is extra.
func TestKedaCRDCheckHoldsTheVendoredFilesToThePackage(t *testing.T) {
	if _, err := exec.LookPath("helm"); err != nil {
		t.Fatalf("helm is needed on PATH to render the package: %v", err)
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "keda")
	crd := func(name string) string {
		return "apiVersion: apiextensions.k8s.io/v1\nkind: CustomResourceDefinition\nmetadata:\n  name: " + name + ".keda.sh\n"
	}
	for path, body := range map[string]string{
		"Chart.yaml":                          "apiVersion: v2\nname: keda\nversion: 1.0.0\n",
		"values.yaml":                         "crds:\n  install: true\n",
		"templates/crds/crd-a.yaml":           "{{- if .Values.crds.install }}\n" + crd("a") + "{{- end }}\n",
		"templates/crds/crd-b.yaml":           "{{- if .Values.crds.install }}\n" + crd("b") + "{{- end }}\n",
		"templates/deployment-not-a-crd.yaml": "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: x\n",
	} {
		p := filepath.Join(src, path)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if out, err := exec.Command("helm", "package", src, "--destination", dir).CombinedOutput(); err != nil {
		t.Fatalf("helm package: %v\n%s", err, out)
	}
	pkg := filepath.Join(dir, "keda-1.0.0.tgz")
	values := filepath.Join(dir, "values.yaml")
	if err := os.WriteFile(values, []byte("crds:\n  install: false\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	check := filepath.Join(repoRoot(), "infra", "tests", "kind", "operator-apply", "keda-crds-check.sh")

	vendor := func(t *testing.T, files map[string]string) string {
		t.Helper()
		chart := t.TempDir()
		if err := os.Mkdir(filepath.Join(chart, "files"), 0o755); err != nil {
			t.Fatal(err)
		}
		for name, body := range files {
			if err := os.WriteFile(filepath.Join(chart, "files", name), []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		return chart
	}
	render := func(name string) string {
		out, err := exec.Command("helm", "template", "keda", pkg, "--namespace", "keda", "--set", "crds.install=true",
			"--show-only", "templates/crds/"+name).Output()
		if err != nil {
			t.Fatalf("render %s: %v", name, err)
		}
		return string(out)
	}
	a, b := render("crd-a.yaml"), render("crd-b.yaml")

	cases := []struct {
		name    string
		files   map[string]string
		wantErr string
	}{
		{"the files are the render", map[string]string{"crd-a.yaml": a, "crd-b.yaml": b}, ""},
		{"a file differs", map[string]string{"crd-a.yaml": a, "crd-b.yaml": strings.Replace(b, "b.keda.sh", "c.keda.sh", 1)}, "files/crd-b.yaml is not what"},
		{"a file is missing", map[string]string{"crd-a.yaml": a}, "does not hold the CRD files of"},
		{"a file is extra", map[string]string{"crd-a.yaml": a, "crd-b.yaml": b, "crd-z.yaml": a}, "does not hold the CRD files of"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			out, err := exec.Command("bash", check, pkg, values, vendor(t, c.files)).CombinedOutput()
			if c.wantErr == "" {
				if err != nil {
					t.Fatalf("the check failed on vendored files that are the render: %v\n%s", err, out)
				}
				return
			}
			if err == nil || !strings.Contains(string(out), c.wantErr) {
				t.Errorf("err = %v, output:\n%s\nwant a failure saying %q", err, out, c.wantErr)
			}
		})
	}
}
