// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package release

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/lock"
	"github.com/getloopscale/loop-runtime/api/internal/manifests"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
	loopruntimeerrors "github.com/getloopscale/loop-runtime/pkg/errors"
)

// A change of configuration of an environment registered for delivery: a scale, a pause or a
// resume (§3.1 of the operator plan, B24; migration delivery_configuration_operations). It
// carries a configuration and no release, and the decision worker renders its revision when
// it starts, from the release the environment serves, the environment's pause and the changes
// the operation carries. This is the one path that asks the outbox for such a change, so the
// scale and the pause handlers cannot ask for it in two ways.
//
// The pause has no record of its own: it is the environment's last pause or resume operation
// (ports.DeliveryPauseState). The request reads it in the transaction that asks for the
// operation, under the environment's lock, so the rule below and the operation it admits are
// one decision.

// ConfigurationOutbox is what a change of configuration reads and writes in the delivery
// outbox (store.PostgresDeliveryOutbox).
type ConfigurationOutbox interface {
	LiveEnvironment(ctx context.Context, q db.DBTX, tenantID, projectID, environment string) (ports.DeliveryEnvironment, bool, error)
	PauseState(ctx context.Context, q db.DBTX, tenantID, environmentUID, operationID string) (ports.DeliveryPauseState, error)
	RequestOperation(ctx context.Context, tx *db.PgxTxAdapter, in ports.DeliveryOperationRequest) (ports.DeliveryRequestAnswer, error)
}

// OperatorConfigurationDeps holds the dependencies of OperatorConfiguration.
type OperatorConfigurationDeps struct {
	Outbox ConfigurationOutbox
	// Pool runs each request in a READ COMMITTED transaction of its own that holds the
	// environment's lock, as the deploy does.
	Pool *pgxpool.Pool
}

// OperatorConfiguration asks for the changes of configuration of environments registered for
// delivery.
type OperatorConfiguration struct {
	deps OperatorConfigurationDeps
}

// NewOperatorConfiguration returns the requests of changes of configuration.
func NewOperatorConfiguration(deps OperatorConfigurationDeps) *OperatorConfiguration {
	return &OperatorConfiguration{deps: deps}
}

// ConfigurationRequest is one change of configuration of an environment.
type ConfigurationRequest struct {
	TenantID, ProjectID, Environment string
	// Kind is DeliveryOperationScale, DeliveryOperationPause or DeliveryOperationResume.
	Kind ports.DeliveryOperationKind
	// Configuration is the canonical configuration of Kind (ports.CanonicalScaleConfiguration
	// or ports.CanonicalPauseConfiguration).
	Configuration json.RawMessage
	// IdempotencyKey names the operation: the same key, kind and environment ask for the same
	// operation, and a request sent again answers it. Empty asks for a new operation.
	IdempotencyKey string
	CorrelationID  string
	// InTransaction, when set, runs after the operation was asked for, in the same
	// transaction under the environment's lock, with the environment registered: the scale
	// saves the app's scaling configuration there, so the next deploy and rollback render the
	// same scale. It does not run on a replay: the change it saves may have been overtaken
	// since. An error takes the whole request back.
	InTransaction func(ctx context.Context, tx *db.PgxTxAdapter, env ports.DeliveryEnvironment) error
}

// ConfigurationAnswer is where a change of configuration stands once its operation was asked
// for.
type ConfigurationAnswer struct {
	OperationID    string
	EnvironmentUID string
	Outcome        ports.DeliveryRequestOutcome
	State          ports.DeliveryOperationState
	// Revision is the operation's revision, 0 while it waits for its turn or its render.
	Revision int64
}

// errOperatorConfigurationNotWired refuses a request when the composition root wired no pool
// or outbox.
var errOperatorConfigurationNotWired = &loopruntimeerrors.LoopRuntimeError{
	Code:    loopruntimeerrors.ErrInternalError.Code,
	Message: "operator configuration: no pool or delivery outbox wired; set OperatorConfigurationDeps at the composition root",
}

// configurationNamespace is the UUID namespace of the operation IDs a key names.
var configurationNamespace = uuid.MustParse("6f3a0c84-2d1b-5e7a-9c41-8b0d5f2e6a17")

