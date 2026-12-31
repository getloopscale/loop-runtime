// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package tenancy owns the Tenant custom resource and tenant eviction.
//
// It is one of the three homes the B-058 split gave the responsibilities that used
// to share api/internal/k8s because they shared client-go. Its admission criterion
// is a subject, not a library: a file belongs here when it reads or writes the
// Tenant CR, or removes a tenant's footprint from a cluster.
package tenancy

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/getloopscale/loop-runtime/api/internal/k8s"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
	apiv1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	pkgdomain "github.com/getloopscale/loop-runtime/pkg/domain"
	"github.com/getloopscale/loop-runtime/pkg/naming"
)

// tenantNamespace is the canonical namespace for all Tenant + Environment CRs.
//
// ADR-0018 v2 (MEET-ADR-0018 condition C1): hard-coded `const`, NOT
// `var`/env-overridable. The previous `TENANT_NAMESPACE` env var was the
// misplacement vector that allowed iter 7-8 of dogfood to land Tenants in
// `default`. Removed entirely; future multi-namespace topology requires a
// new ADR superseding this one (ADR-0018 §Constraints C3).
const tenantNamespace = "loop-runtime-system"

// tenantsGroupResource is used to synthesize Conflict errors for RetryOnConflict.
var tenantsGroupResource = schema.GroupResource{Group: "runtime.getloopscale.com", Resource: "tenants"}

// TenantCRManager manages Tenant custom resources in Kubernetes.
// It implements ports.TenantCRManager (DIP) using the TYPED controller-runtime
// client (M8): the api is now the second Go consumer of the operators/api
// contract module, so the compiler checks every CR field at build time.
type TenantCRManager struct {
	Client client.Client
	// BuildConcurrency is written to every Tenant CR's
	// spec.limits.maxBuildConcurrency: the same per-tenant limit the API
	// enforces (config.MaxConcurrentBuildsPerTenant).
	BuildConcurrency int
}

// NewTenantCRManager creates a TenantCRManager connected to the management cluster.
// It tries in-cluster config first (for when the API runs inside the cluster),
// then falls back to kubeconfig with the specified context.
func NewTenantCRManager(kubeconfig, kubeContext string, buildConcurrency int) (*TenantCRManager, error) {
	if buildConcurrency <= 0 {
		return nil, fmt.Errorf("k8s: tenant CR manager: build concurrency must be positive, got %d", buildConcurrency)
	}
	cfg, err := k8s.RestConfig(kubeconfig, kubeContext)
	if err != nil {
		return nil, fmt.Errorf("k8s: tenant CR manager config: %w", err)
	}
	c, err := k8s.NewTypedClient(cfg)
	if err != nil {
		return nil, fmt.Errorf("k8s: tenant CR manager typed client: %w", err)
	}
	return &TenantCRManager{Client: c, BuildConcurrency: buildConcurrency}, nil
}

func tenantKey(tenantID string) client.ObjectKey {
	return client.ObjectKey{Namespace: tenantNamespace, Name: tenantID}
}

// tenantSpecFieldManager owns, through server-side apply, the Tenant spec fields the API
// decides on every project create: displayName, plan, gitops, preview and limits. Not
// cellID, which only the create sets (a project create never moves a tenant, #412), and
// not environments, which AddEnvironment and RemoveEnvironment edit as one shared list.
const tenantSpecFieldManager = "loop-runtime-api-tenant-spec"

// tenantWriteBackoff bounds the retries of a version-checked write to a Tenant CR. The
// environment list is shared by every project of a team, so a write to it can meet a real
// conflict, and five projects created at once meet several in a row; client-go's
// DefaultRetry gives up after about 50 ms (#996). This one waits at most about 5 s.
var tenantWriteBackoff = wait.Backoff{Steps: 10, Duration: 10 * time.Millisecond, Factor: 2, Jitter: 0.2, Cap: 2 * time.Second}

