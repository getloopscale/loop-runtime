// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package scaling

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
	loopruntimeerrors "github.com/getloopscale/loop-runtime/pkg/errors"
)

// releasesByID answers the release of the running shop by its ID, and any other ID as the
// release store does: not found.
type releasesByID map[string]*db.Release

func (r releasesByID) GetByID(_ context.Context, id string) (*db.Release, error) {
	if release, ok := r[id]; ok {
		return release, nil
	}
	return nil, loopruntimeerrors.ErrReleaseNotFound
}

// storeDomains answers what the domain store lists for each app.
type storeDomains map[string][]ports.CustomDomain

// unreadableDomains is a domain store whose every read fails.
type unreadableDomains struct{}

func (unreadableDomains) ListActiveByApp(context.Context, string, string, string, string) ([]ports.CustomDomain, error) {
	return nil, errors.New("connection refused")
}

func (s storeDomains) ListActiveByApp(_ context.Context, _, _, app, _ string) ([]ports.CustomDomain, error) {
	return s[app], nil
}

func shopRenderer(domains storeDomains) *DeliveryRenderer {
	scaler, _, _ := runningShop(nil)
	scaler.Domains = domains
	active, _ := scaler.Releases.GetActiveByEnv(context.Background(), "tn-1", "shop", "production")
	return &DeliveryRenderer{Scaler: scaler, Releases: releasesByID{active.ID: active}}
}

func domainChange(t *testing.T, operationID string, entries ...ports.DomainEntry) ports.DeliveryConfigurationChange {
	t.Helper()
	if entries == nil {
		entries = []ports.DomainEntry{}
	}
	raw, err := json.Marshal(ports.DomainConfiguration{Domains: entries})
	if err != nil {
		t.Fatalf("marshal the domain configuration: %v", err)
	}
	canonical, err := ports.CanonicalDomainConfiguration(raw)
	if err != nil {
		t.Fatalf("canonical domain configuration: %v", err)
	}
	return ports.DeliveryConfigurationChange{Kind: ports.DeliveryOperationDomain, OperationID: operationID, Configuration: canonical}
}

// snapshotObjects are the kind, root and custom domain annotation of each object of a snapshot.
type snapshotEntry struct{ kind, root, domain string }

func snapshotEntries(t *testing.T, raw []byte) []snapshotEntry {
	t.Helper()
	var s struct {
		Objects []struct {
			Root     string `json:"root"`
			Manifest struct {
				Kind     string `json:"kind"`
				Metadata struct {
					Annotations map[string]string `json:"annotations"`
				} `json:"metadata"`
			} `json:"manifest"`
		} `json:"objects"`
	}
	if err := json.Unmarshal(raw, &s); err != nil {
		t.Fatalf("parse the snapshot: %v", err)
	}
	var out []snapshotEntry
	for _, o := range s.Objects {
		out = append(out, snapshotEntry{o.Manifest.Kind, o.Root, o.Manifest.Metadata.Annotations["runtime.getloopscale.com/custom-domain"]})
	}
	return out
}

func objectsFor(entries []snapshotEntry, kind, domain string) []snapshotEntry {
	var out []snapshotEntry
	for _, e := range entries {
		if e.kind == kind && e.domain == domain {
			out = append(out, e)
		}
	}
	return out
}

