// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package crdgeneration_test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/getloopscale/loop-runtime/operators/internal/celltest"
	"github.com/getloopscale/loop-runtime/operators/internal/envtestguard"
)

// The admission-policies release of a cell, as the cell helmfile names it.
const (
	admissionRelease = "admission-policies"
	policyName       = "loop-runtime-crd-forward-only-" + admissionRelease
)

// guarded is an API server with the crd-forward-only policy of the admission-policies chart.
type guarded struct {
	admin      client.WithWatch
	kubeconfig string
}

// startGuarded starts an API server, runs before (what the cluster held before the policy
// existed), then installs the policy as its own release would and waits until the API server
// enforces it.
func startGuarded(t *testing.T, before func(*guarded)) *guarded {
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
	admin, err := client.NewWithWatch(cfg, client.Options{Scheme: scheme})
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
	if err := admin.Create(ctx, held); err != nil {
		t.Fatal(err)
	}
	if before != nil {
		before(g)
	}
	for _, obj := range renderPolicy(t) {
		if err := admin.Create(ctx, obj); err != nil {
			t.Fatalf("install %s %s: %v", obj.GetKind(), obj.GetName(), err)
		}
	}
	// The API server enforces a new policy once its informer has it. Wait for a dry run the
	// policy refuses, by either of two rules, so that a broken rule is not mistaken for a
	// policy not yet loaded.
	deadline := time.Now().Add(60 * time.Second)
	for {
		created := admin.Create(ctx, testCRD("forwardonlyprobes", nil), client.DryRunAll)
		lowered := g.patch(t, held.Name, func(c *apiextensionsv1.CustomResourceDefinition) {
			c.Annotations[GenerationAnnotation] = "1"
		}, client.DryRunAll)
		for _, err := range []error{created, lowered} {
			if err != nil && strings.Contains(err.Error(), "ValidatingAdmissionPolicy '"+policyName+"'") {
				return g
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("the API server does not enforce the policy after 60s: the dry runs returned %v and %v", created, lowered)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// renderPolicy renders the admission-policies chart as the cell's release does and keeps the
// crd-forward-only policy and its binding.
func renderPolicy(t *testing.T) []*unstructured.Unstructured {
	t.Helper()
	var policy []*unstructured.Unstructured
	for _, obj := range celltest.HelmTemplate(t, admissionRelease, filepath.Join(celltest.ChartsDir(), "loop-runtime-admission-policies")) {
		if obj.GetName() == policyName && strings.HasPrefix(obj.GetKind(), "ValidatingAdmissionPolicy") {
			policy = append(policy, obj)
		}
	}
	if len(policy) != 2 {
		t.Fatalf("the admission-policies chart renders %d objects named %s, want the policy and its binding (vaps.crdForwardOnly off?)", len(policy), policyName)
	}
	return policy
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

// releaseGeneration matches the generation annotation of a chart template.
var releaseGeneration = regexp.MustCompile(`(?m)^    ` + regexp.QuoteMeta(GenerationAnnotation) + `: "([1-9][0-9]*)"\n`)

// releaseTemplate is the environmentreleases template of the loop-runtime-crds chart.
func releaseTemplate(dir string) string {
	return filepath.Join(dir, "templates", "environmentreleases.yaml")
}

// chartGeneration is the generation of environmentreleases in the chart of this commit.
func chartGeneration(t *testing.T) int {
	t.Helper()
	b, err := os.ReadFile(releaseTemplate(filepath.Join(celltest.ChartsDir(), "loop-runtime-crds")))
	if err != nil {
		t.Fatal(err)
	}
	m := releaseGeneration.FindSubmatch(b)
	if m == nil {
		t.Fatalf("the environmentreleases template carries no %s", GenerationAnnotation)
	}
	n, err := strconv.Atoi(string(m[1]))
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// chartCopy copies the loop-runtime-crds chart, with its built dependencies, and gives the
// environmentreleases template the generation want (none when want is 0) and, unless column is
// Epoch, another name for its first printer column: a spec of another release of the chart.
func chartCopy(t *testing.T, want int, column string) string {
	t.Helper()
	src := filepath.Join(celltest.ChartsDir(), "loop-runtime-crds")
	// A copy of the chart with its file:// dependency built, outside the repository.
	dir := celltest.ChartWorkingCopy(t, src)
	tmpl := releaseTemplate(dir)
	b, err := os.ReadFile(tmpl) //nolint:gosec // G304: the copy this test made
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	to := ""
	if want > 0 {
		to = fmt.Sprintf("    %s: \"%d\"\n", GenerationAnnotation, want)
	}
	s = releaseGeneration.ReplaceAllLiteralString(s, to)
	const epoch = "    - jsonPath: .spec.epoch\n      name: Epoch\n"
	if strings.Count(s, epoch) != 1 {
		t.Fatalf("%s has no printer column Epoch", tmpl)
	}
	s = strings.Replace(s, epoch, "    - jsonPath: .spec.epoch\n      name: "+column+"\n", 1)
	if err := os.WriteFile(tmpl, []byte(s), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func (g *guarded) crd(t *testing.T, name string) *apiextensionsv1.CustomResourceDefinition {
	t.Helper()
	crd := &apiextensionsv1.CustomResourceDefinition{}
	if err := g.admin.Get(context.Background(), client.ObjectKey{Name: name}, crd); err != nil {
		t.Fatal(err)
	}
	return crd
}

// patch writes the change mutate makes to a CRD as a merge patch. A merge patch carries no
// resourceVersion: the apiextensions controllers write the status of a CRD after each of its
// writes, and an update would race them for nothing this test checks.
func (g *guarded) patch(t *testing.T, name string, mutate func(*apiextensionsv1.CustomResourceDefinition), opts ...client.PatchOption) error {
	t.Helper()
	crd := g.crd(t, name)
	base := crd.DeepCopy()
	mutate(crd)
	return g.admin.Patch(context.Background(), crd, client.MergeFrom(base), opts...)
}

// requireRelease fails unless the environmentreleases CRD is at generation want, with the
// printer column the newer spec names, and established.
func (g *guarded) requireRelease(t *testing.T, step string, want int) {
	t.Helper()
	crd := g.crd(t, "environmentreleases.runtime.getloopscale.com")
	if got := crd.Annotations[GenerationAnnotation]; got != strconv.Itoa(want) {
		t.Fatalf("%s: environmentreleases is at generation %q, want %d", step, got, want)
	}
	var columns []string
	for _, c := range crd.Spec.Versions[0].AdditionalPrinterColumns {
		columns = append(columns, c.Name)
	}
	if columns[0] != "ReleaseEpoch" {
		t.Fatalf("%s: environmentreleases serves the printer columns %v, want the newer spec's ReleaseEpoch first", step, columns)
	}
	established := false
	for _, c := range crd.Status.Conditions {
		if c.Type == apiextensionsv1.Established && c.Status == apiextensionsv1.ConditionTrue {
			established = true
		}
	}
	if !established {
		t.Fatalf("%s: environmentreleases is not established: %v", step, crd.Status.Conditions)
	}
}

// TestRollbackOfTheCRDReleaseIsRefused is the incident the policy exists for, with the history
// a cluster has: two releases of the CRD chart from before the generations existed, the policy
// installed by its own release, an upgrade that adopts the CRDs, one to a newer schema, then
// rollbacks to each earlier revision. Rolling back to revision 1 after the refused rollback to
// revision 2 patches from a manifest without the annotation, so the live annotation stays and
// only the spec moves back.
func TestRollbackOfTheCRDReleaseIsRefused(t *testing.T) {
	const release, ns = "loop-runtime-delivery-crds", celltest.PlatformNamespace
	values := filepath.Join(celltest.ChartsDir(), "loop-runtime-crds", "values-cell.yaml")
	n := chartGeneration(t)

	g := startGuarded(t, func(g *guarded) {
		// Revisions 1 and 2: two charts from before the generations existed.
		if out, err := g.helm(t, "install", release, chartCopy(t, 0, "FirstEpoch"), "--namespace", ns, "--create-namespace", "--values", values, "--wait"); err != nil {
			t.Fatalf("install the CRD release: %v\n%s", err, out)
		}
		if out, err := g.helm(t, "upgrade", release, chartCopy(t, 0, "Epoch"), "--namespace", ns, "--values", values, "--wait"); err != nil {
			t.Fatalf("upgrade the CRD release before the policy: %v\n%s", err, out)
		}
	})
	// Revision 3: the chart of this commit adopts the CRDs.
	if out, err := g.helm(t, "upgrade", release, chartCopy(t, n, "Epoch"), "--namespace", ns, "--values", values, "--wait"); err != nil {
		t.Fatalf("upgrade the CRD release to the chart of this commit: %v\n%s", err, out)
	}
	// Revision 4: the next schema of environmentreleases.
	if out, err := g.helm(t, "upgrade", release, chartCopy(t, n+1, "ReleaseEpoch"), "--namespace", ns, "--values", values, "--wait"); err != nil {
		t.Fatalf("upgrade the CRD release to generation %d: %v\n%s", n+1, err, out)
	}
	g.requireRelease(t, "after the upgrade", n+1)

	out, err := g.helm(t, "rollback", release, "3", "--namespace", ns, "--wait")
	if err == nil {
		t.Fatalf("helm rollback to generation %d succeeded, want the API server to refuse it:\n%s", n, out)
	}
	if want := fmt.Sprintf("is at schema generation %d and this write would take it back to %d", n+1, n); !strings.Contains(out, want) {
		t.Fatalf("helm rollback to revision 3 failed, but not on the policy:\n%s", out)
	}
	g.requireRelease(t, "after the refused rollback to revision 3", n+1)

	for _, revision := range []string{"2", "1"} {
		out, err := g.helm(t, "rollback", release, revision, "--namespace", ns, "--wait")
		if err == nil {
			t.Fatalf("helm rollback to revision %s, from before the generations, succeeded, want it refused:\n%s", revision, out)
		}
		if !strings.Contains(out, "ValidatingAdmissionPolicy '"+policyName+"'") {
			t.Fatalf("helm rollback to revision %s failed, but not on the policy:\n%s", revision, out)
		}
		t.Logf("rollback to revision %s refused: %s", revision, out[strings.Index(out, "denied request: ")+len("denied request: "):])
		g.requireRelease(t, "after the refused rollback to revision "+revision, n+1)
	}

	// An older spec under the live annotation, as that patch or a client-side kubectl apply of
	// an older file writes it.
	err = g.patch(t, "environmentreleases.runtime.getloopscale.com", func(c *apiextensionsv1.CustomResourceDefinition) {
		c.Spec.Versions[0].AdditionalPrinterColumns[0].Name = "Epoch"
	})
	if !apierrors.IsForbidden(err) || !strings.Contains(err.Error(), "would change its spec under schema generation") {
		t.Fatalf("an older spec under the live generation returned %v, want the policy to refuse it", err)
	}
	g.requireRelease(t, "after the refused apply", n+1)
}

// TestCRDOfTheGroupNeedsASchemaGeneration: a CRD created without a generation would leave
// the ratchet, and the next write of it would have nothing to compare with.
func TestCRDOfTheGroupNeedsASchemaGeneration(t *testing.T) {
	g := startGuarded(t, nil)
	ctx := context.Background()
	refused := map[string]map[string]string{
		"noannotation": nil,
		"zero":         generation("0"),
		"leadingzero":  generation("01"),
		"negative":     generation("-1"),
		"notanumber":   generation("two"),
		"empty":        generation(""),
		"nineteen":     generation("1000000000000000000"),
		"otherkey":     {"runtime.getloopscale.com/schema": "1"},
	}
	for name, annotations := range refused {
		err := g.admin.Create(ctx, testCRD(name+"s", annotations))
		if !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), "needs the annotation "+GenerationAnnotation) {
			t.Errorf("%s: create returned %v, want the policy to refuse it", name, err)
		}
	}
	if err := g.admin.Create(ctx, testCRD("markeds", generation("1"))); err != nil {
		t.Errorf("a CRD at generation 1 was refused: %v", err)
	}
	if err := g.admin.Create(ctx, crdOfGroup("widgets", "example.com", nil)); err != nil {
		t.Errorf("a CRD of another group was refused: %v", err)
	}
}

// TestCRDSchemaGenerationNeverGoesDown: lowering or dropping the generation is refused, a new
// spec needs a higher generation, and a write that keeps both is accepted.
func TestCRDSchemaGenerationNeverGoesDown(t *testing.T) {
	g := startGuarded(t, nil)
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
	if !apierrors.IsInvalid(err) {
		t.Errorf("replacing the generation with a non-number returned %v, want the policy to refuse it", err)
	}
	err = update(func(c *apiextensionsv1.CustomResourceDefinition) { c.Spec.Names.ShortNames = []string{"rt"} })
	if !apierrors.IsForbidden(err) || !strings.Contains(err.Error(), "would change its spec under schema generation 3") {
		t.Errorf("a new spec under generation 3 returned %v, want the policy to refuse it", err)
	}
	if err := update(func(c *apiextensionsv1.CustomResourceDefinition) { c.Labels = map[string]string{"team": "platform"} }); err != nil {
		t.Errorf("a write that keeps the generation and the spec was refused: %v", err)
	}
	if err := update(func(c *apiextensionsv1.CustomResourceDefinition) {
		c.Annotations[GenerationAnnotation] = "10"
		c.Spec.Names.ShortNames = []string{"rt"}
	}); err != nil {
		t.Errorf("a new spec at generation 10 was refused: %v", err)
	}
	// 10 > 9 as numbers, not as strings.
	err = update(func(c *apiextensionsv1.CustomResourceDefinition) { c.Annotations[GenerationAnnotation] = "9" })
	if !apierrors.IsForbidden(err) {
		t.Errorf("lowering the generation from 10 to 9 returned %v, want the policy to refuse it", err)
	}
}

// TestStatusWriteKeepsTheGeneration: a write of the status subresource is a way to the CRD's
// metadata too, and it may not lower or drop the generation either.
func TestStatusWriteKeepsTheGeneration(t *testing.T) {
	g := startGuarded(t, nil)
	ctx := context.Background()
	const name = "statuses.runtime.getloopscale.com"
	if err := g.admin.Create(ctx, testCRD("statuses", generation("3"))); err != nil {
		t.Fatal(err)
	}
	for _, change := range []struct {
		what   string
		mutate func(*apiextensionsv1.CustomResourceDefinition)
	}{
		{"lowering", func(c *apiextensionsv1.CustomResourceDefinition) { c.Annotations[GenerationAnnotation] = "1" }},
		{"dropping", func(c *apiextensionsv1.CustomResourceDefinition) { delete(c.Annotations, GenerationAnnotation) }},
	} {
		crd := g.crd(t, name)
		base := crd.DeepCopy()
		change.mutate(crd)
		err := g.admin.Status().Patch(ctx, crd, client.MergeFrom(base))
		if got := g.crd(t, name).Annotations[GenerationAnnotation]; got != "3" {
			t.Errorf("%s the generation through the status subresource (returned %v) left it at %q, want 3", change.what, err, got)
		}
	}
}

// TestCRDWrittenBeforeThePolicyIsAdoptedThenHeld: a cluster that installed the CRDs before
// the policy existed keeps working, the first write with a generation adopts the CRD, and
// from then on the generation stays.
func TestCRDWrittenBeforeThePolicyIsAdoptedThenHeld(t *testing.T) {
	g := startGuarded(t, func(g *guarded) {
		for _, crd := range []*apiextensionsv1.CustomResourceDefinition{testCRD("legacies", nil), testCRD("malformeds", nil)} {
			if err := g.admin.Create(context.Background(), crd); err != nil {
				t.Fatal(err)
			}
		}
	})
	update := func(name string, mutate func(*apiextensionsv1.CustomResourceDefinition)) error {
		return g.patch(t, name+".runtime.getloopscale.com", mutate)
	}
	if err := update("legacies", func(c *apiextensionsv1.CustomResourceDefinition) { c.Spec.Names.ShortNames = []string{"lg"} }); err != nil {
		t.Errorf("a write of a CRD from before the policy, still without a generation, was refused: %v", err)
	}
	if err := update("legacies", func(c *apiextensionsv1.CustomResourceDefinition) { c.Annotations = generation("1") }); err != nil {
		t.Errorf("adopting a CRD from before the policy at generation 1 was refused: %v", err)
	}
	if err := update("legacies", func(c *apiextensionsv1.CustomResourceDefinition) { c.Annotations = nil }); err == nil {
		t.Error("dropping the generation of an adopted CRD was accepted")
	}
	for _, v := range []string{"01", "x", "0"} {
		if err := update("malformeds", func(c *apiextensionsv1.CustomResourceDefinition) { c.Annotations = generation(v) }); !apierrors.IsInvalid(err) {
			t.Errorf("adopting a CRD from before the policy at generation %q returned %v, want the policy to refuse it", v, err)
		}
	}
}

// TestGuardedCRDsCanBeDeleted: the apiextensions finalizer removes itself from a CRD being
// deleted with a status write, which the policy matches. It must pass for a CRD from before
// the policy and for one at a generation, or every such CRD would stay terminating.
//
// Each CRD is deleted only once the API server serves its custom resources (servedForDeletion):
// a CRD deleted while their storage is still initializing can stay terminating for minutes
// whatever the policy says, and that is not what this test is about.
func TestGuardedCRDsCanBeDeleted(t *testing.T) {
	g := startGuarded(t, func(g *guarded) {
		// From before the policy: one without a generation, one with a value it cannot read.
		for _, crd := range []*apiextensionsv1.CustomResourceDefinition{testCRD("legacies", nil), testCRD("malformeds", generation("01"))} {
			if err := g.admin.Create(context.Background(), crd); err != nil {
				t.Fatal(err)
			}
		}
	})
	ctx := context.Background()
	if err := g.admin.Create(ctx, testCRD("adopteds", generation("4"))); err != nil {
		t.Fatal(err)
	}
	for _, crd := range []*apiextensionsv1.CustomResourceDefinition{testCRD("legacies", nil), testCRD("malformeds", nil), testCRD("adopteds", nil)} {
		g.servedForDeletion(t, crd)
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
				t.Fatalf("%s is still there 60s after its delete: the policy holds its finalizer (%s)", crd.Name, g.describeDeletion(t, crd.Name))
			}
			time.Sleep(200 * time.Millisecond)
		}
	}
}

// describeDeletion says where the deletion of a CRD stands: its finalizers and conditions, which
// tell a finalizer that never ran from one whose status write was refused.
func (g *guarded) describeDeletion(t *testing.T, name string) string {
	t.Helper()
	crd := &apiextensionsv1.CustomResourceDefinition{}
	if err := g.admin.Get(context.Background(), client.ObjectKey{Name: name}, crd); err != nil {
		return fmt.Sprintf("get: %v", err)
	}
	var conditions []string
	for _, c := range crd.Status.Conditions {
		conditions = append(conditions, fmt.Sprintf("%s=%s %s %q at %s", c.Type, c.Status, c.Reason, c.Message, c.LastTransitionTime.UTC().Format(time.RFC3339)))
	}
	return fmt.Sprintf("resourceVersion %s, deletionTimestamp %v, finalizers %v, conditions [%s]",
		crd.ResourceVersion, crd.DeletionTimestamp, crd.Finalizers, strings.Join(conditions, "; "))
}

// servedForDeletion waits until the API server serves the custom resources of a CRD from a
// ready watch cache, which a watch of them proves: one opened on a storage still initializing
// is refused with 429.
//
// The apiextensions finalizer of Kubernetes 1.34 lists those custom resources first. The API
// server builds their storage on the first request for them, so on a CRD whose custom resources
// nothing has read, that list is the first request and fails with "storage is (re)initializing"
// (it did for nearly every CRD of this test under load on the ops VPS). The finalizer then
// writes InstanceDeletionFailed and queues itself again. Most of the time the retry deletes the
// CRD. Now and then (5 runs in 360 there) the retry reads the CRD from an informer that has not
// seen that write yet, its own status write conflicts, and it gives up waiting for the next
// event. The events that follow change only the Terminating condition, which the finalizer
// ignores, so the CRD stays terminating until the informer resyncs, five minutes later: past the
// 60s deadline below, with Terminating=True InstanceDeletionFailed "could not list instances:
// storage is (re)initializing" and no further finalizer error in the API server's log.
//
// The storage a watch was served from is the one the finalizer lists from: the API server
// serves a CRD from the version that accepted its names, and the storage is rebuilt only when
// the spec or the accepted names change, which a deletion does not.
func (g *guarded) servedForDeletion(t *testing.T, crd *apiextensionsv1.CustomResourceDefinition) {
	t.Helper()
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(schema.GroupVersionKind{Group: crd.Spec.Group, Version: crd.Spec.Versions[0].Name, Kind: crd.Spec.Names.ListKind})
	deadline := time.Now().Add(60 * time.Second)
	for {
		w, err := g.admin.Watch(context.Background(), list)
		if err == nil {
			w.Stop()
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the API server does not serve the custom resources of %s 60s after its creation: the last watch returned %v (%s)", crd.Name, err, g.describeDeletion(t, crd.Name))
		}
		time.Sleep(200 * time.Millisecond)
	}
}
