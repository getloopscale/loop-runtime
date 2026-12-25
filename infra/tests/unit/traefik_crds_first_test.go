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
	bin := t.TempDir()
	log := filepath.Join(bin, "calls")
	writeStub(t, bin, "helm", `echo "helm $*" >>"`+log+`"`)
	writeStub(t, bin, "kubectl", `echo "kubectl $*" >>"`+log+`"
case "$*" in
  *"get crd middlewares.traefik.io"*) printf '%s' "$CRD_FIELD" ;;
esac
`)
	cmd := exec.Command("bash", append([]string{"infra/staging/traefik-crds.sh"}, contexts...)...)
	cmd.Dir = repoRoot()
	cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "CRD_FIELD="+crdField,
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