// EnsureTenant creates the Tenant CR in the loop-runtime-system namespace, or brings the
// spec fields the API owns to the desired state. It is idempotent, and writes nothing when
// the CR already has that state, which is every project create after a team's first.
//
// An existing CR is changed by server-side apply, which carries no resourceVersion: the
// operator's status and finalizer writes, and the other project creates of the same team,
// cannot make it fail with a conflict (#996).
func (m *TenantCRManager) EnsureTenant(ctx context.Context, tenantID string, spec ports.TenantCRSpec) error {
	desired := buildTenant(tenantID, spec, m.BuildConcurrency)
	return retry.RetryOnConflict(tenantWriteBackoff, func() error {
		var existing apiv1.Tenant
		err := m.Client.Get(ctx, tenantKey(tenantID), &existing)
		if k8serrors.IsNotFound(err) {
			createErr := m.Client.Create(ctx, desired.DeepCopy())
			if k8serrors.IsAlreadyExists(createErr) {
				// Another caller created it between our Get and Create: read it again.
				return k8serrors.NewConflict(tenantsGroupResource, tenantID, createErr)
			}
			if createErr != nil {
				return fmt.Errorf("k8s: create tenant CR %q: %w", tenantID, createErr)
			}
			return nil
		}
		if err != nil {
			return fmt.Errorf("k8s: get tenant CR %q: %w", tenantID, err)
		}
		if apiOwnedSpecEqual(existing.Spec, desired.Spec) {
			return nil
		}
		apply, err := tenantSpecApply(desired)
		if err != nil {
			return fmt.Errorf("k8s: tenant CR %q apply configuration: %w", tenantID, err)
		}
		if err := m.Client.Apply(ctx, apply, client.FieldOwner(tenantSpecFieldManager), client.ForceOwnership); err != nil {
			return fmt.Errorf("k8s: apply tenant CR %q: %w", tenantID, err)
		}
		return nil
	})
}

// apiOwnedSpecEqual reports whether two specs agree on every field tenantSpecFieldManager
// owns.
func apiOwnedSpecEqual(a, b apiv1.TenantSpec) bool {
	return a.DisplayName == b.DisplayName &&
		a.Plan == b.Plan &&
		equality.Semantic.DeepEqual(a.GitOps, b.GitOps) &&
		equality.Semantic.DeepEqual(a.Preview, b.Preview) &&
		equality.Semantic.DeepEqual(a.Limits, b.Limits)
}

// tenantSpecApply is the server-side apply configuration of the fields
// tenantSpecFieldManager owns, taken from desired. Every other field is left out, so the
// apply neither sets nor claims it.
func tenantSpecApply(desired *apiv1.Tenant) (runtime.ApplyConfiguration, error) {
	spec, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&desired.Spec)
	if err != nil {
		return nil, err
	}
	owned := map[string]any{}
	for _, field := range []string{"displayName", "plan", "gitops", "preview", "limits"} {
		value, ok := spec[field]
		if !ok {
			return nil, fmt.Errorf("the tenant spec has no field %q", field)
		}
		owned[field] = value
	}
	u := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": apiv1.GroupVersion.String(),
		"kind":       "Tenant",
		"metadata":   map[string]any{"name": desired.Name, "namespace": desired.Namespace},
		"spec":       owned,
	}}
	return client.ApplyConfigurationFromUnstructured(u), nil
}

// isEnvMatch reports whether an environments[] entry matches the (name, project)
// tuple. M2 v1.2 (2026-06-07): post-refactor the per-(project, env) tuple is the
// uniqueness key; legacy entries carry empty project and match only when the
// lookup project is also empty (production legacy — ADR D2).
func isEnvMatch(entry apiv1.TenantEnvironmentEntry, envName, project string) bool {
	return entry.Name == envName && entry.Project == project
}

