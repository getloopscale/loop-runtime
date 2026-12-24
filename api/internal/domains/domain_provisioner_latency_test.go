// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package domains

import (
	"context"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// These tests run the provisioner's own loop (Start) inside a synctest bubble: its tickers
// and every time.Now read the bubble's fake clock, which only moves when every goroutine in
// the bubble is blocked. A test that waits 60 seconds runs in microseconds, and the time it
// measures is the time the loop would take.

// productionInterval is the full scan's interval in production (backgroundloops).
const productionInterval = 30 * time.Second

// argoApplies is how long the fake Argo CD takes to apply a sync once it is requested.
const argoApplies = 3 * time.Second

// clockedStore guards the fake store for the loop's goroutine and the test's, records when
// each row was deleted, and lets the test mark a domain removing or verified while the loop
// runs, as the API does.
type clockedStore struct {
	mu        sync.Mutex
	inner     *fakeDomainProvisionerStore
	deletedAt map[string]time.Time
	activeAt  map[string]time.Time
}

func newClockedStore(inner *fakeDomainProvisionerStore) *clockedStore {
	return &clockedStore{inner: inner, deletedAt: map[string]time.Time{}, activeAt: map[string]time.Time{}}
}

func (s *clockedStore) markRemoving(d ports.CustomDomain) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d.Status = "removing"
	s.inner.removingDomains = append(s.inner.removingDomains, d)
}

// markVerified queues d for the next claim, which moves it to provisioning.
func (s *clockedStore) markVerified(d ports.CustomDomain) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d.Status = "provisioning"
	s.inner.verifiedDomains = append(s.inner.verifiedDomains, d)
}

// leaveRemoving takes domain out of removing without deleting it, as a write by another
// path would.
func (s *clockedStore) leaveRemoving(domain string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	kept := s.inner.removingDomains[:0]
	for _, d := range s.inner.removingDomains {
		if d.Domain != domain {
			kept = append(kept, d)
		}
	}
	s.inner.removingDomains = kept
}

func (s *clockedStore) deletedTime(domain string) (time.Time, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	at, ok := s.deletedAt[domain]
	return at, ok
}

func (s *clockedStore) activeTime(domain string) (time.Time, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	at, ok := s.activeAt[domain]
	return at, ok
}

func (s *clockedStore) FindAndClaimVerified(ctx context.Context) ([]ports.CustomDomain, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	claimed := s.inner.verifiedDomains
	s.inner.verifiedDomains = nil
	return claimed, nil
}

func (s *clockedStore) FindRemoving(ctx context.Context) ([]ports.CustomDomain, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]ports.CustomDomain(nil), s.inner.removingDomains...), nil
}

func (s *clockedStore) FindStaleProvisioning(ctx context.Context, maxAge time.Duration) ([]ports.CustomDomain, error) {
	return nil, nil
}

func (s *clockedStore) ListActiveByApp(ctx context.Context, tenantID, project, app, env string) ([]ports.CustomDomain, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.inner.ListActiveByApp(ctx, tenantID, project, app, env)
}

func (s *clockedStore) TransitionStatus(ctx context.Context, domain, expectedStatus, newStatus string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if newStatus == "active" {
		if _, done := s.activeAt[domain]; !done {
			s.activeAt[domain] = time.Now()
		}
	}
	return s.inner.TransitionStatus(ctx, domain, expectedStatus, newStatus)
}

func (s *clockedStore) UpdateCFZoneStatus(ctx context.Context, domain, cfZoneStatus string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.inner.UpdateCFZoneStatus(ctx, domain, cfZoneStatus)
}

func (s *clockedStore) UpdateFailure(ctx context.Context, domain, status, reason string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.inner.UpdateFailure(ctx, domain, status, reason)
}

func (s *clockedStore) Delete(ctx context.Context, domain string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, done := s.deletedAt[domain]; !done {
		s.deletedAt[domain] = time.Now()
	}
	kept := s.inner.removingDomains[:0]
	for _, d := range s.inner.removingDomains {
		if d.Domain != domain {
			kept = append(kept, d)
		}
	}
	s.inner.removingDomains = kept
	return s.inner.Delete(ctx, domain)
}

func (s *clockedStore) FindPendingNS(ctx context.Context) ([]ports.CustomDomain, error) {
	return nil, nil
}

func (s *clockedStore) FindNSActive(ctx context.Context) ([]ports.CustomDomain, error) {
	return nil, nil
}

// clockedArgo applies a sync argoApplies after it is requested, as Argo CD does when its
// queue is empty, and counts what the provisioner asked of it.
type clockedArgo struct {
	mu        sync.Mutex
	requested []time.Time
	reads     int
	// unhealthy holds the app's workloads unhealthy, as a crash-looping app.
	unhealthy bool
}

