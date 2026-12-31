// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/generated"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// PostgresDeliveryOutbox stores delivery revisions and the commands that carry them to the
// cells (migration 000092, #1094). Every write is a call to one of the migration's
// functions, which hold the rules of each transition; the serving roles can only read the
// tables. RegisterEnvironment and CommandsOf run on the pool they are given;
// RecordRevision and SettleOperation run in the caller's transaction. Claim, Defer and Fail
// run only on the cross-tenant worker pool that serves the cells' agents, bound to the cell
// the agent authenticated as, each as one statement the database commits: a claim taken,
// and a claim found expired and dropped, are durable before the agent hears of them, so no
// caller's rollback brings an old claim back (formal/delivery/AckAttempt.tla: Claim is
// atomic and Expire is never undone).
//
// Leases are measured on the database's clock, read after any lock is held. Time decides
// only when a claim may be taken again and when a deferred command is due; it never
// confirms a delivery.
type PostgresDeliveryOutbox struct {
	DB db.DBTX
	// Deadlines are the observation timeout and the progress budget; zero values take
	// the defaults (DefaultObservationTimeout, DefaultProgressBudget).
	Deadlines DeliveryDeadlineSettings
	// Announcer writes, in the transaction of a decision that activates a deploy, the
	// environment target, the deploy's events and its effects (#1664). Activate refuses to
	// decide without one: an activation it did not announce would leave the CLI waiting.
	Announcer DeliveryActivationAnnouncer
	// RendersStartingOperations is set only where a ports.DeliveryRenderer is wired into the
	// decision worker: without one, RequestOperation refuses what the worker would have to
	// render (ErrDeliveryRenderNotWired), so no operation starts that nothing can render.
	RendersStartingOperations bool
}

var (
	hexDigest = regexp.MustCompile(`^[0-9a-f]{64}$`)
	// canonicalUUID is the only spelling of an ID the outbox takes: two spellings of one ID
	// would name it twice.
	canonicalUUID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
)

// The operation kinds the outbox carries today: each delivers the whole revision to the
// environment's cell. Deletion and moves need retirement commands and a new epoch. A
// compensation must restore the content that was ACTIVE before the operation it cancels
// (the model's CommitCancel), which the outbox cannot know until activation is recorded.
// delivery_record_revision refuses the same kinds.
var supportedDeliveryOperations = map[ports.DeliveryOperationKind]bool{
	ports.DeliveryOperationDeploy: true, ports.DeliveryOperationRollback: true,
	ports.DeliveryOperationPromote: true, ports.DeliveryOperationScale: true,
	ports.DeliveryOperationDomain: true, ports.DeliveryOperationPause: true,
	ports.DeliveryOperationResume: true, ports.DeliveryOperationRemoveApp: true,
	ports.DeliveryOperationRunDefinition: true,
}

// The errors the migration's functions raise, by SQLSTATE. LD005 (a kind the outbox does
// not carry) and LD006 (a claim without a lease or batch, a negative delay) are refused by
// the outbox before any statement; the functions refuse them again for a direct call.
// LD007 is a worker's call in a transaction that already held another (migration 000098).
// LD020 is an environment that left Serving after a database restore (migration 000104).
// LD040 is a revision of an environment whose deletion is recorded, and LD043 the failure
// of one of its retirements, which end only by their confirmation (migration delivery_environment_deletion).
// LD044 is a removal of the last app rendered from what the environment no longer has, and
// LD003 also refuses a removal while another operation is in flight or pending (migration
// delivery_remove_app).
var deliveryFunctionErrors = map[string]error{
	"LD001": ports.ErrDeliveryEnvironmentNotFound,
	"LD002": ports.ErrDeliveryOperationConflict,
	"LD003": ports.ErrDeliveryOperationInFlight,
	"LD004": ports.ErrDeliveryOperationNotInFlight,
	"LD007": ports.ErrDeliveryWorkerCallNotAlone,
	"LD020": ports.ErrDeliveryEnvironmentRecovering,
	"LD030": ports.ErrDeliveryOperationNotInFlight,
	"LD031": ports.ErrDeliveryTerminalConflict,
	"LD032": ports.ErrDeliveryNotAcknowledged,
	"LD033": ports.ErrDeliveryOperationEndsByTerminal,
	"LD034": ports.ErrDeliveryCertificationRequestUnknown,
	"LD039": ports.ErrDeliveryConfigurationChanged,
	"LD040": ports.ErrDeliveryEnvironmentDeleting,
	"LD043": ports.ErrDeliveryOperationNotSupported,
	"LD044": ports.ErrDeliveryRemovalStale,
}

