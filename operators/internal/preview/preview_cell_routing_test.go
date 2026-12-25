// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package preview

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/constants"
	"github.com/getloopscale/loop-runtime/pkg/naming"
)

// previewCells routes each cellID to its own client, as the production factory
// routes each cell to its own cluster. err, when set, fails every lookup.
type previewCells struct {
	cells map[string]client.Client
	err   error
}

func (p previewCells) For(_ context.Context, cellID string) (client.Client, error) {
	if p.err != nil {
		return nil, p.err
	}
	c, ok := p.cells[cellID]
	if !ok {
		return nil, fmt.Errorf("no client for cell %q", cellID)
	}
	return c, nil
}

func previewCellScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(s); err != nil {
		t.Fatalf("client-go scheme: %v", err)
	}
	if err := loopruntimev1.AddToScheme(s); err != nil {
		t.Fatalf("loop-runtime scheme: %v", err)
	}
	return s
}

func cellPreview(cellID string) *loopruntimev1.PreviewEnvironment {
	return &loopruntimev1.PreviewEnvironment{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "pr-7",
			Namespace:  "loop-runtime-system",
			Finalizers: []string{previewFinalizer},
		},
		Spec: loopruntimev1.PreviewEnvironmentSpec{TenantID: "tn-acme", ProjectID: "shop", PRNumber: 7, CellID: cellID},
	}
}

// cellPreviewNamespace is the namespace pkg/naming composes for PR 7 of tn-acme/shop.
var cellPreviewNamespace = func() string {
	ns, err := naming.Namespace("tn-acme", "shop", naming.PreviewEnvName(7))
	if err != nil {
		panic(err)
	}
	return ns
}()

func reconcileCellPreview(t *testing.T, r *PreviewReconciler) error {
	t.Helper()
	_, err := r.Reconcile(context.Background(),
		ctrl.Request{NamespacedName: types.NamespacedName{Name: "pr-7", Namespace: "loop-runtime-system"}})
	return err
}

func TestPreviewReconcile_ProvisionsEveryResourceInThePreviewCell(t *testing.T) {
	s := previewCellScheme(t)
	mgmt := fake.NewClientBuilder().WithScheme(s).WithObjects(cellPreview("cell-1")).
		WithStatusSubresource(&loopruntimev1.PreviewEnvironment{}).Build()
	cell0 := fake.NewClientBuilder().WithScheme(s).Build()
	cell1 := fake.NewClientBuilder().WithScheme(s).Build()
	r := &PreviewReconciler{Client: mgmt, Scheme: s,
		RuntimeFactory: previewCells{cells: map[string]client.Client{"": cell0, "cell-1": cell1}}}

	if err := reconcileCellPreview(t, r); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	ctx := context.Background()
	if err := cell1.Get(ctx, client.ObjectKey{Name: cellPreviewNamespace}, &corev1.Namespace{}); err != nil {
		t.Fatalf("namespace must exist in the preview's cell: %v", err)
	}
	var policies networkingv1.NetworkPolicyList
	if err := cell1.List(ctx, &policies, client.InNamespace(cellPreviewNamespace)); err != nil || len(policies.Items) == 0 {
		t.Fatalf("isolation NetworkPolicies must be in the preview's cell, got %d (err %v)", len(policies.Items), err)
	}
	if err := cell1.Get(ctx, client.ObjectKey{Namespace: cellPreviewNamespace, Name: "loop-runtime-app"}, &corev1.ServiceAccount{}); err != nil {
		t.Fatalf("loop-runtime-app ServiceAccount must be in the preview's cell: %v", err)
	}
	var quotas corev1.ResourceQuotaList
	if err := cell1.List(ctx, &quotas, client.InNamespace(cellPreviewNamespace)); err != nil || len(quotas.Items) == 0 {
		t.Fatalf("ResourceQuota must be in the preview's cell, got %d (err %v)", len(quotas.Items), err)
	}

	var strays networkingv1.NetworkPolicyList
	if err := cell0.List(ctx, &strays); err != nil {
		t.Fatalf("list default cell: %v", err)
	}
	if len(strays.Items) != 0 {
		t.Fatalf("no preview object may land on the default cell, found %d NetworkPolicies", len(strays.Items))
	}
}

func TestPreviewReconcile_FailsWhenThePreviewCellCannotBeResolved(t *testing.T) {
	s := previewCellScheme(t)
	mgmt := fake.NewClientBuilder().WithScheme(s).WithObjects(cellPreview("cell-1")).
		WithStatusSubresource(&loopruntimev1.PreviewEnvironment{}).Build()
	factoryErr := errors.New("cell-1 kubeconfig Secret unreadable")
	r := &PreviewReconciler{Client: mgmt, Scheme: s,
		RuntimeFactory: previewCells{err: factoryErr}}

	if err := reconcileCellPreview(t, r); !errors.Is(err, factoryErr) {
		t.Fatalf("Reconcile error = %v, want the factory error", err)
	}
}

