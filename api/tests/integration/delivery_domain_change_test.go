// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/google/uuid"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
	"github.com/getloopscale/loop-runtime/api/internal/release"
	"github.com/getloopscale/loop-runtime/api/internal/scaling"
)

// The domain change of an environment registered for delivery, asked for by the domain
// provisioner on the worker pool, against a real PostgreSQL. The registration is a fake that
// reads the database when it is called: the model's counterexample of RegistryFirst
// (formal/delivery/PendingConfiguration.tla, the mutant that authorizes after the operation)
// is a domain operation that exists before its hosts are authorized.

// registrationOrder authorizes hosts and records how many domain operations the environment
// had when it was asked.
type registrationOrder struct {
	f          deliveryOutboxFixture
	env        ports.DeliveryEnvironment
	err        error
	authorized [][]string
	opsBefore  []int
}

func (r *registrationOrder) AuthorizeDeliveryHosts(ctx context.Context, _, _, _ string, hosts []string) (bool, error) {
	var n int
	if err := r.f.admin.QueryRow(ctx, `SELECT count(*) FROM delivery_operations
		WHERE environment_uid = $1 AND operation_kind = 'domain'`, r.env.UID).Scan(&n); err != nil {
		return false, err
	}
	r.opsBefore = append(r.opsBefore, n)
	r.authorized = append(r.authorized, hosts)
	return r.err == nil, r.err
}

// releaseBuilds answers every release as one of build b with the app web.
type releaseBuilds struct{}

func (releaseBuilds) GetByID(_ context.Context, id string) (*db.Release, error) {
	return &db.Release{ID: id, BuildID: "build-" + id, TenantID: doutTenant}, nil
}

func (releaseBuilds) GetBuildApps(context.Context, string) ([]db.BuildAppSpec, error) {
	return []db.BuildAppSpec{{Name: "web"}}, nil
}

// listedDomains is what the domain store lists for the app web.
type listedDomains []ports.CustomDomain

func (l listedDomains) ListActiveByApp(context.Context, string, string, string, string) ([]ports.CustomDomain, error) {
	return l, nil
}

func (f deliveryOutboxFixture) domainChanges(env ports.DeliveryEnvironment, hosts release.DomainHostAuthorizer, listed listedDomains) *release.OperatorDomainChange {
	worker := &db.PgxAdapter{Pool: f.worker}
	outbox := &store.PostgresDeliveryOutbox{DB: worker, RendersStartingOperations: true,
		RenderedConfigurationKinds: scaling.RenderedConfigurationKinds}
	return release.NewOperatorDomainChange(release.DomainChangeDeps{
		Reader: worker, Outbox: outbox, Requests: &release.LockedRequests{Pool: f.worker, Outbox: outbox},
		Hosts: hosts, Releases: releaseBuilds{}, Builds: releaseBuilds{}, Domains: listed,
	})
}

func shopDomain(env ports.DeliveryEnvironment) ports.CustomDomain {
	return ports.CustomDomain{ID: uuid.NewString(), TenantID: doutTenant, ProjectName: env.ProjectID,
		AppName: "web", Environment: env.Environment, Domain: "shop.example.com", Status: "provisioning"}
}

// A domain change is recorded only after its hosts were authorized in the registration, and
// one whose authorization failed is never recorded: no revision carries a host the cell's
// admission does not know.
func TestDeliveryADomainChangeIsRecordedOnlyAfterItsHostsAreAuthorized(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "domain-registry", "cell-0")
	deploy := uuid.NewString()
	f.ask(t, operationRequest(env, ports.DeliveryOperationDeploy, deploy, "v1"))
	f.succeed(t, env, deploy)
	d := shopDomain(env)

	refused := &registrationOrder{f: f, env: env, err: errors.New("tenant CR conflict")}
	if _, err := f.domainChanges(env, refused, listedDomains{d}).Request(context.Background(), d, ports.DomainChangeAdd); err == nil {
		t.Fatal("Request = nil, want the registration's failure")
	}
	if n := f.domainOperations(t, env); n != 0 {
		t.Fatalf("domain operations = %d after the registration refused the hosts, want none", n)
	}

	registration := &registrationOrder{f: f, env: env}
	answer, err := f.domainChanges(env, registration, listedDomains{d}).Request(context.Background(), d, ports.DomainChangeAdd)
	if err != nil {
		t.Fatalf("Request = %v", err)
	}
	if !slices.Equal(registration.opsBefore, []int{0}) || !slices.Equal(registration.authorized[0], []string{"shop.example.com"}) {
		t.Fatalf("authorized %v with %v domain operations recorded, want shop.example.com before any", registration.authorized, registration.opsBefore)
	}
	if !answer.Asked || answer.State != ports.DeliveryOperationStarting {
		t.Fatalf("answer = %+v, want the change asked for and starting", answer)
	}
	in := f.renderInput(t, env)
	if in.OperationID != answer.OperationID || in.ReleaseID != releaseOf(env, "v1") || len(in.Configurations) != 1 ||
		string(in.Configurations[0].Configuration) != `{"domains": [{"app": "web", "host": "shop.example.com", "certificate_source": "cert_manager"}]}` {
		t.Fatalf("render input = %+v, want the domain change on the served release", in)
	}
}