// deliveryError wraps err with what failed, and with the outbox's own error when a
// function raised one. An error the database returns every time for the same arguments
// also wraps ErrDeliveryInvalidRequest, so no caller takes it for a failure that passes:
// the outbox validates its arguments first, and this catches what that validation misses.
func deliveryError(what string, err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		if domain, ok := deliveryFunctionErrors[pgErr.Code]; ok {
			return fmt.Errorf("delivery outbox: %s: %s: %w", what, pgErr.Message, domain)
		}
		if refusesTheArgumentsForGood(pgErr.Code) && !repeatableDeliveryRefusal(err) {
			return fmt.Errorf("delivery outbox: %s: %w: %w", what, ports.ErrDeliveryInvalidRequest, err)
		}
	}
	return fmt.Errorf("delivery outbox: %s: %w", what, err)
}

// refusesTheArgumentsForGood is true for a SQLSTATE that the same arguments get on every
// attempt: a data exception (class 22, such as a NUL character in text), a check violation
// (23514) other than the pending check a worker transaction repeats on, or LD006, the
// functions' own refusal of a malformed argument. A serialization
// failure, a deadlock, a lost connection or a unique violation from a race is not one of
// them, and neither is a program limit (class 54): 54000 is also what the database answers
// while it refuses new transactions to avoid wraparound, which maintenance clears. The key
// above the B-tree maximum that class 54 would have caught is prevented by the UID bound.
func refusesTheArgumentsForGood(code string) bool {
	return strings.HasPrefix(code, "22") || code == "23514" || code == "LD006"
}

// RegisterEnvironment gives the environment its UUID, or returns the live environment
// with the same name. cellID places a new environment; a live one keeps its cell.
func (o *PostgresDeliveryOutbox) RegisterEnvironment(ctx context.Context, tenantID, projectID, environment, cellID string) (ports.DeliveryEnvironment, error) {
	if err := validateDeliveryIdentity(tenantID, projectID); err != nil {
		return ports.DeliveryEnvironment{}, fmt.Errorf("register environment %s/%s: %w", projectID, environment, err)
	}
	row, err := generated.New().RegisterDeliveryEnvironment(ctx, db.Generated(o.DB), generated.RegisterDeliveryEnvironmentParams{
		TenantID: tenantID, ProjectID: projectID, Environment: environment, CellID: cellID,
	})
	if err != nil {
		return ports.DeliveryEnvironment{}, deliveryError("register environment "+projectID+"/"+environment, err)
	}
	return deliveryEnvironmentFromRow(row), nil
}

// LiveEnvironment returns the live delivery environment of the name, and false when there is
// none: the environment is not registered for delivery and its deploys take the GitOps path.
// q is the pool or a transaction, scoped to the tenant, that the row is read in.
func (o *PostgresDeliveryOutbox) LiveEnvironment(ctx context.Context, q db.DBTX, tenantID, projectID, environment string) (ports.DeliveryEnvironment, bool, error) {
	if q == nil {
		return ports.DeliveryEnvironment{}, false, errors.New("delivery outbox: read a live environment: a connection is required")
	}
	if err := validateDeliveryIdentity(tenantID, projectID); err != nil {
		return ports.DeliveryEnvironment{}, false, fmt.Errorf("read live environment %s/%s: %w", projectID, environment, err)
	}
	row, err := generated.New().LiveDeliveryEnvironment(ctx, db.Generated(q), generated.LiveDeliveryEnvironmentParams{
		TenantID: tenantID, ProjectID: projectID, Environment: environment,
	})
	if errors.Is(err, pgx.ErrNoRows) || errors.Is(err, db.ErrNoRows) {
		return ports.DeliveryEnvironment{}, false, nil
	}
	if err != nil {
		return ports.DeliveryEnvironment{}, false, deliveryError("read live environment "+projectID+"/"+environment, err)
	}
	return deliveryEnvironmentFromRow(row), true, nil
}

