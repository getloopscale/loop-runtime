// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package environment

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	loopruntimev1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/operators/internal/cellrouting"
	"github.com/getloopscale/loop-runtime/operators/internal/conditions"
	"github.com/getloopscale/loop-runtime/operators/internal/constants"
	"github.com/getloopscale/loop-runtime/operators/internal/tenantpolicy"
	"github.com/getloopscale/loop-runtime/pkg/statemachine"
)

// LabelDeliveryNamespace marks a namespace the cell operator delivers into. Only the cell's
// registry writer creates a namespace with it, and no update changes it
// (vap-cell-registry.yaml).
const LabelDeliveryNamespace = "runtime.getloopscale.com/delivery-namespace"

// The reasons of the environment's conditions on the delivery path.
const (
	// ReasonDeliveryPathMismatch: the environment's entry and its cell disagree on how the
	// environment is delivered. Nothing is written in the cell.
	ReasonDeliveryPathMismatch = "DeliveryPathMismatch"
	// ReasonNamespaceTaken: a namespace under the environment's name is not the one the
	// registry writer created for it. It is never adopted.
	ReasonNamespaceTaken = "NamespaceTaken"
	// ReasonDeliveryEpochBehind: the entry's placement epoch is below the cell's registration.
	ReasonDeliveryEpochBehind = "DeliveryEpochBehind"
	// ReasonRenderedByTheCellOperator: on the delivery path the tenant controller provisions
	// neither RBAC nor quota in the namespace.
	ReasonRenderedByTheCellOperator = "RenderedByTheCellOperator"
	// ReasonEnvironmentDeleted: the API recorded the environment's deletion, or the cell's
	// registration holds a tombstone that covers the record's epoch. Nothing is provisioned.
	ReasonEnvironmentDeleted = "EnvironmentDeleted"
)

// errDeliveryPath is a disagreement the reconcile reports in a condition and does not retry:
// it changes only when the entry or the cell's record does.
var errDeliveryPath = errors.New("delivery path")

// deliveryEntry is the entry of the environment in its Tenant's spec, or nil.
func deliveryEntry(tenant *loopruntimev1.Tenant, env *loopruntimev1.Environment) *loopruntimev1.TenantEnvironmentEntry {
	for i := range tenant.Spec.Environments {
		e := &tenant.Spec.Environments[i]
		if e.Name == env.Spec.Environment && e.Project == env.Spec.Project {
			return e
		}
	}
	return nil
}

// cellDelivery is how the cell receives its releases (cellrouting.CellDelivery). A delivery
// record for a cell no credential names is a mismatch until the credential says Operator.
func (r *EnvironmentReconciler) cellDelivery(ctx context.Context, cellID string) (loopruntimev1.CellDelivery, error) {
	return cellrouting.CellDelivery(ctx, r.Client, cellID)
}

// deliveryPath decides whether the environment is delivered by its cell's operator. The
// entry's delivery block and the cell's record must agree: a block for a GitOps cell, a cell
// that delivers by operator without a block, or a block naming another cell is
// errDeliveryPath.
func deliveryPath(entry *loopruntimev1.TenantEnvironmentEntry, cellID string, mode loopruntimev1.CellDelivery) (bool, error) {
	operator := mode == loopruntimev1.CellDeliveryOperator
	var block *loopruntimev1.EnvironmentDelivery
	if entry != nil {
		block = entry.Delivery
	}
	switch {
	case block != nil && !operator:
		return false, fmt.Errorf("%w: the environment has a delivery record and its cell %s delivers through %s", errDeliveryPath, cellID, mode)
	case block == nil && operator:
		return false, fmt.Errorf("%w: the cell %s delivers by operator and the environment has no delivery record", errDeliveryPath, cellID)
	case block != nil && block.CellID != cellID:
		return false, fmt.Errorf("%w: the delivery record names the cell %s and the tenant is placed in %s", errDeliveryPath, block.CellID, cellID)
	}
	return operator, nil
}