// Asked again, a domain change already recorded answers where it stands and records nothing:
// the provisioner follows it pass after pass, until it succeeded.
func TestDeliveryADomainChangeAskedAgainIsFollowed(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "domain-follow", "cell-0")
	deploy := uuid.NewString()
	f.ask(t, operationRequest(env, ports.DeliveryOperationDeploy, deploy, "v1"))
	f.succeed(t, env, deploy)
	d := shopDomain(env)
	changes := f.domainChanges(env, &registrationOrder{f: f, env: env}, listedDomains{d})

	first, err := changes.Request(context.Background(), d, ports.DomainChangeAdd)
	if err != nil {
		t.Fatal(err)
	}
	f.rendered(t, env, "domain")
	again, err := changes.Request(context.Background(), d, ports.DomainChangeAdd)
	if err != nil || again.Asked || again.OperationID != first.OperationID || again.State != ports.DeliveryOperationInFlight {
		t.Fatalf("asked again = %+v, %v; want the first change, in flight, not asked again", again, err)
	}
	f.succeed(t, env, first.OperationID)
	done, err := changes.Request(context.Background(), d, ports.DomainChangeAdd)
	if err != nil || done.Asked || done.State != ports.DeliveryOperationState(ports.DeliveryTransitionSucceeded) {
		t.Fatalf("after it succeeded = %+v, %v; want it succeeded", done, err)
	}
	if n := f.domainOperations(t, env); n != 1 {
		t.Fatalf("domain operations = %d, want one", n)
	}
}

func (f deliveryOutboxFixture) domainOperations(t *testing.T, env ports.DeliveryEnvironment) int {
	t.Helper()
	var n int
	if err := f.admin.QueryRow(context.Background(), `SELECT count(*) FROM delivery_operations
		WHERE environment_uid = $1 AND operation_kind = 'domain'`, env.UID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// The release a domain change is checked against is the one it renders with: the release of a
// deploy that waits or starts, which the change folds into; else that of the deploy in
// flight, which the change waits for; else the one the environment serves.
func TestDeliveryTheReleaseADomainChangeRendersWith(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "domain-release", "cell-0")
	outbox := &store.PostgresDeliveryOutbox{DB: &db.PgxAdapter{Pool: f.worker}}
	changeRelease := func() string {
		t.Helper()
		got, err := outbox.ChangeRelease(context.Background(), &db.PgxAdapter{Pool: f.worker}, doutTenant, env.UID)
		if err != nil {
			t.Fatalf("ChangeRelease: %v", err)
		}
		return got
	}
	if got := changeRelease(); got != "" {
		t.Fatalf("with no deploy: %q, want none", got)
	}
	d1, d2, d3 := uuid.NewString(), uuid.NewString(), uuid.NewString()
	f.ask(t, operationRequest(env, ports.DeliveryOperationDeploy, d1, "v1"))
	if got := changeRelease(); got != releaseOf(env, "v1") {
		t.Fatalf("with the first deploy in flight: %q, want its release", got)
	}
	f.succeed(t, env, d1)
	if got := changeRelease(); got != releaseOf(env, "v1") {
		t.Fatalf("serving v1: %q, want v1", got)
	}
	f.ask(t, operationRequest(env, ports.DeliveryOperationDeploy, d2, "v2"))
	if got := changeRelease(); got != releaseOf(env, "v2") {
		t.Fatalf("with v2 in flight: %q, want v2", got)
	}
	f.ask(t, operationRequest(env, ports.DeliveryOperationDeploy, d3, "v3"))
	if got := changeRelease(); got != releaseOf(env, "v3") {
		t.Fatalf("with v3 pending behind v2: %q, want v3", got)
	}
}