// LiveEnvironmentsOfProject returns the live delivery environments of the project, in name
// order: every environment a deletion of the whole project has to retire, deployed or not.
// q is the pool or a transaction, scoped to the tenant, that the rows are read in.
func (o *PostgresDeliveryOutbox) LiveEnvironmentsOfProject(ctx context.Context, q db.DBTX, tenantID, projectID string) ([]ports.DeliveryEnvironment, error) {
	if q == nil {
		return nil, errors.New("delivery outbox: read the live environments of a project: a connection is required")
	}
	if err := validateDeliveryIdentity(tenantID, projectID); err != nil {
		return nil, fmt.Errorf("read the live environments of %s: %w", projectID, err)
	}
	rows, err := generated.New().LiveDeliveryEnvironmentsOfProject(ctx, db.Generated(q), generated.LiveDeliveryEnvironmentsOfProjectParams{
		TenantID: tenantID, ProjectID: projectID,
	})
	if err != nil {
		return nil, deliveryError("read the live environments of "+projectID, err)
	}
	out := make([]ports.DeliveryEnvironment, 0, len(rows))
	for _, r := range rows {
		out = append(out, deliveryEnvironmentFromRow(r))
	}
	return out, nil
}

// ReleaseHasDeliveryOperation reports whether a delivery operation names the release in the
// tenant: a release the deploy of an environment registered for delivery recorded.
func (o *PostgresDeliveryOutbox) ReleaseHasDeliveryOperation(ctx context.Context, tenantID, releaseID string) (bool, error) {
	if tenantID == "" || releaseID == "" {
		return false, fmt.Errorf("delivery outbox: release %q of tenant %q: %w", releaseID, tenantID, ports.ErrDeliveryInvalidRequest)
	}
	named, err := generated.New().ReleaseHasDeliveryOperation(ctx, db.Generated(o.DB), generated.ReleaseHasDeliveryOperationParams{
		TenantID: tenantID, ReleaseID: &releaseID,
	})
	if err != nil {
		return false, deliveryError("read the operation of release "+releaseID, err)
	}
	return named, nil
}

// LastActiveRelease is the release a rollback "to the previous release" of the environment
// brings back: the release of its succeeded operation of the highest revision that is
// SUPERSEDED (query LastActiveDeliveryRelease). False when no such release exists.
func (o *PostgresDeliveryOutbox) LastActiveRelease(ctx context.Context, q db.DBTX, tenantID, environmentUID string) (string, bool, error) {
	if q == nil {
		return "", false, errors.New("delivery outbox: read the last active release: a connection is required")
	}
	env, err := parseDeliveryUUID("environment", environmentUID)
	if err != nil {
		return "", false, err
	}
	if tenantID == "" {
		return "", false, fmt.Errorf("delivery outbox: the last active release of %s: no tenant: %w", environmentUID, ports.ErrDeliveryInvalidRequest)
	}
	id, err := generated.New().LastActiveDeliveryRelease(ctx, db.Generated(q), generated.LastActiveDeliveryReleaseParams{
		TenantID: tenantID, EnvironmentUid: env,
	})
	if errors.Is(err, pgx.ErrNoRows) || errors.Is(err, db.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, deliveryError("read the last active release of "+environmentUID, err)
	}
	return id, true, nil
}

// EnvironmentEmpty reports, on the tenant scoped pool, whether the environment of the name
// is Empty: its last app was removed, so it is alive and serves nothing (migration
// delivery_remove_app). With no project named, every live environment of the name counts and
// all of them must be Empty. An environment not registered for delivery is never Empty.
func (o *PostgresDeliveryOutbox) EnvironmentEmpty(ctx context.Context, tenantID, projectID, environment string) (bool, error) {
	if tenantID == "" || environment == "" {
		return false, fmt.Errorf("delivery outbox: whether %s/%s is empty: no tenant or environment: %w", projectID, environment, ports.ErrDeliveryInvalidRequest)
	}
	rows, err := generated.New().DeliveryEnvironmentsEmptiness(ctx, db.Generated(o.DB), generated.DeliveryEnvironmentsEmptinessParams{
		TenantID: tenantID, Environment: environment, ProjectID: projectID,
	})
	if err != nil {
		return false, deliveryError("read whether "+projectID+"/"+environment+" is empty", err)
	}
	for _, row := range rows {
		if !row.Empty {
			return false, nil
		}
	}
	return len(rows) > 0, nil
}

