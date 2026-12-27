// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package domains

import (
	"context"
	"errors"
	"testing"

	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// deliveryChanges stands for the domain changes of an environment registered for delivery:
// it answers each request with the state given, and records what was asked.
type deliveryChanges struct {
	asked  []ports.DomainChangeStep
	answer ports.DomainChangeAnswer
	err    error
}

func (c *deliveryChanges) Request(_ context.Context, _ ports.CustomDomain, step ports.DomainChangeStep) (ports.DomainChangeAnswer, error) {
	c.asked = append(c.asked, step)
	return c.answer, c.err
}

func stateOf(s string) ports.DomainChangeAnswer {
	return ports.DomainChangeAnswer{OperationID: "op-1", State: ports.DeliveryOperationState(s)}
}

func becameActive(store *fakeDomainProvisionerStore) bool {
	for _, moved := range store.transitionedPairs {
		if moved.To == "active" {
			return true
		}
	}
	return false
}

// A domain of an environment registered for delivery is delivered by a domain change, never
// pushed to the GitOps repository, and is active only once the change succeeded: until then
// it stays in provisioning and a later pass asks where the change stands.
func TestADeliveredDomainIsActiveOnlyOnceItsChangeSucceeded(t *testing.T) {
	for _, state := range []string{"pending", "starting", "in_flight"} {
		t.Run(state, func(t *testing.T) {
			// Arrange
			provisioner, gitops, store := provisionerForDomain(domainInStatus("provisioning"))
			changes := &deliveryChanges{answer: stateOf(state)}
			provisioner.WithDeliveryDomainChanges(changes)

			// Act
			provisioner.ProcessOnce(context.Background())

			// Assert
			if gitops.pushCalled {
				t.Fatal("pushed to the GitOps repository a domain its environment's delivery carries")
			}
			if len(changes.asked) != 1 || changes.asked[0] != ports.DomainChangeAdd {
				t.Fatalf("asked = %v, want the domain added", changes.asked)
			}
			if becameActive(store) || len(store.updatedFailures) != 0 {
				t.Fatalf("the domain moved (%v, %v) while its change is %s", store.transitionedPairs, store.updatedFailures, state)
			}
		})
	}
	t.Run("succeeded", func(t *testing.T) {
		provisioner, _, store := provisionerForDomain(domainInStatus("provisioning"))
		provisioner.WithDeliveryDomainChanges(&deliveryChanges{answer: stateOf("succeeded")})

		provisioner.ProcessOnce(context.Background())

		if !becameActive(store) {
			t.Fatalf("transitions = %v, want the domain active", store.transitionedPairs)
		}
	})
}

// A domain change that failed fails its domain with the change's reason.
func TestADeliveredDomainWhoseChangeFailedFails(t *testing.T) {
	// Arrange
	provisioner, _, store := provisionerForDomain(domainInStatus("provisioning"))
	answer := stateOf("failed")
	answer.ReasonCode, answer.Reason = "MANIFEST_RENDER_FAILED", "the render refused the change"
	provisioner.WithDeliveryDomainChanges(&deliveryChanges{answer: answer})

	// Act
	provisioner.ProcessOnce(context.Background())

	// Assert
	if becameActive(store) {
		t.Fatal("the domain is active although its change failed")
	}
	if reason := store.updatedFailures["example.com"]; reason == "" {
		t.Fatalf("failures = %v, want the domain failed", store.updatedFailures)
	}
}

// A domain of an app the release does not have fails as the GitOps path fails it.
func TestADeliveredDomainOfAnAppNotInTheReleaseFails(t *testing.T) {
	// Arrange
	provisioner, _, store := provisionerForDomain(domainInStatus("provisioning"))
	provisioner.WithDeliveryDomainChanges(&deliveryChanges{err: ports.ErrDeliveryDomainAppNotInRelease})

	// Act
	provisioner.ProcessOnce(context.Background())

	// Assert
	if got, want := store.updatedFailures["example.com"], appNotDeployedReason("api", "production"); got != want {
		t.Fatalf("failure = %q, want %q", got, want)
	}
}

// A request that could not be made leaves the domain as it is: the next pass asks again.
func TestADeliveredDomainWhoseChangeCouldNotBeAskedForWaits(t *testing.T) {
	for name, err := range map[string]error{
		"no release":   ports.ErrDeliveryNoReleaseToRender,
		"a read error": errors.New("connection refused"),
	} {
		t.Run(name, func(t *testing.T) {
			provisioner, gitops, store := provisionerForDomain(domainInStatus("provisioning"))
			provisioner.WithDeliveryDomainChanges(&deliveryChanges{err: err})

			provisioner.ProcessOnce(context.Background())

			if gitops.pushCalled || becameActive(store) || len(store.updatedFailures) != 0 {
				t.Fatalf("pushed %v, transitions %v, failures %v: want the domain left as it is",
					gitops.pushCalled, store.transitionedPairs, store.updatedFailures)
			}
		})
	}
}

// An environment that is not registered for delivery keeps the GitOps path.
func TestADomainOfAnEnvironmentNotRegisteredIsPushed(t *testing.T) {
	// Arrange
	provisioner, gitops, _ := provisionerForDomain(domainInStatus("provisioning"))
	provisioner.WithDeliveryDomainChanges(&deliveryChanges{err: ports.ErrDeliveryEnvironmentNotFound})

	// Act
	provisioner.ProcessOnce(context.Background())

	// Assert
	if !gitops.pushCalled {
		t.Fatal("expected the GitOps push for an environment not registered for delivery")
	}
}

// A delivered domain that is removed asks for the change without it, and its row is deleted
// only once that change succeeded.
func TestADeliveredDomainIsDeletedOnlyOnceTheChangeWithoutItSucceeded(t *testing.T) {
	for state, deleted := range map[string]bool{"starting": false, "in_flight": false, "failed": false, "succeeded": true} {
		t.Run(state, func(t *testing.T) {
			// Arrange
			provisioner, gitops, store := provisionerForDomain(domainInStatus("removing"))
			changes := &deliveryChanges{answer: stateOf(state)}
			provisioner.WithDeliveryDomainChanges(changes)

			// Act
			provisioner.ProcessOnce(context.Background())

			// Assert
			if gitops.pushCalled {
				t.Fatal("pushed to the GitOps repository a removal its environment's delivery carries")
			}
			if len(changes.asked) != 1 || changes.asked[0] != ports.DomainChangeRemove {
				t.Fatalf("asked = %v, want the domain removed", changes.asked)
			}
			if got := len(store.deletedDomains) == 1; got != deleted {
				t.Fatalf("deleted = %v with the change %s, want %v", store.deletedDomains, state, deleted)
			}
		})
	}
}