func TestPreviewDelete_DeletesTheNamespaceInThePreviewCell(t *testing.T) {
	s := previewCellScheme(t)
	deleting := cellPreview("cell-1")
	now := metav1.NewTime(time.Now())
	deleting.DeletionTimestamp = &now
	mgmt := fake.NewClientBuilder().WithScheme(s).WithObjects(deleting).
		WithStatusSubresource(&loopruntimev1.PreviewEnvironment{}).Build()
	cell1 := fake.NewClientBuilder().WithScheme(s).
		WithObjects(previewMadeNamespace(constants.ManagedByPreviewController)).Build()
	r := &PreviewReconciler{Client: mgmt, Scheme: s,
		RuntimeFactory: previewCells{cells: map[string]client.Client{"cell-1": cell1}}}

	if err := reconcileCellPreview(t, r); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	if err := cell1.Get(context.Background(), client.ObjectKey{Name: cellPreviewNamespace}, &corev1.Namespace{}); !apierrors.IsNotFound(err) {
		t.Fatalf("the preview namespace in its cell must be deleted, Get err = %v", err)
	}
}

// previewMadeNamespace is PR 7's namespace as managedBy labels it: the preview
// controller for the preview's own, the environment controller for a permanent
// environment named preview-pr-7, which carries the same tenant, project and environment.
func previewMadeNamespace(managedBy string) *corev1.Namespace {
	return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: cellPreviewNamespace, Labels: map[string]string{
		constants.LabelTenant:      "tn-acme",
		constants.LabelProject:     "shop",
		constants.LabelEnvironment: naming.PreviewEnvName(7),
		constants.LabelManagedBy:   managedBy,
	}}}
}

// getloopscale/loop-runtime#1387: deleting a preview deletes only the namespace the
// preview controller made for it. The namespace of a permanent environment named
// preview-pr-7 stays, and the preview's finalizer is released.
func TestPreviewDelete_LeavesANamespaceItDidNotMake(t *testing.T) {
	s := previewCellScheme(t)
	deleting := cellPreview("cell-1")
	now := metav1.NewTime(time.Now())
	deleting.DeletionTimestamp = &now
	mgmt := fake.NewClientBuilder().WithScheme(s).WithObjects(deleting).
		WithStatusSubresource(&loopruntimev1.PreviewEnvironment{}).Build()
	cell1 := fake.NewClientBuilder().WithScheme(s).
		WithObjects(previewMadeNamespace(constants.ManagedByEnvironmentController)).Build()
	r := &PreviewReconciler{Client: mgmt, Scheme: s,
		RuntimeFactory: previewCells{cells: map[string]client.Client{"cell-1": cell1}}}

	if err := reconcileCellPreview(t, r); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	if err := cell1.Get(context.Background(), client.ObjectKey{Name: cellPreviewNamespace}, &corev1.Namespace{}); err != nil {
		t.Fatalf("the environment's namespace must stay, Get err = %v", err)
	}
	var got loopruntimev1.PreviewEnvironment
	err := mgmt.Get(context.Background(), types.NamespacedName{Name: "pr-7", Namespace: "loop-runtime-system"}, &got)
	if err == nil && len(got.Finalizers) > 0 {
		t.Fatalf("the preview keeps its finalizer %v over a namespace it does not own", got.Finalizers)
	}
}

// A preview does not adopt the namespace of a permanent environment named like it.
func TestPreviewReconcile_RefusesTheNamespaceOfAPermanentEnvironment(t *testing.T) {
	s := previewCellScheme(t)
	mgmt := fake.NewClientBuilder().WithScheme(s).WithObjects(cellPreview("cell-1")).
		WithStatusSubresource(&loopruntimev1.PreviewEnvironment{}).Build()
	cell1 := fake.NewClientBuilder().WithScheme(s).
		WithObjects(previewMadeNamespace(constants.ManagedByEnvironmentController)).Build()
	r := &PreviewReconciler{Client: mgmt, Scheme: s,
		RuntimeFactory: previewCells{cells: map[string]client.Client{"cell-1": cell1}}}

	if err := reconcileCellPreview(t, r); err == nil {
		t.Fatal("Reconcile adopted the namespace of a permanent environment")
	}
	var ns corev1.Namespace
	if err := cell1.Get(context.Background(), client.ObjectKey{Name: cellPreviewNamespace}, &ns); err != nil {
		t.Fatal(err)
	}
	if ns.Labels[constants.LabelManagedBy] != constants.ManagedByEnvironmentController {
		t.Fatalf("the environment's namespace was relabelled: %v", ns.Labels)
	}
}