// RecordRevision records the next revision of the environment and the command that
// delivers it to the environment's cell, in tx: the revision, its snapshot and its command
// commit together, or none of them does. The environment's row is locked until tx ends.
//
// A request whose operation ID already recorded a revision gets that revision back, with
// no new command, when its kind and digest match, and ErrDeliveryOperationConflict when
// they do not. Otherwise a new operation starts only when no other is in flight
// (ErrDeliveryOperationInFlight; the model's Deploy needs Idle). The new operation becomes
// the one in flight, and its command supersedes the environment's older pending command
// for the same cell.
func (o *PostgresDeliveryOutbox) RecordRevision(ctx context.Context, tx *db.PgxTxAdapter, in ports.DeliveryRevisionRequest) (ports.DeliveryRevision, error) {
	if tx == nil {
		return ports.DeliveryRevision{}, errors.New("delivery outbox: record a revision: a transaction is required")
	}
	envUID, opID, err := validateRevisionRequest(in)
	if err != nil {
		return ports.DeliveryRevision{}, err
	}
	row, err := generated.New().RecordDeliveryRevision(ctx, tx.GeneratedDB(), generated.RecordDeliveryRevisionParams{
		TenantID: in.TenantID, EnvironmentUid: envUID, OperationID: opID,
		OperationKind: string(in.OperationKind), RequestDigest: in.RequestDigest, Snapshot: in.Snapshot,
	})
	if err != nil {
		return ports.DeliveryRevision{}, deliveryError(fmt.Sprintf("record operation %s of environment %s", in.OperationID, in.EnvironmentUID), err)
	}
	return ports.DeliveryRevision{
		EnvironmentUID: pgtypeUUIDToString(row.EnvironmentUid), Revision: row.Revision,
		PlacementEpoch: row.PlacementEpoch, CellID: row.CellID, OperationID: pgtypeUUIDToString(row.OperationID),
		OperationKind: ports.DeliveryOperationKind(row.OperationKind), RequestDigest: row.RequestDigest,
		SnapshotDigest: row.SnapshotDigest, Replayed: row.Replayed,
	}, nil
}

// SettleOperation ends the operation in flight once its terminal decision is recorded in
// tx, so the environment admits the next operation. Settling an operation that is not in
// flight returns ErrDeliveryOperationNotInFlight and changes nothing.
func (o *PostgresDeliveryOutbox) SettleOperation(ctx context.Context, tx *db.PgxTxAdapter, tenantID, environmentUID, operationID string) error {
	if tx == nil {
		return errors.New("delivery outbox: settle an operation: a transaction is required")
	}
	envUID, err := parseDeliveryUUID("environment", environmentUID)
	if err != nil {
		return err
	}
	opID, err := parseDeliveryUUID("operation", operationID)
	if err != nil {
		return err
	}
	if err := generated.New().SettleDeliveryOperation(ctx, tx.GeneratedDB(), generated.SettleDeliveryOperationParams{
		TenantID: tenantID, EnvironmentUid: envUID, OperationID: opID,
	}); err != nil {
		return deliveryError(fmt.Sprintf("settle operation %s of environment %s", operationID, environmentUID), err)
	}
	return nil
}

// CommandsOf returns every command of the environment, oldest key first.
func (o *PostgresDeliveryOutbox) CommandsOf(ctx context.Context, tenantID, environmentUID string) ([]ports.DeliveryCommand, error) {
	envUID, err := parseDeliveryUUID("environment", environmentUID)
	if err != nil {
		return nil, err
	}
	rows, err := generated.New().DeliveryCommandsOfEnvironment(ctx, db.Generated(o.DB), generated.DeliveryCommandsOfEnvironmentParams{
		TenantID: tenantID, EnvironmentUid: envUID,
	})
	if err != nil {
		return nil, fmt.Errorf("delivery outbox: list the commands of environment %s: %w", environmentUID, err)
	}
	out := make([]ports.DeliveryCommand, 0, len(rows))
	for _, r := range rows {
		out = append(out, deliveryCommandFromRow(r))
	}
	return out, nil
}

