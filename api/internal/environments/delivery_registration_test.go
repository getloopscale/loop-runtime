// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package environments

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/manifests"
	"github.com/getloopscale/loop-runtime/api/internal/placement"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
	apiv1 "github.com/getloopscale/loop-runtime/operators/api/v1"
	"github.com/getloopscale/loop-runtime/pkg/naming"
)

type fakeEntries struct {
	// gitops is an entry without a delivery record: AuthorizeDeliveryRoutes writes nothing.
	gitops    bool
	existing  bool
	plain     []string
	delivered map[string]apiv1.EnvironmentDelivery
	// hosts and secrets are what the record holds, each once and sorted, as the Tenant CR's.
	hosts    []string
	secrets  []string
	hostsErr error
	// writes counts AuthorizeDeliveryRoutes calls; failWrite > 0 fails the call of that number.
	writes    int
	failWrite int
}

func (f *fakeEntries) AddEnvironment(_ context.Context, _, project, envName string) error {
	f.plain = append(f.plain, project+"/"+envName)
	return nil
}

func (f *fakeEntries) AddDeliveredEnvironment(_ context.Context, _, project, envName string, d apiv1.EnvironmentDelivery) error {
	if f.delivered == nil {
		f.delivered = map[string]apiv1.EnvironmentDelivery{}
	}
	f.delivered[project+"/"+envName] = d
	return nil
}

func (f *fakeEntries) HasProjectEnvironment(context.Context, string, string, string) (bool, error) {
	return f.existing, nil
}

func (f *fakeEntries) AuthorizeDeliveryRoutes(_ context.Context, _, project, envName string, hosts, secrets []string) (bool, error) {
	f.writes++
	if f.writes == f.failWrite {
		return true, errors.New("conflict budget spent")
	}
	if f.gitops {
		return false, f.hostsErr
	}
	merge := func(have, add []string) []string {
		out := append(slices.Clone(have), add...)
		slices.Sort(out)
		return slices.Compact(out)
	}
	f.hosts, f.secrets = merge(f.hosts, hosts), merge(f.secrets, secrets)
	return true, f.hostsErr
}

type fakePlacement struct{ cell, plan string }

func (f fakePlacement) TenantPlacement(context.Context, string) (string, string, error) {
	return f.cell, f.plan, nil
}

type fakeCells map[string]placement.CellDelivery

func (f fakeCells) CellDelivery(_ context.Context, cellID string) (placement.CellDelivery, error) {
	d, ok := f[cellID]
	if !ok {
		return "", errors.New("unknown cell")
	}
	return d, nil
}

type fakeRegistrar struct {
	calls int
	cell  string
}

func (f *fakeRegistrar) RegisterEnvironment(_ context.Context, tenantID, projectID, environment, cellID string) (ports.DeliveryEnvironment, error) {
	f.calls++
	cell := cellID
	if f.cell != "" {
		cell = f.cell
	}
	return ports.DeliveryEnvironment{UID: "0c000000-0000-4000-8000-0000000000e1", TenantID: tenantID, ProjectID: projectID,
		Environment: environment, CellID: cell, PlacementEpoch: 1}, nil
}

type fakePlans map[string]int

func (f fakePlans) GetLimits(_ context.Context, _, metric string) (int, int, error) {
	return f[metric], 0, nil
}

var proPlan = fakePlans{"max_replicas_per_service": 5, "vcpu_millicores": 2000, "ram_mb": 2048}

func newRegistration(cell string, cells fakeCells, entries *fakeEntries, registrar *fakeRegistrar, plans fakePlans) *DeliveryRegistration {
	return &DeliveryRegistration{Entries: entries, Tenants: fakePlacement{cell: cell, plan: "pro"}, Cells: cells, Registrar: registrar, Plans: plans}
}

func TestAnEnvironmentInAGitOpsCellIsNotRegistered(t *testing.T) {
	entries, registrar := &fakeEntries{}, &fakeRegistrar{}
	d := newRegistration("cell-0", fakeCells{"cell-0": placement.DeliveryGitOps}, entries, registrar, proPlan)
	if err := d.AddEnvironment(context.Background(), "tn-a", "shop", "production"); err != nil {
		t.Fatal(err)
	}
	if registrar.calls != 0 || len(entries.delivered) != 0 || len(entries.plain) != 1 {
		t.Errorf("registered %d times, delivered entries %v, plain entries %v; want one plain entry and no registration",
			registrar.calls, entries.delivered, entries.plain)
	}
}