// configurationOperationID names the operation of a request: UUIDv5 of the tenant, project,
// environment, kind and key, or a new UUID when the request has no key.
func configurationOperationID(req ConfigurationRequest) (string, error) {
	if req.IdempotencyKey == "" {
		return uuid.NewString(), nil
	}
	name, err := json.Marshal([]string{req.TenantID, req.ProjectID, req.Environment, string(req.Kind), req.IdempotencyKey})
	if err != nil {
		return "", fmt.Errorf("configuration operation ID: %w", err)
	}
	return uuid.NewSHA1(configurationNamespace, name).String(), nil
}

// configurationRequestDigest is the digest of what a change of configuration asks for: its
// kind and its canonical configuration.
func configurationRequestDigest(kind ports.DeliveryOperationKind, configuration json.RawMessage) (string, error) {
	canonical, err := json.Marshal(struct {
		Kind          ports.DeliveryOperationKind `json:"kind"`
		Configuration json.RawMessage             `json:"configuration"`
	}{kind, configuration})
	if err != nil {
		return "", fmt.Errorf("configuration request digest: %w", err)
	}
	sum := sha256.Sum256(canonical)
	return hex.EncodeToString(sum[:]), nil
}

// admitPauseChange is the rule of a pause and a resume: a pause of an environment whose last
// pause or resume asked for is a pause is refused, and so is a resume of one whose last is
// not. A request whose operation is already recorded is a replay and is admitted whatever the
// pause is now: it answers the operation it asked for. Every other kind passes.
func admitPauseChange(kind ports.DeliveryOperationKind, state ports.DeliveryPauseState) error {
	if state.OperationRecorded {
		return nil
	}
	switch {
	case kind == ports.DeliveryOperationPause && state.Requested:
		return loopruntimeerrors.ErrEnvironmentAlreadyPaused
	case kind == ports.DeliveryOperationResume && !state.Requested:
		return loopruntimeerrors.ErrEnvironmentNotPaused
	}
	return nil
}

// admitScaleChange is the rule of a scale on an operator cell: a floor of 0 is refused until
// the cell serves an app at zero (#2027), before anything is saved or asked for. Every other
// kind passes. The configuration is canonical (ports.CheckOperationConfiguration ran).
func admitScaleChange(kind ports.DeliveryOperationKind, configuration json.RawMessage) error {
	if kind != ports.DeliveryOperationScale {
		return nil
	}
	var c ports.ScaleConfiguration
	if err := json.Unmarshal(configuration, &c); err != nil {
		return fmt.Errorf("operator configuration: read the scale: %v: %w", err, ports.ErrDeliveryInvalidRequest)
	}
	if c.MinReplicas != nil && *c.MinReplicas == 0 {
		return manifests.ScaleToZeroUnavailableOnOperatorCell(c.App)
	}
	return nil
}

var configurationKinds = map[ports.DeliveryOperationKind]bool{
	ports.DeliveryOperationScale: true, ports.DeliveryOperationPause: true, ports.DeliveryOperationResume: true,
}