// A domain change renders the release the environment serves with the change's list: each
// host routed to its app, a certificate only where cert-manager issues it, and no domain the
// store lists, since the change is the environment's whole list.
func TestTheRenderOfADomainChangeRoutesEachHostOfItsListToItsApp(t *testing.T) {
	// Arrange
	renderer := shopRenderer(storeDomains{"api": {{ID: "d-old", Domain: "old.example.com", AppName: "api"}}})
	in := ports.DeliveryRenderInput{
		TenantID: "tn-1", OperationKind: ports.DeliveryOperationDomain, ReleaseID: "rel-1",
		Configurations: []ports.DeliveryConfigurationChange{domainChange(t, "op-1",
			ports.DomainEntry{App: "api", Host: "shop.example.com", CertificateSource: ports.DomainCertificateCertManager},
			ports.DomainEntry{App: "api", Host: "edge.example.com", CertificateSource: ports.DomainCertificateCloudflareEdge})},
	}

	// Act
	snapshot, err := renderer.Render(context.Background(), in)

	// Assert
	if err != nil {
		t.Fatalf("Render = %v, want a snapshot", err)
	}
	entries := snapshotEntries(t, snapshot)
	for _, host := range []string{"shop.example.com", "edge.example.com"} {
		if routes := objectsFor(entries, "IngressRoute", host); len(routes) != 1 {
			t.Errorf("IngressRoutes for %s = %v, want one", host, routes)
		}
	}
	if certs := objectsFor(entries, "Certificate", "shop.example.com"); len(certs) != 1 {
		t.Errorf("Certificates for shop.example.com = %v, want one from cert-manager", certs)
	}
	if certs := objectsFor(entries, "Certificate", "edge.example.com"); len(certs) != 0 {
		t.Errorf("Certificates for edge.example.com = %v, want none: Cloudflare's edge holds it", certs)
	}
	if routes := objectsFor(entries, "IngressRoute", "old.example.com"); len(routes) != 0 {
		t.Errorf("IngressRoutes for old.example.com = %v, want none: the change's list replaces the store's", routes)
	}
}

// The newest domain change a render carries is the list: an older one carried with it is
// not rendered, and an empty list removes every custom domain.
func TestTheNewestDomainChangeOfARenderIsItsList(t *testing.T) {
	// Arrange
	renderer := shopRenderer(storeDomains{})
	in := ports.DeliveryRenderInput{
		TenantID: "tn-1", OperationKind: ports.DeliveryOperationDomain, ReleaseID: "rel-1",
		Configurations: []ports.DeliveryConfigurationChange{
			domainChange(t, "op-1", ports.DomainEntry{App: "api", Host: "shop.example.com", CertificateSource: ports.DomainCertificateCertManager}),
			domainChange(t, "op-2"),
		},
	}

	// Act
	snapshot, err := renderer.Render(context.Background(), in)

	// Assert
	if err != nil {
		t.Fatalf("Render = %v, want a snapshot", err)
	}
	if routes := objectsFor(snapshotEntries(t, snapshot), "IngressRoute", "shop.example.com"); len(routes) != 0 {
		t.Errorf("IngressRoutes for shop.example.com = %v, want none: the newer change removed it", routes)
	}
}

// A domain of an app the release does not have is refused for good: the render would leave
// the host with no route.
func TestTheRenderRefusesADomainOfAnAppTheReleaseDoesNotHave(t *testing.T) {
	// Arrange
	renderer := shopRenderer(storeDomains{})
	in := ports.DeliveryRenderInput{
		TenantID: "tn-1", OperationKind: ports.DeliveryOperationDomain, ReleaseID: "rel-1",
		Configurations: []ports.DeliveryConfigurationChange{domainChange(t, "op-1",
			ports.DomainEntry{App: "web", Host: "shop.example.com", CertificateSource: ports.DomainCertificateCertManager})},
	}

	// Act
	_, err := renderer.Render(context.Background(), in)

	// Assert
	if !errors.Is(err, ports.ErrDeliveryDomainAppNotInRelease) || !errors.Is(err, ports.ErrDeliveryRenderRefused) {
		t.Fatalf("Render = %v, want ErrDeliveryDomainAppNotInRelease, a refusal", err)
	}
}