// AddEnvironment adds an environment entry to the Tenant CR spec.environments[].
// When the same (envName, project) pair is already present it changes nothing
// and returns ports.ErrEnvironmentExists, so a caller can tell a create from a
// no-op: the create route answers 409, the first-deploy ensurer carries on.
//
// M2 v1.2 (2026-06-07): writes the canonical `project` field so the operator
// can compute the 3-segment namespace `loop-runtime-<tenant>-<project>-<env>` via
// pkg/naming.Namespace. Empty project preserves the legacy 2-segment
// pathway for production legacy (ADR D2).
//
// EC-4: the combined namespace is validated against the 63-char RFC 1123
// ceiling BEFORE the API server mutation. Failure returns a typed error
// pointing the operator to project/env name choice — the operator-side
// CRD validation provides the second defence-in-depth layer.
func (m *TenantCRManager) AddEnvironment(ctx context.Context, tenantID, project, envName string) error {
	return m.addEnvironmentEntry(ctx, tenantID, project, envName, nil)
}

// AddDeliveredEnvironment adds the entry of an environment its cell's operator delivers,
// with the delivery record the tenant controller projects into the cell's registration. Like
// AddEnvironment it returns ports.ErrEnvironmentExists when the (envName, project) pair is
// already present, and changes nothing then: a record is written only with the entry it is
// for.
func (m *TenantCRManager) AddDeliveredEnvironment(ctx context.Context, tenantID, project, envName string, delivery apiv1.EnvironmentDelivery) error {
	return m.addEnvironmentEntry(ctx, tenantID, project, envName, &delivery)
}

// TenantPlacement reads the cell the tenant is placed in and its plan from the Tenant CR. A
// tenant without a CR has no placement yet: the CR is created with its first project.
func (m *TenantCRManager) TenantPlacement(ctx context.Context, tenantID string) (cellID, plan string, err error) {
	var t apiv1.Tenant
	if err := m.Client.Get(ctx, tenantKey(tenantID), &t); err != nil {
		return "", "", fmt.Errorf("k8s: get tenant CR %q for its placement: %w", tenantID, err)
	}
	return t.Spec.CellID, string(t.Spec.Plan), nil
}

func (m *TenantCRManager) addEnvironmentEntry(ctx context.Context, tenantID, project, envName string, delivery *apiv1.EnvironmentDelivery) error {
	// EC-4 pre-flight: reject combined namespace > 63 chars before the
	// k8s round-trip. Legacy callers (project="") bypass this check —
	// the legacy `loop-runtime-<tenant>-<env>` path is enforced elsewhere.
	if project != "" {
		ref, refErr := pkgdomain.NewEnvRef(tenantID, project, envName)
		if refErr != nil {
			return fmt.Errorf("k8s: AddEnvironment(%q, %q, %q) EnvRef: %w", tenantID, project, envName, refErr)
		}
		if _, err := ref.Namespace(); err != nil {
			return fmt.Errorf("k8s: AddEnvironment(%q, %q, %q): %w", tenantID, project, envName, err)
		}
	}

	return retry.RetryOnConflict(tenantWriteBackoff, func() error {
		var t apiv1.Tenant
		if err := m.Client.Get(ctx, tenantKey(tenantID), &t); err != nil {
			return fmt.Errorf("k8s: get tenant CR %q for AddEnvironment: %w", tenantID, err)
		}

		// Idempotent on (name, project) tuple — same env name in different
		// projects is intentional in M2 (each lands in its own namespace).
		for _, e := range t.Spec.Environments {
			if isEnvMatch(e, envName, project) {
				return ports.ErrEnvironmentExists
			}
		}

		t.Spec.Environments = append(t.Spec.Environments, apiv1.TenantEnvironmentEntry{
			Name:     envName,
			Cluster:  "workload",
			Project:  project,
			Delivery: delivery,
		})
		return m.Client.Update(ctx, &t) // RetryOnConflict handles Conflict errors
	})
}