// deliveryNamespaceLabels are the labels the registry writer creates the environment's App
// namespace with: the delivery label the cell operator's writes depend on, the environment's
// UID the barrier and the exclusion read, the tenant and the image signature opt-in the
// registry token minter and the policy-controller read, and the restricted pod security
// profile of every tenant namespace.
func deliveryNamespaceLabels(tenantName string, block *loopruntimev1.EnvironmentDelivery) map[string]string {
	return map[string]string{
		LabelDeliveryNamespace:               "true",
		constants.LabelEnvironment:           block.Identity.EnvironmentUID,
		constants.LabelTenant:                tenantName,
		constants.LabelImageSignatureInclude: "true",
		"pod-security.kubernetes.io/enforce": "restricted",
		"pod-security.kubernetes.io/warn":    "restricted",
		"pod-security.kubernetes.io/audit":   "restricted",
	}
}

// errNamespaceTaken is a namespace under the environment's name that is not the one created
// for it.
var errNamespaceTaken = errors.New("namespace taken")

// registrationName is the name of the environment's EnvironmentRegistration in the platform
// namespace of the cell: its App namespace's.
func registrationName(nsName string) string { return nsName }

// ensureDeliveryNamespace creates the environment's App namespace, as the registry writer and
// only by CREATE. A namespace already under the name is the environment's only when it carries
// the labels the registry writer creates it with (no one else can create a namespace with the
// delivery label, and no update changes it) and, once the registration pins a UID, that UID.
// Anything else is errNamespaceTaken: it is never adopted.
func ensureDeliveryNamespace(ctx context.Context, w client.Client, nsName, pinnedUID string, labels map[string]string) (*corev1.Namespace, error) {
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: nsName, Labels: labels}}
	err := w.Create(ctx, ns)
	switch {
	case err == nil:
		if pinnedUID != "" && string(ns.UID) != pinnedUID {
			return nil, fmt.Errorf("%w: %s was created again (UID %s) and the registration pins %s", errNamespaceTaken, nsName, ns.UID, pinnedUID)
		}
		return ns, nil
	case !apierrors.IsAlreadyExists(err):
		return nil, fmt.Errorf("create namespace %s: %w", nsName, err)
	}
	existing := &corev1.Namespace{}
	if err := w.Get(ctx, client.ObjectKey{Name: nsName}, existing); err != nil {
		return nil, fmt.Errorf("read namespace %s: %w", nsName, err)
	}
	if err := ownedNamespace(existing, pinnedUID, labels); err != nil {
		return nil, err
	}
	return existing, nil
}

// ownedNamespace is errNamespaceTaken unless the namespace carries the labels the registry
// writer creates it with and, once the registration pins a UID, that UID.
func ownedNamespace(existing *corev1.Namespace, pinnedUID string, labels map[string]string) error {
	for _, key := range []string{LabelDeliveryNamespace, constants.LabelEnvironment, constants.LabelTenant} {
		if got := existing.Labels[key]; got != labels[key] {
			return fmt.Errorf("%w: %s has %s=%q, want %q", errNamespaceTaken, existing.Name, key, got, labels[key])
		}
	}
	if pinnedUID != "" && string(existing.UID) != pinnedUID {
		return fmt.Errorf("%w: %s has UID %s and the registration pins %s", errNamespaceTaken, existing.Name, existing.UID, pinnedUID)
	}
	return nil
}

// namespaceNotTaken is errNamespaceTaken when a namespace under the name exists and is not the
// environment's, read before anything is written in the cell: a taken name leaves no
// registration behind.
func namespaceNotTaken(ctx context.Context, w client.Client, nsName, pinnedUID string, labels map[string]string) error {
	existing := &corev1.Namespace{}
	err := w.Get(ctx, client.ObjectKey{Name: nsName}, existing)
	switch {
	case apierrors.IsNotFound(err):
		return nil
	case err != nil:
		return fmt.Errorf("read namespace %s: %w", nsName, err)
	}
	return ownedNamespace(existing, pinnedUID, labels)
}