// Claim takes up to batch due commands of the cell that no current claim holds, each under
// a new claim that lasts lease. A command another transaction holds is skipped. The claims
// are committed before they are returned.
func (o *PostgresDeliveryOutbox) Claim(ctx context.Context, cellID string, lease time.Duration, batch int32) ([]ports.ClaimedDeliveryCommand, error) {
	if err := validateClaimRequest(cellID, lease, batch); err != nil {
		return nil, err
	}
	pool, err := o.ownPool("claim")
	if err != nil {
		return nil, err
	}
	rows, err := generated.New().ClaimDeliveryCommands(ctx, pool, generated.ClaimDeliveryCommandsParams{
		CellID: cellID, LeaseSeconds: lease.Seconds(), Batch: batch,
	})
	if err != nil {
		return nil, deliveryError("claim the commands of cell "+cellID, err)
	}
	out := make([]ports.ClaimedDeliveryCommand, 0, len(rows))
	for _, r := range rows {
		out = append(out, ports.ClaimedDeliveryCommand{
			DeliveryCommand: ports.DeliveryCommand{
				ID: pgtypeUUIDToString(r.ID), TenantID: r.TenantID,
				EnvironmentUID: pgtypeUUIDToString(r.EnvironmentUid), CellID: r.CellID,
				PlacementEpoch: r.PlacementEpoch, Revision: r.Revision,
				Kind: ports.DeliveryCommandKind(r.Kind), SnapshotDigest: r.SnapshotDigest,
				State: ports.DeliveryCommandPending, Attempts: int(r.Attempts),
			},
			OperationID: pgtypeUUIDToString(r.OperationID), OperationKind: ports.DeliveryOperationKind(r.OperationKind),
			ClaimID: pgtypeUUIDToString(r.ClaimID), ClaimExpiresAt: r.ClaimExpiresAt.Time,
			Snapshot: r.Snapshot, RestoreGeneration: r.RestoreGeneration,
		})
	}
	return out, nil
}

// Defer gives a claimed command back, to be taken again after retryAfter, and records why.
// Only the current, unexpired claim of a pending command may defer; any other gets
// ErrDeliveryClaimNotCurrent and changes nothing, except that a claim found expired loses
// its identity for good.
func (o *PostgresDeliveryOutbox) Defer(ctx context.Context, claim ports.DeliveryClaim, retryAfter time.Duration, reason string) error {
	id, claimID, err := parseClaim(claim)
	if err != nil {
		return err
	}
	if retryAfter < 0 {
		return fmt.Errorf("delivery outbox: defer command %s: negative retry delay %s: %w", claim.CommandID, retryAfter, ports.ErrDeliveryInvalidRequest)
	}
	if err := textTheDatabaseHolds("reason", reason); err != nil {
		return err
	}
	return o.underClaim(ctx, "defer", claim, func(g generated.DBTX) (bool, error) {
		return generated.New().DeferDeliveryCommand(ctx, g, generated.DeferDeliveryCommandParams{
			CellID: claim.CellID, ID: id, ClaimID: claimID, RetrySeconds: retryAfter.Seconds(), LastError: reason,
		})
	})
}

// Fail ends a claimed command with an error no retry can fix. Only the current, unexpired
// claim of a pending command may fail it; any other gets ErrDeliveryClaimNotCurrent and
// changes nothing, except that a claim found expired loses its identity for good.
func (o *PostgresDeliveryOutbox) Fail(ctx context.Context, claim ports.DeliveryClaim, reason string) error {
	id, claimID, err := parseClaim(claim)
	if err != nil {
		return err
	}
	if err := textTheDatabaseHolds("reason", reason); err != nil {
		return err
	}
	return o.underClaim(ctx, "fail", claim, func(g generated.DBTX) (bool, error) {
		return generated.New().FailDeliveryCommand(ctx, g, generated.FailDeliveryCommandParams{
			CellID: claim.CellID, ID: id, ClaimID: claimID, LastError: reason,
		})
	})
}

