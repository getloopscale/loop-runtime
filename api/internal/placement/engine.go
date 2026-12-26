// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

// Package placement implements the Cell placement and routing layer.
// ADR-0008 Phase 1+: Multi-cell only — no DefaultEngine / single-cell mode.
//
// Production wiring:
//
//	DynamicRouter   ← discovers cells from ClusterCredential CRs
//	RoundRobinEngine ← assigns NEW tenants to least-loaded cell, sticky for
//	                   existing tenants. Wrapped by an advisory-lock
//	                   Serializer in production to prevent TOCTOU on
//	                   concurrent tenant creation.
//
// CHG-2026-04-30-DELETE-SINGLE-CELL deleted DefaultEngine, the Engine
// interface, ConstraintEngine and CellLabelQuerier, all unused in production
// paths. ExtractRegion (below) was kept: it feeds CellStatus.Region. The
// default cell id itself is domain.DefaultCellID (pkg/domain), shared with
// operators and cmd/loop-runtime-ops. The cell-0 value of tenants.cell_id remains as the SQL DEFAULT — this
// is data, not code, and has its own comment in 000001_initial_schema.up.sql.
package placement

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/db/dbtx"
	"github.com/getloopscale/loop-runtime/api/internal/metrics"
	"github.com/getloopscale/loop-runtime/pkg/domain"
)

// TenantCellQuerier abstracts tenant-to-cell lookups against the DB.
type TenantCellQuerier interface {
	// CountByCell returns tenant count per cell_id.
	CountByCell(ctx context.Context) (map[string]int, error)
	// GetTenantCellID returns the cell_id for a specific tenant.
	GetTenantCellID(ctx context.Context, tenantID string) (string, error)
	// CapacityByCell returns the tenant capacity each cell declares
	// (cells.capacity_tenants_max). A cell absent from the map declares none
	// and is bounded by the platform-wide capacity.
	CapacityByCell(ctx context.Context) (map[string]int, error)
	// ClosedCells returns the cells whose cells.status refuses new tenants
	// (draining, maintenance, retired), with that status.
	ClosedCells(ctx context.Context) (map[string]string, error)
	// TenantsPlacedSince counts the tenants placed on a cell after an instant.
	TenantsPlacedSince(ctx context.Context, cellID string, since time.Time) (int, error)
}

// ExtractRegion derives a region label from a cell_id.
// Convention: cell-{region}-{nn}. Examples:
//
//	domain.DefaultCellID  → "default" (legacy single-cell installs)
//	"cell-sfo3-02" → "sfo3"
//	"cell-1"       → "1" (no region encoded; rare)
//
// Used by services/cell_service.go to populate CellStatus.Region in
// API responses.
func ExtractRegion(cellID string) string {
	if cellID == domain.DefaultCellID {
		return "default"
	}
	if len(cellID) > 5 { // strip "cell-" prefix
		rest := cellID[5:]
		for i := len(rest) - 1; i >= 0; i-- {
			if rest[i] == '-' {
				return rest[:i]
			}
		}
		return rest
	}
	return cellID
}

// Serializer wraps a callback in a critical section so concurrent callers
// cannot both read the same tenant count and both assign to the same cell.
// In production the wrapper acquires a process-wide `pg_advisory_xact_lock`
// on PlacementLockID so multi-replica API deployments serialize their
// placement decisions through Postgres. In tests a `sync.Mutex.Lock`
// wrapper is enough.
//
// The callback must be called exactly once and its error returned verbatim.
// The Serializer must NOT swallow the callback error.
type Serializer func(ctx context.Context, fn func(ctx context.Context) error) error

// PlacementLockID is the Postgres advisory lock id used by production
// Serializer implementations. Chosen from the user-reserved lock space so
// it never collides with built-in Postgres locks or with LoopRuntime's environment
// lock family (which uses hashes of (tenant, project, env)).
// "plcmtlck" in hex. The value is declared once, in dbtx, because the admin
// cell pin must take the same lock (see dbtx.PlacementLockID).
const PlacementLockID = dbtx.PlacementLockID