// desiredRegistration is the registration the environment's delivery record projects into
// the cell, authorizing its App namespace under its UID.
func desiredRegistration(block *loopruntimev1.EnvironmentDelivery, ns *corev1.Namespace) loopruntimev1.EnvironmentRegistrationSpec {
	return registrationSpec(block, []loopruntimev1.AuthorizedNamespace{{Name: ns.Name, UID: string(ns.UID), Role: loopruntimev1.NamespaceRoleApp}})
}

// registrationSpec is the registration the delivery record projects, naming namespaces.
func registrationSpec(block *loopruntimev1.EnvironmentDelivery, namespaces []loopruntimev1.AuthorizedNamespace) loopruntimev1.EnvironmentRegistrationSpec {
	return loopruntimev1.EnvironmentRegistrationSpec{
		Identity:         block.Identity,
		CellID:           block.CellID,
		Epoch:            block.PlacementEpoch,
		Namespaces:       namespaces,
		Hosts:            block.Hosts,
		ExecutionProfile: block.ExecutionProfile,
		Limits:           block.Limits,
		References:       block.References,
	}
}

// errEpochBehind is a delivery record whose placement epoch is below the cell's registration.
var errEpochBehind = errors.New("delivery epoch behind")

// writeRegistration creates the environment's registration, or updates the one in the cell
// from the object read: only the fields the delivery record projects change, and every other
// field, the tombstone and the restore generation among them, is sent back as read. A record
// whose epoch is below the registration's is errEpochBehind.
func writeRegistration(ctx context.Context, w client.Client, nsName string, spec loopruntimev1.EnvironmentRegistrationSpec) (*loopruntimev1.EnvironmentRegistration, error) {
	reg := &loopruntimev1.EnvironmentRegistration{}
	key := client.ObjectKey{Namespace: constants.NamespacePlatformSystem, Name: registrationName(nsName)}
	err := w.Get(ctx, key, reg)
	switch {
	case apierrors.IsNotFound(err):
		reg = &loopruntimev1.EnvironmentRegistration{ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name}, Spec: spec}
		if err := w.Create(ctx, reg); err != nil {
			return nil, fmt.Errorf("create registration %s: %w", key.Name, err)
		}
		return reg, nil
	case err != nil:
		return nil, fmt.Errorf("read registration %s: %w", key.Name, err)
	}
	if spec.Epoch < reg.Spec.Epoch {
		return nil, fmt.Errorf("%w: the delivery record is at epoch %d and the registration %s at %d", errEpochBehind, spec.Epoch, key.Name, reg.Spec.Epoch)
	}
	next := reg.DeepCopy()
	next.Spec.Identity, next.Spec.CellID, next.Spec.Epoch = spec.Identity, spec.CellID, spec.Epoch
	next.Spec.Namespaces, next.Spec.Hosts = spec.Namespaces, spec.Hosts
	next.Spec.ExecutionProfile, next.Spec.Limits, next.Spec.References = spec.ExecutionProfile, spec.Limits, spec.References
	if reflect.DeepEqual(next.Spec, reg.Spec) {
		return reg, nil
	}
	if err := w.Update(ctx, next); err != nil {
		return nil, fmt.Errorf("update registration %s: %w", key.Name, err)
	}
	return next, nil
}

