// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package unit

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The API renders each app route's body cap with disableResponseBuffer (#678). A cell whose
// Middleware CRD predates Traefik v3.8.0 drops the field without an error, and the route's
// responses are buffered again, with nothing to notice it: the tenant Applications sync by
// hand and with client-side apply, so the object keeps the dropped field until its next
// release. infra/staging/traefik-crds.sh installs the vendored CRDs on the cells and refuses
// to go on while a cell's CRD lacks the field; the deploy runs it before it syncs the API.

func runTraefikCRDs(t *testing.T, crdField string, contexts ...string) (calls, out string, err error) {
	t.Helper()
	return runTraefikCRDsWith(t, crdField, "", "", contexts...)
}

// runTraefikCRDsWith answers helm list with deployed, the JSON of the release on every cell, and
// helm get manifest with manifest; helm template renders "the vendored CRDs".
func runTraefikCRDsWith(t *testing.T, crdField, deployed, manifest string, contexts ...string) (calls, out string, err error) {
	t.Helper()
	bin := t.TempDir()
	log := filepath.Join(bin, "calls")
	writeStub(t, bin, "helm", `echo "helm $*" >>"`+log+`"
case "$1 $2" in
  "list "*) printf '%s' "${DEPLOYED:-[]}" ;;
  "get manifest") printf '%s\n' "$MANIFEST" ;;
  "template "*) printf '%s\n' "the vendored CRDs" ;;
esac
`)
	writeStub(t, bin, "kubectl", `echo "kubectl $*" >>"`+log+`"
case "$*" in
  *"get crd middlewares.traefik.io"*) printf '%s' "$CRD_FIELD" ;;
esac
`)
	cmd := exec.Command("bash", append([]string{"infra/staging/traefik-crds.sh"}, contexts...)...)
	cmd.Dir = repoRoot()
	cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "CRD_FIELD="+crdField, "DEPLOYED="+deployed, "MANIFEST="+manifest,
		"RETRY_ATTEMPTS=1", "RETRY_PAUSE_SECONDS=0")
	o, err := cmd.CombinedOutput()
	data, _ := os.ReadFile(log)
	return string(data), string(o), err
}

func TestTraefikCRDsInstallsTheVendoredCRDsOnEachCell(t *testing.T) {
	calls, out, err := runTraefikCRDs(t, "boolean", "cell-0", "cell-1")
	if err != nil {
		t.Fatalf("traefik-crds.sh: %v\n%s", err, out)
	}
	for _, cell := range []string{"cell-0", "cell-1"} {
		want := "helm upgrade --install traefik-crds infra/helm/traefik-crds --namespace kube-system --kube-context " + cell + " --take-ownership"
		if !strings.Contains(calls, want) {
			t.Errorf("no %q among the calls:\n%s", want, calls)
		}
	}
}

// Every deploy upgraded the release, so its Helm revision moved and sync-changed.sh synced
// traefik-crds on both cells again, with the rest of the cell helmfile run that came with it
// (deploy logs of 3c809f6 and 4249fb0, 2026-12-30). A cell whose deployed release holds what the
// vendored chart renders, and whose CRD knows the field, is left alone.
const deployedTraefikCRDs = `[{"name":"traefik-crds","namespace":"kube-system","status":"deployed"}]`

func TestTraefikCRDsLeavesACellThatRunsTheVendoredCRDs(t *testing.T) {
	calls, out, err := runTraefikCRDsWith(t, "boolean", deployedTraefikCRDs, "the vendored CRDs", "cell-0", "cell-1")
	if err != nil {
		t.Fatalf("traefik-crds.sh: %v\n%s", err, out)
	}
	if strings.Contains(calls, "helm upgrade") {
		t.Errorf("a cell that runs the vendored CRDs and knows disableResponseBuffer was upgraded again:\n%s", calls)
	}
}

func TestTraefikCRDsUpgradesACellThatRunsOtherCRDs(t *testing.T) {
	for name, c := range map[string]struct{ deployed, manifest, field string }{
		"older manifest":        {deployedTraefikCRDs, "the CRDs of traefik 43.2.0", "boolean"},
		"failed release":        {`[{"name":"traefik-crds","namespace":"kube-system","status":"failed"}]`, "the vendored CRDs", "boolean"},
		"no release":            {"[]", "", "boolean"},
		"CRD without the field": {deployedTraefikCRDs, "the vendored CRDs", ""},
	} {
		t.Run(name, func(t *testing.T) {
			calls, out, _ := runTraefikCRDsWith(t, c.field, c.deployed, c.manifest, "cell-0")
			if !strings.Contains(calls, "helm upgrade --install traefik-crds infra/helm/traefik-crds --namespace kube-system --kube-context cell-0") {
				t.Errorf("the cell was not upgraded to the vendored CRDs:\n%s\n%s", calls, out)
			}
		})
	}
}

func TestTraefikCRDsRefusesACellWhoseMiddlewareCRDLacksTheField(t *testing.T) {
	_, out, err := runTraefikCRDs(t, "", "cell-0")
	if err == nil || !strings.Contains(out, "cell-0") || !strings.Contains(out, "disableResponseBuffer") {
		t.Fatalf("a cell without disableResponseBuffer in its Middleware CRD must stop the deploy and be named, got err %v:\n%s", err, out)
	}
}

func TestTraefikCRDsNeedsACell(t *testing.T) {
	if _, out, err := runTraefikCRDs(t, "boolean"); err == nil {
		t.Fatalf("traefik-crds.sh without a context succeeded:\n%s", out)
	}
}

// Staging syncs core, the API among it, before the cells: the CRDs go first.
func TestStagingInstallsTheCellsTraefikCRDsBeforeTheAPI(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(repoRoot(), "taskfiles/staging.yml"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	crds := strings.Index(text, "bash infra/staging/traefik-crds.sh cell-0 cell-1")
	if crds < 0 {
		t.Fatal("taskfiles/staging.yml never runs infra/staging/traefik-crds.sh cell-0 cell-1")
	}
	core := strings.Index(text, "-f infra/helmfile/core.helmfile.yaml.gotmpl -e staging")
	if core < 0 {
		t.Fatal("taskfiles/staging.yml no longer syncs core: the pattern is stale")
	}
	if crds > core {
		t.Error("traefik-crds.sh runs after the first core sync, which deploys the API that renders the body caps")
	}
}