// ErrNoCellAvailable is a placement with no cell to pick: none is connected, or every
// one is at its tenant capacity. A caller may retry; nothing was written.
var ErrNoCellAvailable = errors.New("placement: no cell available")

// IsUnavailable reports a placement that found no cell, found none that can reach a new
// tenant's entry footprint (a *CapacityError), or could not take the placement lock in
// time. Nothing was written, and the same request may be retried.
func IsUnavailable(err error) bool {
	return errors.Is(err, ErrNoCellAvailable) || errors.Is(err, ErrCellCapacityExhausted) || errors.Is(err, ErrPlacementLockTimeout)
}

// RoundRobinEngine assigns a new tenant to an eligible cell: the one with the
// most free CPU when it has fresh usage samples (WithUsage), else the one with
// the fewest tenants. Existing tenants keep their cell_id (sticky assignment).
type RoundRobinEngine struct {
	router     Router
	querier    TenantCellQuerier
	maxPerCell int
	serialize  Serializer // nil → single-writer mode (tests only)

	// usage, when set, makes placement load-aware (see WithUsage).
	usage       CellUsageSource
	usageMaxAge time.Duration
	now         func() time.Time
	// entryDemand is what a new tenant reserves on its cell (WithEntryDemand).
	entryDemand Demand
	// demands, when set, admits deploys and scales (WithEnvironmentDemands).
	demands EnvironmentDemandStore
	logger  *slog.Logger

	// rule is the rule of the last decision, read by tests.
	ruleMu sync.Mutex
	rule   string
}

// NewRoundRobinEngine creates a placement engine that distributes tenants
// across Cells using a bin-packing (least-loaded) strategy.
// maxPerCell is the platform-wide capacity (MAX_TENANTS_PER_CELL), applied to
// every cell that declares no capacity of its own (default 500 if <= 0).
func NewRoundRobinEngine(router Router, querier TenantCellQuerier, maxPerCell int) *RoundRobinEngine {
	if maxPerCell <= 0 {
		maxPerCell = 500
	}
	return &RoundRobinEngine{
		router:     router,
		querier:    querier,
		maxPerCell: maxPerCell,
	}
}

// WithSerializer returns a copy of the engine that runs every AssignCell
// call inside the given serializer. Use this in production with a
// pg_advisory_xact_lock wrapper so concurrent tenant creations cannot
// both observe the same counts and both pick the same cell (TOCTOU).
//
//	engine := placement.NewRoundRobinEngine(router, querier, 500).
//	    WithSerializer(advisoryLockSerializer(pool))
//
// The original engine is not mutated — callers may continue to use it if
// they need an unserialized variant (e.g. tests that assert the race).
func (e *RoundRobinEngine) WithSerializer(s Serializer) *RoundRobinEngine {
	cp := e.clone()
	cp.serialize = s
	return cp
}

// WithRouter returns a copy of the engine that places on the cells router
// lists. The capacity admission of deploys and scales needs no router; the
// process builds one engine for both and gives placement its router.
func (e *RoundRobinEngine) WithRouter(router Router) *RoundRobinEngine {
	cp := e.clone()
	cp.router = router
	return cp
}

// WithLogger returns a copy of the engine that logs its fallbacks to logger.
func (e *RoundRobinEngine) WithLogger(logger *slog.Logger) *RoundRobinEngine {
	cp := e.clone()
	cp.logger = logger
	return cp
}

// clone copies the engine's configuration; the copy records its own decisions.
func (e *RoundRobinEngine) clone() *RoundRobinEngine {
	return &RoundRobinEngine{
		router:      e.router,
		querier:     e.querier,
		maxPerCell:  e.maxPerCell,
		serialize:   e.serialize,
		usage:       e.usage,
		usageMaxAge: e.usageMaxAge,
		now:         e.now,
		entryDemand: e.entryDemand,
		demands:     e.demands,
		logger:      e.logger,
	}
}

