// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package crdgeneration_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/getloopscale/loop-runtime/operators/internal/celltest"
	"github.com/getloopscale/loop-runtime/operators/internal/envtestguard"
)

// guarded is an API server with the crd-forward-only policy of the admission-policies chart.
type guarded struct {
	admin      client.Client
	kubeconfig string
}

// startGuarded starts an API server, creates the CRDs written before the policy existed, then
// installs the policy as its own release would and waits until the API server enforces it.
func startGuarded(t *testing.T, before ...*apiextensionsv1.CustomResourceDefinition) *guarded {
	t.Helper()
	ctrllog.SetLogger(logr.Discard())
	assets := os.Getenv("KUBEBUILDER_ASSETS")
	if assets == "" {
		t.Fatal("KUBEBUILDER_ASSETS is not set: install the envtest binaries with setup-envtest (see the operator-admission job in .github/workflows/ci.yml)")
	}
	env := &envtest.Environment{BinaryAssetsDirectory: assets}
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
	for _, add := range []func(*k8sruntime.Scheme) error{clientgoscheme.AddToScheme, apiextensionsv1.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	admin, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	user, err := env.AddUser(envtest.User{Name: "deployer", Groups: []string{"system:masters"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	kc, err := user.KubeConfig()
	if err != nil {
		t.Fatal(err)
	}
	kubeconfig := filepath.Join(t.TempDir(), "kubeconfig")
	if err := os.WriteFile(kubeconfig, kc, 0o600); err != nil {
		t.Fatal(err)
	}
	g := &guarded{admin: admin, kubeconfig: kubeconfig}
	ctx := context.Background()
	// The probe that lowers a generation needs a CRD at a generation to lower.
	held := testCRD("heldprobes", generation("2"))
	for _, crd := range append(before, held) {
		if err := admin.Create(ctx, crd); err != nil {
			t.Fatalf("create %s before the policy: %v", crd.Name, err)
		}
	}
	// With vaps.crdForwardOnly off the template renders nothing, and helm template --show-only
	// fails on it: HelmTemplate stops the test there.
	policy := celltest.HelmTemplate(t, "admission-policies", filepath.Join(celltest.ChartsDir(), "loop-runtime-admission-policies"),
		"--show-only", "templates/vap-crd-forward-only.yaml")
	for _, obj := range policy {
		if err := admin.Create(ctx, obj); err != nil {
			t.Fatalf("install %s %s: %v", obj.GetKind(), obj.GetName(), err)
		}
	}
	// The API server enforces a new policy once its informer has it. Wait for a dry run the
	// policy refuses, by either of its rules, so that a broken rule is not mistaken for a
	// policy not yet loaded.
	deadline := time.Now().Add(60 * time.Second)
	for {
		created := admin.Create(ctx, testCRD("forwardonlyprobes", nil), client.DryRunAll)
		lowered := g.patch(t, held.Name, func(c *apiextensionsv1.CustomResourceDefinition) {
			c.Annotations[GenerationAnnotation] = "1"
		}, client.DryRunAll)
		for _, err := range []error{created, lowered} {
			if err != nil && strings.Contains(err.Error(), "ValidatingAdmissionPolicy 'loop-runtime-crd-forward-only'") {
				return g
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("the API server does not enforce the policy after 60s: the dry runs returned %v and %v", created, lowered)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// testCRD is a CRD of runtime.getloopscale.com with the given annotations.
func testCRD(plural string, annotations map[string]string) *apiextensionsv1.CustomResourceDefinition {
	return crdOfGroup(plural, "runtime.getloopscale.com", annotations)
}

func crdOfGroup(plural, group string, annotations map[string]string) *apiextensionsv1.CustomResourceDefinition {
	preserve := true
	return &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: plural + "." + group, Annotations: annotations},
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{
			Group: group,
			Names: apiextensionsv1.CustomResourceDefinitionNames{Plural: plural, Kind: "K" + plural, ListKind: "K" + plural + "List", Singular: "k" + plural},
			Scope: apiextensionsv1.NamespaceScoped,
			Versions: []apiextensionsv1.CustomResourceDefinitionVersion{{
				Name: "v1", Served: true, Storage: true,
				Schema: &apiextensionsv1.CustomResourceValidation{OpenAPIV3Schema: &apiextensionsv1.JSONSchemaProps{
					Type: "object", XPreserveUnknownFields: &preserve,
				}},
			}},
		},
	}
}

func generation(n string) map[string]string { return map[string]string{GenerationAnnotation: n} }

// helm runs the helm binary against the guarded API server, with its own state directories.
func (g *guarded) helm(t *testing.T, args ...string) (string, error) {
	t.Helper()
	home := t.TempDir()
	cmd := exec.Command("helm", append(args, "--kubeconfig", g.kubeconfig)...) //nolint:gosec // G204: helm on PATH, run by a test on a chart of this repository
	cmd.Env = append(os.Environ(),
		"HELM_CACHE_HOME="+filepath.Join(home, "cache"),
		"HELM_CONFIG_HOME="+filepath.Join(home, "config"),
		"HELM_DATA_HOME="+filepath.Join(home, "data"),
	)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// chartCopy copies the loop-runtime-crds chart, with its built dependencies, and rewrites the
// generation annotation of the environmentreleases template: to want, or away when want is "".
func chartCopy(t *testing.T, want string) string {
	t.Helper()
	src := filepath.Join(celltest.ChartsDir(), "loop-runtime-crds")
	// HelmTemplate builds the chart's file:// dependency into its charts/ directory.
	celltest.HelmTemplate(t, "loop-runtime-crds", src, "--values", filepath.Join(src, "values-cell.yaml"))
	dir := filepath.Join(t.TempDir(), "loop-runtime-crds")
	if err := os.CopyFS(dir, os.DirFS(src)); err != nil {
		t.Fatal(err)
	}
	tmpl := filepath.Join(dir, "templates", "environmentreleases.yaml")
	b, err := os.ReadFile(tmpl) //nolint:gosec // G304: the copy this test made
	if err != nil {
		t.Fatal(err)
	}
	from := "    " + GenerationAnnotation + ": \"1\"\n"
	if !strings.Contains(string(b), from) {
		t.Fatalf("%s does not carry %q: the chart moved past generation 1, update this test", tmpl, strings.TrimSpace(from))
	}
	to := ""
	if want != "" {
		to = "    " + GenerationAnnotation + ": \"" + want + "\"\n"
	}
	if err := os.WriteFile(tmpl, []byte(strings.Replace(string(b), from, to, 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

// patch writes the change mutate makes to a CRD as a merge patch. A merge patch carries no
// resourceVersion: the apiextensions controllers write the status of a CRD after each of its
// writes, and an update would race them for nothing this test checks.
func (g *guarded) patch(t *testing.T, name string, mutate func(*apiextensionsv1.CustomResourceDefinition), opts ...client.PatchOption) error {
	t.Helper()
	crd := &apiextensionsv1.CustomResourceDefinition{}
	if err := g.admin.Get(context.Background(), client.ObjectKey{Name: name}, crd); err != nil {
		t.Fatal(err)
	}
	base := crd.DeepCopy()
	mutate(crd)
	return g.admin.Patch(context.Background(), crd, client.MergeFrom(base), opts...)
}

func (g *guarded) generationOfCRD(t *testing.T, name string) string {
	t.Helper()
	crd := &apiextensionsv1.CustomResourceDefinition{}
	if err := g.admin.Get(context.Background(), client.ObjectKey{Name: name}, crd); err != nil {
		t.Fatal(err)
	}
	return generationOf(crd.Annotations)
}

// TestRollbackOfTheCRDReleaseIsRefused is the incident the policy exists for: the CRD release
// upgraded to a newer schema generation, then rolled back. The policy is installed apart from
// the CRD release, so the rollback cannot take it away.
func TestRollbackOfTheCRDReleaseIsRefused(t *testing.T) {
	g := startGuarded(t)
	const release, ns, crd = "loop-runtime-delivery-crds", celltest.PlatformNamespace, "environmentreleases.runtime.getloopscale.com"
	current := filepath.Join(celltest.ChartsDir(), "loop-runtime-crds")
	values := filepath.Join(current, "values-cell.yaml")

	// Revision 1: the chart of this commit, at generation 1.
	if out, err := g.helm(t, "install", release, chartCopy(t, "1"), "--namespace", ns, "--create-namespace", "--values", values, "--wait"); err != nil {
		t.Fatalf("install the CRD release: %v\n%s", err, out)
	}
	// Revision 2: the next schema of environmentreleases.
	if out, err := g.helm(t, "upgrade", release, chartCopy(t, "2"), "--namespace", ns, "--values", values, "--wait"); err != nil {
		t.Fatalf("upgrade the CRD release to generation 2: %v\n%s", err, out)
	}
	if got := g.generationOfCRD(t, crd); got != "2" {
		t.Fatalf("after the upgrade %s is at generation %s, want 2", crd, got)
	}

	out, err := g.helm(t, "rollback", release, "1", "--namespace", ns, "--wait")
	if err == nil {
		t.Fatalf("helm rollback to generation 1 succeeded, want the API server to refuse it:\n%s", out)
	}
	if !strings.Contains(out, "is at schema generation 2 and this write would take it back to 1") {
		t.Fatalf("helm rollback failed, but not on the policy:\n%s", out)
	}
	if got := g.generationOfCRD(t, crd); got != "2" {
		t.Fatalf("after the refused rollback %s is at generation %s, want 2", crd, got)
	}

	// A chart from before the generations existed renders no annotation: refused too.
	out, err = g.helm(t, "upgrade", release, chartCopy(t, ""), "--namespace", ns, "--values", values, "--wait")
	if err == nil {
		t.Fatalf("an upgrade to a chart without the generation succeeded, want it refused:\n%s", out)
	}
	if !strings.Contains(out, "needs the annotation "+GenerationAnnotation) {
		t.Fatalf("the upgrade without the generation failed, but not on the policy:\n%s", out)
	}
	if got := g.generationOfCRD(t, crd); got != "2" {
		t.Fatalf("after the refused upgrade %s is at generation %s, want 2", crd, got)
	}
}

// TestCRDOfTheGroupNeedsASchemaGeneration: a CRD created without a generation would leave
// the ratchet, and the next write of it would have nothing to compare with.
func TestCRDOfTheGroupNeedsASchemaGeneration(t *testing.T) {
	g := startGuarded(t)
	ctx := context.Background()
	refused := map[string]map[string]string{
		"no annotation":  nil,
		"zero":           generation("0"),
		"leading zero":   generation("01"),
		"negative":       generation("-1"),
		"not a number":   generation("two"),
		"empty":          generation(""),
		"other key only": {"runtime.getloopscale.com/schema": "1"},
	}
	for name, annotations := range refused {
		err := g.admin.Create(ctx, testCRD("unmarked", annotations))
		if !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), "needs the annotation "+GenerationAnnotation) {
			t.Errorf("%s: create returned %v, want the policy to refuse it", name, err)
		}
	}
	if err := g.admin.Create(ctx, testCRD("marked", generation("1"))); err != nil {
		t.Errorf("a CRD at generation 1 was refused: %v", err)
	}
	if err := g.admin.Create(ctx, crdOfGroup("widgets", "example.com", nil)); err != nil {
		t.Errorf("a CRD of another group was refused: %v", err)
	}
}

// TestCRDSchemaGenerationNeverGoesDown: lowering or dropping the generation is refused, and
// keeping or raising it is not.
func TestCRDSchemaGenerationNeverGoesDown(t *testing.T) {
	g := startGuarded(t)
	ctx := context.Background()
	if err := g.admin.Create(ctx, testCRD("ratchets", generation("3"))); err != nil {
		t.Fatal(err)
	}
	update := func(mutate func(*apiextensionsv1.CustomResourceDefinition)) error {
		return g.patch(t, "ratchets.runtime.getloopscale.com", mutate)
	}

	err := update(func(c *apiextensionsv1.CustomResourceDefinition) { c.Annotations[GenerationAnnotation] = "2" })
	if !apierrors.IsForbidden(err) || !strings.Contains(err.Error(), "is at schema generation 3 and this write would take it back to 2") {
		t.Errorf("lowering the generation returned %v, want the policy to refuse it", err)
	}
	err = update(func(c *apiextensionsv1.CustomResourceDefinition) { delete(c.Annotations, GenerationAnnotation) })
	if !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), "needs the annotation") {
		t.Errorf("dropping the generation returned %v, want the policy to refuse it", err)
	}
	err = update(func(c *apiextensionsv1.CustomResourceDefinition) { c.Annotations[GenerationAnnotation] = "x" })
	if err == nil {
		t.Error("replacing the generation with a non-number was accepted")
	}
	if err := update(func(c *apiextensionsv1.CustomResourceDefinition) { c.Spec.Names.ShortNames = []string{"rt"} }); err != nil {
		t.Errorf("a write that keeps generation 3 was refused: %v", err)
	}
	if err := update(func(c *apiextensionsv1.CustomResourceDefinition) { c.Annotations[GenerationAnnotation] = "10" }); err != nil {
		t.Errorf("raising the generation to 10 was refused: %v", err)
	}
	// 10 > 9 as numbers, not as strings.
	err = update(func(c *apiextensionsv1.CustomResourceDefinition) { c.Annotations[GenerationAnnotation] = "9" })
	if !apierrors.IsForbidden(err) {
		t.Errorf("lowering the generation from 10 to 9 returned %v, want the policy to refuse it", err)
	}
}

// TestCRDWrittenBeforeThePolicyIsAdoptedThenHeld: a cluster that installed the CRDs before
// the policy existed keeps working, the first write with a generation adopts the CRD, and
// from then on the generation stays. A guarded CRD can still be deleted: the apiextensions
// finalizer's write must not be refused.
func TestCRDWrittenBeforeThePolicyIsAdoptedThenHeld(t *testing.T) {
	g := startGuarded(t, testCRD("legacies", nil), testCRD("doomed", nil))
	ctx := context.Background()
	update := func(mutate func(*apiextensionsv1.CustomResourceDefinition)) error {
		return g.patch(t, "legacies.runtime.getloopscale.com", mutate)
	}
	if err := update(func(c *apiextensionsv1.CustomResourceDefinition) { c.Spec.Names.ShortNames = []string{"lg"} }); err != nil {
		t.Errorf("a write of a CRD from before the policy, still without a generation, was refused: %v", err)
	}
	if err := update(func(c *apiextensionsv1.CustomResourceDefinition) { c.Annotations = generation("1") }); err != nil {
		t.Errorf("adopting a CRD from before the policy at generation 1 was refused: %v", err)
	}
	if err := update(func(c *apiextensionsv1.CustomResourceDefinition) { c.Annotations = nil }); err == nil {
		t.Error("dropping the generation of an adopted CRD was accepted")
	}

	for _, crd := range []*apiextensionsv1.CustomResourceDefinition{testCRD("doomed", nil), testCRD("legacies", nil)} {
		if err := g.admin.Delete(ctx, crd); err != nil {
			t.Fatalf("delete %s: %v", crd.Name, err)
		}
		deadline := time.Now().Add(60 * time.Second)
		for {
			err := g.admin.Get(ctx, client.ObjectKeyFromObject(crd), &apiextensionsv1.CustomResourceDefinition{})
			if apierrors.IsNotFound(err) {
				break
			}
			if err != nil {
				t.Fatalf("get %s: %v", crd.Name, err)
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s is still there 60s after its delete: the policy holds its finalizer", crd.Name)
			}
			time.Sleep(200 * time.Millisecond)
		}
	}
}