// writeParameter writes the CellEnvironment the registration derives for the namespace, from
// the object read when there is one, held by CellEnvironmentFinalizer: the delivery policies
// deny every write in the namespace without it, its teardown included (#2030). A parameter
// written before the finalizer existed gets it, unless it is already being deleted, when the
// API server takes no new finalizer.
func writeParameter(ctx context.Context, w client.Client, reg *loopruntimev1.EnvironmentRegistration, nsName string) error {
	want, err := reg.ParameterFor(nsName)
	if err != nil {
		return fmt.Errorf("parameter of %s: %w", nsName, err)
	}
	want.Finalizers = []string{loopruntimev1.CellEnvironmentFinalizer}
	current := &loopruntimev1.CellEnvironment{}
	err = w.Get(ctx, client.ObjectKeyFromObject(want), current)
	switch {
	case apierrors.IsNotFound(err):
		if err := w.Create(ctx, want); err != nil {
			return fmt.Errorf("create the parameter of %s: %w", nsName, err)
		}
		return nil
	case err != nil:
		return fmt.Errorf("read the parameter of %s: %w", nsName, err)
	}
	held := current.DeletionTimestamp != nil || slices.Contains(current.Finalizers, loopruntimev1.CellEnvironmentFinalizer)
	if held && reflect.DeepEqual(current.Spec, want.Spec) {
		return nil
	}
	if !held {
		current.Finalizers = append(current.Finalizers, loopruntimev1.CellEnvironmentFinalizer)
	}
	current.Spec = want.Spec
	if err := w.Update(ctx, current); err != nil {
		return fmt.Errorf("update the parameter of %s: %w", nsName, err)
	}
	return nil
}

// currentRegistration is the environment's registration in the cell, or nil when there is none.
func currentRegistration(ctx context.Context, w client.Client, nsName string) (*loopruntimev1.EnvironmentRegistration, error) {
	reg := &loopruntimev1.EnvironmentRegistration{}
	err := w.Get(ctx, client.ObjectKey{Namespace: constants.NamespacePlatformSystem, Name: registrationName(nsName)}, reg)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read registration %s: %w", nsName, err)
	}
	return reg, nil
}

// pinnedUID is the UID the registration pins for the namespace, or "" when it names none.
func pinnedUID(reg *loopruntimev1.EnvironmentRegistration, nsName string) string {
	if reg == nil {
		return ""
	}
	for _, n := range reg.Spec.Namespaces {
		if n.Name == nsName {
			return n.UID
		}
	}
	return ""
}

// errEnvironmentDeleted is an environment whose deletion the API recorded, or whose
// registration in the cell holds a tombstone that covers the record's epoch: nothing is
// provisioned for it again.
var errEnvironmentDeleted = errors.New("environment deleted")

// tombstoneCells writes the deletion's tombstone on the environment's registration in every
// cell the deletion names, creating a registration that holds only the tombstone where a cell
// has none, and raising the one a cell holds. Nothing else of a registration changes, and a
// tombstone at a newer key stays.
func (r *EnvironmentReconciler) tombstoneCells(ctx context.Context, nsName string, block *loopruntimev1.EnvironmentDelivery) error {
	if r.RegistryWriters == nil {
		return fmt.Errorf("the environment's deletion names cells %v and the tenant controller has no registry writer client", block.Deletion.Cells)
	}
	del := block.Deletion
	tomb := &loopruntimev1.EnvironmentTombstone{DeletedUpToEpoch: del.Epoch, DeletedAtRevision: del.Revision}
	var errs []error
	for _, cellID := range del.Cells {
		if err := r.tombstoneCell(ctx, cellID, nsName, block, tomb); err != nil {
			errs = append(errs, fmt.Errorf("cell %s: %w", cellID, err))
		}
	}
	return errors.Join(errs...)
}