// A deploy of an environment that never had a domain change renders the active domains the
// store lists. A domain still being provisioned is left out: it reaches a revision only
// through its own domain change, after its host was authorized in the registration.
func TestADeployWithNoDomainChangeRendersTheActiveDomainsOfTheStore(t *testing.T) {
	// Arrange
	renderer := shopRenderer(storeDomains{"api": {
		{ID: "d-1", Domain: "shop.example.com", AppName: "api", Status: "active"},
		{ID: "d-2", Domain: "new.example.com", AppName: "api", Status: "provisioning"},
	}})
	in := ports.DeliveryRenderInput{TenantID: "tn-1", OperationKind: ports.DeliveryOperationDeploy, ReleaseID: "rel-1"}

	// Act
	snapshot, err := renderer.Render(context.Background(), in)

	// Assert
	if err != nil {
		t.Fatalf("Render = %v, want a snapshot", err)
	}
	entries := snapshotEntries(t, snapshot)
	if routes := objectsFor(entries, "IngressRoute", "shop.example.com"); len(routes) != 1 {
		t.Errorf("IngressRoutes for shop.example.com = %v, want one", routes)
	}
	if routes := objectsFor(entries, "IngressRoute", "new.example.com"); len(routes) != 0 {
		t.Errorf("IngressRoutes for new.example.com = %v, want none: it is still being provisioned", routes)
	}
}

// The renderer renders the domain kind and no other change of configuration yet: a scale
// change is refused for good instead of rendered without its value.
func TestTheRenderRefusesAChangeOfAKindItDoesNotRender(t *testing.T) {
	// Arrange
	renderer := shopRenderer(storeDomains{})
	in := ports.DeliveryRenderInput{
		TenantID: "tn-1", OperationKind: ports.DeliveryOperationScale, ReleaseID: "rel-1",
		Configurations: []ports.DeliveryConfigurationChange{{Kind: ports.DeliveryOperationScale, OperationID: "op-1",
			Configuration: json.RawMessage(`{"replicas":2}`)}},
	}

	// Act
	_, err := renderer.Render(context.Background(), in)

	// Assert
	if !errors.Is(err, ports.ErrDeliveryRenderRefused) {
		t.Fatalf("Render = %v, want a refusal", err)
	}
}

// A render with no release to render is refused: a change of configuration has nothing to
// start on.
func TestTheRenderRefusesAnInputWithNoRelease(t *testing.T) {
	// Arrange
	renderer := shopRenderer(storeDomains{})
	in := ports.DeliveryRenderInput{TenantID: "tn-1", OperationKind: ports.DeliveryOperationDomain,
		Configurations: []ports.DeliveryConfigurationChange{domainChange(t, "op-1")}}

	// Act
	_, err := renderer.Render(context.Background(), in)

	// Assert
	if !errors.Is(err, ports.ErrDeliveryRenderRefused) {
		t.Fatalf("Render = %v, want a refusal", err)
	}
}

// A release of another tenant is refused: the input names the tenant whose environment the
// snapshot is for.
func TestTheRenderRefusesAReleaseOfAnotherTenant(t *testing.T) {
	// Arrange
	renderer := shopRenderer(storeDomains{})
	in := ports.DeliveryRenderInput{
		TenantID: "tn-2", OperationKind: ports.DeliveryOperationDomain, ReleaseID: "rel-1",
		Configurations: []ports.DeliveryConfigurationChange{domainChange(t, "op-1")},
	}

	// Act
	_, err := renderer.Render(context.Background(), in)

	// Assert
	if !errors.Is(err, ports.ErrDeliveryRenderRefused) {
		t.Fatalf("Render = %v, want a refusal", err)
	}
}

// A release that no longer exists is refused for good: no later attempt can render it.
func TestTheRenderRefusesAReleaseThatDoesNotExist(t *testing.T) {
	// Arrange
	renderer := shopRenderer(storeDomains{})
	in := ports.DeliveryRenderInput{
		TenantID: "tn-1", OperationKind: ports.DeliveryOperationDomain, ReleaseID: "rel-gone",
		Configurations: []ports.DeliveryConfigurationChange{domainChange(t, "op-1")},
	}

	// Act
	_, err := renderer.Render(context.Background(), in)

	// Assert
	if !errors.Is(err, ports.ErrDeliveryRenderRefused) {
		t.Fatalf("Render = %v, want a refusal", err)
	}
}