// The URL a preview reports is the one the API computed, never a formula of
// the controller's own.
func TestPreviewReconcile_ReportsTheURLTheAPIComputed(t *testing.T) {
	s := previewCellScheme(t)
	pv := cellPreview("cell-1")
	pv.Spec.PublicURL = "https://tn-acme-shop-web-preview-pr-7.preview.example.test"
	mgmt := fake.NewClientBuilder().WithScheme(s).WithObjects(pv).
		WithStatusSubresource(&loopruntimev1.PreviewEnvironment{}).Build()
	r := &PreviewReconciler{Client: mgmt, Scheme: s,
		RuntimeFactory: previewCells{cells: map[string]client.Client{"cell-1": fake.NewClientBuilder().WithScheme(s).Build()}}}

	if err := reconcileCellPreview(t, r); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	var got loopruntimev1.PreviewEnvironment
	if err := mgmt.Get(context.Background(), types.NamespacedName{Name: "pr-7", Namespace: "loop-runtime-system"}, &got); err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Status.URL != pv.Spec.PublicURL {
		t.Fatalf("status.url = %q, want the API's %q", got.Status.URL, pv.Spec.PublicURL)
	}
}

// An Active preview gets its NetworkPolicies applied on every reconcile, so a preview created
// by an older operator picks up the owner label and a policy deleted or changed in the cell
// is restored (#740).
func TestPreviewReconcile_ActivePreviewReappliesItsNetworkPolicies(t *testing.T) {
	s := previewCellScheme(t)
	active := cellPreview("cell-1")
	active.Status.Phase = loopruntimev1.PreviewPhaseActive
	mgmt := fake.NewClientBuilder().WithScheme(s).WithObjects(active).
		WithStatusSubresource(&loopruntimev1.PreviewEnvironment{}).Build()
	unlabeled := &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: "deny-all", Namespace: cellPreviewNamespace}}
	cell1 := fake.NewClientBuilder().WithScheme(s).
		WithObjects(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: cellPreviewNamespace}}, unlabeled).Build()
	r := &PreviewReconciler{Client: mgmt, Scheme: s,
		RuntimeFactory: previewCells{cells: map[string]client.Client{"cell-1": cell1}}}

	if err := reconcileCellPreview(t, r); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	var policies networkingv1.NetworkPolicyList
	if err := cell1.List(context.Background(), &policies, client.InNamespace(cellPreviewNamespace)); err != nil {
		t.Fatalf("list policies: %v", err)
	}
	got := map[string]string{}
	for _, np := range policies.Items {
		got[np.Name] = np.Labels["runtime.getloopscale.com/managed-by"]
	}
	for _, name := range []string{"deny-all", "allow-ingress-traefik", "allow-egress"} {
		if got[name] != "preview-controller" {
			t.Errorf("%s in an Active preview has owner label %q, want preview-controller (policies: %v)", name, got[name], got)
		}
	}
}

// An Active preview whose TTL has passed expires even when its namespace is gone from the
// cell, as it is after the namespace formula changed (#1387): applying the NetworkPolicies
// first returned NotFound on every pass and kept the preview Active for good.
func TestPreviewReconcile_ExpiresWhenItsNamespaceIsGone(t *testing.T) {
	s := previewCellScheme(t)
	active := cellPreview("cell-1")
	active.Status.Phase = loopruntimev1.PreviewPhaseActive
	expired := metav1.NewTime(time.Now().Add(-time.Hour))
	active.Spec.ExpiresAt = &expired
	mgmt := fake.NewClientBuilder().WithScheme(s).WithObjects(active).
		WithStatusSubresource(&loopruntimev1.PreviewEnvironment{}).Build()
	cell1 := fake.NewClientBuilder().WithScheme(s).WithInterceptorFuncs(interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if obj.GetNamespace() == cellPreviewNamespace {
				return apierrors.NewNotFound(schema.GroupResource{Resource: "namespaces"}, cellPreviewNamespace)
			}
			return c.Create(ctx, obj, opts...)
		},
	}).Build()
	r := &PreviewReconciler{Client: mgmt, Scheme: s,
		RuntimeFactory: previewCells{cells: map[string]client.Client{"cell-1": cell1}}}

	_ = reconcileCellPreview(t, r)

	var got loopruntimev1.PreviewEnvironment
	if err := mgmt.Get(context.Background(), types.NamespacedName{Name: "pr-7", Namespace: "loop-runtime-system"}, &got); err != nil {
		t.Fatalf("get preview: %v", err)
	}
	if got.Status.Phase != loopruntimev1.PreviewPhaseExpiring {
		t.Errorf("phase = %q, want %q: a preview past its TTL must expire without its namespace", got.Status.Phase, loopruntimev1.PreviewPhaseExpiring)
	}
}