// AuthorizeDeliveryRoutes adds hosts and Secrets to the delivery record of the environment's
// entry, which the tenant controller projects into the cell's registration: the cell admits
// routes and certificates only for those hosts, naming only those Secrets. What is already
// there stays. It reports whether the entry has a delivery record: an environment of a GitOps
// cell has none, and nothing is written. The entry must exist. A record that carries the
// environment's deletion takes nothing: ErrDeletionMarked.
func (m *TenantCRManager) AuthorizeDeliveryRoutes(ctx context.Context, tenantID, project, envName string, hosts, secrets []string) (bool, error) {
	delivered := false
	err := retry.RetryOnConflict(tenantWriteBackoff, func() error {
		delivered = false
		var t apiv1.Tenant
		if err := m.Client.Get(ctx, tenantKey(tenantID), &t); err != nil {
			return fmt.Errorf("k8s: get tenant CR %q for AuthorizeDeliveryRoutes: %w", tenantID, err)
		}
		for i := range t.Spec.Environments {
			e := &t.Spec.Environments[i]
			if !isEnvMatch(*e, envName, project) {
				continue
			}
			if e.Delivery == nil {
				return nil
			}
			delivered = true
			if d := e.Delivery.Deletion; d != nil {
				return fmt.Errorf("k8s: AuthorizeDeliveryRoutes(%q, %q, %q): the deletion at epoch %d revision %d: %w",
					tenantID, project, envName, d.Epoch, d.Revision, ErrDeletionMarked)
			}
			mergedHosts := mergeSorted(e.Delivery.Hosts, hosts)
			mergedSecrets := mergeSorted(e.Delivery.References.Secrets, secrets)
			if len(mergedHosts) == len(e.Delivery.Hosts) && len(mergedSecrets) == len(e.Delivery.References.Secrets) {
				return nil
			}
			e.Delivery.Hosts = mergedHosts
			e.Delivery.References.Secrets = mergedSecrets
			return m.Client.Update(ctx, &t)
		}
		return fmt.Errorf("k8s: AuthorizeDeliveryRoutes(%q, %q, %q): %w", tenantID, project, envName, ports.ErrEnvironmentNotFound)
	})
	return delivered, err
}

// ErrDeletionMarked is a write to the delivery record of an environment whose deletion the API
// already marked on it: the record is final once the marker is there, because the tenant
// controller tombstones the environment's registration in every cell the marker names, and
// the deletion's key must stay the one the cells act on.
var ErrDeletionMarked = errors.New("the environment's delivery record carries its deletion")

// SetEnvironmentDeletion writes the API's deletion marker on the delivery record of the
// environment's entry, and changes nothing else of the Tenant. The tenant controller then
// writes the deletion's tombstone in every cell the marker names. The same marker again changes
// nothing; another marker is ErrDeletionMarked. It reports whether the entry has a delivery
// record: an environment of a GitOps cell has none, and nothing is written. The entry must
// exist. Each attempt reads the Tenant and updates it at the resourceVersion it read.
func (m *TenantCRManager) SetEnvironmentDeletion(ctx context.Context, tenantID, project, envName string, marker apiv1.EnvironmentDeletion) (bool, error) {
	delivered := false
	err := retry.RetryOnConflict(tenantWriteBackoff, func() error {
		delivered = false
		var t apiv1.Tenant
		if err := m.Client.Get(ctx, tenantKey(tenantID), &t); err != nil {
			return fmt.Errorf("k8s: get tenant CR %q for SetEnvironmentDeletion: %w", tenantID, err)
		}
		for i := range t.Spec.Environments {
			e := &t.Spec.Environments[i]
			if !isEnvMatch(*e, envName, project) {
				continue
			}
			if e.Delivery == nil {
				return nil
			}
			delivered = true
			if e.Delivery.Deletion != nil {
				if equality.Semantic.DeepEqual(*e.Delivery.Deletion, marker) {
					return nil
				}
				return fmt.Errorf("k8s: SetEnvironmentDeletion(%q, %q, %q) at epoch %d revision %d: the record carries the deletion at epoch %d revision %d: %w",
					tenantID, project, envName, marker.Epoch, marker.Revision, e.Delivery.Deletion.Epoch, e.Delivery.Deletion.Revision, ErrDeletionMarked)
			}
			e.Delivery.Deletion = marker.DeepCopy()
			return m.Client.Update(ctx, &t)
		}
		return fmt.Errorf("k8s: SetEnvironmentDeletion(%q, %q, %q): %w", tenantID, project, envName, ports.ErrEnvironmentNotFound)
	})
	return delivered, err
}