func TestAnEnvironmentWithoutACellIsNotRegistered(t *testing.T) {
	entries, registrar := &fakeEntries{}, &fakeRegistrar{}
	d := newRegistration("", fakeCells{}, entries, registrar, proPlan)
	if err := d.AddEnvironment(context.Background(), "tn-a", "shop", "production"); err != nil {
		t.Fatal(err)
	}
	if registrar.calls != 0 || len(entries.plain) != 1 {
		t.Errorf("registered %d times, plain entries %v; want one plain entry and no registration", registrar.calls, entries.plain)
	}
}

func TestAnEnvironmentInAnOperatorCellIsRegisteredWithItsRecord(t *testing.T) {
	entries, registrar := &fakeEntries{}, &fakeRegistrar{}
	d := newRegistration("cell-1", fakeCells{"cell-1": placement.DeliveryOperator}, entries, registrar, proPlan)
	if err := d.AddEnvironment(context.Background(), "tn-a", "shop", "production"); err != nil {
		t.Fatal(err)
	}
	got, ok := entries.delivered["shop/production"]
	if !ok || registrar.calls != 1 || len(entries.plain) != 0 {
		t.Fatalf("registered %d times, delivered %v, plain %v; want one registration and one delivered entry", registrar.calls, entries.delivered, entries.plain)
	}
	if got.Identity != (apiv1.EnvironmentIdentity{TenantID: "tn-a", ProjectID: "shop", EnvironmentUID: "0c000000-0000-4000-8000-0000000000e1"}) ||
		got.CellID != "cell-1" || got.PlacementEpoch != 1 {
		t.Errorf("the record is %+v, want the registered identity, cell and epoch", got)
	}
	if got.ExecutionProfile.ServiceAccountName != manifests.AppServiceAccountName ||
		got.ExecutionProfile.PriorityClassName != apiv1.PlanPro.PriorityClass().Name {
		t.Errorf("the execution profile is %+v, want the app ServiceAccount and the pro plan's PriorityClass", got.ExecutionProfile)
	}
	if got.Limits.MaxReplicas != 5 || got.Limits.ContainerCPU.String() != "2" || got.Limits.ContainerMemory.String() != "2Gi" ||
		got.Limits.ContainerEphemeralStorage.String() != manifests.AppEphemeralStorageLimit {
		t.Errorf("the limits are %+v, want 5 replicas, 2 CPUs, 2Gi and the app ephemeral storage limit", got.Limits)
	}
}

func TestAnExistingEnvironmentIsNeverRegistered(t *testing.T) {
	entries, registrar := &fakeEntries{existing: true}, &fakeRegistrar{}
	d := newRegistration("cell-1", fakeCells{"cell-1": placement.DeliveryOperator}, entries, registrar, proPlan)
	if err := d.AddEnvironment(context.Background(), "tn-a", "shop", "production"); !errors.Is(err, ports.ErrEnvironmentExists) {
		t.Fatalf("AddEnvironment = %v, want ports.ErrEnvironmentExists", err)
	}
	if registrar.calls != 0 {
		t.Errorf("registered %d times, want none", registrar.calls)
	}
}

func TestAnOperatorCellEnvironmentIsRefusedWithoutWhatItNeeds(t *testing.T) {
	operator := fakeCells{"cell-1": placement.DeliveryOperator}
	for _, tt := range []struct {
		name string
		d    *DeliveryRegistration
	}{
		{"no database", &DeliveryRegistration{Entries: &fakeEntries{}, Tenants: fakePlacement{cell: "cell-1", plan: "pro"}, Cells: operator}},
		{"an unlimited plan", newRegistration("cell-1", operator, &fakeEntries{}, &fakeRegistrar{},
			fakePlans{"max_replicas_per_service": -1, "vcpu_millicores": 2000, "ram_mb": 2048})},
		{"a plan without the metric", newRegistration("cell-1", operator, &fakeEntries{}, &fakeRegistrar{},
			fakePlans{"max_replicas_per_service": 5, "ram_mb": 2048})},
		{"a registration in another cell", newRegistration("cell-1", operator, &fakeEntries{}, &fakeRegistrar{cell: "cell-2"}, proPlan)},
		{"an unknown cell", newRegistration("cell-9", operator, &fakeEntries{}, &fakeRegistrar{}, proPlan)},
	} {
		entries := tt.d.Entries.(*fakeEntries)
		if err := tt.d.AddEnvironment(context.Background(), "tn-a", "shop", "production"); err == nil {
			t.Errorf("%s: AddEnvironment returned no error", tt.name)
		}
		if len(entries.delivered) != 0 || len(entries.plain) != 0 {
			t.Errorf("%s: wrote entries %v and %v, want none", tt.name, entries.delivered, entries.plain)
		}
	}
}

