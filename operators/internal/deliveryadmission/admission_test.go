// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package deliveryadmission_test proves the delivery contract of a cell (#1066)
// against a real API server: the admission policies and RBAC the
// loop-runtime-admission-policies chart installs, exercised with the real
// identities of the delivery agent, the cell operator and the tenant
// controller.
package deliveryadmission_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
)

const (
	platformNamespace = "loop-runtime-system"
	agentSA           = "loop-runtime-delivery-agent"
	operatorSA        = "loop-runtime-delivery-operator"
	registrySA        = "loop-runtime-tenant-operator"
	finalizer         = "runtime.getloopscale.com/environment-release"
	deliveryLabel     = "runtime.getloopscale.com/delivery-namespace"
	digestImage       = "registry.example/app@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
)

var (
	tenantA = loopruntimev1.EnvironmentIdentity{TenantUID: "0a000000-0000-4000-8000-000000000001", ProjectUID: "0b000000-0000-4000-8000-000000000001", EnvironmentUID: "0c000000-0000-4000-8000-000000000001"}
	// Tenant B names its project and environment like tenant A; only the UIDs differ.
	tenantB = loopruntimev1.EnvironmentIdentity{TenantUID: "0a000000-0000-4000-8000-000000000002", ProjectUID: "0b000000-0000-4000-8000-000000000002", EnvironmentUID: "0c000000-0000-4000-8000-000000000002"}
)

// cell is one envtest API server with the chart's delivery contract installed.
type cell struct {
	clientset kubernetes.Interface
	admin     client.Client
	agent     client.Client
	operator  client.Client
	registry  client.Client
	// as returns a client that impersonates a ServiceAccount user name.
	as func(user string) client.Client
}

func startCell(t *testing.T) *cell {
	t.Helper()
	ctrllog.SetLogger(logr.Discard())
	assets := os.Getenv("KUBEBUILDER_ASSETS")
	if assets == "" {
		t.Fatal("KUBEBUILDER_ASSETS is not set: install the envtest binaries with setup-envtest (see the operator-admission job in .github/workflows/ci.yml)")
	}
	env := &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "config", "crd", "bases")},
		ErrorIfCRDPathMissing: true,
		BinaryAssetsDirectory: assets,
	}
	cfg, err := env.Start()
	if err != nil {
		t.Fatalf("start envtest: %v", err)
	}
	t.Cleanup(func() {
		if err := env.Stop(); err != nil {
			t.Errorf("stop envtest: %v", err)
		}
	})

	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{clientgoscheme.AddToScheme, loopruntimev1.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	newClient := func(c *rest.Config) client.Client {
		cl, err := client.New(c, client.Options{Scheme: scheme})
		if err != nil {
			t.Fatal(err)
		}
		return cl
	}
	as := func(user string) client.Client {
		ns := strings.Split(user, ":")[2]
		c := rest.CopyConfig(cfg)
		c.Impersonate = rest.ImpersonationConfig{
			UserName: user,
			Groups:   []string{"system:serviceaccounts", "system:serviceaccounts:" + ns, "system:authenticated"},
		}
		return newClient(c)
	}
	sa := func(name string) string { return "system:serviceaccount:" + platformNamespace + ":" + name }
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	c := &cell{clientset: cs, admin: newClient(cfg), agent: as(sa(agentSA)), operator: as(sa(operatorSA)), registry: as(sa(registrySA)), as: as}

	ctx := context.Background()
	mustCreate(t, c.admin, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: platformNamespace}})
	for _, obj := range renderDeliveryContract(t) {
		if err := c.admin.Create(ctx, obj); err != nil {
			t.Fatalf("install %s %s: %v", obj.GetKind(), obj.GetName(), err)
		}
	}
	return c
}

// renderDeliveryContract renders the chart templates a cell installs.
func renderDeliveryContract(t *testing.T) []*unstructured.Unstructured {
	t.Helper()
	chart := filepath.Join("..", "..", "..", "charts", "loop-runtime-admission-policies")
	cmd := exec.Command("helm", "template", "admission-policies", chart, "--namespace", platformNamespace,
		"--show-only", "templates/vap-cell-delivery.yaml", "--show-only", "templates/rbac-cell-delivery.yaml")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("helm template: %v: %s", err, stderr.String())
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
	if len(objs) == 0 {
		t.Fatal("the chart rendered no delivery contract (vaps.cellDelivery off?)")
	}
	return objs
}

