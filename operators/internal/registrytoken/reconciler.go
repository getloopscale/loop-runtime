// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package registrytoken

import (
	"context"
	"errors"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// ErrSecretNotManaged is returned when the token's Secret name is taken by a Secret the
// minter did not write. The minter neither overwrites nor deletes it.
var ErrSecretNotManaged = errors.New("secret exists and is not managed by the registry token minter")

// TokenMinter mints one tenant's registry token.
type TokenMinter interface {
	Mint(ctx context.Context, tenant string) (Token, error)
}

// Reconciler keeps a fresh tenant registry token in every namespace that opted into the
// policy-controller and names its tenant.
//
// Client must read Secrets from the API server, not from an informer: the minter is
// granted get on one Secret name only, never list or watch on Secrets.
type Reconciler struct {
	Client     client.Client
	Minter     TokenMinter
	SecretName string
	// RegistryHost is the host tenant images are referenced by; see SecretSpec.
	RegistryHost string
	Now          func() time.Time
}

// optIn returns the namespace's tenant and whether it should hold a token.
func optIn(ns *corev1.Namespace) (string, bool) {
	tenant := ns.Labels[LabelTenant]
	return tenant, ns.Labels[LabelImageSignatureInclude] == "true" && tenant != ""
}

// Reconcile mints the token of one namespace, renews it when due, and removes it from a
// namespace that no longer opts in.
func (r *Reconciler) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	log := logf.FromContext(ctx).WithValues("namespace", req.Name)

	var ns corev1.Namespace
	if err := r.Client.Get(ctx, types.NamespacedName{Name: req.Name}, &ns); err != nil {
		if apierrors.IsNotFound(err) {
			// Gone, or no longer opted in (the cache only holds opted-in namespaces).
			return reconcile.Result{}, r.removeToken(ctx, req.Name)
		}
		return reconcile.Result{}, fmt.Errorf("get namespace %s: %w", req.Name, err)
	}
	tenant, included := optIn(&ns)
	if !included {
		return reconcile.Result{}, r.removeToken(ctx, ns.Name)
	}
	if !ns.DeletionTimestamp.IsZero() {
		return reconcile.Result{}, nil
	}
	if err := ValidateTenant(tenant); err != nil {
		// A label nobody can fix by retrying; the namespace's next change brings it back.
		log.Error(err, "refusing to mint a registry token")
		return reconcile.Result{}, reconcile.TerminalError(err)
	}

	existing, err := r.getSecret(ctx, ns.Name)
	if err != nil {
		return reconcile.Result{}, err
	}
	now := r.Now()
	if existing != nil {
		if existing.Labels[LabelManagedBy] != ManagerName {
			return reconcile.Result{}, fmt.Errorf("%w: %s/%s", ErrSecretNotManaged, ns.Name, r.SecretName)
		}
		if existing.Labels[LabelTenant] == tenant {
			refreshAt, parseErr := time.Parse(time.RFC3339, existing.Annotations[AnnotationRefreshAt])
			if parseErr == nil && now.Before(refreshAt) {
				return reconcile.Result{RequeueAfter: refreshAt.Sub(now)}, nil
			}
		}
	}

	token, err := r.Minter.Mint(ctx, tenant)
	if err != nil {
		if errors.Is(err, ErrInvalidTenant) || errors.Is(err, ErrInvalidScope) {
			return reconcile.Result{}, reconcile.TerminalError(err)
		}
		return reconcile.Result{}, fmt.Errorf("mint registry token for namespace %s: %w", ns.Name, err)
	}
	desired := BuildSecret(SecretSpec{Namespace: ns.Name, Name: r.SecretName, Tenant: tenant, RegistryHost: r.RegistryHost}, token, now)
	if existing == nil {
		if err := r.Client.Create(ctx, desired); err != nil {
			return reconcile.Result{}, fmt.Errorf("create %s/%s: %w", ns.Name, r.SecretName, err)
		}
	} else {
		existing.Labels = desired.Labels
		existing.Annotations = desired.Annotations
		existing.Data = desired.Data
		if err := r.Client.Update(ctx, existing); err != nil {
			return reconcile.Result{}, fmt.Errorf("update %s/%s: %w", ns.Name, r.SecretName, err)
		}
	}
	interval := RefreshInterval(now, token.ExpiresAt)
	log.Info("registry token minted", "tenant", tenant, "expiresAt", token.ExpiresAt.UTC(), "refreshIn", interval)
	return reconcile.Result{RequeueAfter: interval}, nil
}

func (r *Reconciler) getSecret(ctx context.Context, namespace string) (*corev1.Secret, error) {
	var secret corev1.Secret
	err := r.Client.Get(ctx, types.NamespacedName{Namespace: namespace, Name: r.SecretName}, &secret)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get %s/%s: %w", namespace, r.SecretName, err)
	}
	return &secret, nil
}

// removeToken deletes the namespace's token if the minter wrote it.
func (r *Reconciler) removeToken(ctx context.Context, namespace string) error {
	existing, err := r.getSecret(ctx, namespace)
	if err != nil || existing == nil || existing.Labels[LabelManagedBy] != ManagerName {
		return err
	}
	if err := r.Client.Delete(ctx, existing); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete %s/%s: %w", namespace, r.SecretName, err)
	}
	logf.FromContext(ctx).Info("registry token removed from a namespace that no longer opts in", "namespace", namespace)
	return nil
}

// SetupWithManager reconciles Namespaces. The manager's cache should hold only the
// namespaces labeled policy.sigstore.dev/include=true; a namespace that loses the label then
// arrives as a delete, and its token is removed.
func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named("registry-token-minter").
		For(&corev1.Namespace{}, builder.WithPredicates(predicate.LabelChangedPredicate{})).
		WithOptions(controller.Options{MaxConcurrentReconciles: 4}).
		Complete(r)
}
