// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package domains

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/ports"
	"github.com/getloopscale/loop-runtime/pkg/naming"
)

// recordingSync stands for the Argo CD sync client. Unless notApplied or unhealthy is set,
// the sync it starts has applied by the time it is asked and the app is healthy.
type recordingSync struct {
	apps []string
	err  error
	// notApplied keeps every sync started but not applied, as when Argo CD's queue holds it.
	notApplied bool
	unhealthy  bool
	statusErr  error
	asked      []time.Time
	statusOf   [][]string
	// workloads are the Deployments and Rollouts the Application holds. Nil is the one
	// the renderer makes for domainInStatus: project my-app, app api.
	workloads []string
}

func (r *recordingSync) SyncAppliedSince(_ context.Context, _ string, since time.Time) (bool, error) {
	r.asked = append(r.asked, since)
	return !r.notApplied, nil
}

// GetAppStatus answers like the Argo CD client: with names, healthy only when every name
// is one of the Application's workloads and all are healthy. A name that matches no workload
// is never healthy.
func (r *recordingSync) GetAppStatus(_ context.Context, _ string, deployedApps []string) (bool, bool, error) {
	r.statusOf = append(r.statusOf, deployedApps)
	if r.statusErr != nil {
		return false, false, r.statusErr
	}
	workloads := r.workloads
	if workloads == nil {
		workloads = []string{"my-app-api"}
	}
	held := map[string]bool{}
	for _, w := range workloads {
		held[w] = true
	}
	for _, name := range deployedApps {
		if !held[name] {
			return true, false, nil
		}
	}
	return true, !r.unhealthy, nil
}

func activated(store *fakeDomainProvisionerStore, domain string) bool {
	for _, moved := range store.transitionedPairs {
		if moved.Domain == domain && moved.To == "active" {
			return true
		}
	}
	return false
}

func (r *recordingSync) TriggerSync(_ context.Context, appName string) error {
	r.apps = append(r.apps, appName)
	return r.err
}

// The Application of an environment has no automated sync: a push alone
// changes nothing on the cell.
func TestDomainProvisioner_SyncsTheEnvironmentAfterThePush(t *testing.T) {
	for _, status := range []string{"provisioning", "removing"} {
		t.Run(status, func(t *testing.T) {
			provisioner, gitops, _ := provisionerForDomain(domainInStatus(status))
			sync := &recordingSync{}
			provisioner.WithSync(sync)

			provisioner.ProcessOnce(context.Background())

			if !gitops.pushCalled {
				t.Fatal("expected a push")
			}
			argoApp, _ := naming.ArgoAppName("tn-1", "my-app", "production")
			if len(sync.apps) != 1 || sync.apps[0] != argoApp {
				t.Fatalf("synced %v; want the environment's Application once", sync.apps)
			}
		})
	}
}

func TestDomainProvisioner_ADomainIsNotActiveUntilItsSyncStarted(t *testing.T) {
	provisioner, _, store := provisionerForDomain(domainInStatus("provisioning"))
	provisioner.WithSync(&recordingSync{err: errors.New("argocd down")})

	provisioner.ProcessOnce(context.Background())

	for _, moved := range store.transitionedPairs {
		if moved.To == "active" {
			t.Fatal("the domain is active although its route never reached the cell")
		}
	}
}

func TestDomainProvisioner_ARemovedDomainKeepsItsRowUntilItsSyncStarted(t *testing.T) {
	provisioner, _, store := provisionerForDomain(domainInStatus("removing"))
	provisioner.WithSync(&recordingSync{err: errors.New("argocd down")})

	provisioner.ProcessOnce(context.Background())

	if len(store.deletedDomains) != 0 {
		t.Fatal("the row was deleted although the route is still on the cell")
	}
}

