// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package celltest starts a real API server with what a cell installs for delivery: the
// CRDs of the loop-runtime-crds chart with the cell's values, and the admission policies
// and RBAC of the loop-runtime-admission-policies chart, rendered by helm as the cell
// helmfile renders them. Tests act as each delivery identity by impersonation.
package celltest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/envtestguard"
	"github.com/getloopscale/loop-runtime/operators/internal/mutationtest"
)

// The identities of cell delivery, as the admission-policies chart names them.
const (
	PlatformNamespace = "loop-runtime-system"
	// RouterNamespace is where the cell's Traefik runs (cellDelivery.routerNamespace): the
	// operator's Role to read the router replicas lives there.
	RouterNamespace = "traefik"
	AgentSA         = "loop-runtime-delivery-agent"
	OperatorSA      = "loop-runtime-delivery-operator"
	RegistrySA      = "loop-runtime-tenant-operator"
)

// Cell is one envtest API server with the cell's delivery contract installed.
type Cell struct {
	Config *rest.Config
	Scheme *k8sruntime.Scheme
	Admin  client.Client
}

// ServiceAccount is the user name of a ServiceAccount of the platform namespace.
func ServiceAccount(name string) string {
	return "system:serviceaccount:" + PlatformNamespace + ":" + name
}

// As returns a client that impersonates a ServiceAccount user name.
func (c *Cell) As(t testing.TB, user string) client.Client {
	t.Helper()
	ns := strings.Split(user, ":")[2]
	cfg := rest.CopyConfig(c.Config)
	cfg.Impersonate = rest.ImpersonationConfig{
		UserName: user,
		Groups:   []string{"system:serviceaccounts", "system:serviceaccounts:" + ns, "system:authenticated"},
	}
	return newClient(t, cfg, c.Scheme)
}

// Start starts the API server with the cell's CRDs, the CRDs in extraCRDDirs, and the
// delivery contract in the platform namespace.
func Start(t testing.TB, extraCRDDirs ...string) *Cell {
	t.Helper()
	ctrllog.SetLogger(logr.Discard())
	assets := os.Getenv("KUBEBUILDER_ASSETS")
	if assets == "" {
		t.Fatal("KUBEBUILDER_ASSETS is not set: install the envtest binaries with setup-envtest (see the operator-admission job in .github/workflows/ci.yml)")
	}
	env := &envtest.Environment{
		CRDs:                  CellCRDs(t),
		CRDDirectoryPaths:     extraCRDDirs,
		ErrorIfCRDPathMissing: true,
		BinaryAssetsDirectory: assets,
	}
	cfg, err := envtestguard.Start(env)
	if err != nil {
		t.Fatalf("start envtest: %v", err)
	}
	t.Cleanup(func() {
		if err := env.Stop(); err != nil {
			t.Errorf("stop envtest: %v", err)
		}
	})
	scheme := k8sruntime.NewScheme()
	for _, add := range []func(*k8sruntime.Scheme) error{clientgoscheme.AddToScheme, loopruntimev1.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	c := &Cell{Config: cfg, Scheme: scheme, Admin: newClient(t, cfg, scheme)}
	ctx := context.Background()
	for _, ns := range []string{PlatformNamespace, RouterNamespace} {
		if err := c.Admin.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}); err != nil {
			t.Fatal(err)
		}
	}
	contract := DeliveryContract(t)
	for _, obj := range contract {
		if err := c.Admin.Create(ctx, obj); err != nil {
			t.Fatalf("install %s %s: %v", obj.GetKind(), obj.GetName(), err)
		}
	}
	AwaitBindings(t, c, contract)
	return c
}

func newClient(t testing.TB, cfg *rest.Config, scheme *k8sruntime.Scheme) client.Client {
	t.Helper()
	cl, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	return cl
}

// RepoRoot is the repository's root directory.
func RepoRoot() string {
	_, file, _, _ := runtime.Caller(0)
	return filepath.Join(filepath.Dir(file), "..", "..", "..")
}

// ChartsDir is the repository's charts directory.
func ChartsDir() string { return filepath.Join(RepoRoot(), "charts") }