func mustCreate(t *testing.T, c client.Client, obj client.Object) {
	t.Helper()
	if err := c.Create(context.Background(), obj); err != nil {
		t.Fatalf("create %T %s: %v", obj, obj.GetName(), err)
	}
}

// namespace creates a delivery namespace, labelled as the tenant controller
// creates it, and, unless role is empty, the CellEnvironment parameter the
// tenant controller derives for it.
func (c *cell) namespace(t *testing.T, name string, id loopruntimev1.EnvironmentIdentity, epoch int64, role loopruntimev1.NamespaceRole) *corev1.Namespace {
	t.Helper()
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{deliveryLabel: "true"}}}
	mustCreate(t, c.admin, ns)
	if role != "" {
		mustCreate(t, c.registry, param(name, string(ns.UID), id, epoch, role, nil))
	}
	return ns
}

func param(ns, nsUID string, id loopruntimev1.EnvironmentIdentity, epoch int64, role loopruntimev1.NamespaceRole, hosts []string) *loopruntimev1.CellEnvironment {
	return &loopruntimev1.CellEnvironment{
		ObjectMeta: metav1.ObjectMeta{Name: loopruntimev1.CellEnvironmentParameterName, Namespace: ns},
		Spec: loopruntimev1.CellEnvironmentSpec{
			Identity: id, CellID: "cell-0", Epoch: epoch, NamespaceUID: nsUID, Role: role, Hosts: hosts,
		},
	}
}

func release(ns, name string, id loopruntimev1.EnvironmentIdentity, epoch, revision int64) *loopruntimev1.EnvironmentRelease {
	return &loopruntimev1.EnvironmentRelease{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Spec:       loopruntimev1.EnvironmentReleaseSpec{Identity: id, Epoch: epoch, Revision: revision},
	}
}

func deployment(ns, name string, id loopruntimev1.EnvironmentIdentity, image string, mutate func(*appsv1.Deployment)) *appsv1.Deployment {
	labels := map[string]string{"app": name}
	d := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, Labels: map[string]string{
			"runtime.getloopscale.com/tenant-uid":      id.TenantUID,
			"runtime.getloopscale.com/project-uid":     id.ProjectUID,
			"runtime.getloopscale.com/environment-uid": id.EnvironmentUID,
		}},
		Spec: appsv1.DeploymentSpec{
			Selector: &metav1.LabelSelector{MatchLabels: labels},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: image}}},
			},
		},
	}
	if mutate != nil {
		mutate(d)
	}
	return d
}

// recreateNamespace deletes a namespace as the namespace controller would
// (its contents first, then the kubernetes finalizer; envtest runs no
// controller manager) and creates it again under the same name.
func (c *cell) recreateNamespace(t *testing.T, ns *corev1.Namespace) *corev1.Namespace {
	t.Helper()
	ctx := context.Background()
	for _, list := range []client.ObjectList{&loopruntimev1.EnvironmentReleaseList{}, &loopruntimev1.CellEnvironmentList{}} {
		if err := c.admin.DeleteAllOf(ctx, objectOf(t, list), client.InNamespace(ns.Name)); err != nil {
			t.Fatalf("empty namespace %s: %v", ns.Name, err)
		}
	}
	if err := c.admin.Delete(ctx, ns); err != nil {
		t.Fatal(err)
	}
	current := &corev1.Namespace{}
	if err := c.admin.Get(ctx, client.ObjectKeyFromObject(ns), current); err != nil {
		t.Fatal(err)
	}
	current.Spec.Finalizers = nil
	if _, err := c.clientset.CoreV1().Namespaces().Finalize(ctx, current, metav1.UpdateOptions{}); err != nil {
		t.Fatalf("finalize namespace %s: %v", ns.Name, err)
	}
	deadline := time.Now().Add(30 * time.Second)
	for {
		err := c.admin.Get(ctx, client.ObjectKeyFromObject(ns), &corev1.Namespace{})
		if apierrors.IsNotFound(err) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("namespace %s still present after finalize: %v", ns.Name, err)
		}
		time.Sleep(100 * time.Millisecond)
	}
	again := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns.Name, Labels: map[string]string{deliveryLabel: "true"}}}
	mustCreate(t, c.admin, again)
	return again
}

