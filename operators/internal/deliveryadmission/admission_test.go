// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package deliveryadmission_test proves the delivery contract of a cell (#1066)
// against a real API server: the admission policies and RBAC the
// loop-runtime-admission-policies chart installs, exercised with the real
// identities of the delivery agent, the cell operator and the tenant
// controller.
package deliveryadmission_test

import (
	"context"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/controller-runtime/pkg/client"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/celltest"
	"github.com/getloopscale/loop-runtime/operators/internal/routes"
)

const (
	platformNamespace = "loop-runtime-system"
	agentSA           = "loop-runtime-delivery-agent"
	operatorSA        = "loop-runtime-delivery-operator"
	registrySA        = "loop-runtime-cell-registry-writer"
	finalizer         = "runtime.getloopscale.com/environment-release"
	deliveryLabel     = "runtime.getloopscale.com/delivery-namespace"
	digestImage       = "registry.example/app@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	envoyDigestImage  = "registry.example/envoy@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
)

var (
	tenantA = loopruntimev1.EnvironmentIdentity{TenantID: "tn-dout-a", ProjectID: "proj-shop-a", EnvironmentUID: "0c000000-0000-4000-8000-000000000001"}
	// Tenant B names its project and environment like tenant A; only the UIDs differ.
	tenantB = loopruntimev1.EnvironmentIdentity{TenantID: "tn-dout-b", ProjectID: "proj-shop-b", EnvironmentUID: "0c000000-0000-4000-8000-000000000002"}
)

// cell is one envtest API server with the chart's delivery contract installed.
type cell struct {
	cell      *celltest.Cell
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
	k := celltest.Start(t, thirdPartyCRDs...)
	cs, err := kubernetes.NewForConfig(k.Config)
	if err != nil {
		t.Fatal(err)
	}
	as := func(user string) client.Client { return k.As(t, user) }
	return &cell{
		cell: k, clientset: cs, admin: k.Admin, as: as,
		agent:    as(celltest.ServiceAccount(agentSA)),
		operator: as(celltest.ServiceAccount(operatorSA)),
		registry: as(celltest.ServiceAccount(registrySA)),
	}
}

// thirdPartyCRDs are the CRDs of the controllers a cell runs beside the
// operator, at the versions the cells install: Argo Rollouts v1.7.2, KEDA
// 2.21.2, the KEDA HTTP add-on 0.16.1, cert-manager v1.21.4 and External Secrets v0.18.2 (vendored in
// testdata/crds, one directory per project with its license), and Traefik's from the
// traefik-crds chart the cells install.
var thirdPartyCRDs = []string{
	filepath.Join("testdata", "crds", "argo-rollouts"),
	filepath.Join("testdata", "crds", "keda"),
	filepath.Join("testdata", "crds", "keda-http-add-on"),
	filepath.Join("testdata", "crds", "cert-manager"),
	filepath.Join("testdata", "crds", "external-secrets"),
	filepath.Join(celltest.RepoRoot(), "infra", "helm", "traefik-crds", "files"),
}

func ptr[T any](v T) *T { return &v }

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
	ns := deliveryNamespace(name, id.EnvironmentUID)
	mustCreate(t, c.registry, ns)
	if role != "" {
		mustCreate(t, c.registry, param(name, string(ns.UID), id, epoch, role, nil))
		c.awaitParameter(t, name, id, epoch)
	}
	return ns
}

// The execution profile, limits and references every test environment is
// registered with.
var (
	testProfile = loopruntimev1.ExecutionProfile{ServiceAccountName: "loop-runtime-app", PriorityClassName: "loop-runtime-tenant-pro"}
	testLimits  = loopruntimev1.EnvironmentLimits{
		MaxReplicas:               5,
		ContainerCPU:              resource.MustParse("1"),
		ContainerMemory:           resource.MustParse("1Gi"),
		ContainerEphemeralStorage: resource.MustParse("1Gi"),
	}
	testReferences = loopruntimev1.AuthorizedReferences{Secrets: []string{"app-env"}}
)

func param(ns, nsUID string, id loopruntimev1.EnvironmentIdentity, epoch int64, role loopruntimev1.NamespaceRole, hosts []string) *loopruntimev1.CellEnvironment {
	return &loopruntimev1.CellEnvironment{
		ObjectMeta: metav1.ObjectMeta{Name: loopruntimev1.CellEnvironmentParameterName, Namespace: ns},
		Spec: loopruntimev1.CellEnvironmentSpec{
			Identity: id, CellID: "cell-0", Epoch: epoch, NamespaceUID: nsUID, Role: role, Hosts: hosts,
			ExecutionProfile: testProfile, Limits: testLimits, References: testReferences,
		},
	}
}

// podSpec is a pod that fits the test registration.
func podSpec(image string) corev1.PodSpec {
	return corev1.PodSpec{
		ServiceAccountName: testProfile.ServiceAccountName,
		PriorityClassName:  testProfile.PriorityClassName,
		Containers: []corev1.Container{{
			Name: "app", Image: image,
			Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
				corev1.ResourceCPU: resource.MustParse("500m"), corev1.ResourceMemory: resource.MustParse("512Mi"),
				corev1.ResourceEphemeralStorage: resource.MustParse("512Mi"),
			}},
			EnvFrom: []corev1.EnvFromSource{{SecretRef: &corev1.SecretEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: "app-env"}}}},
		}},
	}
}

func release(ns, name string, id loopruntimev1.EnvironmentIdentity, epoch, revision int64) *loopruntimev1.EnvironmentRelease {
	return &loopruntimev1.EnvironmentRelease{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Spec:       loopruntimev1.EnvironmentReleaseSpec{Identity: id, Epoch: epoch, Revision: revision, Snapshot: []byte("snapshot")},
	}
}

