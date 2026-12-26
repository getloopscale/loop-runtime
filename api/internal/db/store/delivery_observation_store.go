// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/dbtx"
	"github.com/getloopscale/loop-runtime/api/internal/db/generated"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// The cells' observation and the progress deadline (migration 000105, #1094;
// formal/delivery/CellDeadlines.tla).

const (
	// DefaultObservationTimeout is three passes of the reporter's default interval (10s,
	// #1215): a cell whose latest report is older is unknown.
	DefaultObservationTimeout = 30 * time.Second
	// DefaultDeliveryBudget is the observed time a cell has, from the first report after an
	// operation's command, to acknowledge it. A design value: the agent claims every poll
	// (the gateway's default claim lease is 60s, config.go), so ten minutes of observed time is
	// ten leases of a cell seen up without a write; to be measured with the progress
	// budget (plan section 4.5).
	DefaultDeliveryBudget = 10 * time.Minute
	// DefaultProgressBudget is the observed time an operation's components have, from the
	// acknowledgement, to reach their decision. A design value until the probes derive it
	// (plan section 4.5).
	DefaultProgressBudget = 15 * time.Minute
	// maxComponents bounds the components of one status, as the release's status does.
	maxComponents = 64
)

// The fields of a component as the release's status holds them (operators/api/v1,
// ComponentStatus): the outbox takes from a cell nothing the CRD would refuse.
var (
	componentName   = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)
	componentReason = regexp.MustCompile(`^[A-Za-z]([A-Za-z0-9_,:]{0,126}[A-Za-z0-9_])?$`)
	componentStates = map[string]bool{"Ready": true, "Progressing": true, "Stalled": true, "Unknown": true, "Paused": true}
)

// DeliveryDeadlineSettings are the bounds of the deadlines the outbox counts.
type DeliveryDeadlineSettings struct {
	// ObservationTimeout is the timeout of each observation session the outbox opens; the
	// database keeps it with the session, and every later call and reader judges the
	// session by it.
	ObservationTimeout time.Duration
	Progress           time.Duration
	// Delivery is the delivery deadline's budget (DefaultDeliveryBudget when zero; at most a
	// day).
	Delivery time.Duration
	// CertificationValidity is how long a certification request the outbox issues stays
	// valid (ports.DefaultCertificationValidity when zero; at most 300 seconds).
	CertificationValidity time.Duration
}

func (s DeliveryDeadlineSettings) observationTimeout() time.Duration {
	if s.ObservationTimeout > 0 {
		return s.ObservationTimeout
	}
	return DefaultObservationTimeout
}

func (s DeliveryDeadlineSettings) progress() time.Duration {
	if s.Progress > 0 {
		return s.Progress
	}
	return DefaultProgressBudget
}

// ObserveCell opens one report of the cell's observation session (delivery_observe_cell),
// on the worker pool.
func (o *PostgresDeliveryOutbox) ObserveCell(ctx context.Context, r ports.CellReport) (ports.CellReportOutcome, error) {
	session, err := parseDeliveryUUID("observation session", r.SessionID)
	if err != nil {
		return "", err
	}
	if r.CellID == "" || r.ReportSeq < 1 {
		return "", fmt.Errorf("delivery outbox: observe a cell: cell %q, report %d: the cell is empty or the report below 1: %w",
			r.CellID, r.ReportSeq, ports.ErrDeliveryInvalidRequest)
	}
	if err := textTheDatabaseHolds("cell", r.CellID); err != nil {
		return "", err
	}
	pool, err := o.ownPool("observe a cell")
	if err != nil {
		return "", err
	}
	outcome, err := generated.New().ObserveDeliveryCell(ctx, pool, generated.ObserveDeliveryCellParams{
		CellID: r.CellID, SessionID: session, ReportSeq: r.ReportSeq,
		ObservationTimeoutSeconds: o.Deadlines.observationTimeout().Seconds(),
	})
	what := fmt.Sprintf("report %d of session %s of cell %s", r.ReportSeq, r.SessionID, r.CellID)
	if err != nil {
		return "", deliveryError(what, err)
	}
	switch got := ports.CellReportOutcome(outcome); got {
	case ports.CellReportOpened, ports.CellReportTaken, ports.CellReportUnchanged, ports.CellReportStale:
		return got, nil
	}
	return "", fmt.Errorf("delivery outbox: %s: unknown outcome %q", what, outcome)
}