func objectOf(t *testing.T, list client.ObjectList) client.Object {
	t.Helper()
	switch list.(type) {
	case *loopruntimev1.EnvironmentReleaseList:
		return &loopruntimev1.EnvironmentRelease{}
	case *loopruntimev1.CellEnvironmentList:
		return &loopruntimev1.CellEnvironment{}
	}
	t.Fatalf("no object for %T", list)
	return nil
}

// waitForPolicies blocks until the API server enforces the policies: a
// release for another tenant is refused in a namespace whose parameter names
// tenant A. The policies take effect once the API server's informers see them.
func (c *cell) waitForPolicies(t *testing.T) {
	t.Helper()
	c.namespace(t, "policy-probe", tenantA, 1, loopruntimev1.NamespaceRoleApp)
	deadline := time.Now().Add(60 * time.Second)
	for {
		err := c.agent.Create(context.Background(), release("policy-probe", "probe", tenantB, 1, 1))
		if outcome(err) == "denied" && strings.Contains(err.Error(), "ValidatingAdmissionPolicy") {
			return
		}
		if err == nil {
			if derr := c.admin.Delete(context.Background(), release("policy-probe", "probe", tenantB, 1, 1)); derr != nil {
				t.Fatal(derr)
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("the delivery policies were not enforced within 60s; last answer: %v", err)
		}
		time.Sleep(250 * time.Millisecond)
	}
}

// outcome runs one write and reports whether the API server admitted it.
func outcome(err error) string {
	switch {
	case err == nil:
		return "allowed"
	case apierrors.IsForbidden(err) || apierrors.IsInvalid(err):
		return "denied"
	default:
		return fmt.Sprintf("error: %v", err)
	}
}

func expect(t *testing.T, what string, err error, want string) {
	t.Helper()
	if got := outcome(err); got != want {
		t.Errorf("%s: %s, want %s (%v)", what, got, want, err)
	}
}

func TestAdmissionBindsNamespaceOwnerAndEpoch(t *testing.T) {
	c := startCell(t)
	c.waitForPolicies(t)
	ctx := context.Background()

	nsA := c.namespace(t, "shop-production-a", tenantA, 1, loopruntimev1.NamespaceRoleApp)
	c.namespace(t, "shop-production-b", tenantB, 2, loopruntimev1.NamespaceRoleApp)
	c.namespace(t, "shop-production-a-run", tenantA, 1, loopruntimev1.NamespaceRoleRun)

	expect(t, "agent creates tenant A's release in A's namespace", c.agent.Create(ctx, release(nsA.Name, "r1", tenantA, 1, 1)), "allowed")
	expect(t, "agent creates tenant B's release in A's namespace", c.agent.Create(ctx, release(nsA.Name, "cross", tenantB, 1, 1)), "denied")
	expect(t, "agent creates a release for epoch 2 where epoch 1 is authorized", c.agent.Create(ctx, release(nsA.Name, "promoted", tenantA, 2, 1)), "denied")
	expect(t, "agent creates tenant B's release at its epoch 2 in B's namespace", c.agent.Create(ctx, release("shop-production-b", "r1", tenantB, 2, 1)), "allowed")
	expect(t, "agent creates tenant B's release at the old epoch 1", c.agent.Create(ctx, release("shop-production-b", "old", tenantB, 1, 1)), "denied")
	expect(t, "agent creates a release in the environment's Run namespace", c.agent.Create(ctx, release("shop-production-a-run", "r1", tenantA, 1, 1)), "denied")

	r := &loopruntimev1.EnvironmentRelease{}
	if err := c.agent.Get(ctx, client.ObjectKey{Namespace: nsA.Name, Name: "r1"}, r); err != nil {
		t.Fatal(err)
	}
	r.Spec.Revision = 3
	expect(t, "agent raises the revision", c.agent.Update(ctx, r), "allowed")
	r.Spec.Revision = 2
	expect(t, "agent lowers the revision", c.agent.Update(ctx, r), "denied")
	r.Spec.Revision, r.Spec.Epoch = 4, 2
	expect(t, "agent moves the release to an epoch the cell did not authorize", c.agent.Update(ctx, r), "denied")

	// The namespace's labels select nothing: changing them changes no check.
	nsLabels := nsA.DeepCopy()
	nsLabels.Labels = map[string]string{"runtime.getloopscale.com/tenant": "someone-else", "admission": "off"}
	if err := c.admin.Update(ctx, nsLabels); err != nil {
		t.Fatal(err)
	}
	expect(t, "agent creates tenant B's release after A's namespace was relabelled", c.agent.Create(ctx, release(nsA.Name, "relabelled", tenantB, 1, 1)), "denied")
	expect(t, "operator creates tenant B's workload after A's namespace was relabelled", c.operator.Create(ctx, deployment(nsA.Name, "relabelled", tenantB, digestImage, nil)), "denied")
	expect(t, "operator creates tenant A's workload once A's namespace lost its delivery label", c.operator.Create(ctx, deployment(nsA.Name, "unlabelled-ns", tenantA, digestImage, nil)), "denied")

	// A namespace deleted and created again under the same name starts with
	// no parameter, so nothing is admitted until the tenant controller
	// authorizes the new namespace.
	recreated := c.namespace(t, "shop-production-recreated", tenantA, 1, loopruntimev1.NamespaceRoleApp)
	expect(t, "agent creates a release in the original namespace", c.agent.Create(ctx, release(recreated.Name, "r1", tenantA, 1, 1)), "allowed")
	again := c.recreateNamespace(t, recreated)
	if again.UID == recreated.UID {
		t.Fatal("the recreated namespace kept its UID")
	}
	expect(t, "agent creates a release in the recreated namespace", c.agent.Create(ctx, release(recreated.Name, "r1", tenantA, 1, 1)), "denied")
	mustCreate(t, c.registry, param(again.Name, string(again.UID), tenantA, 1, loopruntimev1.NamespaceRoleApp, nil))
	expect(t, "agent creates a release once the new namespace is authorized", c.agent.Create(ctx, release(recreated.Name, "r1", tenantA, 1, 1)), "allowed")

	// Neither delivery identity can raise an epoch or touch a tombstone.
	reg := &loopruntimev1.EnvironmentRegistration{
		ObjectMeta: metav1.ObjectMeta{Name: "shop-production-a", Namespace: platformNamespace},
		Spec: loopruntimev1.EnvironmentRegistrationSpec{
			Identity: tenantA, CellID: "cell-0", Epoch: 1,
			Namespaces: []loopruntimev1.AuthorizedNamespace{{Name: nsA.Name, UID: string(nsA.UID), Role: loopruntimev1.NamespaceRoleApp}},
			Tombstone:  &loopruntimev1.EnvironmentTombstone{DeletedUpToEpoch: 1},
		},
	}
	expect(t, "tenant controller writes the registration", c.registry.Create(ctx, reg), "allowed")
	for name, cl := range map[string]client.Client{"agent": c.agent, "operator": c.operator} {
		pa := &loopruntimev1.CellEnvironment{}
		if err := c.registry.Get(ctx, client.ObjectKey{Namespace: nsA.Name, Name: loopruntimev1.CellEnvironmentParameterName}, pa); err != nil {
			t.Fatal(err)
		}
		pa.Spec.Epoch = 9
		expect(t, name+" raises the authorized epoch", cl.Update(ctx, pa), "denied")
		rg := &loopruntimev1.EnvironmentRegistration{}
		if err := c.registry.Get(ctx, client.ObjectKeyFromObject(reg), rg); err != nil {
			t.Fatal(err)
		}
		rg.Spec.Tombstone = nil
		expect(t, name+" clears the tombstone", cl.Update(ctx, rg), "denied")
		expect(t, name+" writes a parameter into a new namespace", cl.Create(ctx, param("policy-probe", "x", tenantA, 1, loopruntimev1.NamespaceRoleApp, nil)), "denied")
	}
}

func TestMissingAdmissionParameterDeniesMutation(t *testing.T) {
	c := startCell(t)
	c.waitForPolicies(t)
	ctx := context.Background()

	ns := c.namespace(t, "shop-production-a", tenantA, 1, loopruntimev1.NamespaceRoleApp)
	expect(t, "agent creates a release while the parameter exists", c.agent.Create(ctx, release(ns.Name, "r1", tenantA, 1, 1)), "allowed")
	expect(t, "operator creates a workload while the parameter exists", c.operator.Create(ctx, deployment(ns.Name, "api", tenantA, digestImage, nil)), "allowed")

	p := &loopruntimev1.CellEnvironment{ObjectMeta: metav1.ObjectMeta{Namespace: ns.Name, Name: loopruntimev1.CellEnvironmentParameterName}}
	if err := c.registry.Delete(ctx, p); err != nil {
		t.Fatal(err)
	}

	expect(t, "agent CREATE without the parameter", c.agent.Create(ctx, release(ns.Name, "r2", tenantA, 1, 1)), "denied")
	expect(t, "agent PATCH without the parameter",
		c.agent.Patch(ctx, release(ns.Name, "r1", tenantA, 1, 1), client.RawPatch("application/merge-patch+json", []byte(`{"spec":{"revision":2}}`))), "denied")
	expect(t, "agent DELETE without the parameter", c.agent.Delete(ctx, release(ns.Name, "r1", tenantA, 1, 1)), "denied")
	expect(t, "operator CREATE without the parameter", c.operator.Create(ctx, deployment(ns.Name, "web", tenantA, digestImage, nil)), "denied")
	expect(t, "operator PATCH without the parameter",
		c.operator.Patch(ctx, deployment(ns.Name, "api", tenantA, digestImage, nil), client.RawPatch("application/merge-patch+json", []byte(`{"metadata":{"annotations":{"x":"y"}}}`))), "denied")
	expect(t, "operator DELETE without the parameter", c.operator.Delete(ctx, deployment(ns.Name, "api", tenantA, digestImage, nil)), "denied")
}

func TestDeliveryIdentitiesHoldOnlyTheirAuthority(t *testing.T) {
	c := startCell(t)
	c.waitForPolicies(t)
	ctx := context.Background()

	ns := c.namespace(t, "shop-production-a", tenantA, 1, loopruntimev1.NamespaceRoleApp)
	run := c.namespace(t, "shop-production-a-run", tenantA, 1, loopruntimev1.NamespaceRoleRun)
	mustCreate(t, c.registry, &loopruntimev1.EnvironmentRegistration{
		ObjectMeta: metav1.ObjectMeta{Name: "shop-production-a", Namespace: platformNamespace},
		Spec: loopruntimev1.EnvironmentRegistrationSpec{Identity: tenantA, CellID: "cell-0", Epoch: 1,
			Namespaces: []loopruntimev1.AuthorizedNamespace{{Name: ns.Name, UID: string(ns.UID), Role: loopruntimev1.NamespaceRoleApp}}},
	})
	get := func(name string) *loopruntimev1.EnvironmentRelease {
		r := &loopruntimev1.EnvironmentRelease{}
		if err := c.admin.Get(ctx, client.ObjectKey{Namespace: ns.Name, Name: name}, r); err != nil {
			t.Fatal(err)
		}
		return r
	}
	getParam := func() *loopruntimev1.CellEnvironment {
		p := &loopruntimev1.CellEnvironment{}
		if err := c.admin.Get(ctx, client.ObjectKey{Namespace: ns.Name, Name: loopruntimev1.CellEnvironmentParameterName}, p); err != nil {
			t.Fatal(err)
		}
		return p
	}
	getReg := func() *loopruntimev1.EnvironmentRegistration {
		r := &loopruntimev1.EnvironmentRegistration{}
		if err := c.admin.Get(ctx, client.ObjectKey{Namespace: platformNamespace, Name: "shop-production-a"}, r); err != nil {
			t.Fatal(err)
		}
		return r
	}

	// The delivery agent.
	expect(t, "agent creates a release", c.agent.Create(ctx, release(ns.Name, "r1", tenantA, 1, 1)), "allowed")
	withFinalizer := release(ns.Name, "r0", tenantA, 1, 1)
	withFinalizer.Finalizers = []string{finalizer}
	expect(t, "agent creates a release with a finalizer", c.agent.Create(ctx, withFinalizer), "denied")
	r := get("r1")
	r.Spec.Revision = 2
	expect(t, "agent raises the release revision", c.agent.Update(ctx, r), "allowed")
	r = get("r1")
	r.Status.ObservedRevision = 2
	expect(t, "agent writes the release status", c.agent.Status().Update(ctx, r), "denied")
	r = get("r1")
	r.Finalizers = []string{finalizer}
	expect(t, "agent adds a finalizer", c.agent.Update(ctx, r), "denied")
	expect(t, "agent creates a workload", c.agent.Create(ctx, deployment(ns.Name, "agent-made", tenantA, digestImage, nil)), "denied")
	p := getParam()
	p.Spec.Epoch = 2
	expect(t, "agent raises the authorized epoch", c.agent.Update(ctx, p), "denied")
	rg := getReg()
	rg.Spec.Tombstone = &loopruntimev1.EnvironmentTombstone{DeletedUpToEpoch: 1}
	expect(t, "agent writes a tombstone", c.agent.Update(ctx, rg), "denied")

	// The cell operator.
	expect(t, "operator creates a release", c.operator.Create(ctx, release(ns.Name, "op-made", tenantA, 1, 1)), "denied")
	r = get("r1")
	r.Spec.Revision = 5
	expect(t, "operator changes a release spec", c.operator.Update(ctx, r), "denied")
	r = get("r1")
	r.Finalizers = []string{finalizer}
	expect(t, "operator adds its finalizer", c.operator.Update(ctx, r), "allowed")
	r = get("r1")
	r.Status.ObservedRevision = 2
	expect(t, "operator writes the release status", c.operator.Status().Update(ctx, r), "allowed")
	r = get("r1")
	r.Finalizers = nil
	expect(t, "operator removes its finalizer", c.operator.Update(ctx, r), "allowed")
	expect(t, "operator creates a workload by digest", c.operator.Create(ctx, deployment(ns.Name, "api", tenantA, digestImage, nil)), "allowed")
	expect(t, "operator creates a workload by tag", c.operator.Create(ctx, deployment(ns.Name, "tagged", tenantA, "registry.example/app:1.0", nil)), "denied")
	expect(t, "operator creates another tenant's workload", c.operator.Create(ctx, deployment(ns.Name, "foreign", tenantB, digestImage, nil)), "denied")
	expect(t, "operator creates an unlabelled workload", c.operator.Create(ctx, deployment(ns.Name, "bare", tenantA, digestImage, func(d *appsv1.Deployment) { d.Labels = nil })), "denied")
	privileged := true
	expect(t, "operator creates a privileged workload", c.operator.Create(ctx, deployment(ns.Name, "priv", tenantA, digestImage, func(d *appsv1.Deployment) {
		d.Spec.Template.Spec.Containers[0].SecurityContext = &corev1.SecurityContext{Privileged: &privileged}
	})), "denied")
	expect(t, "operator creates a workload on the host network", c.operator.Create(ctx, deployment(ns.Name, "hostnet", tenantA, digestImage, func(d *appsv1.Deployment) {
		d.Spec.Template.Spec.HostNetwork = true
	})), "denied")
	expect(t, "operator creates a workload with a host path", c.operator.Create(ctx, deployment(ns.Name, "hostpath", tenantA, digestImage, func(d *appsv1.Deployment) {
		d.Spec.Template.Spec.Volumes = []corev1.Volume{{Name: "h", VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: "/"}}}}
	})), "denied")
	job := func(nsName, name string) *batchv1.Job {
		return &batchv1.Job{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: nsName, Labels: map[string]string{
				"runtime.getloopscale.com/tenant-uid": tenantA.TenantUID, "runtime.getloopscale.com/project-uid": tenantA.ProjectUID,
				"runtime.getloopscale.com/environment-uid": tenantA.EnvironmentUID,
			}},
			Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
				RestartPolicy: corev1.RestartPolicyNever, Containers: []corev1.Container{{Name: "run", Image: digestImage}},
			}}},
		}
	}
	expect(t, "operator creates a Job in the App namespace", c.operator.Create(ctx, job(ns.Name, "j1")), "denied")
	expect(t, "operator creates a Job in the Run namespace", c.operator.Create(ctx, job(run.Name, "j1")), "allowed")
	expect(t, "operator creates a workload in the Run namespace", c.operator.Create(ctx, deployment(run.Name, "api", tenantA, digestImage, nil)), "denied")
	expect(t, "operator writes a parameter", c.operator.Update(ctx, getParam()), "denied")
	rg = getReg()
	rg.Spec.Epoch = 2
	expect(t, "operator raises the registration's epoch", c.operator.Update(ctx, rg), "denied")
	expect(t, "operator creates a Secret", c.operator.Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "s", Namespace: ns.Name}}), "denied")
	expect(t, "operator deletes its workload", c.operator.Delete(ctx, deployment(ns.Name, "api", tenantA, digestImage, nil)), "allowed")

	// The tenant controller.
	expect(t, "tenant controller creates a release", c.registry.Create(ctx, release(ns.Name, "tc-made", tenantA, 1, 1)), "denied")
	expect(t, "tenant controller creates a workload", c.registry.Create(ctx, deployment(ns.Name, "tc-made", tenantA, digestImage, nil)), "denied")
	p = getParam()
	p.Spec.Epoch = 2
	expect(t, "tenant controller authorizes epoch 2", c.registry.Update(ctx, p), "allowed")
	expect(t, "agent creates a release at the newly authorized epoch", c.agent.Create(ctx, release(ns.Name, "r-epoch2", tenantA, 2, 1)), "allowed")

	// Every other namespace keeps working for everyone but the operator.
	other := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "monitoring"}}
	mustCreate(t, c.admin, other)
	expect(t, "an admin creates a Deployment where no environment lives", c.admin.Create(ctx, deployment(other.Name, "prometheus", tenantA, "registry.example/prometheus:v3", func(d *appsv1.Deployment) { d.Labels = nil })), "allowed")
	expect(t, "an admin creates a Service where no environment lives", c.admin.Create(ctx, &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "prometheus", Namespace: other.Name},
		Spec:       corev1.ServiceSpec{Ports: []corev1.ServicePort{{Port: 9090}}},
	}), "allowed")
	expect(t, "an admin deletes a Deployment where no environment lives", c.admin.Delete(ctx, deployment(other.Name, "prometheus", tenantA, digestImage, nil)), "allowed")
	expect(t, "operator creates a workload where no environment lives", c.operator.Create(ctx, deployment(other.Name, "op", tenantA, digestImage, nil)), "denied")

	// The agent deletes a release it wrote.
	expect(t, "agent deletes a release", c.agent.Delete(ctx, get("r1")), "allowed")
}