// underClaim runs act, one function call, as a statement of its own on the worker pool:
// the function locks the cell's command before it judges the claim, and the drop of a
// claim found expired commits with the statement, before ErrDeliveryClaimNotCurrent is
// returned.
func (o *PostgresDeliveryOutbox) underClaim(ctx context.Context, action string, claim ports.DeliveryClaim, act func(generated.DBTX) (bool, error)) error {
	pool, err := o.ownPool(action)
	if err != nil {
		return err
	}
	acted, err := act(pool)
	if err != nil {
		return deliveryError(fmt.Sprintf("%s command %s", action, claim.CommandID), err)
	}
	if !acted {
		return fmt.Errorf("delivery outbox: %s command %s of cell %s under claim %s: %w",
			action, claim.CommandID, claim.CellID, claim.ClaimID, ports.ErrDeliveryClaimNotCurrent)
	}
	return nil
}

// ownPool returns the pool the outbox acts on under a claim. A caller's transaction is
// refused: its rollback could undo a claim the agent already holds, or bring back a claim
// found expired.
func (o *PostgresDeliveryOutbox) ownPool(what string) (*pgxpool.Pool, error) {
	if d, ok := o.DB.(*db.PgxAdapter); ok && d.Pool != nil {
		return d.Pool, nil
	}
	return nil, fmt.Errorf("delivery outbox: %s runs only on the worker pool, in a statement the database commits, got DBTX %T", what, o.DB)
}

// SnapshotDigest is the hex SHA-256 of a snapshot, as the outbox records it.
func SnapshotDigest(snapshot []byte) string {
	sum := sha256.Sum256(snapshot)
	return hex.EncodeToString(sum[:])
}

// The shapes of the IDs the cell holds, as the CRDs' spec.identity validates them and as
// the cell writes them into label values (at most 63 characters): a tenant is named as
// tenant provisioning names it, and a project as a lower case DNS label. Change them
// together with operators/api/v1/delivery_types.go.
var (
	deliveryTenantID  = regexp.MustCompile(`^tn-[a-z0-9]([a-z0-9-]{0,58}[a-z0-9])?$`)
	deliveryProjectID = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
)

// validateDeliveryIdentity refuses a tenant or project ID the cell's API server would
// refuse, so no command is recorded that no cell can hold.
func validateDeliveryIdentity(tenantID, projectID string) error {
	switch {
	case !deliveryTenantID.MatchString(tenantID):
		return fmt.Errorf("delivery outbox: tenant ID %q is not one a cell can hold: %w", tenantID, ports.ErrDeliveryInvalidRequest)
	case !deliveryProjectID.MatchString(projectID):
		return fmt.Errorf("delivery outbox: project ID %q is not one a cell can hold: %w", projectID, ports.ErrDeliveryInvalidRequest)
	}
	return nil
}

func validateRevisionRequest(in ports.DeliveryRevisionRequest) (envUID, opID pgtype.UUID, err error) {
	if envUID, err = parseDeliveryUUID("environment", in.EnvironmentUID); err != nil {
		return
	}
	if opID, err = parseDeliveryUUID("operation", in.OperationID); err != nil {
		return
	}
	switch {
	case in.TenantID == "":
		err = errors.New("delivery outbox: record a revision: the tenant is empty")
	case !supportedDeliveryOperations[in.OperationKind]:
		err = fmt.Errorf("delivery outbox: record a revision of kind %q: %w", in.OperationKind, ports.ErrDeliveryOperationNotSupported)
	case !hexDigest.MatchString(in.RequestDigest):
		err = fmt.Errorf("delivery outbox: record a revision: request digest %q is not a hex SHA-256", in.RequestDigest)
	case len(in.Snapshot) == 0:
		err = errors.New("delivery outbox: record a revision: the snapshot is empty")
	}
	return
}