// Request asks for one change of configuration, in one transaction under the environment's
// lock: the environment's registration and pause are read, the pause rule is applied, the
// operation is asked for, and InTransaction runs; or nothing is written.
func (r *OperatorConfiguration) Request(ctx context.Context, req ConfigurationRequest) (ConfigurationAnswer, error) {
	if !configurationKinds[req.Kind] {
		return ConfigurationAnswer{}, fmt.Errorf("operator configuration: kind %q is not a scale, pause or resume: %w", req.Kind, ports.ErrDeliveryInvalidRequest)
	}
	if err := ports.CheckOperationConfiguration(req.Kind, req.Configuration); err != nil {
		return ConfigurationAnswer{}, fmt.Errorf("operator configuration: %s of %s/%s: %w", req.Kind, req.ProjectID, req.Environment, err)
	}
	if r.deps.Outbox == nil || r.deps.Pool == nil {
		return ConfigurationAnswer{}, errOperatorConfigurationNotWired
	}
	digest, err := configurationRequestDigest(req.Kind, req.Configuration)
	if err != nil {
		return ConfigurationAnswer{}, err
	}
	// One operation per request, kept across the transaction's repetitions.
	operationID, err := configurationOperationID(req)
	if err != nil {
		return ConfigurationAnswer{}, err
	}
	answer, err := store.InDeliveryWorkerTransaction(ctx, r.deps.Pool, func(ptx pgx.Tx) (ConfigurationAnswer, error) {
		if err := lock.HoldEnvironmentLock(ctx, ptx, req.TenantID, req.ProjectID, req.Environment); err != nil {
			return ConfigurationAnswer{}, err
		}
		tx := &db.PgxTxAdapter{Tx: ptx}
		env, registered, err := r.deps.Outbox.LiveEnvironment(ctx, tx, req.TenantID, req.ProjectID, req.Environment)
		if err != nil {
			return ConfigurationAnswer{}, err
		}
		if !registered {
			return ConfigurationAnswer{}, notRegistered(req.Kind)
		}
		state, err := r.deps.Outbox.PauseState(ctx, tx, req.TenantID, env.UID, operationID)
		if err != nil {
			return ConfigurationAnswer{}, err
		}
		if err := admitPauseChange(req.Kind, state); err != nil {
			return ConfigurationAnswer{}, err
		}
		if err := admitScaleChange(req.Kind, req.Configuration); err != nil {
			return ConfigurationAnswer{}, err
		}
		got, err := r.deps.Outbox.RequestOperation(ctx, tx, ports.DeliveryOperationRequest{
			DeliveryRevisionRequest: ports.DeliveryRevisionRequest{
				TenantID: req.TenantID, EnvironmentUID: env.UID, OperationID: operationID,
				OperationKind: req.Kind, RequestDigest: digest,
			},
			CorrelationID: req.CorrelationID, Configuration: req.Configuration,
		})
		if err != nil {
			return ConfigurationAnswer{}, err
		}
		if req.InTransaction != nil && got.Outcome != ports.DeliveryRequestReplayed {
			if err := req.InTransaction(ctx, tx, env); err != nil {
				return ConfigurationAnswer{}, err
			}
		}
		return ConfigurationAnswer{
			OperationID: operationID, EnvironmentUID: env.UID,
			Outcome: got.Outcome, State: got.State, Revision: got.Revision,
		}, nil
	})
	if err != nil {
		return ConfigurationAnswer{}, configurationRefusal(req, err)
	}
	return answer, nil
}

// ErrConfigurationNotRegistered is returned for a scale of an environment that is not
// registered for delivery: its caller delivers it through GitOps instead.
var ErrConfigurationNotRegistered = errors.New("the environment is not registered for delivery")

func notRegistered(kind ports.DeliveryOperationKind) error {
	if kind == ports.DeliveryOperationScale {
		return ErrConfigurationNotRegistered
	}
	return loopruntimeerrors.ErrPauseNotSupportedOnCell
}

// configurationRefusal gives the outbox's refusals of a change of configuration the answer a
// client reads, as deployRefusal does for a deploy. The cause stays in the chain for
// errors.Is.
func configurationRefusal(req ConfigurationRequest, err error) error {
	var coded *loopruntimeerrors.LoopRuntimeError
	switch {
	case errors.Is(err, ErrConfigurationNotRegistered):
		return err
	case errors.Is(err, ports.ErrDeliveryOperationConflict):
		return &loopruntimeerrors.LoopRuntimeError{
			Code: loopruntimeerrors.ErrDeliveryOperationConflict.Code,
			Message: fmt.Sprintf("the Idempotency-Key of this %s of %s/%s already asked for another change; send a new key",
				req.Kind, req.ProjectID, req.Environment),
			Cause: err,
		}
	case errors.Is(err, ports.ErrDeliveryEnvironmentRecovering):
		return &loopruntimeerrors.LoopRuntimeError{
			Code: loopruntimeerrors.ErrEnvironmentRecovering.Code,
			Message: fmt.Sprintf("%s/%s is recovering from a database restore; the %s was not asked for, send it again in a moment",
				req.ProjectID, req.Environment, req.Kind),
			Cause: err,
		}
	case errors.Is(err, ports.ErrDeliveryEnvironmentDeleting):
		return &loopruntimeerrors.LoopRuntimeError{
			Code: loopruntimeerrors.ErrProjectBeingDeleted.Code,
			Message: fmt.Sprintf("%s/%s is being deleted; the %s was not asked for",
				req.ProjectID, req.Environment, req.Kind),
			Cause: err,
		}
	case errors.As(err, &coded):
		return err
	}
	return fmt.Errorf("%s of %s/%s: %w", req.Kind, req.ProjectID, req.Environment, err)
}
