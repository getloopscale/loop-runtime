// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package integration

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/domains"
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

func (l listedDomains) ListActiveByEnvironment(context.Context, string, string, string) ([]ports.CustomDomain, error) {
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

// releaseApps answers each release as a build of its own with the apps given for it.
type releaseApps map[string][]string

func (r releaseApps) GetByID(_ context.Context, id string) (*db.Release, error) {
	return &db.Release{ID: id, BuildID: id, TenantID: doutTenant}, nil
}

func (r releaseApps) GetBuildApps(_ context.Context, buildID string) ([]db.BuildAppSpec, error) {
	var apps []db.BuildAppSpec
	for _, name := range r[buildID] {
		apps = append(apps, db.BuildAppSpec{Name: name})
	}
	return apps, nil
}

// domainsByApp is a domain store that lists the domains of each app, and of the environment.
type domainsByApp map[string][]ports.CustomDomain

func (d domainsByApp) ListActiveByApp(_ context.Context, _, _, app, _ string) ([]ports.CustomDomain, error) {
	return d[app], nil
}

func (d domainsByApp) ListActiveByEnvironment(context.Context, string, string, string) ([]ports.CustomDomain, error) {
	var all []ports.CustomDomain
	for _, listed := range d {
		all = append(all, listed...)
	}
	return all, nil
}

// The model's counterexample of WholeList (DomainRoutes, domain-routes-candidate-apps): v1
// serves api and web, x is active on web, a deploy of v2 without web is in flight, y is added
// on api and v2 fails. The change renders on v1, and its list still routes x.
func TestDeliveryADomainChangeKeepsTheActiveDomainOfAnAppTheDeployInFlightLacks(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "domain-whole-list", "cell-0")
	d1, d2 := uuid.NewString(), uuid.NewString()
	f.ask(t, operationRequest(env, ports.DeliveryOperationDeploy, d1, "v1"))
	f.succeed(t, env, d1)
	f.ask(t, operationRequest(env, ports.DeliveryOperationDeploy, d2, "v2"))
	x := ports.CustomDomain{ID: uuid.NewString(), TenantID: doutTenant, ProjectName: env.ProjectID,
		AppName: "web", Environment: env.Environment, Domain: "x.example.com", Status: "active"}
	y := ports.CustomDomain{ID: uuid.NewString(), TenantID: doutTenant, ProjectName: env.ProjectID,
		AppName: "api", Environment: env.Environment, Domain: "y.example.com", Status: "provisioning"}
	worker := &db.PgxAdapter{Pool: f.worker}
	outbox := &store.PostgresDeliveryOutbox{DB: worker, RendersStartingOperations: true,
		RenderedConfigurationKinds: scaling.RenderedConfigurationKinds}
	apps := releaseApps{releaseOf(env, "v1"): {"api", "web"}, releaseOf(env, "v2"): {"api"}}
	changes := release.NewOperatorDomainChange(release.DomainChangeDeps{
		Reader: worker, Outbox: outbox, Requests: &release.LockedRequests{Pool: f.worker, Outbox: outbox},
		Hosts: &registrationOrder{f: f, env: env}, Releases: apps, Builds: apps,
		Domains: domainsByApp{"web": {x}, "api": {y}},
	})

	asked, err := changes.Request(context.Background(), y, ports.DomainChangeAdd)
	if err != nil {
		t.Fatalf("add y: %v", err)
	}
	if asked.State != ports.DeliveryOperationPending {
		t.Fatalf("add y = %+v, want it waiting for deploy 2", asked)
	}
	if err := f.failKind(t, env, d2, ""); err != nil {
		t.Fatalf("deploy 2 fails: %v", err)
	}
	in := f.renderInput(t, env)
	if in.OperationID != asked.OperationID || in.ReleaseID != releaseOf(env, "v1") {
		t.Fatalf("render input = %+v, want the change on v1", in)
	}
	if len(in.Configurations) != 1 {
		t.Fatalf("the change renders %+v, want its own list", in.Configurations)
	}
	var list ports.DomainConfiguration
	if err := json.Unmarshal(in.Configurations[0].Configuration, &list); err != nil {
		t.Fatal(err)
	}
	routed := map[string]string{}
	for _, e := range list.Domains {
		routed[e.Host] = e.App
	}
	if routed["x.example.com"] != "web" || routed["y.example.com"] != "api" {
		t.Fatalf("the change carries %+v, want x on web still in the list beside y on api", list.Domains)
	}
}

// domainRows is the domain store the provisioner and the domain changes share: one row per
// host, which the provisioner claims, fails, activates or deletes.
type domainRows struct {
	rows     map[string]*ports.CustomDomain
	verified []string
}

func (s *domainRows) listed(keep func(ports.CustomDomain) bool) []ports.CustomDomain {
	var out []ports.CustomDomain
	for _, d := range s.rows {
		if (d.Status == "active" || d.Status == "provisioning") && keep(*d) {
			out = append(out, *d)
		}
	}
	return out
}