func (r *EnvironmentReconciler) tombstoneCell(ctx context.Context, cellID, nsName string, block *loopruntimev1.EnvironmentDelivery, tomb *loopruntimev1.EnvironmentTombstone) error {
	w, err := r.RegistryWriters.RegistryWriterFor(ctx, cellID)
	if err != nil {
		return fmt.Errorf("registry writer client: %w", err)
	}
	reg, err := currentRegistration(ctx, w, nsName)
	if err != nil {
		return err
	}
	if reg == nil {
		reg = &loopruntimev1.EnvironmentRegistration{
			ObjectMeta: metav1.ObjectMeta{Namespace: constants.NamespacePlatformSystem, Name: registrationName(nsName)},
			Spec: loopruntimev1.EnvironmentRegistrationSpec{
				Identity: block.Identity, CellID: cellID, Epoch: tomb.DeletedUpToEpoch,
				ExecutionProfile: block.ExecutionProfile, Limits: block.Limits, References: block.References,
				Tombstone: tomb.DeepCopy(),
			},
		}
		if err := w.Create(ctx, reg); err != nil {
			return fmt.Errorf("create the tombstone registration %s: %w", reg.Name, err)
		}
		return nil
	}
	if !reg.Spec.Tombstone.Below(tomb.DeletedUpToEpoch, tomb.DeletedAtRevision) {
		return nil
	}
	raised := reg.DeepCopy()
	raised.Spec.Tombstone = tomb.DeepCopy()
	if err := w.Update(ctx, raised); err != nil {
		return fmt.Errorf("write the tombstone on registration %s: %w", reg.Name, err)
	}
	return nil
}

// ensureAppServiceAccount creates the ServiceAccount the environment's pods run as, as the
// registry writer and only by CREATE: the snapshot's pods name it, the cell operator's
// policy admits no other, and the API server refuses a pod whose ServiceAccount does not
// exist. It mounts no token and holds no Secret. One already under the name is accepted
// only as the registry writer creates it (loop-runtime-registry-writer-serviceaccounts
// refuses any other from it).
func ensureAppServiceAccount(ctx context.Context, w client.Client, nsName, name string) error {
	automount := false
	sa := &corev1.ServiceAccount{
		ObjectMeta: metav1.ObjectMeta{Namespace: nsName, Name: name,
			Labels: map[string]string{constants.LabelManagedBy: constants.ManagedByEnvironmentController}},
		AutomountServiceAccountToken: &automount,
	}
	err := w.Create(ctx, sa)
	if err == nil {
		return nil
	}
	if !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("create ServiceAccount %s/%s: %w", nsName, name, err)
	}
	existing := &corev1.ServiceAccount{}
	if err := w.Get(ctx, client.ObjectKeyFromObject(sa), existing); err != nil {
		return fmt.Errorf("read ServiceAccount %s/%s: %w", nsName, name, err)
	}
	if existing.AutomountServiceAccountToken == nil || *existing.AutomountServiceAccountToken ||
		len(existing.Secrets) > 0 || len(existing.ImagePullSecrets) > 0 {
		return fmt.Errorf("ServiceAccount %s/%s mounts a token or holds a Secret: the environment's pods do not run as it", nsName, name)
	}
	return nil
}