// CellCRDs renders the CRDs a cell installs: the loop-runtime-crds chart with the values
// the cell helmfile gives its loop-runtime-delivery-crds release.
func CellCRDs(t testing.TB) []*apiextensionsv1.CustomResourceDefinition {
	t.Helper()
	chart := filepath.Join(ChartsDir(), "loop-runtime-crds")
	var crds []*apiextensionsv1.CustomResourceDefinition
	for _, u := range HelmTemplate(t, "loop-runtime-delivery-crds", chart, "--values", filepath.Join(chart, "values-cell.yaml")) {
		crd := &apiextensionsv1.CustomResourceDefinition{}
		if err := k8sruntime.DefaultUnstructuredConverter.FromUnstructured(u.Object, crd); err != nil {
			t.Fatalf("decode CRD %s: %v", u.GetName(), err)
		}
		crds = append(crds, crd)
	}
	if len(crds) == 0 {
		t.Fatal("the cell renders no CRD from loop-runtime-crds")
	}
	return crds
}

// DeliveryContract renders the admission policies and RBAC of cell delivery.
func DeliveryContract(t testing.TB) []*unstructured.Unstructured {
	t.Helper()
	objs := HelmTemplate(t, "admission-policies", filepath.Join(ChartsDir(), "loop-runtime-admission-policies"),
		"--show-only", "templates/vap-cell-delivery.yaml", "--show-only", "templates/rbac-cell-delivery.yaml")
	if len(objs) == 0 {
		t.Fatal("the chart rendered no delivery contract (vaps.cellDelivery off?)")
	}
	return objs
}

// mutatedChart is chart itself, or, under a mutant that changes one of its files
// (mutationtest.FilesEnv), a copy of it with the mutated files in place.
func mutatedChart(t testing.TB, chart string) string {
	t.Helper()
	files, err := mutationtest.MutatedFiles()
	if err != nil {
		t.Fatal(err)
	}
	chart = filepath.Clean(chart)
	var mine []string
	for original := range files {
		if strings.HasPrefix(original, chart+string(filepath.Separator)) {
			mine = append(mine, original)
		}
	}
	if len(mine) == 0 {
		return chart
	}
	dir := filepath.Join(t.TempDir(), filepath.Base(chart))
	if err := os.CopyFS(dir, os.DirFS(chart)); err != nil {
		t.Fatalf("copy chart %s for a mutant: %v", chart, err)
	}
	for _, original := range mine {
		src, err := os.ReadFile(files[original]) //nolint:gosec // G304: the mutated copy mutationtest wrote
		if err != nil {
			t.Fatal(err)
		}
		rel, err := filepath.Rel(chart, original)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, rel), src, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// chartDependenciesBuilt records the charts whose dependencies this test binary already
// built.
var chartDependenciesBuilt sync.Map

// HelmTemplate renders a chart with helm, as the helmfile release does.
func HelmTemplate(t testing.TB, release, chart string, args ...string) []*unstructured.Unstructured {
	t.Helper()
	objs, err := HelmTemplateE(t, release, chart, args...)
	if err != nil {
		t.Fatal(err)
	}
	return objs
}

// HelmTemplateE is HelmTemplate for a test whose assertion is that helm refuses: the error
// carries helm's own message.
func HelmTemplateE(t testing.TB, release, chart string, args ...string) ([]*unstructured.Unstructured, error) {
	t.Helper()
	// A fresh checkout has no charts/ directory for a chart's file:// dependencies
	// (loop-runtime-common), and helm template refuses to render without it.
	if _, built := chartDependenciesBuilt.LoadOrStore(chart, true); !built {
		build := exec.Command("helm", "dependency", "build", chart) //nolint:gosec // G204: helm on PATH, run by a test on a chart of this repository
		if out, err := build.CombinedOutput(); err != nil {
			chartDependenciesBuilt.Delete(chart)
			t.Fatalf("helm dependency build %s: %v: %s", chart, err, out)
		}
	}
	chart = mutatedChart(t, chart)
	cmd := exec.Command("helm", append([]string{"template", release, chart, "--namespace", PlatformNamespace}, args...)...) //nolint:gosec // G204: helm on PATH, run by a test on a chart of this repository
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("helm template %s: %w: %s", chart, err, stderr.String())
	}
	var objs []*unstructured.Unstructured
	dec := utilyaml.NewYAMLOrJSONDecoder(bytes.NewReader(out), 4096)
	for {
		u := &unstructured.Unstructured{}
		if err := dec.Decode(&u.Object); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			t.Fatalf("decode the rendered chart: %v", err)
		}
		if len(u.Object) > 0 {
			objs = append(objs, u)
		}
	}
	return objs, nil
}
