// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package release

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// domainChangeWorld records, in order, what a domain change did: the hosts it authorized and
// the operations it asked for.
type domainChangeWorld struct {
	steps      []string
	authorized [][]string
	requests   []ports.DeliveryOperationRequest
	// changeRelease is the release a change asked for now renders with; empty for none.
	changeRelease string
	releases      map[string]*db.Release
	apps          map[string][]db.BuildAppSpec
	domains       map[string][]ports.CustomDomain
	authorizeErr  error
	delivered     bool
	answer        ports.DeliveryRequestAnswer
	// unregistered is an environment with no delivery registration.
	unregistered bool
	// clock is the time now, and when a change asked for now is recorded.
	clock time.Time
	// newest is the environment's newest domain change, as the database returns it.
	newest *ports.DeliveryChangeRecord
}

func (w *domainChangeWorld) NewestChange(context.Context, db.DBTX, string, string, ports.DeliveryOperationKind) (ports.DeliveryChangeRecord, bool, error) {
	if w.newest == nil {
		return ports.DeliveryChangeRecord{}, false, nil
	}
	return *w.newest, true, nil
}

func (w *domainChangeWorld) LiveEnvironment(_ context.Context, _ db.DBTX, tenantID, projectID, environment string) (ports.DeliveryEnvironment, bool, error) {
	if w.unregistered {
		return ports.DeliveryEnvironment{}, false, nil
	}
	return ports.DeliveryEnvironment{UID: "0f8fad5b-d9cb-469f-a165-70867728950e", TenantID: tenantID, ProjectID: projectID, Environment: environment}, true, nil
}

func (w *domainChangeWorld) ChangeRelease(context.Context, db.DBTX, string, string) (string, error) {
	return w.changeRelease, nil
}

func (w *domainChangeWorld) RequestUnderLock(_ context.Context, _, _, _ string, in ports.DeliveryOperationRequest) (ports.DeliveryRequestAnswer, error) {
	w.steps = append(w.steps, "request")
	w.requests = append(w.requests, in)
	var seq int64 = 1
	if w.newest != nil {
		seq = w.newest.Seq + 1
	}
	// The database returns JSONB with spaces after the colons and commas.
	spaced := strings.NewReplacer(`":`, `": `, `,"`, `, "`).Replace(string(in.Configuration))
	w.newest = &ports.DeliveryChangeRecord{OperationID: in.OperationID, State: w.answer.State,
		Configuration: []byte(spaced), Seq: seq, RequestedAt: w.clock}
	return w.answer, nil
}

func (w *domainChangeWorld) AuthorizeDeliveryHosts(_ context.Context, _, _, _ string, hosts []string) (bool, error) {
	w.steps = append(w.steps, "authorize")
	w.authorized = append(w.authorized, hosts)
	return w.delivered, w.authorizeErr
}

func (w *domainChangeWorld) GetByID(_ context.Context, id string) (*db.Release, error) {
	return w.releases[id], nil
}

func (w *domainChangeWorld) GetBuildApps(_ context.Context, buildID string) ([]db.BuildAppSpec, error) {
	return w.apps[buildID], nil
}

func (w *domainChangeWorld) ListActiveByEnvironment(context.Context, string, string, string) ([]ports.CustomDomain, error) {
	var all []ports.CustomDomain
	for _, listed := range w.domains {
		all = append(all, listed...)
	}
	return all, nil
}

// shopWithDomains serves release rel-1 of build-1, with the apps web and api, and lists the
// domains given for each app.
func shopWithDomains(domains map[string][]ports.CustomDomain) (*domainChangeWorld, *OperatorDomainChange) {
	w := &domainChangeWorld{
		changeRelease: "rel-1",
		releases: map[string]*db.Release{
			"rel-1": {ID: "rel-1", BuildID: "build-1", TenantID: "tn-a", ProjectID: "shop", Environment: "production"},
		},
		apps:      map[string][]db.BuildAppSpec{"build-1": {{Name: "api"}, {Name: "web"}}},
		domains:   domains,
		delivered: true,
		clock:     time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC),
		answer:    ports.DeliveryRequestAnswer{Outcome: ports.DeliveryRequestStarted, State: ports.DeliveryOperationStarting},
	}
	return w, &OperatorDomainChange{deps: DomainChangeDeps{
		Outbox: w, Requests: w, Hosts: w, Releases: w, Builds: w, Domains: w,
		Now: func() time.Time { return w.clock },
	}}
}