// AssignCell returns the cell a new tenant goes to (see assignLocked). It
// returns a *CapacityError when no eligible cell can reach the tenant's entry
// footprint.
func (e *RoundRobinEngine) AssignCell(ctx context.Context) (string, error) {
	var cellID string
	run := func(ctx context.Context) error {
		picked, refusal, err := e.assignLocked(ctx)
		if err != nil {
			return err
		}
		if refusal != nil {
			e.refuse(refusal)
			return refusal
		}
		cellID = picked
		return nil
	}
	if e.serialize != nil {
		if err := e.serialize(ctx, run); err != nil {
			return "", err
		}
		return cellID, nil
	}
	if err := run(ctx); err != nil {
		return "", err
	}
	return cellID, nil
}

// assignLocked performs the actual count-and-pick. It does NOT acquire any
// lock on its own — the caller is responsible for serialization if the
// engine is used from multiple goroutines / replicas.
//
// A cell is eligible when the router lists it (its ClusterCredential is
// connected), it delivers through GitOps, its cells.status accepts tenants (#784)
// and it is under its tenant capacity. Among eligible cells the engine picks the one with the most
// free CPU, measured on the cell, when every eligible cell has a fresh usage
// sample; otherwise the one with the fewest tenants.
//
// With fresh samples, a cell is a fit when it can reach the entry footprint
// after its reservations. When none is, assignLocked returns the cell that
// came closest together with the refusal: a new tenant is refused, and the
// caller decides for a tenant that already exists (AssignAndExecute).
func (e *RoundRobinEngine) assignLocked(ctx context.Context) (string, *CapacityError, error) {
	cells, err := e.router.ListCells(ctx)
	if err != nil {
		return "", nil, fmt.Errorf("placement: list cells: %w", err)
	}
	if len(cells) == 0 {
		return "", nil, fmt.Errorf("%w: no cells are connected", ErrNoCellAvailable)
	}

	counts, err := e.querier.CountByCell(ctx)
	if err != nil {
		return "", nil, fmt.Errorf("placement: count tenants by cell: %w", err)
	}
	declared, err := e.querier.CapacityByCell(ctx)
	if err != nil {
		return "", nil, fmt.Errorf("placement: read cell capacities: %w", err)
	}
	closed, err := e.querier.ClosedCells(ctx)
	if err != nil {
		return "", nil, fmt.Errorf("placement: read cell statuses: %w", err)
	}

	var cands []candidate
	for _, cell := range cells {
		if cell.Delivery != DeliveryGitOps {
			// A tenant of the operator's cells is placed there by an admin pin, with its
			// environments registered for delivery; one placed on its own would deploy nowhere.
			continue
		}
		if _, isClosed := closed[cell.CellID]; isClosed {
			continue // draining, maintenance or retired: no new tenant (#784)
		}
		count := counts[cell.CellID] // 0 if no tenants yet
		if count >= e.capacityOf(cell.CellID, declared) {
			continue
		}
		cands = append(cands, candidate{cellID: cell.CellID, tenants: count})
	}
	if len(cands) == 0 {
		return "", nil, fmt.Errorf("%w: none of %d cells delivers through GitOps, is open and is under capacity (platform default %d tenants per cell)", ErrNoCellAvailable, len(cells), e.maxPerCell)
	}

	if e.usage == nil {
		e.record(RuleTenantCount)
		return pickByTenantCount(cands), nil, nil
	}
	reason, err := e.measure(ctx, cands)
	if err != nil {
		return "", nil, err
	}
	if reason != "" {
		e.record(RuleTenantCountFallback)
		if e.logger != nil {
			e.logger.Warn("placement: usage unavailable, placing by tenant count", "reason", reason)
		}
		return pickByTenantCount(cands), nil, nil
	}
	e.record(RuleUsage)
	var fits []candidate
	for _, c := range cands {
		if e.entryDemand.FitsIn(Demand{CPUMillis: c.freeCPU, MemoryBytes: c.freeBytes}) {
			fits = append(fits, c)
		}
	}
	if len(fits) == 0 {
		best := pickByUsage(cands)
		for _, c := range cands {
			if c.cellID == best {
				return best, &CapacityError{CellID: best, Demand: e.entryDemand, Reachable: Demand{CPUMillis: c.freeCPU, MemoryBytes: c.freeBytes}}, nil
			}
		}
	}
	return pickByUsage(fits), nil, nil
}