func deployment(ns, name string, id loopruntimev1.EnvironmentIdentity, image string, mutate func(*appsv1.Deployment)) *appsv1.Deployment {
	labels := map[string]string{"app": name}
	d := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, Labels: map[string]string{
			"runtime.getloopscale.com/tenant-id":       id.TenantID,
			"runtime.getloopscale.com/project-id":      id.ProjectID,
			"runtime.getloopscale.com/environment-uid": id.EnvironmentUID,
		}},
		Spec: appsv1.DeploymentSpec{
			Selector: &metav1.LabelSelector{MatchLabels: labels},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec:       podSpec(image),
			},
		},
	}
	if mutate != nil {
		mutate(d)
	}
	return d
}

// removeNamespace deletes a namespace as the namespace controller would (its contents first,
// then the kubernetes finalizer; envtest runs no controller manager) and waits until the name
// is free. A namespace that does not exist is left alone.
func (c *cell) removeNamespace(t *testing.T, name string) {
	t.Helper()
	ctx := context.Background()
	current := &corev1.Namespace{}
	if err := c.admin.Get(ctx, client.ObjectKey{Name: name}, current); apierrors.IsNotFound(err) {
		return
	} else if err != nil {
		t.Fatal(err)
	}
	// Only the namespace controller deletes a release, once the namespace is going away.
	if err := c.admin.Delete(ctx, current); err != nil {
		t.Fatal(err)
	}
	c.emptyReleasesAsNamespaceController(t, name)
	if err := c.admin.DeleteAllOf(ctx, &loopruntimev1.CellEnvironment{}, client.InNamespace(name)); err != nil {
		t.Fatalf("empty namespace %s: %v", name, err)
	}
	if err := c.admin.Get(ctx, client.ObjectKey{Name: name}, current); err != nil {
		t.Fatal(err)
	}
	current.Spec.Finalizers = nil
	if _, err := c.clientset.CoreV1().Namespaces().Finalize(ctx, current, metav1.UpdateOptions{}); err != nil {
		t.Fatalf("finalize namespace %s: %v", name, err)
	}
	deadline := time.Now().Add(30 * time.Second)
	for {
		err := c.admin.Get(ctx, client.ObjectKey{Name: name}, &corev1.Namespace{})
		if apierrors.IsNotFound(err) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("namespace %s still present after finalize: %v", name, err)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// recreateNamespace deletes a namespace as the namespace controller would and creates it again
// under the same name.
func (c *cell) recreateNamespace(t *testing.T, ns *corev1.Namespace) *corev1.Namespace {
	t.Helper()
	c.removeNamespace(t, ns.Name)
	again := deliveryNamespace(ns.Name, ns.Labels[environmentLabel])
	mustCreate(t, c.registry, again)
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

// waitForPolicies blocks until the API server enforces each of the three
// delivery policies, each proven by a dry-run write it alone refuses, with its
// own message: a release for another tenant (the release policy), another
// tenant's workload by the operator (the operator-writes policy), and an
// operator write into a namespace without the delivery label (the
// operator-namespaces policy). The policies take effect once the API server's
// informers see them, and each may arrive on its own.
func (c *cell) waitForPolicies(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	c.namespace(t, "policy-probe", tenantA, 1, loopruntimev1.NamespaceRoleApp)
	mustCreate(t, c.admin, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "policy-probe-unlabelled"}})
	c.awaitRefusal(t, "the release policy", func() error {
		return c.agent.Create(ctx, release("policy-probe", "probe", tenantB, 1, 1), client.DryRunAll)
	}, releasePolicy, "The release names another tenant")
	c.awaitRefusal(t, "the operator-writes policy", func() error {
		return c.operator.Create(ctx, deployment("policy-probe", "probe", tenantB, digestImage, nil), client.DryRunAll)
	}, writesPolicy, "not labelled with the tenant, project and environment UIDs")
	c.awaitRefusal(t, "the operator-namespaces policy", func() error {
		return c.operator.Create(ctx, deployment("policy-probe-unlabelled", "probe", tenantA, digestImage, nil), client.DryRunAll)
	}, namespacesPolicy, "writes only into the delivery namespaces")
}

// awaitRefusal repeats a dry-run write until the named policy refuses it with
// the expected message, and fails with the last answer at the deadline.
func (c *cell) awaitRefusal(t *testing.T, state string, probe func() error, policy, detail string) {
	t.Helper()
	deadline := time.Now().Add(propagationDeadline)
	for {
		v := classify(probe())
		if v.policy == policy && strings.Contains(v.detail, detail) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s did not refuse its probe within %s; last answer: %s", state, propagationDeadline, v)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// The delivery policies, by name.
const (
	releasePolicy    = "loop-runtime-environment-release"
	writesPolicy     = "loop-runtime-cell-operator-writes"
	previewPolicy    = "loop-runtime-preview-entry-point"
	namespacesPolicy = "loop-runtime-cell-operator-namespaces"
	// The cell operator's CREATE and DELETE of namespaces, and the labels of a namespace
	// created again for cleanup (#1202).
	cleanupNamespacesPolicy     = "loop-runtime-cell-operator-cleanup-namespaces"
	cleanupStaysClosedPolicy    = "loop-runtime-cleanup-namespaces-stay-closed"
	cleanupTakesNoObjectsPolicy = "loop-runtime-cleanup-namespaces-take-no-objects"
	holdsPolicy                 = "loop-runtime-cell-operator-holds"
	noHTTPScaledObjectsPolicy   = "loop-runtime-no-httpscaledobjects"
)

// noParameter is how the API server says the binding found no CellEnvironment.
const noParameter = "no params found for policy binding with `Deny` parameterNotFoundAction"

// verdict is the API server's answer to one write: who refused it and why.
type verdict struct {
	cause  string // allowed, rbac, structural, admission or other
	policy string // the refusing ValidatingAdmissionPolicy, for cause admission
	detail string // the refusal message
}

func (v verdict) String() string {
	if v.policy != "" {
		return fmt.Sprintf("%s by %s: %s", v.cause, v.policy, v.detail)
	}
	return fmt.Sprintf("%s: %s", v.cause, v.detail)
}

var policyDenial = regexp.MustCompile(`ValidatingAdmissionPolicy '([^']+)' with binding '[^']+' denied request: (.*)$`)

// classify separates the three gates a write passes, in the order the API
// server runs them: authorization (RBAC), the schema of the resource
// (structural validation) and the admission policies.
func classify(err error) verdict {
	if err == nil {
		return verdict{cause: "allowed"}
	}
	msg := err.Error()
	if m := policyDenial.FindStringSubmatch(msg); m != nil {
		return verdict{cause: "admission", policy: m[1], detail: m[2]}
	}
	switch {
	case apierrors.IsForbidden(err) && strings.Contains(msg, " cannot "):
		return verdict{cause: "rbac", detail: msg}
	case apierrors.IsInvalid(err):
		return verdict{cause: "structural", detail: msg}
	}
	return verdict{cause: "other", detail: msg}
}

func expectAllowed(t *testing.T, what string, err error) {
	t.Helper()
	if v := classify(err); v.cause != "allowed" {
		t.Errorf("%s: %s, want allowed", what, v)
	}
}

// expectRBAC wants the write refused by authorization, before admission.
func expectRBAC(t *testing.T, what string, err error) {
	t.Helper()
	if v := classify(err); v.cause != "rbac" {
		t.Errorf("%s: %s, want an RBAC refusal", what, v)
	}
}

// expectStructural wants the write refused by the resource's schema, with a
// message that names the field.
func expectStructural(t *testing.T, what string, err error, field string) {
	t.Helper()
	if v := classify(err); v.cause != "structural" || !strings.Contains(v.detail, field) {
		t.Errorf("%s: %s, want a structural refusal naming %s", what, v, field)
	}
}

// expectPolicy wants the write refused by the named policy, for the reason
// whose message contains detail.
func expectPolicy(t *testing.T, what string, err error, policy, detail string) {
	t.Helper()
	if v := classify(err); v.cause != "admission" || v.policy != policy || !strings.Contains(v.detail, detail) {
		t.Errorf("%s: %s, want a refusal by %s containing %q", what, v, policy, detail)
	}
}

// propagationDeadline bounds how long the API server's informers may take to
// see a parameter the test wrote.
const propagationDeadline = 30 * time.Second

// awaitParameter blocks until the admission plugin resolves the namespace's
// CellEnvironment at the given epoch: a dry-run release of that identity and
// epoch is admitted, or refused only for the namespace's role. The policies
// read parameters from an informer, so a write the test made a moment ago may
// not be visible yet.
func (c *cell) awaitParameter(t *testing.T, ns string, id loopruntimev1.EnvironmentIdentity, epoch int64) {
	t.Helper()
	c.await(t, ns, id, epoch, "the parameter at epoch "+fmt.Sprint(epoch), func(v verdict) bool {
		return v.cause == "allowed" || (v.policy == releasePolicy && strings.Contains(v.detail, roleMessage))
	})
}

// awaitNoParameter blocks until the admission plugin no longer finds the
// namespace's CellEnvironment.
func (c *cell) awaitNoParameter(t *testing.T, ns string) {
	t.Helper()
	c.await(t, ns, tenantA, 1, "no parameter", func(v verdict) bool {
		return v.policy == releasePolicy && strings.Contains(v.detail, noParameter)
	})
}

func (c *cell) await(t *testing.T, ns string, id loopruntimev1.EnvironmentIdentity, epoch int64, state string, reached func(verdict) bool) {
	t.Helper()
	deadline := time.Now().Add(propagationDeadline)
	for {
		v := classify(c.agent.Create(context.Background(), release(ns, "propagation-probe", id, epoch, 1), client.DryRunAll))
		if reached(v) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("admission in %s did not reach %s within %s; last answer to a dry-run release: %s", ns, state, propagationDeadline, v)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// roleMessage is the release policy's refusal in a namespace whose role is not App.
const roleMessage = "An EnvironmentRelease belongs in an App namespace"

// The KEDA HTTP add-on 0.16.1 turns every HTTPScaledObject into a route of its interceptor, and
// a route with hosts wins over the platform's header routes. No one creates or changes one: the
// policy refuses an administrator, and the cell operator holds no grant on them.
func TestNoOneWritesAnHTTPScaledObject(t *testing.T) {
	c := startCell(t)
	c.waitForPolicies(t)
	ns := c.namespace(t, "shop-production-hso", tenantA, 1, loopruntimev1.NamespaceRoleApp)
	hso := func(name string) *unstructured.Unstructured {
		o := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "http.keda.sh/v1alpha1", "kind": "HTTPScaledObject",
			"metadata": map[string]any{"namespace": ns.Name, "name": name},
			"spec": map[string]any{
				"hosts":          []any{"shop.other-tenant.example.com"},
				"scaleTargetRef": map[string]any{"name": "shop-api", "service": "shop-api", "port": int64(8080)},
				"replicas":       map[string]any{"min": int64(0), "max": int64(3)},
				"scalingMetric":  map[string]any{"concurrency": map[string]any{"targetValue": int64(100)}},
			},
		}}
		return o
	}
	c.awaitRefusal(t, "the HTTPScaledObject policy", func() error {
		return c.admin.Create(context.Background(), hso("probe"), client.DryRunAll)
	}, noHTTPScaledObjectsPolicy, "HTTPScaledObjects are not used")
	expectPolicy(t, "an administrator creates an HTTPScaledObject", c.admin.Create(context.Background(), hso("admin")), noHTTPScaledObjectsPolicy, "HTTPScaledObjects are not used")
	// The cell operator has no grant on them at all: authorization refuses it before admission.
	expectRBAC(t, "the cell operator creates an HTTPScaledObject", c.operator.Create(context.Background(), hso("operator")))
}

func TestAdmissionBindsNamespaceOwnerAndEpoch(t *testing.T) {
	c := startCell(t)
	c.waitForPolicies(t)
	// The delivery-namespaces policy refuses the label's removal below; waitForPolicies
	// probes only the release and operator policies.
	c.awaitRegistryPolicies(t)
	ctx := context.Background()

	nsA := c.namespace(t, "shop-production-a", tenantA, 1, loopruntimev1.NamespaceRoleApp)
	c.namespace(t, "shop-production-b", tenantB, 2, loopruntimev1.NamespaceRoleApp)
	c.namespace(t, "shop-production-a-run", tenantA, 1, loopruntimev1.NamespaceRoleRun)

	expectAllowed(t, "agent creates tenant A's release in A's namespace", c.agent.Create(ctx, release(nsA.Name, "r1", tenantA, 1, 1)))
	expectPolicy(t, "agent creates tenant B's release in A's namespace", c.agent.Create(ctx, release(nsA.Name, "cross", tenantB, 1, 1)), releasePolicy, "The release names another tenant")
	expectPolicy(t, "agent creates a release for epoch 2 where epoch 1 is authorized", c.agent.Create(ctx, release(nsA.Name, "promoted", tenantA, 2, 1)), releasePolicy, "but the cell authorizes epoch")
	expectAllowed(t, "agent creates tenant B's release at its epoch 2 in B's namespace", c.agent.Create(ctx, release("shop-production-b", "r1", tenantB, 2, 1)))
	expectPolicy(t, "agent creates tenant B's release at the old epoch 1", c.agent.Create(ctx, release("shop-production-b", "old", tenantB, 1, 1)), releasePolicy, "but the cell authorizes epoch")
	expectPolicy(t, "agent creates a release in the environment's Run namespace", c.agent.Create(ctx, release("shop-production-a-run", "r1", tenantA, 1, 1)), releasePolicy, roleMessage)

	r := &loopruntimev1.EnvironmentRelease{}
	if err := c.agent.Get(ctx, client.ObjectKey{Namespace: nsA.Name, Name: "r1"}, r); err != nil {
		t.Fatal(err)
	}
	r.Spec.Revision = 3
	expectAllowed(t, "agent raises the revision", c.agent.Update(ctx, r))
	// Labels and annotations share one budget in UTF-8 bytes of keys and values, so the
	// release with its largest status still fits in one etcd request.
	// The last character of the padding takes two bytes: a count of characters would admit
	// the write one byte over.
	r.Labels = map[string]string{"example.com/team": "shop"}
	budget := loopruntimev1.MaxReleaseMetadataBytes - len("example.com/padding") - len("example.com/team") - len("shop")
	r.Annotations = map[string]string{"example.com/padding": strings.Repeat("\x01", budget-2) + "é"}
	expectAllowed(t, "agent writes labels and annotations at the budget", c.agent.Update(ctx, r))
	r.Annotations["example.com/padding"] = strings.Repeat("\x01", budget-1) + "é"
	expectPolicy(t, "agent writes labels and annotations one byte over the budget", c.agent.Update(ctx, r), releasePolicy, "at most 32768 fit")
	r.Labels, r.Annotations = nil, nil
	expectAllowed(t, "agent removes the labels and annotations", c.agent.Update(ctx, r))
	r.Spec.Revision = 2
	expectPolicy(t, "agent lowers the revision", c.agent.Update(ctx, r), releasePolicy, "must carry a higher revision")
	r.Spec.Revision, r.Spec.Snapshot = 3, []byte("another snapshot")
	expectPolicy(t, "agent changes the snapshot under the same revision", c.agent.Update(ctx, r), releasePolicy, "must carry a higher revision")
	r.Spec.Snapshot = []byte("snapshot")
	r.Spec.Revision, r.Spec.Epoch = 4, 2
	expectPolicy(t, "agent moves the release to an epoch the cell did not authorize", c.agent.Update(ctx, r), releasePolicy, "but the cell authorizes epoch")

	// The namespace's labels select nothing: changing them changes no check.
	nsLabels := nsA.DeepCopy()
	nsLabels.Labels = map[string]string{deliveryLabel: "true", environmentLabel: tenantA.EnvironmentUID, "runtime.getloopscale.com/tenant": "someone-else", "admission": "off"}
	if err := c.admin.Update(ctx, nsLabels); err != nil {
		t.Fatal(err)
	}
	expectPolicy(t, "agent creates tenant B's release after A's namespace was relabelled", c.agent.Create(ctx, release(nsA.Name, "relabelled", tenantB, 1, 1)), releasePolicy, "The release names another tenant")
	expectPolicy(t, "operator creates tenant B's workload after A's namespace was relabelled", c.operator.Create(ctx, deployment(nsA.Name, "relabelled", tenantB, digestImage, nil)), writesPolicy, "not labelled with the tenant, project and environment UIDs")
	unlabelled := &corev1.Namespace{}
	if err := c.admin.Get(ctx, client.ObjectKeyFromObject(nsA), unlabelled); err != nil {
		t.Fatal(err)
	}
	// The delivery label stays as the registry writer set it (vap-cell-registry.yaml): a
	// namespace never leaves delivery by losing it. The operator's writes into a namespace
	// without it are refused (waitForPolicies' probe).
	delete(unlabelled.Labels, deliveryLabel)
	expectPolicy(t, "a cluster admin takes the delivery label off A's namespace", c.admin.Update(ctx, unlabelled), deliveryNamespacesPolicy, "No update adds, removes or changes the delivery label")

	// A namespace deleted and created again under the same name starts with
	// no parameter, so nothing is admitted until the tenant controller
	// authorizes the new namespace.
	recreated := c.namespace(t, "shop-production-recreated", tenantA, 1, loopruntimev1.NamespaceRoleApp)
	expectAllowed(t, "agent creates a release in the original namespace", c.agent.Create(ctx, release(recreated.Name, "r1", tenantA, 1, 1)))
	again := c.recreateNamespace(t, recreated)
	if again.UID == recreated.UID {
		t.Fatal("the recreated namespace kept its UID")
	}
	c.awaitNoParameter(t, again.Name)
	expectPolicy(t, "agent creates a release in the recreated namespace", c.agent.Create(ctx, release(recreated.Name, "r1", tenantA, 1, 1)), releasePolicy, noParameter)
	mustCreate(t, c.registry, param(again.Name, string(again.UID), tenantA, 1, loopruntimev1.NamespaceRoleApp, nil))
	c.awaitParameter(t, again.Name, tenantA, 1)
	expectAllowed(t, "agent creates a release once the new namespace is authorized", c.agent.Create(ctx, release(recreated.Name, "r1", tenantA, 1, 1)))

	// Neither delivery identity can raise an epoch or touch a tombstone.
	reg := &loopruntimev1.EnvironmentRegistration{
		ObjectMeta: metav1.ObjectMeta{Name: "shop-production-a", Namespace: platformNamespace},
		Spec: loopruntimev1.EnvironmentRegistrationSpec{
			Identity: tenantA, CellID: "cell-0", Epoch: 1,
			Namespaces:       []loopruntimev1.AuthorizedNamespace{{Name: nsA.Name, UID: string(nsA.UID), Role: loopruntimev1.NamespaceRoleApp}},
			Tombstone:        &loopruntimev1.EnvironmentTombstone{DeletedUpToEpoch: 1},
			ExecutionProfile: testProfile, Limits: testLimits, References: testReferences,
		},
	}
	expectAllowed(t, "tenant controller writes the registration", c.registry.Create(ctx, reg))
	for name, cl := range map[string]client.Client{"agent": c.agent, "operator": c.operator} {
		pa := &loopruntimev1.CellEnvironment{}
		if err := c.registry.Get(ctx, client.ObjectKey{Namespace: nsA.Name, Name: loopruntimev1.CellEnvironmentParameterName}, pa); err != nil {
			t.Fatal(err)
		}
		pa.Spec.Epoch = 9
		if name == "operator" {
			// The operator may update a parameter, to release its finalizer once the retirement
			// proved the namespace empty (#2030); the cell registry policy refuses anything else.
			expectPolicy(t, name+" raises the authorized epoch", cl.Update(ctx, pa), registryWritesPolicy, parameterReleaseMessage)
		} else {
			expectRBAC(t, name+" raises the authorized epoch", cl.Update(ctx, pa))
		}
		rg := &loopruntimev1.EnvironmentRegistration{}
		if err := c.registry.Get(ctx, client.ObjectKeyFromObject(reg), rg); err != nil {
			t.Fatal(err)
		}
		rg.Spec.Tombstone = nil
		expectRBAC(t, name+" clears the tombstone", cl.Update(ctx, rg))
		expectRBAC(t, name+" writes a parameter into a new namespace", cl.Create(ctx, param("policy-probe", "x", tenantA, 1, loopruntimev1.NamespaceRoleApp, nil)))
	}
}

func TestMissingAdmissionParameterDeniesMutation(t *testing.T) {
	c := startCell(t)
	c.waitForPolicies(t)
	ctx := context.Background()

	ns := c.namespace(t, "shop-production-a", tenantA, 1, loopruntimev1.NamespaceRoleApp)
	expectAllowed(t, "agent creates a release while the parameter exists", c.agent.Create(ctx, release(ns.Name, "r1", tenantA, 1, 1)))
	expectAllowed(t, "operator creates a workload while the parameter exists", c.operator.Create(ctx, deployment(ns.Name, "api", tenantA, digestImage, nil)))

	p := &loopruntimev1.CellEnvironment{ObjectMeta: metav1.ObjectMeta{Namespace: ns.Name, Name: loopruntimev1.CellEnvironmentParameterName}}
	if err := c.registry.Delete(ctx, p); err != nil {
		t.Fatal(err)
	}
	c.awaitNoParameter(t, ns.Name)

	expectPolicy(t, "agent CREATE without the parameter", c.agent.Create(ctx, release(ns.Name, "r2", tenantA, 1, 1)), releasePolicy, noParameter)
	expectPolicy(t, "agent PATCH without the parameter",
		c.agent.Patch(ctx, release(ns.Name, "r1", tenantA, 1, 1), client.RawPatch("application/merge-patch+json", []byte(`{"spec":{"revision":2}}`))), releasePolicy, noParameter)
	expectRBAC(t, "agent DELETE without the parameter", c.agent.Delete(ctx, release(ns.Name, "r1", tenantA, 1, 1)))
	expectPolicy(t, "operator CREATE without the parameter", c.operator.Create(ctx, deployment(ns.Name, "web", tenantA, digestImage, nil)), writesPolicy, noParameter)
	expectPolicy(t, "operator PATCH without the parameter",
		c.operator.Patch(ctx, deployment(ns.Name, "api", tenantA, digestImage, nil), client.RawPatch("application/merge-patch+json", []byte(`{"metadata":{"annotations":{"x":"y"}}}`))), writesPolicy, noParameter)
	expectPolicy(t, "operator DELETE without the parameter", c.operator.Delete(ctx, deployment(ns.Name, "api", tenantA, digestImage, nil)), writesPolicy, noParameter)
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
			Namespaces:       []loopruntimev1.AuthorizedNamespace{{Name: ns.Name, UID: string(ns.UID), Role: loopruntimev1.NamespaceRoleApp}},
			ExecutionProfile: testProfile, Limits: testLimits, References: testReferences},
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
	expectAllowed(t, "agent creates a release", c.agent.Create(ctx, release(ns.Name, "r1", tenantA, 1, 1)))
	withFinalizer := release(ns.Name, "r0", tenantA, 1, 1)
	withFinalizer.Finalizers = []string{finalizer}
	expectPolicy(t, "agent creates a release with a finalizer", c.agent.Create(ctx, withFinalizer), releasePolicy, "does not set finalizers")
	malformed := release(ns.Name, "malformed", tenantA, 1, 1)
	malformed.Spec.Identity.TenantID = "tenant-a"
	expectStructural(t, "agent creates a release that names its tenant by name", c.agent.Create(ctx, malformed), "spec.identity.tenantID")
	malformed = release(ns.Name, "malformed-project", tenantA, 1, 1)
	malformed.Spec.Identity.ProjectID = "Proj_A"
	expectStructural(t, "agent creates a release with a project ID the API never gives", c.agent.Create(ctx, malformed), "spec.identity.projectID")
	expectStructural(t, "agent creates a release at revision 0", c.agent.Create(ctx, release(ns.Name, "zero", tenantA, 1, 0)), "spec.revision")
	r := get("r1")
	r.Spec.Revision = 2
	expectAllowed(t, "agent raises the release revision", c.agent.Update(ctx, r))
	r = get("r1")
	r.Status.ObservedRevision = 2
	expectRBAC(t, "agent writes the release status", c.agent.Status().Update(ctx, r))
	// The outcome of the spec's revision is the one status field the agent writes, by patch.
	statusPatch := func(doc string) client.Patch { return client.RawPatch(types.MergePatchType, []byte(doc)) }
	expectAllowed(t, "agent records the outcome of the spec's revision",
		c.agent.Status().Patch(ctx, get("r1"), statusPatch(`{"status":{"candidateOutcome":{"epoch":1,"revision":2,"outcome":"Succeeded"}}}`)))
	expectPolicy(t, "agent records the outcome of another revision",
		c.agent.Status().Patch(ctx, get("r1"), statusPatch(`{"status":{"candidateOutcome":{"epoch":1,"revision":1,"outcome":"Failed"}}}`)),
		releasePolicy, "of the epoch and revision its spec names")
	expectPolicy(t, "agent writes another status field with the outcome",
		c.agent.Status().Patch(ctx, get("r1"), statusPatch(`{"status":{"observedRevision":2,"candidateOutcome":{"epoch":1,"revision":2,"outcome":"Failed"}}}`)),
		releasePolicy, "changes no status field but")
	for _, field := range []string{"confirmedRevision", "candidateRevision"} {
		expectPolicy(t, "agent writes the "+field+" the operator restates from its record",
			c.agent.Status().Patch(ctx, get("r1"), statusPatch(`{"status":{"`+field+`":2}}`)),
			releasePolicy, "changes no status field but")
	}
	expectPolicy(t, "operator records an outcome",
		c.operator.Status().Patch(ctx, get("r1"), statusPatch(`{"status":{"candidateOutcome":{"epoch":1,"revision":2,"outcome":"Failed"}}}`)),
		releasePolicy, "Only the delivery agent")
	r = get("r1")
	r.Finalizers = []string{finalizer}
	expectPolicy(t, "agent adds a finalizer", c.agent.Update(ctx, r), releasePolicy, "does not change finalizers")
	expectRBAC(t, "agent creates a workload", c.agent.Create(ctx, deployment(ns.Name, "agent-made", tenantA, digestImage, nil)))
	p := getParam()
	p.Spec.Epoch = 2
	expectRBAC(t, "agent raises the authorized epoch", c.agent.Update(ctx, p))
	rg := getReg()
	rg.Spec.Tombstone = &loopruntimev1.EnvironmentTombstone{DeletedUpToEpoch: 1}
	expectRBAC(t, "agent writes a tombstone", c.agent.Update(ctx, rg))
	// The agent reads the registrations of the platform namespace to find where a
	// command's release goes, and nothing else of them.
	var regs loopruntimev1.EnvironmentRegistrationList
	expectAllowed(t, "agent lists the registrations of the platform namespace", c.agent.List(ctx, &regs, client.InNamespace(platformNamespace)))
	expectRBAC(t, "agent lists registrations in a tenant namespace", c.agent.List(ctx, &regs, client.InNamespace(ns.Name)))
	expectRBAC(t, "agent lists every registration", c.agent.List(ctx, &regs))
	expectRBAC(t, "agent deletes a registration", c.agent.Delete(ctx, getReg()))
	// Its leader election lease, in the platform namespace only.
	lease := func(ns string) *coordinationv1.Lease {
		return &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Name: "delivery-agent.runtime.getloopscale.com", Namespace: ns}}
	}
	expectAllowed(t, "agent takes its lease in the platform namespace", c.agent.Create(ctx, lease(platformNamespace)))
	expectRBAC(t, "agent takes a lease in a tenant namespace", c.agent.Create(ctx, lease(ns.Name)))

	// The cell operator.
	expectRBAC(t, "operator creates a release", c.operator.Create(ctx, release(ns.Name, "op-made", tenantA, 1, 1)))
	r = get("r1")
	r.Spec.Revision = 5
	expectPolicy(t, "operator changes a release spec", c.operator.Update(ctx, r), releasePolicy, "does not change a release spec")
	r = get("r1")
	r.Finalizers = []string{finalizer}
	expectAllowed(t, "operator adds its finalizer", c.operator.Update(ctx, r))
	r = get("r1")
	r.Status.ObservedRevision = 2
	expectAllowed(t, "operator writes the release status", c.operator.Status().Update(ctx, r))
	r = get("r1")
	r.Finalizers = nil
	expectAllowed(t, "operator removes its finalizer", c.operator.Update(ctx, r))
	expectAllowed(t, "operator creates a workload by digest", c.operator.Create(ctx, deployment(ns.Name, "api", tenantA, digestImage, nil)))
	// The in-flight sidecar the drain check reads fits the cell's rules for every container.
	sidecar, err := routes.NewSidecar(envoyDigestImage, 8080, 8081)
	if err != nil {
		t.Fatal(err)
	}
	expectAllowed(t, "operator creates a workload behind the in-flight sidecar", c.operator.Create(ctx, deployment(ns.Name, "api-inflight", tenantA, digestImage, func(d *appsv1.Deployment) {
		d.Spec.Template.Spec.InitContainers = []corev1.Container{sidecar}
	})))
	expectPolicy(t, "operator creates a workload by tag", c.operator.Create(ctx, deployment(ns.Name, "tagged", tenantA, "registry.example/app:1.0", nil)), writesPolicy, "referenced by digest")
	expectPolicy(t, "operator creates another tenant's workload", c.operator.Create(ctx, deployment(ns.Name, "foreign", tenantB, digestImage, nil)), writesPolicy, "not labelled with the tenant, project and environment UIDs")
	expectPolicy(t, "operator creates an unlabelled workload", c.operator.Create(ctx, deployment(ns.Name, "bare", tenantA, digestImage, func(d *appsv1.Deployment) { d.Labels = nil })), writesPolicy, "not labelled with the tenant, project and environment UIDs")
	privileged := true
	expectPolicy(t, "operator creates a privileged workload", c.operator.Create(ctx, deployment(ns.Name, "priv", tenantA, digestImage, func(d *appsv1.Deployment) {
		d.Spec.Template.Spec.Containers[0].SecurityContext = &corev1.SecurityContext{Privileged: &privileged}
	})), writesPolicy, "without privilege")
	expectPolicy(t, "operator creates a workload on the host network", c.operator.Create(ctx, deployment(ns.Name, "hostnet", tenantA, digestImage, func(d *appsv1.Deployment) {
		d.Spec.Template.Spec.HostNetwork = true
	})), writesPolicy, "shares nothing with its node")
	expectPolicy(t, "operator creates a workload with a host path", c.operator.Create(ctx, deployment(ns.Name, "hostpath", tenantA, digestImage, func(d *appsv1.Deployment) {
		d.Spec.Template.Spec.Volumes = []corev1.Volume{{Name: "h", VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: "/"}}}}
	})), writesPolicy, "shares nothing with its node")
	// The registration's execution profile, limits and references.
	profileMessage := "ServiceAccount of the environment's execution profile"
	expectPolicy(t, "operator creates a workload as another ServiceAccount", c.operator.Create(ctx, deployment(ns.Name, "other-sa", tenantA, digestImage, func(d *appsv1.Deployment) {
		d.Spec.Template.Spec.ServiceAccountName = "default"
	})), writesPolicy, profileMessage)
	expectPolicy(t, "operator creates a workload with no ServiceAccount", c.operator.Create(ctx, deployment(ns.Name, "no-sa", tenantA, digestImage, func(d *appsv1.Deployment) {
		d.Spec.Template.Spec.ServiceAccountName = ""
	})), writesPolicy, profileMessage)
	expectPolicy(t, "operator creates a workload at another PriorityClass", c.operator.Create(ctx, deployment(ns.Name, "other-priority", tenantA, digestImage, func(d *appsv1.Deployment) {
		d.Spec.Template.Spec.PriorityClassName = "system-cluster-critical"
	})), writesPolicy, "PriorityClass of the environment's execution profile")
	limitsMessage := "limits within the environment's limits"
	expectPolicy(t, "operator creates a workload above the CPU limit", c.operator.Create(ctx, deployment(ns.Name, "cpu", tenantA, digestImage, func(d *appsv1.Deployment) {
		d.Spec.Template.Spec.Containers[0].Resources.Limits[corev1.ResourceCPU] = resource.MustParse("1500m")
	})), writesPolicy, limitsMessage)
	expectPolicy(t, "operator creates a workload above the memory limit", c.operator.Create(ctx, deployment(ns.Name, "memory", tenantA, digestImage, func(d *appsv1.Deployment) {
		d.Spec.Template.Spec.Containers[0].Resources.Limits[corev1.ResourceMemory] = resource.MustParse("2Gi")
	})), writesPolicy, limitsMessage)
	expectPolicy(t, "operator creates a workload with no ephemeral storage limit", c.operator.Create(ctx, deployment(ns.Name, "no-ephemeral", tenantA, digestImage, func(d *appsv1.Deployment) {
		delete(d.Spec.Template.Spec.Containers[0].Resources.Limits, corev1.ResourceEphemeralStorage)
	})), writesPolicy, limitsMessage)
	expectAllowed(t, "operator creates a workload at the replica limit", c.operator.Create(ctx, deployment(ns.Name, "five", tenantA, digestImage, func(d *appsv1.Deployment) {
		d.Spec.Replicas = ptr(testLimits.MaxReplicas)
	})))
	expectPolicy(t, "operator creates a workload above the replica limit", c.operator.Create(ctx, deployment(ns.Name, "six", tenantA, digestImage, func(d *appsv1.Deployment) {
		d.Spec.Replicas = ptr(testLimits.MaxReplicas + 1)
	})), writesPolicy, "above the environment's replica limit")
	secretMessage := "loads only the Secrets the environment's registration authorizes"
	expectPolicy(t, "operator creates a workload that loads an unlisted Secret", c.operator.Create(ctx, deployment(ns.Name, "other-secret", tenantA, digestImage, func(d *appsv1.Deployment) {
		d.Spec.Template.Spec.Containers[0].EnvFrom[0].SecretRef.Name = "platform-credentials"
	})), writesPolicy, secretMessage)
	expectPolicy(t, "operator creates a workload that mounts an unlisted Secret", c.operator.Create(ctx, deployment(ns.Name, "secret-volume", tenantA, digestImage, func(d *appsv1.Deployment) {
		d.Spec.Template.Spec.Volumes = []corev1.Volume{{Name: "s", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: "platform-credentials"}}}}
	})), writesPolicy, secretMessage)
	expectPolicy(t, "operator creates a workload that reads one key of an unlisted Secret", c.operator.Create(ctx, deployment(ns.Name, "secret-key", tenantA, digestImage, func(d *appsv1.Deployment) {
		d.Spec.Template.Spec.Containers[0].Env = []corev1.EnvVar{{Name: "K", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
			LocalObjectReference: corev1.LocalObjectReference{Name: "platform-credentials"}, Key: "k"}}}}
	})), writesPolicy, secretMessage)

	job := func(nsName, name string) *batchv1.Job {
		return &batchv1.Job{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: nsName, Labels: map[string]string{
				"runtime.getloopscale.com/tenant-id": tenantA.TenantID, "runtime.getloopscale.com/project-id": tenantA.ProjectID,
				"runtime.getloopscale.com/environment-uid": tenantA.EnvironmentUID,
			}},
			Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{Spec: func() corev1.PodSpec {
				p := podSpec(digestImage)
				p.RestartPolicy = corev1.RestartPolicyNever
				return p
			}()}},
		}
	}
	expectPolicy(t, "operator creates a Job in the App namespace", c.operator.Create(ctx, job(ns.Name, "j1")), writesPolicy, "Jobs go to the environment's Run namespace")
	expectAllowed(t, "operator creates a Job in the Run namespace", c.operator.Create(ctx, job(run.Name, "j1")))
	expectPolicy(t, "operator creates a workload in the Run namespace", c.operator.Create(ctx, deployment(run.Name, "api", tenantA, digestImage, nil)), writesPolicy, "Jobs go to the environment's Run namespace")
	expectPolicy(t, "operator writes a parameter", c.operator.Update(ctx, getParam()), registryWritesPolicy, parameterReleaseMessage)
	rg = getReg()
	rg.Spec.Epoch = 2
	expectRBAC(t, "operator raises the registration's epoch", c.operator.Update(ctx, rg))
	expectRBAC(t, "operator creates a Secret", c.operator.Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "s", Namespace: ns.Name}}))
	expectAllowed(t, "operator deletes its workload", c.operator.Delete(ctx, deployment(ns.Name, "api", tenantA, digestImage, nil)))

	// The tenant controller.
	expectRBAC(t, "tenant controller creates a release", c.registry.Create(ctx, release(ns.Name, "tc-made", tenantA, 1, 1)))
	expectRBAC(t, "tenant controller creates a workload", c.registry.Create(ctx, deployment(ns.Name, "tc-made", tenantA, digestImage, nil)))
	p = getParam()
	p.Spec.Epoch = 2
	expectAllowed(t, "tenant controller authorizes epoch 2", c.registry.Update(ctx, p))
	c.awaitParameter(t, ns.Name, tenantA, 2)
	expectAllowed(t, "agent creates a release at the newly authorized epoch", c.agent.Create(ctx, release(ns.Name, "r-epoch2", tenantA, 2, 1)))

	// Every other namespace keeps working for everyone but the operator.
	other := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "monitoring"}}
	mustCreate(t, c.admin, other)
	expectAllowed(t, "an admin creates a Deployment where no environment lives", c.admin.Create(ctx, deployment(other.Name, "prometheus", tenantA, "registry.example/prometheus:v3", func(d *appsv1.Deployment) { d.Labels = nil })))
	expectAllowed(t, "an admin creates a Service where no environment lives", c.admin.Create(ctx, &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "prometheus", Namespace: other.Name},
		Spec:       corev1.ServiceSpec{Ports: []corev1.ServicePort{{Port: 9090}}},
	}))
	expectAllowed(t, "an admin deletes a Deployment where no environment lives", c.admin.Delete(ctx, deployment(other.Name, "prometheus", tenantA, digestImage, nil)))
	expectPolicy(t, "operator creates a workload where no environment lives", c.operator.Create(ctx, deployment(other.Name, "op", tenantA, digestImage, nil)), namespacesPolicy, "writes only into the delivery namespaces")

	// The agent never deletes a release, not even one it wrote: an environment's deletion is
	// its registration's tombstone.
	expectRBAC(t, "agent deletes a release", c.agent.Delete(ctx, get("r1")))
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
		// Without the finalizer the parameter is gone, and the release policy refuses
		// the namespace controller for want of it.
		expectTeardown := func(what string, err error) {
			t.Helper()
			if held {
				expectAllowed(t, what, err)
			} else {
				expectPolicy(t, what, err, releasePolicy, noParameter)
			}
		}
		ns := deliveryNamespace(name, tenantA.EnvironmentUID)
		mustCreate(t, c.registry, ns)
		p := param(name, string(ns.UID), tenantA, 1, loopruntimev1.NamespaceRoleApp, nil)
		if held {
			p.Finalizers = []string{paramFinalizer}
		}
		mustCreate(t, c.registry, p)
		c.awaitParameter(t, name, tenantA, 1)
		expectAllowed(t, name+": agent creates a release", c.agent.Create(ctx, release(name, "r1", tenantA, 1, 1)))
		r := &loopruntimev1.EnvironmentRelease{}
		if err := c.operator.Get(ctx, client.ObjectKey{Namespace: name, Name: "r1"}, r); err != nil {
			t.Fatal(err)
		}
		r.Finalizers = []string{finalizer}
		expectAllowed(t, name+": operator adds its finalizer", c.operator.Update(ctx, r))

		// The namespace goes away, and the namespace controller empties it, the parameter
		// first. While the parameter is there, only the deletion policy judges the namespace
		// controller, and it admits it once it sees the namespace going away.
		if err := c.admin.Delete(ctx, ns); err != nil {
			t.Fatal(err)
		}
		c.awaitNamespaceDeletionSeen(t, name, "r1")
		expectAllowed(t, name+": namespace controller deletes the parameter",
			namespaceController.Delete(ctx, &loopruntimev1.CellEnvironment{ObjectMeta: metav1.ObjectMeta{Namespace: name, Name: loopruntimev1.CellEnvironmentParameterName}}))
		if !held {
			c.awaitRefusal(t, name+": the release policy without the parameter", func() error {
				return namespaceController.Delete(ctx, release(name, "r1", tenantA, 1, 1), client.DryRunAll)
			}, releasePolicy, noParameter)
		}
		expectTeardown(name+": namespace controller deletes the release", namespaceController.Delete(ctx, release(name, "r1", tenantA, 1, 1)))

		r = &loopruntimev1.EnvironmentRelease{}
		if err := c.operator.Get(ctx, client.ObjectKey{Namespace: name, Name: "r1"}, r); err != nil {
			t.Fatal(err)
		}
		r.Finalizers = nil
		expectTeardown(name+": operator removes its finalizer while the namespace terminates", c.operator.Update(ctx, r))
	}
}