// fakeDomains are the custom domains the renderer gives each app of the environment a route
// for, keyed by app.
type fakeDomains struct {
	byApp map[string][]string
	// cloudflare are the domains Cloudflare manages, which the cell issues no certificate for.
	cloudflare []string
	err        error
	asked      []string
}

func (f *fakeDomains) ListActiveByApp(_ context.Context, _, project, app, env string) ([]ports.CustomDomain, error) {
	f.asked = append(f.asked, project+"/"+app+"/"+env)
	if f.err != nil {
		return nil, f.err
	}
	var out []ports.CustomDomain
	for _, name := range f.byApp[app] {
		d := ports.CustomDomain{ProjectName: project, AppName: app, Environment: env, Domain: name, Status: "active"}
		if slices.Contains(f.cloudflare, name) {
			zone := "zone-1"
			d.CFZoneID = &zone
		}
		out = append(out, d)
	}
	return out, nil
}

// A routed app adds its host and the Secret its certificate is written to, both as the
// renderer names them; the cell refuses a route that names a Secret the registration does
// not list (#1884). A worker has no route, so it adds neither, and a run renders nothing.
func TestTheAppsRoutesAreTheOnesTheRendererGivesThem(t *testing.T) {
	entries := &fakeEntries{}
	d := &DeliveryRegistration{Entries: entries, Domains: &fakeDomains{}, BaseDomain: "apps.example"}
	apps := []ports.DeployedApp{{Name: "web"}, {Name: "api", Type: manifests.ServiceTypeServer},
		{Name: "jobs", Type: manifests.ServiceTypeWorker}, {Name: "nightly", Type: manifests.ServiceTypeRun}}
	if err := d.AuthorizeAppRoutes(context.Background(), "tn-a", "shop", "production", apps); err != nil {
		t.Fatal(err)
	}
	want := []string{
		naming.AppHostname("tn-a", "shop", "api", "production", "apps.example"),
		naming.AppHostname("tn-a", "shop", "web", "production", "apps.example"),
	}
	slices.Sort(want)
	if !slices.Equal(entries.hosts, want) {
		t.Errorf("authorized hosts = %v, want %v", entries.hosts, want)
	}
	if want := []string{"tls-shop-api", "tls-shop-web"}; !slices.Equal(entries.secrets, want) {
		t.Errorf("authorized secrets = %v, want %v", entries.secrets, want)
	}
}

func TestTheAppsHostsAreRefusedWithoutABaseDomainOrAWrite(t *testing.T) {
	if err := (&DeliveryRegistration{Entries: &fakeEntries{}, Domains: &fakeDomains{}}).AuthorizeAppRoutes(context.Background(), "tn-a", "shop", "production", []ports.DeployedApp{{Name: "web"}}); err == nil {
		t.Error("hosts were authorized with no base domain")
	}
	failing := &fakeEntries{hostsErr: errors.New("conflict budget spent")}
	if err := (&DeliveryRegistration{Entries: failing, Domains: &fakeDomains{}, BaseDomain: "apps.example"}).AuthorizeAppRoutes(context.Background(), "tn-a", "shop", "production", []ports.DeployedApp{{Name: "web"}}); err == nil {
		t.Error("a failed write of the hosts was reported as success")
	}
}