// mergeSorted is have with every name of add it lacks, sorted.
func mergeSorted(have, add []string) []string {
	set := make(map[string]struct{}, len(have)+len(add))
	for _, h := range have {
		set[h] = struct{}{}
	}
	for _, h := range add {
		set[h] = struct{}{}
	}
	merged := make([]string, 0, len(set))
	for h := range set {
		merged = append(merged, h)
	}
	slices.Sort(merged)
	return merged
}

// ErrEnvironmentNotFound is returned by RemoveEnvironment when the named
// environment is not present in the Tenant CR. Callers can map to HTTP 404.
// AUDIT-12 (CHG-2026-04-23-AUDIT-12): previously this was silently idempotent,
// causing `loopscale env delete nonexistent` to return "deleted" misleadingly.
var ErrEnvironmentNotFound = ports.ErrEnvironmentNotFound

// RemoveEnvironment removes an environment entry from the Tenant CR spec.environments[].
// Returns ErrEnvironmentNotFound if the (envName, project) tuple is not present —
// callers should treat as HTTP 404 rather than silent success.
// Returns an error if removing would leave zero environments.
//
// M2 v1.2 (2026-06-07): filters by (name, project) tuple. The same env
// name in different projects lives in different namespaces — removing
// `staging+web` MUST NOT touch `staging+api`.
//
// EC-7: when the env being removed still has an ACTIVE release in
// env_targets, a warning is logged pointing the operator at the orphan
// ArgoCD App that the operator's reaper will clean up asynchronously.
func (m *TenantCRManager) RemoveEnvironment(ctx context.Context, tenantID, project, envName string) error {
	return retry.RetryOnConflict(tenantWriteBackoff, func() error {
		var t apiv1.Tenant
		if err := m.Client.Get(ctx, tenantKey(tenantID), &t); err != nil {
			return fmt.Errorf("k8s: get tenant CR %q for RemoveEnvironment: %w", tenantID, err)
		}

		// Filter out the matching (name, project) tuple. Other entries
		// (including same name in different projects) stay.
		filtered := make([]apiv1.TenantEnvironmentEntry, 0, len(t.Spec.Environments))
		for _, e := range t.Spec.Environments {
			if !isEnvMatch(e, envName, project) {
				filtered = append(filtered, e)
			}
		}

		// AUDIT-12: not found → explicit error (no more silent idempotence).
		if len(filtered) == len(t.Spec.Environments) {
			return ErrEnvironmentNotFound
		}

		// Guard: cannot remove if it would leave zero environments.
		if len(filtered) == 0 {
			return fmt.Errorf("k8s: cannot remove environment %q (project %q) from tenant %q: at least one environment is required", envName, project, tenantID)
		}

		// EC-7: forensic breadcrumb if the (tenant, project, env) namespace
		// might still be in flight at ArgoCD. Best-effort log; errors silenced.
		if project != "" {
			if ref, refErr := pkgdomain.NewEnvRef(tenantID, project, envName); refErr == nil {
				if ns, nerr := ref.Namespace(); nerr == nil {
					slog.Warn("k8s: env removed; orphan ArgoCD App may exist briefly",
						"tenant_id", tenantID, "project", project, "env", envName,
						"namespace", ns,
						"hint", "run `kubectl get application -A -l tenant="+tenantID+"` to verify")
				}
			}
		}

		t.Spec.Environments = filtered
		return m.Client.Update(ctx, &t)
	})
}