// provisionDelivery provisions the environment in a cell that delivers by operator, as the
// cell's registry writer: the App namespace, the tenant NetworkPolicies, the ServiceAccount
// the environment's pods run as, the registration and its parameter, in that order, so the
// cell operator's writes are admitted only once the namespace is closed to the network the
// tenant must not reach and holds the identity its pods run as.
func (r *EnvironmentReconciler) provisionDelivery(ctx context.Context, cellID, nsName, tenantName string, block *loopruntimev1.EnvironmentDelivery) (*corev1.Namespace, error) {
	if r.RegistryWriters == nil {
		return nil, fmt.Errorf("cell %s delivers by operator and the tenant controller has no registry writer client", cellID)
	}
	w, err := r.RegistryWriters.RegistryWriterFor(ctx, cellID)
	if err != nil {
		return nil, fmt.Errorf("cell %s: registry writer client: %w", cellID, err)
	}
	current, err := currentRegistration(ctx, w, nsName)
	if err != nil {
		return nil, err
	}
	// A tombstone covering the record's epoch is the environment's deletion: the record read is
	// stale, and nothing is created again (the cell's admission refuses the namespace too).
	if current != nil && current.Spec.Tombstone.Covers(block.PlacementEpoch) {
		return nil, fmt.Errorf("%w: the registration %s in cell %s holds a tombstone up to epoch %d and the record is at epoch %d",
			errEnvironmentDeleted, current.Name, cellID, current.Spec.Tombstone.DeletedUpToEpoch, block.PlacementEpoch)
	}
	// The registration comes before the namespace, so a delivery namespace never exists without
	// a registration of its environment: the cell's policies decide a write to it against the
	// registration. Until the namespace exists the registration names the ones it already did,
	// none on the first pass, and authorizes nothing new.
	labels := deliveryNamespaceLabels(tenantName, block)
	if err := namespaceNotTaken(ctx, w, nsName, pinnedUID(current, nsName), labels); err != nil {
		return nil, err
	}
	var named []loopruntimev1.AuthorizedNamespace
	if current != nil {
		named = current.Spec.Namespaces
	}
	if _, err := writeRegistration(ctx, w, nsName, registrationSpec(block, named)); err != nil {
		return nil, err
	}
	ns, err := ensureDeliveryNamespace(ctx, w, nsName, pinnedUID(current, nsName), labels)
	if err != nil {
		return nil, err
	}
	if err := tenantpolicy.ApplyTenantNetworkPolicies(ctx, w, nsName, r.ingressNS(), "networkpolicy", constants.ManagedByEnvironmentController, r.Egress); err != nil {
		return ns, err
	}
	if err := ensureAppServiceAccount(ctx, w, nsName, block.ExecutionProfile.ServiceAccountName); err != nil {
		return ns, err
	}
	reg, err := writeRegistration(ctx, w, nsName, desiredRegistration(block, ns))
	if err != nil {
		return ns, err
	}
	return ns, writeParameter(ctx, w, reg, nsName)
}

// reconcileDelivered provisions the environment on the delivery path and records the outcome
// in its conditions. A namespace taken by another writer and a record behind the cell's
// registration are reported and not retried: they change only when someone acts on them.
func (r *EnvironmentReconciler) reconcileDelivered(ctx context.Context, env, base *loopruntimev1.Environment, cellID, nsName, tenantName string, block *loopruntimev1.EnvironmentDelivery) (ctrl.Result, error) {
	gen := env.Generation
	if block.Deletion != nil {
		err := r.tombstoneCells(ctx, nsName, block)
		msg := fmt.Sprintf("the API is deleting the environment: tombstone at epoch %d, revision %d, in cells %v", block.Deletion.Epoch, block.Deletion.Revision, block.Deletion.Cells)
		if err != nil {
			msg = err.Error()
		}
		conditions.SetCondition(&env.Status.Conditions, conditions.TypeEnvNamespaceReady, metav1.ConditionFalse, ReasonEnvironmentDeleted, msg, gen)
		env.Status.ObservedGeneration = gen
		if statusErr := r.patchStatus(ctx, env, base); statusErr != nil {
			return ctrl.Result{}, statusErr
		}
		return ctrl.Result{}, err
	}
	ns, err := r.provisionDelivery(ctx, cellID, nsName, tenantName, block)
	switch {
	case errors.Is(err, errEnvironmentDeleted):
		conditions.SetCondition(&env.Status.Conditions, conditions.TypeEnvNamespaceReady, metav1.ConditionFalse, ReasonEnvironmentDeleted, err.Error(), gen)
	case errors.Is(err, errNamespaceTaken):
		conditions.SetCondition(&env.Status.Conditions, conditions.TypeEnvNamespaceReady, metav1.ConditionFalse, ReasonNamespaceTaken, err.Error(), gen)
	case errors.Is(err, errEpochBehind):
		conditions.SetCondition(&env.Status.Conditions, conditions.TypeEnvNamespaceReady, metav1.ConditionFalse, ReasonDeliveryEpochBehind, err.Error(), gen)
	case err != nil && ns == nil:
		conditions.SetCondition(&env.Status.Conditions, conditions.TypeEnvNamespaceReady, metav1.ConditionFalse, "ReconcileFailed", err.Error(), gen)
	case err != nil:
		conditions.SetCondition(&env.Status.Conditions, conditions.TypeEnvNamespaceReady, metav1.ConditionTrue, "NamespaceReady", "delivery namespace created by the registry writer", gen)
		conditions.SetCondition(&env.Status.Conditions, conditions.TypeEnvNetworkPolicyReady, metav1.ConditionFalse, "ReconcileFailed", err.Error(), gen)
	default:
		conditions.SetCondition(&env.Status.Conditions, conditions.TypeEnvNamespaceReady, metav1.ConditionTrue, "NamespaceReady", "delivery namespace created by the registry writer and registered in the cell", gen)
		conditions.SetCondition(&env.Status.Conditions, conditions.TypeEnvNetworkPolicyReady, metav1.ConditionTrue, "NetworkPoliciesConfigured", "network policies provisioned", gen)
		const msg = "on the delivery path the cell operator renders this from the environment's releases"
		conditions.SetCondition(&env.Status.Conditions, conditions.TypeEnvRBACReady, metav1.ConditionFalse, ReasonRenderedByTheCellOperator, msg, gen)
		conditions.SetCondition(&env.Status.Conditions, conditions.TypeEnvQuotaReady, metav1.ConditionFalse, ReasonRenderedByTheCellOperator, msg, gen)
		if env.Status.Phase != loopruntimev1.EnvironmentPhaseActive {
			next, smErr := environmentSM.TryTransition(statemachine.EnvironmentPhase(env.Status.Phase), statemachine.EPEventProvisioned)
			if smErr != nil {
				return ctrl.Result{}, smErr
			}
			env.Status.Phase = loopruntimev1.EnvironmentPhase(next)
		}
		env.Status.Namespace = nsName
		env.Status.CellID = cellID
	}
	env.Status.ObservedGeneration = gen
	if statusErr := r.patchStatus(ctx, env, base); statusErr != nil {
		return ctrl.Result{}, statusErr
	}
	if errors.Is(err, errNamespaceTaken) || errors.Is(err, errEpochBehind) || errors.Is(err, errEnvironmentDeleted) {
		return ctrl.Result{}, nil
	}
	if err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: 5 * time.Minute}, nil
}