// refuse counts a refused new tenant.
func (e *RoundRobinEngine) refuse(refusal *CapacityError) {
	metrics.PlacementCapacityRefusals.WithLabelValues(RefusalSignup).Inc()
	if e.logger != nil {
		e.logger.Warn("placement: capacity refused", "reason", RefusalSignup, "error", refusal)
	}
}

// measure fills each candidate's free CPU and pod slots from the usage
// samples. It returns a reason instead when a sample is missing or older than
// the bound: samples of different ages are not compared.
func (e *RoundRobinEngine) measure(ctx context.Context, cands []candidate) (string, error) {
	samples, err := e.usage.CellUsage(ctx)
	if err != nil {
		return fmt.Sprintf("read usage: %v", err), nil
	}
	now := e.now()
	for i := range cands {
		u, ok := samples[cands[i].cellID]
		if !ok {
			return fmt.Sprintf("no usage sample for %s", cands[i].cellID), nil
		}
		if age := now.Sub(u.SampledAt); age > e.usageMaxAge {
			return fmt.Sprintf("usage sample of %s is %s old (bound %s)", cands[i].cellID, age.Round(time.Second), e.usageMaxAge), nil
		}
		// What was admitted after the sample has no pods in it yet.
		reserved, err := e.reserved(ctx, cands[i].cellID, u.SampledAt)
		if err != nil {
			return "", err
		}
		cands[i].freeCPU = u.FreeCPUMillis() - reserved.CPUMillis
		cands[i].freeBytes = u.FreeMemoryBytes() - reserved.MemoryBytes
		cands[i].freePods = u.FreePodSlots()
	}
	return "", nil
}

// record counts the decision and keeps its rule for tests.
func (e *RoundRobinEngine) record(rule string) {
	metrics.PlacementDecisions.WithLabelValues(rule).Inc()
	e.ruleMu.Lock()
	e.rule = rule
	e.ruleMu.Unlock()
}

func (e *RoundRobinEngine) lastRule() string {
	e.ruleMu.Lock()
	defer e.ruleMu.Unlock()
	return e.rule
}

// capacityOf is the one definition of a cell's tenant capacity: the capacity
// the cell declares, else the platform-wide default.
func (e *RoundRobinEngine) capacityOf(cellID string, declared map[string]int) int {
	if c, ok := declared[cellID]; ok {
		return c
	}
	return e.maxPerCell
}

// AssignAndExecute picks a cell AND runs the given callback inside the same
// serialized transaction. This fixes the TOCTOU bug (MEET-053 D-01) where
// AssignCell runs under the advisory lock but the tenant INSERT runs outside it.
//
// The callbacks in production are idempotent: for a tenant that already exists
// they change nothing and keep its cell. So when no cell can reach a new
// tenant's entry footprint, the callback still runs on the closest cell, and
// the refusal is returned only when it placed a new tenant there; the
// serializer's transaction then rolls that tenant back.
func (e *RoundRobinEngine) AssignAndExecute(ctx context.Context, fn func(ctx context.Context, cellID string) error) error {
	run := func(txCtx context.Context) error {
		cellID, refusal, err := e.assignLocked(txCtx)
		if err != nil {
			return err
		}
		if refusal == nil {
			return fn(txCtx, cellID)
		}
		before, err := e.querier.CountByCell(txCtx)
		if err != nil {
			return fmt.Errorf("placement: count tenants by cell: %w", err)
		}
		if err := fn(txCtx, cellID); err != nil {
			return err
		}
		after, err := e.querier.CountByCell(txCtx)
		if err != nil {
			return fmt.Errorf("placement: count tenants by cell: %w", err)
		}
		if after[cellID] > before[cellID] {
			e.refuse(refusal)
			return refusal
		}
		return nil
	}
	if e.serialize != nil {
		return e.serialize(ctx, run)
	}
	return run(ctx)
}

// GetCell returns the cell_id for an existing tenant (reads from DB).
// The tenant's cell assignment is sticky — it does not change.
func (e *RoundRobinEngine) GetCell(ctx context.Context, tenantID string) (string, error) {
	cellID, err := e.querier.GetTenantCellID(ctx, tenantID)
	if err != nil {
		return "", fmt.Errorf("placement: get tenant cell: %w", err)
	}
	return cellID, nil
}