func domainOf(id, app, host string, cloudflare bool) ports.CustomDomain {
	d := ports.CustomDomain{ID: id, TenantID: "tn-a", ProjectName: "shop", AppName: app, Environment: "production", Domain: host}
	if cloudflare {
		zone := "zone-1"
		d.CFZoneID = &zone
	}
	return d
}

func digestOf(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// A domain that is being provisioned asks for a domain change that carries the
// environment's whole list, in canonical order, after every host of the list was authorized
// in the cell's registration: the revision it renders is never refused by the cell's
// admission for a host it does not know.
func TestADomainChangeAuthorizesItsHostsBeforeItIsAskedFor(t *testing.T) {
	// Arrange
	adding := domainOf("d-2", "web", "shop.example.com", false)
	w, change := shopWithDomains(map[string][]ports.CustomDomain{
		"web": {adding},
		"api": {domainOf("d-1", "api", "api.example.com", true)},
	})

	// Act
	answer, err := change.Request(context.Background(), adding, ports.DomainChangeAdd)

	// Assert
	if err != nil {
		t.Fatalf("Request = %v, want the change asked for", err)
	}
	if !slices.Equal(w.steps, []string{"authorize", "request"}) {
		t.Fatalf("steps = %v, want the hosts authorized before the change is asked for", w.steps)
	}
	if got := w.authorized[0]; !slices.Equal(got, []string{"api.example.com", "shop.example.com"}) {
		t.Errorf("authorized hosts = %v, want every host of the list", got)
	}
	want := `{"domains":[{"app":"api","host":"api.example.com","certificate_source":"cloudflare_edge"},{"app":"web","host":"shop.example.com","certificate_source":"cert_manager"}]}`
	in := w.requests[0]
	if string(in.Configuration) != want {
		t.Errorf("configuration = %s, want %s", in.Configuration, want)
	}
	if in.OperationKind != ports.DeliveryOperationDomain || in.ReleaseID != "" || len(in.Snapshot) != 0 {
		t.Errorf("request = %+v, want a domain change with no release and no snapshot", in)
	}
	if in.RequestDigest != digestOf(in.Configuration) {
		t.Errorf("request digest = %s, want the SHA-256 of the configuration", in.RequestDigest)
	}
	if answer.OperationID != in.OperationID || !answer.Asked || answer.State != ports.DeliveryOperationStarting {
		t.Errorf("answer = %+v, want the operation asked for, starting", answer)
	}
}

// The registration refusing the hosts, or an environment whose entry carries no delivery
// record, leaves the change unasked: the hosts are authorized first or nothing happens.
func TestADomainChangeWhoseHostsAreNotAuthorizedIsNotAskedFor(t *testing.T) {
	cases := map[string]func(w *domainChangeWorld){
		"refused":         func(w *domainChangeWorld) { w.authorizeErr = errors.New("tenant CR conflict") },
		"not a delivered": func(w *domainChangeWorld) { w.delivered = false },
	}
	for name, setUp := range cases {
		t.Run(name, func(t *testing.T) {
			// Arrange
			adding := domainOf("d-2", "web", "shop.example.com", false)
			w, change := shopWithDomains(map[string][]ports.CustomDomain{"web": {adding}})
			setUp(w)

			// Act
			_, err := change.Request(context.Background(), adding, ports.DomainChangeAdd)

			// Assert
			if err == nil {
				t.Fatal("Request = nil, want the authorization's failure")
			}
			if len(w.requests) != 0 {
				t.Fatalf("requests = %+v, want none", w.requests)
			}
		})
	}
}

// A domain whose app the release the change renders with does not have is refused before
// anything is authorized or asked for.
func TestADomainOfAnAppTheReleaseDoesNotHaveIsRefusedBeforeItIsAskedFor(t *testing.T) {
	// Arrange
	adding := domainOf("d-2", "admin", "admin.example.com", false)
	w, change := shopWithDomains(map[string][]ports.CustomDomain{"admin": {adding}})

	// Act
	_, err := change.Request(context.Background(), adding, ports.DomainChangeAdd)

	// Assert
	if !errors.Is(err, ports.ErrDeliveryDomainAppNotInRelease) {
		t.Fatalf("Request = %v, want ErrDeliveryDomainAppNotInRelease", err)
	}
	if len(w.steps) != 0 {
		t.Fatalf("steps = %v, want nothing authorized or asked for", w.steps)
	}
}

// The app is checked against the release the change renders with, a pending deploy's when
// one waits, not the release the environment serves.
func TestADomainChangeChecksItsAppAgainstTheReleaseItRendersWith(t *testing.T) {
	// Arrange
	adding := domainOf("d-2", "admin", "admin.example.com", false)
	w, change := shopWithDomains(map[string][]ports.CustomDomain{"admin": {adding}})
	w.changeRelease = "rel-2"
	w.releases["rel-2"] = &db.Release{ID: "rel-2", BuildID: "build-2", TenantID: "tn-a", ProjectID: "shop", Environment: "production"}
	w.apps["build-2"] = []db.BuildAppSpec{{Name: "admin"}, {Name: "web"}}

	// Act
	_, err := change.Request(context.Background(), adding, ports.DomainChangeAdd)

	// Assert
	if err != nil {
		t.Fatalf("Request = %v, want the change asked for: the pending deploy's release has the app", err)
	}
	if len(w.requests) != 1 {
		t.Fatalf("requests = %d, want one", len(w.requests))
	}
}

// A domain that is removed leaves the list the change carries, and an environment left with
// no domain asks for the empty list, which removes every custom domain.
func TestARemovedDomainLeavesTheListItsChangeCarries(t *testing.T) {
	// Arrange
	removing := domainOf("d-2", "web", "shop.example.com", false)
	w, change := shopWithDomains(map[string][]ports.CustomDomain{"web": {removing}})

	// Act
	_, err := change.Request(context.Background(), removing, ports.DomainChangeRemove)

	// Assert
	if err != nil {
		t.Fatalf("Request = %v, want the change asked for", err)
	}
	if got := string(w.requests[0].Configuration); got != `{"domains":[]}` {
		t.Errorf("configuration = %s, want the empty list", got)
	}
}

// A list the environment's newest domain change already carries is not asked for again,
// whichever domain asks: the answer is where that change stands. Another list is another
// change.
func TestADomainChangeAlreadyAskedForIsNotAskedForAgain(t *testing.T) {
	// Arrange
	adding := domainOf("d-2", "web", "shop.example.com", false)
	other := domainOf("d-3", "api", "api.example.com", false)
	w, change := shopWithDomains(map[string][]ports.CustomDomain{"web": {adding}, "api": {other}})

	// Act
	first, err1 := change.Request(context.Background(), adding, ports.DomainChangeAdd)
	again, err2 := change.Request(context.Background(), adding, ports.DomainChangeAdd)
	byOther, err3 := change.Request(context.Background(), other, ports.DomainChangeAdd)
	w.newest.State = ports.DeliveryOperationState(ports.DeliveryTransitionSucceeded)
	done, err4 := change.Request(context.Background(), adding, ports.DomainChangeAdd)
	removed, err5 := change.Request(context.Background(), other, ports.DomainChangeRemove)

	// Assert
	if err := errors.Join(err1, err2, err3, err4, err5); err != nil {
		t.Fatalf("Request = %v", err)
	}
	if len(w.requests) != 2 {
		t.Fatalf("requests = %d, want two: the list, then the list without api.example.com", len(w.requests))
	}
	for name, a := range map[string]ports.DomainChangeAnswer{"again": again, "by the other domain": byOther} {
		if a.Asked || a.OperationID != first.OperationID {
			t.Errorf("%s: answer = %+v, want the first change, not asked again", name, a)
		}
	}
	if done.Asked || done.State != ports.DeliveryOperationState(ports.DeliveryTransitionSucceeded) {
		t.Errorf("after the change succeeded: answer = %+v, want it succeeded", done)
	}
	if !removed.Asked || removed.OperationID == first.OperationID {
		t.Errorf("another list: answer = %+v, want another change asked for", removed)
	}
}

// A change asked for again after the one it followed was superseded is asked for with
// another operation ID: the superseded change's ID never comes back.
func TestADomainChangeAfterASupersededOneIsAnotherOperation(t *testing.T) {
	// Arrange
	adding := domainOf("d-2", "web", "shop.example.com", false)
	w, change := shopWithDomains(map[string][]ports.CustomDomain{"web": {adding}})
	first, err := change.Request(context.Background(), adding, ports.DomainChangeAdd)
	if err != nil {
		t.Fatal(err)
	}
	w.newest.State = ports.DeliveryOperationState(ports.DeliveryTransitionSuperseded)

	// Act
	again, err := change.Request(context.Background(), adding, ports.DomainChangeAdd)

	// Assert
	if err != nil {
		t.Fatalf("Request = %v", err)
	}
	if !again.Asked || again.OperationID == first.OperationID {
		t.Fatalf("answer = %+v, want another change asked for", again)
	}
}

// With no release to render with, nothing is asked for: the change would have nothing to
// start on, and the next deploy carries the domain.
func TestADomainChangeWithNoReleaseIsNotAskedFor(t *testing.T) {
	// Arrange
	adding := domainOf("d-2", "web", "shop.example.com", false)
	w, change := shopWithDomains(map[string][]ports.CustomDomain{"web": {adding}})
	w.changeRelease = ""

	// Act
	_, err := change.Request(context.Background(), adding, ports.DomainChangeAdd)

	// Assert
	if !errors.Is(err, ports.ErrDeliveryNoReleaseToRender) {
		t.Fatalf("Request = %v, want ports.ErrDeliveryNoReleaseToRender", err)
	}
	if len(w.steps) != 0 {
		t.Fatalf("steps = %v, want none", w.steps)
	}
}

// An environment that is not registered for delivery asks for no change: its domains go
// through the GitOps repository.
func TestADomainOfAnEnvironmentNotRegisteredAsksForNothing(t *testing.T) {
	// Arrange
	adding := domainOf("d-2", "web", "shop.example.com", false)
	w, change := shopWithDomains(map[string][]ports.CustomDomain{"web": {adding}})
	w.unregistered = true

	// Act
	_, err := change.Request(context.Background(), adding, ports.DomainChangeAdd)

	// Assert
	if !errors.Is(err, ports.ErrDeliveryEnvironmentNotFound) {
		t.Fatalf("Request = %v, want ErrDeliveryEnvironmentNotFound", err)
	}
	if len(w.steps) != 0 {
		t.Fatalf("steps = %v, want none", w.steps)
	}
}

// A failed change answers for the attempt that asked for it: asked again in the same attempt
// it is the failure, and a domain verified again afterwards, whose status moved after the
// failure, asks for the change again.
func TestAFailedDomainChangeIsAskedForAgainOnlyByALaterAttempt(t *testing.T) {
	// Arrange
	adding := domainOf("d-2", "web", "shop.example.com", false)
	adding.UpdatedAt = time.Date(2026, 12, 27, 11, 0, 0, 0, time.UTC)
	w, change := shopWithDomains(map[string][]ports.CustomDomain{"web": {adding}})
	first, err := change.Request(context.Background(), adding, ports.DomainChangeAdd)
	if err != nil {
		t.Fatal(err)
	}
	w.newest.State = ports.DeliveryOperationState(ports.DeliveryTransitionFailed)
	w.clock = w.clock.Add(time.Hour)

	// Act
	same, err1 := change.Request(context.Background(), adding, ports.DomainChangeAdd)
	adding.UpdatedAt = w.clock.Add(-time.Minute)
	later, err2 := change.Request(context.Background(), adding, ports.DomainChangeAdd)

	// Assert
	if err := errors.Join(err1, err2); err != nil {
		t.Fatal(err)
	}
	if same.Asked || same.OperationID != first.OperationID || same.State != ports.DeliveryOperationState(ports.DeliveryTransitionFailed) {
		t.Errorf("in the same attempt = %+v, want the failure", same)
	}
	if !later.Asked || later.OperationID == first.OperationID {
		t.Errorf("verified again = %+v, want another change asked for", later)
	}
}

// A removal whose change failed keeps the failure for a while, then asks again: the host is
// still served, and the removal is not held for good by a failure a later attempt can lift.
func TestAFailedRemovalIsAskedForAgainAfterAWhile(t *testing.T) {
	// Arrange
	removing := domainOf("d-2", "web", "shop.example.com", false)
	removing.UpdatedAt = time.Date(2026, 12, 27, 11, 0, 0, 0, time.UTC)
	w, change := shopWithDomains(map[string][]ports.CustomDomain{"web": {removing}})
	first, err := change.Request(context.Background(), removing, ports.DomainChangeRemove)
	if err != nil {
		t.Fatal(err)
	}
	w.newest.State = ports.DeliveryOperationState(ports.DeliveryTransitionFailed)

	// Act
	w.clock = w.clock.Add(FailedRemovalRetry - time.Second)
	soon, err1 := change.Request(context.Background(), removing, ports.DomainChangeRemove)
	w.clock = w.clock.Add(2 * time.Second)
	after, err2 := change.Request(context.Background(), removing, ports.DomainChangeRemove)

	// Assert
	if err := errors.Join(err1, err2); err != nil {
		t.Fatal(err)
	}
	if soon.Asked || soon.OperationID != first.OperationID {
		t.Errorf("before the retry = %+v, want the failure", soon)
	}
	if !after.Asked || after.OperationID == first.OperationID {
		t.Errorf("after the retry = %+v, want another change asked for", after)
	}
}

// The provisioner claims a removing domain on every scan, which moves its UpdatedAt: a failed
// removal still waits FailedRemovalRetry before it is asked for again, instead of a new
// operation on every scan.
func TestAFailedRemovalClaimedOnEveryScanWaitsBeforeItIsAskedForAgain(t *testing.T) {
	// Arrange
	removing := domainOf("d-2", "web", "shop.example.com", false)
	w, change := shopWithDomains(map[string][]ports.CustomDomain{"web": {removing}})
	scan := func() (ports.DomainChangeAnswer, error) {
		removing.UpdatedAt = w.clock
		return change.Request(context.Background(), removing, ports.DomainChangeRemove)
	}
	first, err := scan()
	if err != nil {
		t.Fatal(err)
	}
	w.newest.State = ports.DeliveryOperationState(ports.DeliveryTransitionFailed)

	// Act
	w.clock = w.clock.Add(30 * time.Second)
	next, err := scan()

	// Assert
	if err != nil {
		t.Fatal(err)
	}
	if next.Asked || next.OperationID != first.OperationID || len(w.requests) != 1 {
		t.Errorf("the next scan = %+v after %d requests, want the failure and no other request", next, len(w.requests))
	}
}

// The list is every domain of the environment, whatever apps the release the change renders
// with has: a domain of an app a deploy in flight dropped keeps its place, so the change does
// not take its route away on the release that still serves it (formal/delivery/DomainRoutes.tla,
// ActiveKeepsItsRoute).
func TestADomainChangeCarriesTheDomainsOfAppsTheReleaseLacks(t *testing.T) {
	// Arrange
	kept := domainOf("d-1", "admin", "admin.example.com", false)
	adding := domainOf("d-2", "web", "shop.example.com", false)
	w, change := shopWithDomains(map[string][]ports.CustomDomain{"admin": {kept}, "web": {adding}})

	// Act
	_, err := change.Request(context.Background(), adding, ports.DomainChangeAdd)

	// Assert
	if err != nil {
		t.Fatalf("Request = %v, want the change asked for", err)
	}
	want := `{"domains":[{"app":"admin","host":"admin.example.com","certificate_source":"cert_manager"},{"app":"web","host":"shop.example.com","certificate_source":"cert_manager"}]}`
	if got := string(w.requests[0].Configuration); got != want {
		t.Errorf("configuration = %s, want %s", got, want)
	}
}