// A change carries the whole list: a domain the store lists and the change does not is not
// rendered, even on an app the change gives no domain.
func TestADomainChangeRendersNoDomainOfTheStore(t *testing.T) {
	// Arrange
	renderer := shopRenderer(storeDomains{
		"api": {{ID: "d-1", Domain: "old.example.com", AppName: "api", Status: "active"}},
	})
	in := ports.DeliveryRenderInput{
		TenantID: "tn-1", OperationKind: ports.DeliveryOperationDomain, ReleaseID: "rel-1",
		Configurations: []ports.DeliveryConfigurationChange{domainChange(t, "op-1")},
	}

	// Act
	snapshot, err := renderer.Render(context.Background(), in)

	// Assert
	if err != nil {
		t.Fatalf("Render = %v, want a snapshot", err)
	}
	if routes := objectsFor(snapshotEntries(t, snapshot), "IngressRoute", "old.example.com"); len(routes) != 0 {
		t.Errorf("IngressRoutes for old.example.com = %v, want none", routes)
	}
}

// A render that carries a domain change does not read the domain store: the change is the
// list, and a store that cannot be read does not hold it back.
func TestADomainChangeIsRenderedWithoutReadingTheStore(t *testing.T) {
	// Arrange
	renderer := shopRenderer(storeDomains{})
	renderer.Scaler.Domains = unreadableDomains{}
	in := ports.DeliveryRenderInput{
		TenantID: "tn-1", OperationKind: ports.DeliveryOperationDomain, ReleaseID: "rel-1",
		Configurations: []ports.DeliveryConfigurationChange{domainChange(t, "op-1",
			ports.DomainEntry{App: "api", Host: "shop.example.com", CertificateSource: ports.DomainCertificateCertManager})},
	}

	// Act
	_, err := renderer.Render(context.Background(), in)

	// Assert
	if err != nil {
		t.Fatalf("Render = %v, want a snapshot", err)
	}
}

// A list the render cannot make into a snapshot is refused for good, not read again: two
// hosts whose objects get the same name make no snapshot.
func TestTheRenderRefusesAListThatMakesNoValidSnapshot(t *testing.T) {
	// Arrange
	renderer := shopRenderer(storeDomains{})
	in := ports.DeliveryRenderInput{
		TenantID: "tn-1", OperationKind: ports.DeliveryOperationDomain, ReleaseID: "rel-1",
		Configurations: []ports.DeliveryConfigurationChange{domainChange(t, "op-1",
			ports.DomainEntry{App: "api", Host: "a-b.example.com", CertificateSource: ports.DomainCertificateCertManager},
			ports.DomainEntry{App: "api", Host: "a.b.example.com", CertificateSource: ports.DomainCertificateCertManager})},
	}

	// Act
	_, err := renderer.Render(context.Background(), in)

	// Assert
	if !errors.Is(err, ports.ErrDeliveryRenderRefused) {
		t.Fatalf("Render = %v, want a refusal", err)
	}
}