func validateClaimRequest(cellID string, lease time.Duration, batch int32) error {
	switch {
	case cellID == "":
		return errors.New("delivery outbox: claim needs a cell")
	case lease <= 0:
		return fmt.Errorf("delivery outbox: claim needs a positive lease, got %s", lease)
	case batch <= 0:
		return fmt.Errorf("delivery outbox: claim needs a positive batch, got %d", batch)
	}
	return nil
}

func parseClaim(c ports.DeliveryClaim) (pgtype.UUID, pgtype.UUID, error) {
	if c.CellID == "" {
		return pgtype.UUID{}, pgtype.UUID{}, fmt.Errorf("delivery outbox: the claim names no cell: %w", ports.ErrDeliveryInvalidRequest)
	}
	if err := textTheDatabaseHolds("cell", c.CellID); err != nil {
		return pgtype.UUID{}, pgtype.UUID{}, err
	}
	id, err := parseDeliveryUUID("command", c.CommandID)
	if err != nil {
		return id, pgtype.UUID{}, err
	}
	claimID, err := parseDeliveryUUID("claim", c.ClaimID)
	return id, claimID, err
}

// textTheDatabaseHolds refuses a string PostgreSQL text cannot hold: one with a NUL
// character or that is not UTF-8. The database would refuse it on every attempt, so it is
// a malformed request, not an outbox failure.
func textTheDatabaseHolds(what, s string) error {
	if strings.ContainsRune(s, 0) || !utf8.ValidString(s) {
		return fmt.Errorf("delivery outbox: the %s %q holds a NUL character or is not UTF-8: %w", what, s, ports.ErrDeliveryInvalidRequest)
	}
	return nil
}

func parseDeliveryUUID(what, s string) (pgtype.UUID, error) {
	var u pgtype.UUID
	if !canonicalUUID.MatchString(s) || s == "00000000-0000-0000-0000-000000000000" {
		return u, fmt.Errorf("delivery outbox: %s id %q is not a canonical, non-nil UUID: %w", what, s, ports.ErrDeliveryInvalidRequest)
	}
	if err := u.Scan(s); err != nil {
		return u, fmt.Errorf("delivery outbox: %s id %q is not a UUID: %w", what, s, errors.Join(ports.ErrDeliveryInvalidRequest, err))
	}
	return u, nil
}

func deliveryEnvironmentFromRow(r generated.DeliveryEnvironment) ports.DeliveryEnvironment {
	return ports.DeliveryEnvironment{
		UID: pgtypeUUIDToString(r.EnvironmentUid), TenantID: r.TenantID, ProjectID: r.ProjectID,
		Environment: r.Environment, CellID: r.CellID, PlacementEpoch: r.PlacementEpoch,
		LastRevision: r.LastRevision,
	}
}

func deliveryCommandFromRow(r generated.DeliveryCommand) ports.DeliveryCommand {
	return ports.DeliveryCommand{
		ID: pgtypeUUIDToString(r.ID), TenantID: r.TenantID, EnvironmentUID: pgtypeUUIDToString(r.EnvironmentUid),
		CellID: r.CellID, PlacementEpoch: r.PlacementEpoch, Revision: r.Revision,
		Kind: ports.DeliveryCommandKind(r.Kind), SnapshotDigest: r.SnapshotDigest,
		State: ports.DeliveryCommandState(r.State), Attempts: int(r.Attempts), LastError: r.LastError,
	}
}

// RouteSnapshots reads the snapshot of the latest revision of every live environment,
// across tenants, for the edge's host-to-cell index. It runs on the worker pool, whose
// policy shows it every environment.
func (o *PostgresDeliveryOutbox) RouteSnapshots(ctx context.Context) ([]ports.DeliveryRouteSnapshot, error) {
	rows, err := generated.New().ListDeliveryRouteSnapshots(ctx, db.Generated(o.DB))
	if err != nil {
		return nil, fmt.Errorf("delivery outbox: route snapshots: %w", err)
	}
	out := make([]ports.DeliveryRouteSnapshot, 0, len(rows))
	for _, r := range rows {
		out = append(out, ports.DeliveryRouteSnapshot{TenantID: r.TenantID, Snapshot: r.Snapshot})
	}
	return out, nil
}
