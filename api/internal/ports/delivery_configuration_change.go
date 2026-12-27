// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package ports

import (
	"context"
	"encoding/json"
	"errors"
	"time"
)

// ErrDeliveryNoReleaseToRender is returned for a domain change of an environment that serves
// no release and waits for none: the change would have nothing to start on, and the next
// deploy renders the domain from the store.
var ErrDeliveryNoReleaseToRender = errors.New("the environment has no release a domain change could render with")

// DeliveryChangeRecord is a change of configuration as the outbox recorded it: the newest of
// its kind is the environment's desired value of that kind.
type DeliveryChangeRecord struct {
	OperationID string
	State       DeliveryOperationState
	// Configuration is the configuration as the database returns it, not byte for byte
	// what was asked for: compare it in its canonical form.
	Configuration json.RawMessage
	// Seq is the change's place in the environment's order of changes.
	Seq        int64
	ReasonCode string
	Reason     string
	// RequestedAt is when the change was asked for.
	RequestedAt time.Time
}

// DomainChangeStep is what a domain change does to its domain.
type DomainChangeStep string

const (
	// DomainChangeAdd puts the domain in the environment's list.
	DomainChangeAdd DomainChangeStep = "add"
	// DomainChangeRemove takes the domain out of the environment's list.
	DomainChangeRemove DomainChangeStep = "remove"
)

// DomainChangeAnswer is where the domain change that carries a list stands.
type DomainChangeAnswer struct {
	OperationID string
	// Asked is true when this call asked for the change; false when the environment's
	// newest domain change already carried the list.
	Asked bool
	State DeliveryOperationState
	// ReasonCode and Reason are a failed change's.
	ReasonCode, Reason string
}

// DeliveryDomainChanges asks for the domain changes of environments registered for
// delivery (release.OperatorDomainChange). An environment that is not registered is
// ErrDeliveryEnvironmentNotFound: its domains are delivered through GitOps.
type DeliveryDomainChanges interface {
	Request(ctx context.Context, d CustomDomain, step DomainChangeStep) (DomainChangeAnswer, error)
}