func TestCreateEnvironmentReportsWhereTheEnvironmentWasPlaced(t *testing.T) {
	ctx := context.Background()
	operator := newRegistration("cell-1", fakeCells{"cell-1": placement.DeliveryOperator}, &fakeEntries{}, &fakeRegistrar{}, proPlan)
	got, err := operator.CreateEnvironment(ctx, "tn-a", "shop", "production")
	if err != nil || got != (ports.CreatedEnvironment{UID: "0c000000-0000-4000-8000-0000000000e1", CellID: "cell-1"}) {
		t.Errorf("operator cell: CreateEnvironment = (%+v, %v), want the registered UUID and cell-1", got, err)
	}
	gitops := newRegistration("cell-0", fakeCells{"cell-0": placement.DeliveryGitOps}, &fakeEntries{}, &fakeRegistrar{}, proPlan)
	got, err = gitops.CreateEnvironment(ctx, "tn-a", "shop", "production")
	if err != nil || got != (ports.CreatedEnvironment{CellID: "cell-0"}) {
		t.Errorf("GitOps cell: CreateEnvironment = (%+v, %v), want cell-0 and no UUID", got, err)
	}
	none := newRegistration("", fakeCells{}, &fakeEntries{}, &fakeRegistrar{}, proPlan)
	if got, err = none.CreateEnvironment(ctx, "tn-a", "shop", "production"); err != nil || got != (ports.CreatedEnvironment{}) {
		t.Errorf("no cell: CreateEnvironment = (%+v, %v), want nothing", got, err)
	}
}

// The registration of an environment with a custom domain lists the domain beside the app's
// platform host: the cell admits the domain's route and certificate only for a host of the
// registration, and the release the deploy renders carries the domain's root.
func TestTheCustomDomainsOfAnAppAreAuthorizedBesideItsHost(t *testing.T) {
	entries := &fakeEntries{}
	domains := &fakeDomains{byApp: map[string][]string{"web": {"shop.example.com"}}}
	d := &DeliveryRegistration{Entries: entries, Domains: domains, BaseDomain: "apps.example"}
	if err := d.AuthorizeAppRoutes(context.Background(), "tn-a", "shop", "production", []ports.DeployedApp{{Name: "web"}}); err != nil {
		t.Fatal(err)
	}
	want := []string{"shop.example.com", naming.AppHostname("tn-a", "shop", "web", "production", "apps.example")}
	if !slices.Equal(entries.hosts, want) {
		t.Errorf("authorized hosts = %v, want %v", entries.hosts, want)
	}
	if !slices.Equal(domains.asked, []string{"shop/web/production"}) {
		t.Errorf("domains read for %v, want those of shop/web/production", domains.asked)
	}
}

// A domain is one host of the registration however many objects its root holds (its route
// and, when the cell terminates its TLS, its certificate), and two apps that list the same
// name, which the domain store refuses, would still give one host.
func TestACustomDomainIsOneHostOfTheRegistration(t *testing.T) {
	entries := &fakeEntries{}
	domains := &fakeDomains{byApp: map[string][]string{"web": {"shop.example.com", "shop.example.com"}, "api": {"shop.example.com"}}}
	d := &DeliveryRegistration{Entries: entries, Domains: domains, BaseDomain: "apps.example"}
	if err := d.AuthorizeAppRoutes(context.Background(), "tn-a", "shop", "production", []ports.DeployedApp{{Name: "web"}, {Name: "api"}}); err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, h := range entries.hosts {
		if h == "shop.example.com" {
			n++
		}
	}
	if n != 1 {
		t.Errorf("authorized hosts = %v, want shop.example.com once", entries.hosts)
	}
}

// A worker has no route, so a domain the store still holds for it adds no host; an
// environment without a domain authorizes its platform hosts alone.
func TestOnlyARoutedAppAuthorizesItsCustomDomains(t *testing.T) {
	entries := &fakeEntries{}
	domains := &fakeDomains{byApp: map[string][]string{"jobs": {"jobs.example.com"}}}
	d := &DeliveryRegistration{Entries: entries, Domains: domains, BaseDomain: "apps.example"}
	apps := []ports.DeployedApp{{Name: "web"}, {Name: "jobs", Type: manifests.ServiceTypeWorker}}
	if err := d.AuthorizeAppRoutes(context.Background(), "tn-a", "shop", "production", apps); err != nil {
		t.Fatal(err)
	}
	want := []string{naming.AppHostname("tn-a", "shop", "web", "production", "apps.example")}
	if !slices.Equal(entries.hosts, want) {
		t.Errorf("authorized hosts = %v, want %v", entries.hosts, want)
	}
}