// CellObservation reads the cell's observation. A cell that never reported is unknown.
func (o *PostgresDeliveryOutbox) CellObservation(ctx context.Context, cellID string) (ports.CellObservation, error) {
	row, err := generated.New().DeliveryCellObservation(ctx, db.Generated(o.DB), cellID)
	if errors.Is(err, pgx.ErrNoRows) {
		return ports.CellObservation{CellID: cellID, State: ports.CellObservationUnknown}, nil
	}
	if err != nil {
		return ports.CellObservation{}, fmt.Errorf("delivery outbox: observation of cell %s: %w", cellID, err)
	}
	obs := ports.CellObservation{CellID: row.CellID, State: ports.CellObservationUnknown,
		Session: row.ObservationSession, ReportSeq: row.ReportSeq, ReportedAt: row.ReportedAt.Time}
	if row.Available {
		obs.State = ports.CellObservationAvailable
	}
	return obs, nil
}

// DeliveryDeadlines reads the deadlines of the environment's operation in flight, on the
// request pool, scoped to the tenant of ctx. The delivery deadline counts until the cell
// acknowledges the operation's command, the progress deadline from then on. With no
// operation in flight nothing is counted.
func (o *PostgresDeliveryOutbox) DeliveryDeadlines(ctx context.Context, environmentUID string) (ports.DeliveryDeadlines, error) {
	envUID, err := parseDeliveryUUID("environment", environmentUID)
	if err != nil {
		return ports.DeliveryDeadlines{}, err
	}
	tenant, ok := dbtx.TenantScope(ctx)
	if !ok {
		return ports.DeliveryDeadlines{}, fmt.Errorf("delivery outbox: deadlines of environment %s: no tenant in the context: %w",
			environmentUID, ports.ErrDeliveryInvalidRequest)
	}
	out := ports.DeliveryDeadlines{EnvironmentUID: environmentUID}
	out.Progress.Budget = o.Deadlines.progress()
	if err := o.readDeliveryDeadline(ctx, tenant, envUID, &out); err != nil {
		return ports.DeliveryDeadlines{}, err
	}
	row, err := generated.New().DeliveryProgressDeadline(ctx, db.Generated(o.DB), generated.DeliveryProgressDeadlineParams{
		TenantID: tenant, EnvironmentUid: envUID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return out, nil
	}
	if err != nil {
		return ports.DeliveryDeadlines{}, fmt.Errorf("delivery outbox: deadlines of environment %s: %w", environmentUID, err)
	}
	out.OperationID = pgtypeUUIDToString(row.InflightOperationID)
	if out.OperationID == "" {
		return out, nil
	}
	p := &out.Progress
	p.Decidable = row.Decidable
	// What was counted for the operation before is not this one's.
	if pgtypeUUIDToString(row.ProgressOperationID) == out.OperationID {
		p.Consumed = time.Duration(row.ConsumedUs) * time.Microsecond
		p.LastCountedReportSeq = row.ProgressCountedSeq
	}
	p.Expired = p.Decidable && p.Consumed >= p.Budget
	// The observation deadline: the time since the cell's latest message, against its
	// session's timeout. A cell that never reported has run out of it.
	obs := &out.Observation
	obs.Decidable, obs.Expired = true, !row.Observed
	obs.Budget = o.Deadlines.observationTimeout()
	if row.Observed {
		obs.Budget = time.Duration(row.ObservationTimeoutUs) * time.Microsecond
		obs.Consumed = time.Duration(row.ObservationAgeUs) * time.Microsecond
		obs.Expired = obs.Consumed > obs.Budget
	}
	return out, nil
}

// componentsJSON is the components of a status as the outbox stores them, validated.
func componentsJSON(cs []ports.DeliveryComponent) ([]byte, error) {
	if len(cs) > maxComponents {
		return nil, fmt.Errorf("delivery outbox: report a status: %d components, at most %d: %w", len(cs), maxComponents, ports.ErrDeliveryInvalidRequest)
	}
	out := make([]storedComponent, 0, len(cs))
	seen := map[string]bool{}
	for _, c := range cs {
		if !componentName.MatchString(c.Name) || !componentName.MatchString(c.Role) || !componentStates[c.State] ||
			!componentReason.MatchString(c.Reason) || seen[c.Name] || c.Epoch < 1 || c.Revision < 1 || c.Generation < 1 {
			return nil, fmt.Errorf("delivery outbox: report a status: component %q: a name or role, state or reason the release's status cannot hold, a repeated name, or an epoch, revision or generation below 1: %w",
				c.Name, ports.ErrDeliveryInvalidRequest)
		}
		seen[c.Name] = true
		out = append(out, storedComponent(c))
	}
	return json.Marshal(out)
}

// storedComponent is a component as the outbox stores it (status_components).
type storedComponent struct {
	Name       string `json:"name"`
	Role       string `json:"role"`
	Epoch      int64  `json:"epoch"`
	Revision   int64  `json:"revision"`
	Generation int64  `json:"generation"`
	State      string `json:"state"`
	Reason     string `json:"reason"`
}

// componentsOf reads the components the outbox stored with a status.
func componentsOf(raw []byte) ([]ports.DeliveryComponent, error) {
	if raw == nil {
		return nil, nil
	}
	var stored []storedComponent
	if err := json.Unmarshal(raw, &stored); err != nil {
		return nil, fmt.Errorf("the stored components are not an array of components: %w", err)
	}
	out := make([]ports.DeliveryComponent, len(stored))
	for i, c := range stored {
		out[i] = ports.DeliveryComponent(c)
	}
	return out, nil
}

// reportUnobservable records that the agent could not observe the environment in its
// report (delivery_report_unobservable).
func (o *PostgresDeliveryOutbox) reportUnobservable(ctx context.Context, st ports.DeliveryStatus) error {
	envUID, err := parseDeliveryUUID("environment", st.EnvironmentUID)
	if err != nil {
		return err
	}
	session, err := parseDeliveryUUID("observation session", st.SessionID)
	if err != nil {
		return err
	}
	switch st.UnavailableReason {
	case ports.DeliveryObservationDuplicateRegistration, ports.DeliveryObservationAppNamespaceAmbiguous,
		ports.DeliveryObservationReleaseMissing, ports.DeliveryObservationReadFailed:
	default:
		return fmt.Errorf("delivery outbox: report an environment unobservable: reason %q: %w", st.UnavailableReason, ports.ErrDeliveryInvalidRequest)
	}
	if st.CellID == "" || st.ReportSeq < 1 {
		return fmt.Errorf("delivery outbox: report an environment unobservable: cell %q, report %d: %w", st.CellID, st.ReportSeq, ports.ErrDeliveryInvalidRequest)
	}
	if err := textTheDatabaseHolds("cell", st.CellID); err != nil {
		return err
	}
	pool, err := o.ownPool("report an environment unobservable")
	if err != nil {
		return err
	}
	what := fmt.Sprintf("environment %s unobservable (%s) in report %d of cell %s", st.EnvironmentUID, st.UnavailableReason, st.ReportSeq, st.CellID)
	outcome, err := generated.New().ReportDeliveryUnobservable(ctx, pool, generated.ReportDeliveryUnobservableParams{
		CellID: st.CellID, EnvironmentUid: envUID, SessionID: session, ReportSeq: st.ReportSeq, Reason: string(st.UnavailableReason),
	})
	if err != nil {
		return deliveryError(what, err)
	}
	switch outcome {
	case "taken":
		return nil
	case "stale":
		return fmt.Errorf("delivery outbox: %s: %w", what, ports.ErrDeliveryStatusStale)
	}
	return fmt.Errorf("delivery outbox: %s: unknown outcome %q", what, outcome)
}