// RemoveProjectEnvironments removes the environment entries of a project from the
// Tenant CR: the one named by environment, or all of them when environment is empty.
// The operator deletes the Argo CD Application of each entry that leaves, and the
// workload with it, which is what makes a deleted project stop serving.
//
// Unlike RemoveEnvironment it may leave the list empty, since deleting the last project
// puts the tenant back where EnsureTenant started it, and it succeeds when nothing
// matches or the tenant has no CR, so a delete can be retried. An empty project is
// refused: it would match the legacy entries that carry no project.
func (m *TenantCRManager) RemoveProjectEnvironments(ctx context.Context, tenantID, project, environment string) error {
	if project == "" {
		return fmt.Errorf("k8s: RemoveProjectEnvironments for tenant %q: project is required", tenantID)
	}
	return retry.RetryOnConflict(tenantWriteBackoff, func() error {
		var t apiv1.Tenant
		if err := m.Client.Get(ctx, tenantKey(tenantID), &t); err != nil {
			if k8serrors.IsNotFound(err) {
				return nil
			}
			return fmt.Errorf("k8s: get tenant CR %q for RemoveProjectEnvironments: %w", tenantID, err)
		}

		kept := make([]apiv1.TenantEnvironmentEntry, 0, len(t.Spec.Environments))
		for _, e := range t.Spec.Environments {
			if e.Project != project || (environment != "" && e.Name != environment) {
				kept = append(kept, e)
			}
		}
		if len(kept) == len(t.Spec.Environments) {
			return nil
		}

		t.Spec.Environments = kept
		return m.Client.Update(ctx, &t)
	})
}

// HasProjectEnvironment reports whether the Tenant CR lists the environment of
// the project. A tenant with no Tenant CR lists none.
func (m *TenantCRManager) HasProjectEnvironment(ctx context.Context, tenantID, project, environment string) (bool, error) {
	entries, err := m.ListEnvironments(ctx, tenantID)
	if err != nil {
		return false, err
	}
	for _, e := range entries {
		if e.Project == project && e.Name == environment {
			return true, nil
		}
	}
	return false, nil
}

// ListEnvironments reads spec.environments[] from the Tenant CR and returns
// them as EnvironmentEntry values with status "active".
//
// M2 v1.2 (2026-06-07): each entry carries the project field; legacy entries
// (production) have empty project per ADR D2.
//
// A tenant with no Tenant CR has no environments: the CR is created with the
// tenant's first project (EnsureTenant), so a tenant provisioned at sign-up
// lists as empty (#17). Every other read failure is returned.
func (m *TenantCRManager) ListEnvironments(ctx context.Context, tenantID string) ([]ports.EnvironmentEntry, error) {
	var t apiv1.Tenant
	if err := m.Client.Get(ctx, tenantKey(tenantID), &t); err != nil {
		if k8serrors.IsNotFound(err) {
			return []ports.EnvironmentEntry{}, nil
		}
		return nil, fmt.Errorf("k8s: get tenant CR %q for ListEnvironments: %w", tenantID, err)
	}

	result := make([]ports.EnvironmentEntry, 0, len(t.Spec.Environments))
	for _, e := range t.Spec.Environments {
		if e.Name == "" {
			continue
		}
		result = append(result, ports.EnvironmentEntry{
			Name:    e.Name,
			Status:  "active",
			Project: e.Project, // empty for legacy entries
		})
	}
	return result, nil
}

// GetEnvironmentDetail returns detail for a single environment from the Tenant CR.
// Returns nil (without error) if the (envName, project) tuple is not found.
//
// M2 v1.2 (2026-06-07): filter by (name, project) tuple. Legacy lookups
// with project="" target the production-legacy entry that was created
// before the M2 migration (ADR D2).
func (m *TenantCRManager) GetEnvironmentDetail(ctx context.Context, tenantID, project, envName string) (*ports.EnvironmentDetail, error) {
	var t apiv1.Tenant
	if err := m.Client.Get(ctx, tenantKey(tenantID), &t); err != nil {
		// No Tenant CR means no environments yet, so the one asked for is not found (#223).
		if k8serrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("k8s: get tenant CR %q for GetEnvironmentDetail: %w", tenantID, err)
	}

	// Issue #139 — a project-less lookup (the CLI's `loopscale env inspect <name>`
	// has no --project flag) used to require entry.Project == "", which the
	// #124 backfill made unsatisfiable. resolveEnvEntry documents the full
	// order; it returns an error only for the genuinely ambiguous case.
	idx, _, rerr := resolveEnvEntry(t.Spec.Environments, envName, project)
	if rerr != nil {
		return nil, rerr
	}
	if idx < 0 {
		return nil, nil // not found
	}
	e := t.Spec.Environments[idx]
	return &ports.EnvironmentDetail{
		Name:     e.Name,
		Status:   "active",
		Projects: []ports.EnvProjectInfo{},
	}, nil
}