func (a *clockedArgo) setHealthy(healthy bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.unhealthy = !healthy
}

func (a *clockedArgo) TriggerSync(context.Context, string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.requested = append(a.requested, time.Now())
	return nil
}

func (a *clockedArgo) SyncAppliedSince(_ context.Context, _ string, since time.Time) (bool, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.reads++
	for _, at := range a.requested {
		if !at.Before(since) && !time.Now().Before(at.Add(argoApplies)) {
			return true, nil
		}
	}
	return false, nil
}

func (a *clockedArgo) GetAppStatus(context.Context, string, []string) (bool, bool, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return true, !a.unhealthy, nil
}

func (a *clockedArgo) lastRequest() time.Time {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.requested[len(a.requested)-1]
}

func (a *clockedArgo) firstRequest() (time.Time, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.requested) == 0 {
		return time.Time{}, false
	}
	return a.requested[0], true
}

func (a *clockedArgo) counts() (requests, reads int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.requested), a.reads
}

// runningProvisioner starts the loop of a provisioner configured as production is, for an
// environment with an active release, and returns its store and Argo CD. Call it inside a
// synctest bubble.
func runningProvisioner(t *testing.T, waiting ...ports.CustomDomain) (*DomainProvisioner, *clockedStore, *clockedArgo) {
	t.Helper()
	provisioner, _, inner := provisionerForDomain(domainInStatus("active"))
	inner.verifiedDomains = nil
	store := newClockedStore(inner)
	provisioner.store = store
	provisioner.interval = productionInterval
	argo := &clockedArgo{}
	provisioner.WithSync(argo)
	for _, d := range waiting {
		store.markRemoving(d)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		provisioner.Start(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	return provisioner, store, argo
}

// advanceUntil lets the fake clock run until ok holds, or limit passes.
func advanceUntil(limit time.Duration, ok func() bool) {
	deadline := time.Now().Add(limit)
	for !ok() && time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
	}
}

// Once the provisioner has pushed a removal and requested its sync, the row goes as soon as
// Argo CD applies the sync, not on the next 30 second scan: on staging the tick after the
// push came 29.5 seconds later, while Argo CD had applied the sync in seconds (#1352).
func TestDomainProvisioner_ARemovalEndsSecondsAfterItsSyncApplies(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, store, argo := runningProvisioner(t, domainInStatus("removing"))

		advanceUntil(3*productionInterval, func() bool {
			_, deleted := store.deletedTime("example.com")
			return deleted
		})

		requested, ok := argo.firstRequest()
		if !ok {
			t.Fatal("the provisioner never requested the sync of the removal")
		}
		deleted, ok := store.deletedTime("example.com")
		if !ok {
			t.Fatalf("the row was not deleted within %s of the start", 3*productionInterval)
		}
		took := deleted.Sub(requested)
		t.Logf("sync requested to row deleted: %s (Argo CD applied after %s)", took, argoApplies)
		// Argo CD's time plus one short step at most; the full scan's interval is not in it.
		if limit := argoApplies + 2*time.Second; took > limit || took < argoApplies {
			t.Errorf("the row was deleted %s after the sync was requested, want between %s and %s", took, argoApplies, limit)
		}
	})
}

// The worst case of #1352: the DELETE lands a second after a scan. Without a wake the row
// waits 29 seconds for the next scan to push and 30 more for the scan after it, 59 seconds,
// and the staging screen gives up at 60. The API's mark wakes the provisioner (Wake, which
// the listener of the domain work channel calls), so the removal costs Argo CD's time.
func TestDomainProvisioner_ADomainMarkedRemovingIsGoneWithinSeconds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		provisioner, store, _ := runningProvisioner(t)
		time.Sleep(productionInterval + time.Second) // one second after the first scan

		marked := time.Now()
		store.markRemoving(domainInStatus("removing"))
		provisioner.Wake()

		advanceUntil(3*productionInterval, func() bool {
			_, deleted := store.deletedTime("example.com")
			return deleted
		})
		deleted, ok := store.deletedTime("example.com")
		if !ok {
			t.Fatalf("the row was not deleted within %s of the DELETE", 3*productionInterval)
		}
		took := deleted.Sub(marked)
		t.Logf("DELETE to row deleted: %s (Argo CD applied after %s)", took, argoApplies)
		if limit := argoApplies + 2*time.Second; took > limit || took < argoApplies {
			t.Errorf("the row was deleted %s after the DELETE, want between %s and %s", took, argoApplies, limit)
		}
	})
}