// A namespace that goes away takes its releases with it, but the API server
// resolves the parameter before it looks at who is asking: once the
// CellEnvironment is gone, even the namespace controller is denied. The tenant
// controller therefore holds the parameter with a finalizer until the
// namespace is empty; while it does, the namespace controller deletes the
// release and the operator removes its finalizer.
func TestNamespaceTeardownNeedsTheParameterHeld(t *testing.T) {
	c := startCell(t)
	c.waitForPolicies(t)
	ctx := context.Background()
	namespaceController := c.as("system:serviceaccount:kube-system:namespace-controller")
	const paramFinalizer = "runtime.getloopscale.com/cell-environment"

	for _, held := range []bool{true, false} {
		name := fmt.Sprintf("teardown-held-%t", held)
		want := "denied"
		if held {
			want = "allowed"
		}
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{deliveryLabel: "true"}}}
		mustCreate(t, c.admin, ns)
		p := param(name, string(ns.UID), tenantA, 1, loopruntimev1.NamespaceRoleApp, nil)
		if held {
			p.Finalizers = []string{paramFinalizer}
		}
		mustCreate(t, c.registry, p)
		expect(t, name+": agent creates a release", c.agent.Create(ctx, release(name, "r1", tenantA, 1, 1)), "allowed")
		r := &loopruntimev1.EnvironmentRelease{}
		if err := c.operator.Get(ctx, client.ObjectKey{Namespace: name, Name: "r1"}, r); err != nil {
			t.Fatal(err)
		}
		r.Finalizers = []string{finalizer}
		expect(t, name+": operator adds its finalizer", c.operator.Update(ctx, r), "allowed")

		// The namespace controller empties the namespace, the parameter first.
		expect(t, name+": namespace controller deletes the parameter",
			namespaceController.Delete(ctx, &loopruntimev1.CellEnvironment{ObjectMeta: metav1.ObjectMeta{Namespace: name, Name: loopruntimev1.CellEnvironmentParameterName}}), "allowed")
		expect(t, name+": namespace controller deletes the release", namespaceController.Delete(ctx, release(name, "r1", tenantA, 1, 1)), want)

		r = &loopruntimev1.EnvironmentRelease{}
		if err := c.operator.Get(ctx, client.ObjectKey{Namespace: name, Name: "r1"}, r); err != nil {
			t.Fatal(err)
		}
		r.Finalizers = nil
		expect(t, name+": operator removes its finalizer while the namespace terminates", c.operator.Update(ctx, r), want)
	}
}