func (s *domainRows) FindAndClaimVerified(context.Context) ([]ports.CustomDomain, error) {
	var out []ports.CustomDomain
	for _, host := range s.verified {
		s.rows[host].Status = "provisioning"
		out = append(out, *s.rows[host])
	}
	s.verified = nil
	return out, nil
}

func (s *domainRows) FindStaleProvisioning(context.Context, time.Duration) ([]ports.CustomDomain, error) {
	return s.listed(func(d ports.CustomDomain) bool { return d.Status == "provisioning" }), nil
}

func (s *domainRows) ListActiveByApp(_ context.Context, _, _, app, _ string) ([]ports.CustomDomain, error) {
	return s.listed(func(d ports.CustomDomain) bool { return d.AppName == app }), nil
}

func (s *domainRows) ListActiveByEnvironment(context.Context, string, string, string) ([]ports.CustomDomain, error) {
	return s.listed(func(ports.CustomDomain) bool { return true }), nil
}

func (s *domainRows) TransitionStatus(_ context.Context, host, _, status string) error {
	s.rows[host].Status = status
	return nil
}

func (s *domainRows) UpdateFailure(_ context.Context, host, status, reason string) error {
	s.rows[host].Status, s.rows[host].FailureReason = status, &reason
	return nil
}

func (s *domainRows) Delete(_ context.Context, host string) error {
	delete(s.rows, host)
	return nil
}

func (s *domainRows) FindRemoving(context.Context) ([]ports.CustomDomain, error)  { return nil, nil }
func (s *domainRows) FindPendingNS(context.Context) ([]ports.CustomDomain, error) { return nil, nil }
func (s *domainRows) FindNSActive(context.Context) ([]ports.CustomDomain, error)  { return nil, nil }
func (s *domainRows) UpdateCFZoneStatus(context.Context, string, string) error    { return nil }

// The model's counterexample of RemoveFailed (DomainRoutes, domain-routes-failed-kept): the
// change that adds y fails, the provisioner fails y, and the next deploy does not route y:
// a failed change stays the newest list unless a change without the domain is asked for.
func TestDeliveryAFailedDomainIsNotRoutedByTheNextDeploy(t *testing.T) {
	f := newDeliveryOutboxFixture(t)
	env := f.environment(t, doutTenant, "domain-failed", "cell-0")
	d1, d2 := uuid.NewString(), uuid.NewString()
	f.ask(t, operationRequest(env, ports.DeliveryOperationDeploy, d1, "v1"))
	f.succeed(t, env, d1)
	rows := &domainRows{rows: map[string]*ports.CustomDomain{"y.example.com": {ID: uuid.NewString(), TenantID: doutTenant,
		ProjectName: env.ProjectID, AppName: "api", Environment: env.Environment, Domain: "y.example.com", Status: "verified"}},
		verified: []string{"y.example.com"}}
	worker := &db.PgxAdapter{Pool: f.worker}
	outbox := &store.PostgresDeliveryOutbox{DB: worker, RendersStartingOperations: true,
		RenderedConfigurationKinds: scaling.RenderedConfigurationKinds}
	apps := releaseApps{releaseOf(env, "v1"): {"api"}, releaseOf(env, "v2"): {"api"}}
	changes := release.NewOperatorDomainChange(release.DomainChangeDeps{
		Reader: worker, Outbox: outbox, Requests: &release.LockedRequests{Pool: f.worker, Outbox: outbox},
		Hosts: &registrationOrder{f: f, env: env}, Releases: apps, Builds: apps, Domains: rows,
	})
	provisioner := domains.NewDomainProvisioner(rows, nil, nil, nil, nil, slog.Default(), domains.DomainProvisionerConfig{}).
		WithDeliveryDomainChanges(changes)

	provisioner.ProcessOnce(context.Background())
	adding := f.renderInput(t, env)
	f.rendered(t, env, "y")
	if err := f.failKind(t, env, adding.OperationID, ports.DeliveryOperationDomain); err != nil {
		t.Fatalf("the change that adds y fails: %v", err)
	}
	provisioner.ProcessOnce(context.Background())
	if got := rows.rows["y.example.com"].Status; got != "failed" {
		t.Fatalf("y is %s, want failed", got)
	}
	if in, starting, err := outbox.RenderInput(context.Background(), env.UID); err == nil && starting {
		f.rendered(t, env, "without y")
		f.succeed(t, env, in.OperationID)
	}

	next := operationRequest(env, ports.DeliveryOperationDeploy, d2, "v2")
	next.Snapshot = nil
	f.ask(t, next)
	in := f.renderInput(t, env)
	if in.OperationID != d2 {
		t.Fatalf("starting %s, want the next deploy", in.OperationID)
	}
	for _, c := range in.Configurations {
		if c.Kind == ports.DeliveryOperationDomain && strings.Contains(string(c.Configuration), "y.example.com") {
			t.Fatalf("the next deploy carries %s, want y left out", c.Configuration)
		}
	}
}