// environmentsOfTenant maps a Tenant to its Environments, so a delivery record the API writes
// on the tenant's entry reaches the environment it is for.
func environmentsOfTenant(c client.Reader) handler.MapFunc {
	return func(ctx context.Context, obj client.Object) []reconcile.Request {
		return tenantEnvironments(ctx, c, obj.GetNamespace(), obj.GetName())
	}
}

// environmentsOfCell maps a ClusterCredential to the Environments of the tenants placed in its
// cell, so a cell that changes how it delivers reconciles each of them.
func environmentsOfCell(c client.Reader) handler.MapFunc {
	return func(ctx context.Context, obj client.Object) []reconcile.Request {
		cc, ok := obj.(*loopruntimev1.ClusterCredential)
		if !ok || cc.Spec.CellID == "" {
			return nil
		}
		var tenants loopruntimev1.TenantList
		if err := c.List(ctx, &tenants); err != nil {
			log.FromContext(ctx).Error(err, "list the tenants of a cell", "cell", cc.Spec.CellID)
			return nil
		}
		var out []reconcile.Request
		for i := range tenants.Items {
			if tenants.Items[i].Spec.CellID == cc.Spec.CellID {
				out = append(out, tenantEnvironments(ctx, c, tenants.Items[i].Namespace, tenants.Items[i].Name)...)
			}
		}
		return out
	}
}

func tenantEnvironments(ctx context.Context, c client.Reader, namespace, tenant string) []reconcile.Request {
	var envs loopruntimev1.EnvironmentList
	if err := c.List(ctx, &envs, client.InNamespace(namespace)); err != nil {
		log.FromContext(ctx).Error(err, "list the environments of a tenant", "tenant", tenant)
		return nil
	}
	var out []reconcile.Request
	for i := range envs.Items {
		if envs.Items[i].Spec.TenantRef.Name == tenant {
			out = append(out, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&envs.Items[i])})
		}
	}
	return out
}