// A deploy that carries the environment's list renders the domains of the apps its release
// has and leaves out the others, as the GitOps path does: a release without an app does not
// fail for the domain the app had.
func TestADeployRendersOnlyTheDomainsOfTheAppsItsReleaseHas(t *testing.T) {
	// Arrange
	renderer := shopRenderer(storeDomains{
		"api": {{ID: "d-1", Domain: "shop.example.com", AppName: "api", Status: "active"}},
		"web": {{ID: "d-2", Domain: "web.example.com", AppName: "web", Status: "active"}},
	})
	in := ports.DeliveryRenderInput{
		TenantID: "tn-1", OperationKind: ports.DeliveryOperationDeploy, ReleaseID: "rel-1",
		Configurations: []ports.DeliveryConfigurationChange{domainChange(t, "op-1",
			ports.DomainEntry{App: "api", Host: "shop.example.com", CertificateSource: ports.DomainCertificateCertManager},
			ports.DomainEntry{App: "web", Host: "web.example.com", CertificateSource: ports.DomainCertificateCertManager})},
	}

	// Act
	snapshot, err := renderer.Render(context.Background(), in)

	// Assert
	if err != nil {
		t.Fatalf("Render = %v, want a snapshot", err)
	}
	entries := snapshotEntries(t, snapshot)
	if routes := objectsFor(entries, "IngressRoute", "shop.example.com"); len(routes) != 1 {
		t.Errorf("IngressRoutes for shop.example.com = %v, want one", routes)
	}
	if routes := objectsFor(entries, "IngressRoute", "web.example.com"); len(routes) != 0 {
		t.Errorf("IngressRoutes for web.example.com = %v, want none: the release has no app web", routes)
	}
}

// A domain change leaves out an active domain of an app the release lacks: a release after
// the domain dropped its app, and the domain keeps its place in the list for a release that
// brings the app back.
func TestADomainChangeLeavesOutAnActiveDomainOfAnAppTheReleaseLacks(t *testing.T) {
	// Arrange
	renderer := shopRenderer(storeDomains{"web": {{ID: "d-1", Domain: "web.example.com", AppName: "web", Status: "active"}}})
	in := ports.DeliveryRenderInput{
		TenantID: "tn-1", OperationKind: ports.DeliveryOperationDomain, ReleaseID: "rel-1",
		Configurations: []ports.DeliveryConfigurationChange{domainChange(t, "op-1",
			ports.DomainEntry{App: "api", Host: "shop.example.com", CertificateSource: ports.DomainCertificateCertManager},
			ports.DomainEntry{App: "web", Host: "web.example.com", CertificateSource: ports.DomainCertificateCertManager})},
	}

	// Act
	snapshot, err := renderer.Render(context.Background(), in)

	// Assert
	if err != nil {
		t.Fatalf("Render = %v, want a snapshot", err)
	}
	entries := snapshotEntries(t, snapshot)
	if routes := objectsFor(entries, "IngressRoute", "shop.example.com"); len(routes) != 1 {
		t.Errorf("IngressRoutes for shop.example.com = %v, want one", routes)
	}
	if routes := objectsFor(entries, "IngressRoute", "web.example.com"); len(routes) != 0 {
		t.Errorf("IngressRoutes for web.example.com = %v, want none: the release has no app web", routes)
	}
}

// A domain change refuses a domain still being provisioned for an app the release lacks: it
// would never be routed, and only an active domain is left out.
func TestADomainChangeRefusesAProvisioningDomainOfAnAppTheReleaseLacks(t *testing.T) {
	// Arrange
	renderer := shopRenderer(storeDomains{"web": {{ID: "d-1", Domain: "web.example.com", AppName: "web", Status: "provisioning"}}})
	in := ports.DeliveryRenderInput{
		TenantID: "tn-1", OperationKind: ports.DeliveryOperationDomain, ReleaseID: "rel-1",
		Configurations: []ports.DeliveryConfigurationChange{domainChange(t, "op-1",
			ports.DomainEntry{App: "web", Host: "web.example.com", CertificateSource: ports.DomainCertificateCertManager})},
	}

	// Act
	_, err := renderer.Render(context.Background(), in)

	// Assert
	if !errors.Is(err, ports.ErrDeliveryDomainAppNotInRelease) || !errors.Is(err, ports.ErrDeliveryRenderRefused) {
		t.Fatalf("Render = %v, want ErrDeliveryDomainAppNotInRelease, a refusal", err)
	}
}