// A deploy whose domains cannot be read is refused: its release would carry a domain's route
// the cell refuses, or leave the domain out of the registration without a word.
func TestTheAppsHostsAreRefusedWhenTheDomainsCannotBeRead(t *testing.T) {
	entries := &fakeEntries{}
	apps := []ports.DeployedApp{{Name: "web"}}
	if err := (&DeliveryRegistration{Entries: entries, BaseDomain: "apps.example"}).AuthorizeAppRoutes(context.Background(), "tn-a", "shop", "production", apps); err == nil {
		t.Error("hosts were authorized with no store to read the custom domains from")
	}
	failing := &fakeDomains{byApp: map[string][]string{"web": {"shop.example.com"}}, err: errors.New("connection reset")}
	if err := (&DeliveryRegistration{Entries: entries, Domains: failing, BaseDomain: "apps.example"}).AuthorizeAppRoutes(context.Background(), "tn-a", "shop", "production", apps); err == nil {
		t.Error("a failed read of the custom domains was reported as success")
	}
	if slices.Contains(entries.hosts, "shop.example.com") {
		t.Errorf("hosts %v hold a domain that was not read", entries.hosts)
	}
}

// An environment without a delivery record is delivered through GitOps: its custom domains
// are not read, and no store is needed for them.
func TestAGitOpsEnvironmentReadsNoCustomDomains(t *testing.T) {
	domains := &fakeDomains{byApp: map[string][]string{"web": {"shop.example.com"}}}
	d := &DeliveryRegistration{Entries: &fakeEntries{gitops: true}, Domains: domains, BaseDomain: "apps.example"}
	if err := d.AuthorizeAppRoutes(context.Background(), "tn-a", "shop", "production", []ports.DeployedApp{{Name: "web"}}); err != nil {
		t.Fatal(err)
	}
	if len(domains.asked) != 0 {
		t.Errorf("domains read for %v, want none", domains.asked)
	}
	noStore := &DeliveryRegistration{Entries: &fakeEntries{gitops: true}, BaseDomain: "apps.example"}
	if err := noStore.AuthorizeAppRoutes(context.Background(), "tn-a", "shop", "production", []ports.DeployedApp{{Name: "web"}}); err != nil {
		t.Errorf("a GitOps environment's deploy needs no domain store: %v", err)
	}
}

// The custom domains are written after the platform hosts, and a failure of that write fails
// the deploy as the first one does.
func TestTheAppsHostsAreRefusedWhenTheirDomainsCannotBeWritten(t *testing.T) {
	entries := &fakeEntries{failWrite: 2}
	domains := &fakeDomains{byApp: map[string][]string{"web": {"shop.example.com"}}}
	d := &DeliveryRegistration{Entries: entries, Domains: domains, BaseDomain: "apps.example"}
	if err := d.AuthorizeAppRoutes(context.Background(), "tn-a", "shop", "production", []ports.DeployedApp{{Name: "web"}}); err == nil {
		t.Error("a failed write of the custom domains was reported as success")
	}
}

// A custom domain whose certificate the cell issues needs its Secret in the registration as
// much as its host: with the host alone the cell refuses the domain's Certificate and route,
// as it refused the app's own before #1884. Where loop-edge terminates the domain's TLS, or
// Cloudflare manages it, the cell issues no certificate and the host is all it needs.
func TestACustomDomainIsAuthorizedWithItsCertificateSecret(t *testing.T) {
	platform := naming.AppHostname("tn-a", "shop", "web", "production", "apps.example")
	for name, c := range map[string]struct {
		atEdge      bool
		cloudflare  []string
		wantSecrets []string
	}{
		"issued by the cell": {wantSecrets: []string{"tls-cd-shop-example-com", "tls-shop-web"}},
		"TLS at the edge":    {atEdge: true, wantSecrets: []string{"tls-shop-web"}},
		"Cloudflare":         {cloudflare: []string{"shop.example.com"}, wantSecrets: []string{"tls-shop-web"}},
	} {
		t.Run(name, func(t *testing.T) {
			entries := &fakeEntries{}
			domains := &fakeDomains{byApp: map[string][]string{"web": {"shop.example.com"}}, cloudflare: c.cloudflare}
			d := &DeliveryRegistration{Entries: entries, Domains: domains, BaseDomain: "apps.example", CustomDomainTLSAtEdge: c.atEdge}
			if err := d.AuthorizeAppRoutes(context.Background(), "tn-a", "shop", "production", []ports.DeployedApp{{Name: "web"}}); err != nil {
				t.Fatal(err)
			}
			if want := []string{"shop.example.com", platform}; !slices.Equal(entries.hosts, want) {
				t.Errorf("authorized hosts = %v, want %v", entries.hosts, want)
			}
			if !slices.Equal(entries.secrets, c.wantSecrets) {
				t.Errorf("authorized secrets = %v, want %v", entries.secrets, c.wantSecrets)
			}
		})
	}
}
