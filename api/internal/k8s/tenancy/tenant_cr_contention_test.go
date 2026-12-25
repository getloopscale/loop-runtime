// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package tenancy

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/getloopscale/loop-runtime/api/internal/k8s"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
	apiv1 "github.com/getloopscale/loop-runtime/operators/api/v1"
)

// Every project create calls EnsureTenant, then AddEnvironment, on the team's Tenant CR,
// while the tenant operator writes its status and finalizer. A team that creates five
// projects at once had one of them answer 503 on preprod: the version-checked update ran
// out of retries (#996).

func newTenantMgrWith(t *testing.T, funcs interceptor.Funcs) *TenantCRManager {
	t.Helper()
	scheme, err := k8s.NewScheme()
	if err != nil {
		t.Fatalf("NewScheme: %v", err)
	}
	base := fake.NewClientBuilder().WithScheme(scheme).Build()
	return &TenantCRManager{Client: interceptor.NewClient(base, funcs)}
}

// writes counts what reaches the API server as a write, whatever its verb.
type writes struct{ update, patch, apply atomic.Int32 }

func (w *writes) funcs() interceptor.Funcs {
	return interceptor.Funcs{
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			w.update.Add(1)
			return c.Update(ctx, obj, opts...)
		},
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, p client.Patch, opts ...client.PatchOption) error {
			w.patch.Add(1)
			return c.Patch(ctx, obj, p, opts...)
		},
		Apply: func(ctx context.Context, c client.WithWatch, obj runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
			w.apply.Add(1)
			return c.Apply(ctx, obj, opts...)
		},
	}
}

func (w *writes) total() int32 { return w.update.Load() + w.patch.Load() + w.apply.Load() }

// After a team's first project, its Tenant CR already has the spec the API wants. Writing
// it again only makes the other writers conflict.
func TestEnsureTenant_WritesNothingWhenTheTenantAlreadyHasItsSpec(t *testing.T) {
	w := &writes{}
	mgr := newTenantMgrWith(t, w.funcs())
	ctx := context.Background()
	spec := ports.TenantCRSpec{Plan: "pro", CellID: "cell-1"}
	if err := mgr.EnsureTenant(ctx, "tn-steady", spec); err != nil {
		t.Fatalf("first EnsureTenant: %v", err)
	}
	before := w.total()

	if err := mgr.EnsureTenant(ctx, "tn-steady", spec); err != nil {
		t.Fatalf("second EnsureTenant: %v", err)
	}
	if got := w.total() - before; got != 0 {
		t.Errorf("EnsureTenant wrote %d times to a Tenant CR that already had its spec, want 0", got)
	}
}

// A spec the API changes is applied without the object's version, so a status or
// finalizer write in between cannot make it fail. The fake answers every version-checked
// update with a conflict, as a busy operator would.
func TestEnsureTenant_ChangesThePlanWhileEveryVersionedUpdateConflicts(t *testing.T) {
	mgr := newTenantMgrWith(t, interceptor.Funcs{
		Update: func(_ context.Context, _ client.WithWatch, obj client.Object, _ ...client.UpdateOption) error {
			return k8serrors.NewConflict(tenantsGroupResource, obj.GetName(), fmt.Errorf("the object has been modified"))
		},
	})
	ctx := context.Background()
	if err := mgr.EnsureTenant(ctx, "tn-busy", ports.TenantCRSpec{Plan: "starter", CellID: "cell-1"}); err != nil {
		t.Fatalf("create: %v", err)
	}

	if err := mgr.EnsureTenant(ctx, "tn-busy", ports.TenantCRSpec{Plan: "pro", CellID: "cell-0"}); err != nil {
		t.Fatalf("EnsureTenant with a new plan: %v", err)
	}
	got := getTenant(t, mgr, "tn-busy")
	if got.Spec.Plan != "pro" {
		t.Errorf("spec.plan = %q, want pro", got.Spec.Plan)
	}
	if got.Spec.CellID != "cell-1" {
		t.Errorf("spec.cellID = %q, want cell-1 kept: a project create never moves a tenant", got.Spec.CellID)
	}
}

// The environment list is shared by every project of the team, so adding one entry stays
// a version-checked write. A conflict there is a real one, and the retry must outlast a
// burst of them: more than client-go's DefaultRetry allows (5 attempts, about 50 ms).
func TestAddEnvironment_OutlastsABurstOfConflicts(t *testing.T) {
	var conflicts atomic.Int32
	mgr := newTenantMgrWith(t, interceptor.Funcs{
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			if conflicts.Add(1) <= 7 {
				return k8serrors.NewConflict(tenantsGroupResource, obj.GetName(), fmt.Errorf("the object has been modified"))
			}
			return c.Update(ctx, obj, opts...)
		},
	})
	ctx := context.Background()
	if err := mgr.EnsureTenant(ctx, "tn-burst", ports.TenantCRSpec{Plan: "pro"}); err != nil {
		t.Fatalf("create: %v", err)
	}

	if err := mgr.AddEnvironment(ctx, "tn-burst", "web", "production"); err != nil {
		t.Fatalf("AddEnvironment after 7 conflicts: %v", err)
	}
	if envs := getTenant(t, mgr, "tn-burst").Spec.Environments; len(envs) != 1 {
		t.Errorf("environments = %+v, want the one added", envs)
	}
}

// Five projects created at once on one team, as the capacity run does, while the operator
// keeps writing the CR's status: every create succeeds and every environment is listed.
//
// The fake answers in microseconds, where an API server takes milliseconds to persist a
// write; at that speed the retries never run out. Each write here holds the server for
// writeLatency, as etcd's commit does, so the contention is the one preprod saw.
func TestFiveParallelProjectCreatesOnOneTenantAllSucceed(t *testing.T) {
	const writeLatency = 8 * time.Millisecond
	mgr := newTenantMgrLocked(t)
	mgr.Client.(*lockedClient).writeLatency = writeLatency
	ctx := context.Background()
	spec := ports.TenantCRSpec{Plan: "pro", CellID: "cell-1"}

	stop := make(chan struct{})
	var operator sync.WaitGroup
	operator.Add(1)
	go func() {
		defer operator.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			var tn apiv1.Tenant
			if err := mgr.Client.Get(ctx, tenantKey("tn-five"), &tn); err != nil {
				continue
			}
			base := tn.DeepCopy()
			tn.Status.Phase = apiv1.TenantPhase([]string{"Provisioning", "Active"}[i%2])
			_ = mgr.Client.Status().Patch(ctx, &tn, client.MergeFrom(base))
		}
	}()

	const projects = 5
	errs := make(chan error, projects)
	for i := range projects {
		go func() {
			if err := mgr.EnsureTenant(ctx, "tn-five", spec); err != nil {
				errs <- fmt.Errorf("project %d: EnsureTenant: %w", i, err)
				return
			}
			errs <- mgr.AddEnvironment(ctx, "tn-five", fmt.Sprintf("cap%03d", i), "production")
		}()
	}
	for range projects {
		if err := <-errs; err != nil {
			t.Error(err)
		}
	}
	close(stop)
	operator.Wait()

	got := getTenant(t, mgr, "tn-five")
	if len(got.Spec.Environments) != projects {
		t.Errorf("environments = %d, want %d: %+v", len(got.Spec.Environments), projects, got.Spec.Environments)
	}
	if got.Spec.CellID != "cell-1" {
		t.Errorf("spec.cellID = %q, want cell-1", got.Spec.CellID)
	}
}
