// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package domains

import (
	"context"
	"errors"
	"testing"
	"time"
)

// recordingSync stands for the Argo CD sync client. Unless notApplied is set, the sync it
// starts has applied by the time it is asked.
type recordingSync struct {
	apps []string
	err  error
	// notApplied keeps every sync started but not applied, as when Argo CD's queue holds it.
	notApplied bool
	asked      []time.Time
}

func (r *recordingSync) SyncAppliedSince(_ context.Context, _ string, since time.Time) (bool, error) {
	r.asked = append(r.asked, since)
	return !r.notApplied, nil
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
			if len(sync.apps) != 1 || sync.apps[0] != "tn-1-my-app-production" {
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
// next 3 minutes (#962). Active waits for the sync that carries the host to have applied.
func TestDomainProvisioner_ADomainIsNotActiveUntilItsSyncApplied(t *testing.T) {
	provisioner, _, store := provisionerForDomain(domainInStatus("provisioning"))
	sync := &recordingSync{notApplied: true}
	provisioner.WithSync(sync)
	provisioner.syncApplyTimeout, provisioner.syncApplyPoll = 30*time.Millisecond, 5*time.Millisecond

	provisioner.ProcessOnce(context.Background())

	for _, moved := range store.transitionedPairs {
		if moved.To == "active" {
			t.Fatal("the domain is active although the sync that carries its host has not applied")
		}
	}
	if len(sync.asked) == 0 {
		t.Fatal("the provisioner never asked whether the sync applied")
	}

	sync.notApplied = false
	provisioner.ProcessOnce(context.Background())
	active := false
	for _, moved := range store.transitionedPairs {
		active = active || moved.To == "active"
	}
	if !active {
		t.Fatal("the domain did not go active once its sync applied")
	}
}