// A domain change whose entry of an app the release lacks cannot be checked against the store
// is not refused: the store did not answer, and the render is tried again.
func TestADomainChangeIsNotRefusedWhenTheStoreCannotSayADomainIsActive(t *testing.T) {
	// Arrange
	renderer := shopRenderer(storeDomains{})
	renderer.Scaler.Domains = unreadableDomains{}
	in := ports.DeliveryRenderInput{
		TenantID: "tn-1", OperationKind: ports.DeliveryOperationDomain, ReleaseID: "rel-1",
		Configurations: []ports.DeliveryConfigurationChange{domainChange(t, "op-1",
			ports.DomainEntry{App: "web", Host: "web.example.com", CertificateSource: ports.DomainCertificateCertManager})},
	}

	// Act
	_, err := renderer.Render(context.Background(), in)

	// Assert
	if err == nil || errors.Is(err, ports.ErrDeliveryRenderRefused) || errors.Is(err, ports.ErrDeliveryDomainAppNotInRelease) {
		t.Fatalf("Render = %v, want an error that is not a refusal", err)
	}
}

// A deploy leaves out a domain of its list that the store no longer lists as active or being
// provisioned: one that failed, or whose row was deleted, after the list was recorded. The
// list may still carry it when the change without it could not be asked for
// (formal/delivery/DomainRoutes.tla, DeployRendersOnlyListedDomains).
func TestADeployLeavesOutADomainTheStoreNoLongerLists(t *testing.T) {
	// Arrange
	renderer := shopRenderer(storeDomains{"api": {
		{ID: "d-1", Domain: "shop.example.com", AppName: "api", Status: "active"},
		{ID: "d-2", Domain: "new.example.com", AppName: "api", Status: "provisioning"},
	}})
	in := ports.DeliveryRenderInput{
		TenantID: "tn-1", OperationKind: ports.DeliveryOperationDeploy, ReleaseID: "rel-1",
		Configurations: []ports.DeliveryConfigurationChange{domainChange(t, "op-1",
			ports.DomainEntry{App: "api", Host: "shop.example.com", CertificateSource: ports.DomainCertificateCertManager},
			ports.DomainEntry{App: "api", Host: "new.example.com", CertificateSource: ports.DomainCertificateCertManager},
			ports.DomainEntry{App: "api", Host: "failed.example.com", CertificateSource: ports.DomainCertificateCertManager})},
	}

	// Act
	snapshot, err := renderer.Render(context.Background(), in)

	// Assert
	if err != nil {
		t.Fatalf("Render = %v, want a snapshot", err)
	}
	entries := snapshotEntries(t, snapshot)
	for host, want := range map[string]int{"shop.example.com": 1, "new.example.com": 1, "failed.example.com": 0} {
		if routes := objectsFor(entries, "IngressRoute", host); len(routes) != want {
			t.Errorf("IngressRoutes for %s = %v, want %d", host, routes, want)
		}
	}
}

// A deploy whose list cannot be checked against the store is not refused: the render is tried
// again.
func TestADeployIsNotRefusedWhenTheStoreCannotBeRead(t *testing.T) {
	// Arrange
	renderer := shopRenderer(storeDomains{})
	renderer.Scaler.Domains = unreadableDomains{}
	in := ports.DeliveryRenderInput{
		TenantID: "tn-1", OperationKind: ports.DeliveryOperationDeploy, ReleaseID: "rel-1",
		Configurations: []ports.DeliveryConfigurationChange{domainChange(t, "op-1",
			ports.DomainEntry{App: "api", Host: "shop.example.com", CertificateSource: ports.DomainCertificateCertManager})},
	}

	// Act
	_, err := renderer.Render(context.Background(), in)

	// Assert
	if err == nil || errors.Is(err, ports.ErrDeliveryRenderRefused) {
		t.Fatalf("Render = %v, want an error that is not a refusal", err)
	}
}