// Adding a domain waits on the same two steps (#962): a verified domain goes active once
// Argo CD has applied its host, not one or two scans later.
func TestDomainProvisioner_ADomainMarkedVerifiedIsActiveWithinSeconds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		provisioner, store, _ := runningProvisioner(t)
		time.Sleep(productionInterval + time.Second)

		marked := time.Now()
		store.markVerified(domainInStatus("verified"))
		provisioner.Wake()

		advanceUntil(3*productionInterval, func() bool {
			_, active := store.activeTime("example.com")
			return active
		})
		active, ok := store.activeTime("example.com")
		if !ok {
			t.Fatalf("the domain was not active within %s of its verification", 3*productionInterval)
		}
		took := active.Sub(marked)
		t.Logf("verified to active: %s (Argo CD applied after %s)", took, argoApplies)
		if limit := argoApplies + 2*time.Second; took > limit || took < argoApplies {
			t.Errorf("the domain went active %s after its verification, want between %s and %s", took, argoApplies, limit)
		}
	})
}

// The short step reads only the syncs the provisioner is waiting for: with none, a minute
// passes without a call to Argo CD, and a wait costs reads, never a second push or sync.
func TestDomainProvisioner_TheShortStepOnlyReadsTheSyncsItWaitsFor(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, _, argo := runningProvisioner(t)
		time.Sleep(2 * productionInterval)
		if requests, reads := argo.counts(); requests != 0 || reads != 0 {
			t.Fatalf("with nothing to wait for, Argo CD got %d sync requests and %d reads", requests, reads)
		}
	})
	synctest.Test(t, func(t *testing.T) {
		_, store, argo := runningProvisioner(t, domainInStatus("removing"))
		advanceUntil(3*productionInterval, func() bool {
			_, deleted := store.deletedTime("example.com")
			return deleted
		})
		if requests, _ := argo.counts(); requests != 1 {
			t.Errorf("Argo CD got %d sync requests for one removal, want 1", requests)
		}
	})
}

// Marks coalesce: a burst of them does not queue a scan for each.
func TestDomainProvisioner_WakeNeverBlocks(t *testing.T) {
	provisioner, _, _ := provisionerForDomain(domainInStatus("active"))
	for range 100 {
		provisioner.Wake()
	}
}

// The short step finishes a removal only for a row that is still the one being removed: a
// row another path moved out of removing while its sync ran keeps its row.
func TestDomainProvisioner_TheShortStepKeepsARowThatLeftRemoving(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		provisioner, store, argo := runningProvisioner(t)
		time.Sleep(productionInterval + time.Second)
		store.markRemoving(domainInStatus("removing"))
		provisioner.Wake()
		synctest.Wait()
		if requests, _ := argo.counts(); requests != 1 {
			t.Fatalf("the removal requested %d syncs, want 1", requests)
		}

		store.leaveRemoving("example.com") // before Argo CD applies the sync
		time.Sleep(2 * argoApplies)

		if _, deleted := store.deletedTime("example.com"); deleted {
			t.Fatal("the short step deleted a row that was no longer being removed")
		}
	})
}

// A wait belongs to one registration of a name. A domain added, removed while its app was
// unhealthy, and added again under a new ID goes active on its own push and sync, not on
// the first registration's wait.
func TestDomainProvisioner_AWaitOfARemovedRegistrationDoesNotActivateTheNextOne(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		provisioner, store, argo := runningProvisioner(t)
		argo.setHealthy(false)
		time.Sleep(productionInterval + time.Second)

		first := domainInStatus("verified")
		first.ID = "dom-first"
		store.markVerified(first)
		provisioner.Wake()
		time.Sleep(time.Second)
		store.markRemoving(first)
		provisioner.Wake()
		advanceUntil(productionInterval, func() bool {
			_, deleted := store.deletedTime("example.com")
			return deleted
		})
		if _, deleted := store.deletedTime("example.com"); !deleted {
			t.Fatal("the first registration was not removed")
		}

		second := domainInStatus("verified")
		second.ID = "dom-second"
		store.markVerified(second)
		provisioner.Wake()
		synctest.Wait()
		argo.setHealthy(true)
		advanceUntil(productionInterval, func() bool {
			_, active := store.activeTime("example.com")
			return active
		})

		active, ok := store.activeTime("example.com")
		if !ok {
			t.Fatal("the second registration never went active")
		}
		if requests, _ := argo.counts(); requests != 3 {
			t.Fatalf("Argo CD got %d sync requests, want 3: the first add, its removal, the second add", requests)
		}
		if own := argo.lastRequest(); active.Before(own.Add(argoApplies)) {
			t.Errorf("the second registration went active at %s, before its own sync (requested %s) applied", active, own)
		}
	})
}