// Starting the sync is not the route on the cell: Argo CD may hold the operation in its queue
// for minutes. On preprod a domain went active at 22:40:17 and its host answered 404 for the
// next 3 minutes (#962). Active waits for the sync that carries the host to have applied and
// the app that serves the host to be healthy, read once a tick.
func TestDomainProvisioner_ADomainIsNotActiveUntilItsSyncApplied(t *testing.T) {
	provisioner, gitops, store := provisionerForDomain(domainInStatus("provisioning"))
	sync := &recordingSync{notApplied: true}
	provisioner.WithSync(sync)

	provisioner.ProcessOnce(context.Background()) // push and sync
	provisioner.ProcessOnce(context.Background()) // the sync has not applied
	if activated(store, "example.com") {
		t.Fatal("the domain is active although the sync that carries its host has not applied")
	}
	if len(sync.apps) != 1 || len(sync.asked) == 0 {
		t.Fatalf("synced %d times and asked %d times; want one sync, then reads", len(sync.apps), len(sync.asked))
	}
	gitops.pushCalled = false

	sync.notApplied = false
	provisioner.ProcessOnce(context.Background())
	if !activated(store, "example.com") {
		t.Fatal("the domain did not go active once its sync applied")
	}
	if gitops.pushCalled {
		t.Error("it pushed again while it only had to read the sync")
	}
	if got := sync.statusOf[len(sync.statusOf)-1]; len(got) != 1 || got[0] != "my-app-api" {
		t.Errorf("read the health of %v, want the app that serves the host", got)
	}
}

func TestDomainProvisioner_ASyncedHostOnAnUnhealthyAppIsNotActive(t *testing.T) {
	for name, sync := range map[string]*recordingSync{
		"unhealthy":             {unhealthy: true},
		"status cannot be read": {statusErr: errors.New("argocd down")},
	} {
		t.Run(name, func(t *testing.T) {
			provisioner, _, store := provisionerForDomain(domainInStatus("provisioning"))
			provisioner.WithSync(sync)
			for range 3 {
				provisioner.ProcessOnce(context.Background())
			}
			if activated(store, "example.com") {
				t.Fatal("the domain is active although the app that serves it is not known healthy")
			}
		})
	}
}

// A sync that does not land by its deadline is not waited for forever: the next tick pushes
// and syncs again.
func TestDomainProvisioner_ASyncThatNeverLandsIsStartedAgain(t *testing.T) {
	provisioner, _, store := provisionerForDomain(domainInStatus("provisioning"))
	sync := &recordingSync{notApplied: true}
	provisioner.WithSync(sync)
	provisioner.syncLandTimeout = time.Nanosecond

	for range 3 {
		provisioner.ProcessOnce(context.Background())
	}
	if len(sync.apps) < 2 {
		t.Errorf("synced %d times; a sync past its deadline must be started again", len(sync.apps))
	}
	if activated(store, "example.com") {
		t.Fatal("active although no sync landed")
	}
}

// Domains waiting for their sync cost one read each a tick, so one slow sync holds no other
// domain: with 200 waiting, a tick still reaches the last of them and activates the one whose
// sync landed.
func TestDomainProvisioner_ManyWaitingDomainsDoNotHoldTheLoop(t *testing.T) {
	provisioner, _, store := provisionerForDomain(domainInStatus("provisioning"))
	var domains []ports.CustomDomain
	for i := range 200 {
		d := domainInStatus("provisioning")
		d.ID, d.Domain = fmt.Sprintf("dom-%d", i), fmt.Sprintf("d%03d.example.com", i)
		domains = append(domains, d)
	}
	store.verifiedDomains = domains
	sync := &perDomainSync{}
	provisioner.WithSync(sync)

	provisioner.ProcessOnce(context.Background()) // pushes and syncs all 200
	sync.landLast = true
	began := time.Now()
	provisioner.ProcessOnce(context.Background())
	if took := time.Since(began); took > 5*time.Second {
		t.Errorf("a tick over 200 waiting domains took %s", took)
	}
	if !activated(store, "d199.example.com") {
		t.Error("the last domain, whose sync landed, was not reached in the tick")
	}
	if activated(store, "d000.example.com") {
		t.Error("a domain whose sync has not landed went active")
	}
}

// perDomainSync lands only the sync started last, once landLast is set.
type perDomainSync struct {
	starts   []time.Time
	landLast bool
}

func (s *perDomainSync) TriggerSync(context.Context, string) error {
	s.starts = append(s.starts, time.Now())
	time.Sleep(time.Microsecond)
	return nil
}

func (s *perDomainSync) SyncAppliedSince(_ context.Context, _ string, since time.Time) (bool, error) {
	// Only the last domain's request comes after the trigger before it.
	return s.landLast && since.After(s.starts[len(s.starts)-2]), nil
}

func (s *perDomainSync) GetAppStatus(context.Context, string, []string) (bool, bool, error) {
	return true, true, nil
}