// buildTenant constructs a typed Tenant CR matching the CRD schema defined in
// operators/api/v1/tenant_types.go. The compiler now enforces the spec shape.
func buildTenant(tenantID string, spec ports.TenantCRSpec, buildConcurrency int) *apiv1.Tenant {
	t := &apiv1.Tenant{
		ObjectMeta: metav1.ObjectMeta{
			Name:      tenantID,
			Namespace: tenantNamespace,
		},
	}
	applyTenantSpec(t, spec, buildConcurrency)
	// Only a new CR takes the cell: applyTenantSpec also runs on update, and a project
	// create must never move a tenant (#412). Empty keeps the CRD default.
	t.Spec.CellID = spec.CellID
	return t
}

// applyTenantSpec writes the desired TenantCRSpec onto a Tenant object. Used by
// both create (fresh object) and update (fetched object, resourceVersion kept).
// Environments are intentionally NOT set here: the canonical chain in
// routes/projects.go appends the production env via EnvironmentEnsurer right
// after EnsureTenant (CRD allows MinItems=0). Pre-populating an env without a
// project caused the LIVE admission rejection 2026-06-09.
func applyTenantSpec(t *apiv1.Tenant, spec ports.TenantCRSpec, buildConcurrency int) {
	plan := spec.Plan
	if plan == "" {
		plan = "starter"
	}
	t.Spec.DisplayName = t.Name
	t.Spec.Plan = apiv1.PlanTier(plan)
	t.Spec.GitOps = apiv1.GitOpsSpec{
		RepoName: naming.TenantGitOpsRepoName(t.Name),
		Branch:   "main",
	}
	t.Spec.Preview = apiv1.PreviewSpec{
		MaxEnvironments: 3,
		TTLHours:        72,
	}
	t.Spec.Limits = apiv1.ResourceLimits{
		MaxCPU:              resource.MustParse("4"),
		MaxMemory:           resource.MustParse("8Gi"),
		MaxStorage:          resource.MustParse("20Gi"),
		MaxBuildConcurrency: buildConcurrency,
	}
	// Environments: the CRD declares `environments` in spec.required with MinItems=0.
	// A nil slice without omitempty serialises as "environments":null and admission
	// rejects it (required + null is invalid). Initialising an empty slice forces
	// "environments":[] — valid per MinItems=0 and satisfies required.
	// EnvironmentEnsurer appends the production entry right after EnsureTenant.
	if t.Spec.Environments == nil {
		t.Spec.Environments = []apiv1.TenantEnvironmentEntry{}
	}
}

// DeleteTenant deletes the tenant's Tenant CR, for the tenant deletion worker (#874), and
// reports whether it is gone. The delete is an ordinary one: the operator's finalizer first
// removes the tenant-level resources, so the CR stays, being deleted, until it has. Calling
// it again while the CR is going sends no second delete.
func (m *TenantCRManager) DeleteTenant(ctx context.Context, tenantID string) (bool, error) {
	var t apiv1.Tenant
	if err := m.Client.Get(ctx, tenantKey(tenantID), &t); err != nil {
		if k8serrors.IsNotFound(err) {
			return true, nil
		}
		return false, fmt.Errorf("tenant CR: get %s: %w", tenantID, err)
	}
	if t.DeletionTimestamp != nil {
		return false, nil
	}
	if err := m.Client.Delete(ctx, &t, client.Preconditions{UID: &t.UID}); err != nil {
		if k8serrors.IsNotFound(err) {
			return true, nil
		}
		return false, fmt.Errorf("tenant CR: delete %s: %w", tenantID, err)
	}
	return false, nil
}
