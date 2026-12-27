// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package release

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/getloopscale/loop-runtime/api/internal/db"
	"github.com/getloopscale/loop-runtime/api/internal/db/store"
	"github.com/getloopscale/loop-runtime/api/internal/lock"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
)

// The domain change of an environment registered for delivery (§3.1 of the operator plan,
// kind domain): a custom domain that is being provisioned or removed asks for a domain
// change that carries the environment's whole list of custom domains, which the decision
// worker renders when the change starts. Before the change is asked for, every host of the
// list is authorized in the environment's entry of the Tenant CR, the registration the cell's
// admission admits hosts by: a revision that carries the list is never refused for a host the
// cell does not know (formal/delivery/PendingConfiguration.tla, RegistryAdmitsEveryRevision).
// Taking a host out of the registration is the removal's own step, after the revision without
// it is active, and not this one's.

// DomainChangeOutbox reads what a domain change needs of the delivery outbox
// (store.PostgresDeliveryOutbox).
type DomainChangeOutbox interface {
	LiveEnvironment(ctx context.Context, q db.DBTX, tenantID, projectID, environment string) (ports.DeliveryEnvironment, bool, error)
	// ChangeRelease is the release a change of configuration asked for now renders with:
	// the starting deploy's, the pending deploy's, or the one the environment serves; empty
	// when there is none.
	ChangeRelease(ctx context.Context, q db.DBTX, tenantID, environmentUID string) (string, error)
	// NewestChange is the newest change of a kind, the environment's desired value of it.
	NewestChange(ctx context.Context, q db.DBTX, tenantID, environmentUID string, kind ports.DeliveryOperationKind) (ports.DeliveryChangeRecord, bool, error)
}

// DomainChangeRequests asks for an operation under the environment's lock (LockedRequests).
type DomainChangeRequests interface {
	RequestUnderLock(ctx context.Context, tenantID, projectID, environment string, in ports.DeliveryOperationRequest) (ports.DeliveryRequestAnswer, error)
}

// DomainHostAuthorizer authorizes hosts in the environment's entry of the Tenant CR
// (tenancy.TenantCRManager): false when the entry carries no delivery record.
type DomainHostAuthorizer interface {
	AuthorizeDeliveryHosts(ctx context.Context, tenantID, project, envName string, hosts []string) (bool, error)
}

// DomainChangeReleases reads a release by its ID.
type DomainChangeReleases interface {
	GetByID(ctx context.Context, id string) (*db.Release, error)
}

// DomainChangeBuilds reads the apps of a build.
type DomainChangeBuilds interface {
	GetBuildApps(ctx context.Context, buildID string) ([]db.BuildAppSpec, error)
}

// DomainChangeDomains lists the custom domains of an environment, active or being
// provisioned, whatever app each is routed to.
type DomainChangeDomains interface {
	ListActiveByEnvironment(ctx context.Context, tenantID, project, env string) ([]ports.CustomDomain, error)
}

// DomainChangeDeps holds the dependencies of OperatorDomainChange.
type DomainChangeDeps struct {
	// Reader is the pool the registration and the release a change renders with are read on.
	Reader   db.DBTX
	Outbox   DomainChangeOutbox
	Requests DomainChangeRequests
	Hosts    DomainHostAuthorizer
	Releases DomainChangeReleases
	Builds   DomainChangeBuilds
	Domains  DomainChangeDomains
	// Now is the clock; nil is time.Now.
	Now func() time.Time
}

// OperatorDomainChange asks for the domain changes of environments registered for delivery.
type OperatorDomainChange struct {
	deps DomainChangeDeps
}

// NewOperatorDomainChange returns the domain changes of the environments registered for
// delivery.
func NewOperatorDomainChange(deps DomainChangeDeps) *OperatorDomainChange {
	return &OperatorDomainChange{deps: deps}
}

// domainChangeNamespace names the operation IDs of domain changes (UUID version 5).
var _ ports.DeliveryDomainChanges = (*OperatorDomainChange)(nil)

var domainChangeNamespace = uuid.MustParse("2fa66d76-020b-4f3f-b72d-5ff67694b0a0")

// Request asks for the domain change step makes of d: the environment's list with d in it,
// or without it. The list is the custom domains of every app of the release the change
// renders with. When the environment's newest domain change already carries the list,
// nothing is asked for and the answer is where that change stands, whichever domain asked
// for it: two domains provisioned together wait for the one change that carries both, and a
// change is never asked for twice. Otherwise the change is asked for under an operation ID of
// the list and of the newest change it follows, so a retry after a crash replays it, and it
// supersedes a pending change of the kind. A domain of an app the release does not have is
// ErrDeliveryDomainAppNotInRelease, and an environment with no release to render with is
// ports.ErrDeliveryNoReleaseToRender; neither authorizes or asks for anything.
func (c *OperatorDomainChange) Request(ctx context.Context, d ports.CustomDomain, step ports.DomainChangeStep) (ports.DomainChangeAnswer, error) {
	what := fmt.Sprintf("domain change: %s %s of %s/%s", step, d.Domain, d.ProjectName, d.Environment)
	env, registered, err := c.deps.Outbox.LiveEnvironment(ctx, c.deps.Reader, d.TenantID, d.ProjectName, d.Environment)
	if err != nil {
		return ports.DomainChangeAnswer{}, fmt.Errorf("%s: read the delivery registration: %w", what, err)
	}
	if !registered {
		return ports.DomainChangeAnswer{}, fmt.Errorf("%s: %w", what, ports.ErrDeliveryEnvironmentNotFound)
	}
	configuration, err := c.list(ctx, what, env.UID, d, step)
	if err != nil {
		return ports.DomainChangeAnswer{}, err
	}
	newest, found, err := c.deps.Outbox.NewestChange(ctx, c.deps.Reader, d.TenantID, env.UID, ports.DeliveryOperationDomain)
	if err != nil {
		return ports.DomainChangeAnswer{}, fmt.Errorf("%s: read the newest domain change: %w", what, err)
	}
	if found && c.stillAnswers(newest, d, step) {
		carried, err := ports.CanonicalDomainConfiguration(newest.Configuration)
		if err != nil {
			return ports.DomainChangeAnswer{}, fmt.Errorf("%s: the newest domain change %s: %w", what, newest.OperationID, err)
		}
		if bytes.Equal(carried, configuration) {
			return ports.DomainChangeAnswer{OperationID: newest.OperationID, State: newest.State,
				ReasonCode: newest.ReasonCode, Reason: newest.Reason}, nil
		}
	}
	digest := sha256.Sum256(configuration)
	requestDigest := hex.EncodeToString(digest[:])
	operationID := uuid.NewSHA1(domainChangeNamespace,
		[]byte(fmt.Sprintf("domain/%s/%d/%s", env.UID, newest.Seq, requestDigest))).String()

	if err := c.authorize(ctx, what, d, configuration); err != nil {
		return ports.DomainChangeAnswer{}, err
	}
	answer, err := c.deps.Requests.RequestUnderLock(ctx, d.TenantID, d.ProjectName, d.Environment, ports.DeliveryOperationRequest{
		DeliveryRevisionRequest: ports.DeliveryRevisionRequest{
			TenantID: d.TenantID, EnvironmentUID: env.UID, OperationID: operationID,
			OperationKind: ports.DeliveryOperationDomain, RequestDigest: requestDigest,
		},
		Configuration: configuration, CorrelationID: d.ID,
	})
	if err != nil {
		return ports.DomainChangeAnswer{}, fmt.Errorf("%s: %w", what, err)
	}
	return ports.DomainChangeAnswer{OperationID: operationID, Asked: true, State: answer.State}, nil
}

// FailedRemovalRetry is how long a removal whose domain change failed waits before the
// change is asked for again: the host stays served meanwhile, and a failure that a later
// attempt can lift (a render deadline, a cell that did not answer) does not hold the removal
// for good.
const FailedRemovalRetry = 10 * time.Minute

// stillAnswers reports whether the newest domain change answers for d's step when it carries
// the same list. A superseded change never does. A failed one does only when it was asked
// for in d's current attempt, after the domain entered its status: a domain verified again
// after its change failed asks again. A failed removal is asked for again once it is
// FailedRemovalRetry old, whatever its UpdatedAt.
func (c *OperatorDomainChange) stillAnswers(newest ports.DeliveryChangeRecord, d ports.CustomDomain, step ports.DomainChangeStep) bool {
	switch newest.State {
	case ports.DeliveryOperationState(ports.DeliveryTransitionSuperseded):
		return false
	case ports.DeliveryOperationState(ports.DeliveryTransitionFailed):
		// The provisioner claims a removing domain on every scan, which moves its UpdatedAt,
		// so a removal waits by the age of the failed change alone.
		if step == ports.DomainChangeRemove {
			return c.now().Sub(newest.RequestedAt) < FailedRemovalRetry
		}
		return !newest.RequestedAt.Before(d.UpdatedAt)
	}
	return true
}

func (c *OperatorDomainChange) now() time.Time {
	if c.deps.Now != nil {
		return c.deps.Now()
	}
	return time.Now()
}

// list is the canonical configuration of the change: every domain of the environment, d
// added or taken out. A domain added is checked against the release the change renders with.
func (c *OperatorDomainChange) list(ctx context.Context, what, environmentUID string, d ports.CustomDomain, step ports.DomainChangeStep) ([]byte, error) {
	releaseID, err := c.deps.Outbox.ChangeRelease(ctx, c.deps.Reader, d.TenantID, environmentUID)
	if err != nil {
		return nil, fmt.Errorf("%s: read the release the change renders with: %w", what, err)
	}
	if releaseID == "" {
		return nil, fmt.Errorf("%s: %w", what, ports.ErrDeliveryNoReleaseToRender)
	}
	release, err := c.deps.Releases.GetByID(ctx, releaseID)
	if err != nil {
		return nil, fmt.Errorf("%s: read release %s: %w", what, releaseID, err)
	}
	if release == nil {
		return nil, fmt.Errorf("%s: release %s the change renders with is not found", what, releaseID)
	}
	apps, err := c.deps.Builds.GetBuildApps(ctx, release.BuildID)
	if err != nil {
		return nil, fmt.Errorf("%s: read the apps of build %s: %w", what, release.BuildID, err)
	}
	if step == ports.DomainChangeAdd && !slices.ContainsFunc(apps, func(a db.BuildAppSpec) bool { return a.Name == d.AppName }) {
		return nil, fmt.Errorf("%s: release %s has no app %q: %w", what, release.ID, d.AppName, ports.ErrDeliveryDomainAppNotInRelease)
	}
	// The list is the environment's, whatever apps this release has: a domain of an app it
	// lacks is left out by the render when it is active, and an active domain left out of the
	// list here would lose its route on the release that serves it
	// (formal/delivery/DomainRoutes.tla, ActiveKeepsItsRoute).
	domains, err := c.deps.Domains.ListActiveByEnvironment(ctx, d.TenantID, d.ProjectName, d.Environment)
	if err != nil {
		return nil, fmt.Errorf("%s: list the domains of the environment: %w", what, err)
	}
	entries := []ports.DomainEntry{}
	listed := false
	for _, x := range domains {
		if x.Domain == d.Domain {
			if step == ports.DomainChangeRemove {
				continue
			}
			listed = true
		}
		entries = append(entries, domainEntry(x.AppName, x))
	}
	if step == ports.DomainChangeAdd && !listed {
		entries = append(entries, domainEntry(d.AppName, d))
	}
	raw, err := json.Marshal(ports.DomainConfiguration{Domains: entries})
	if err != nil {
		return nil, fmt.Errorf("%s: %w", what, err)
	}
	canonical, err := ports.CanonicalDomainConfiguration(raw)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", what, err)
	}
	return canonical, nil
}

// authorize authorizes every host of the configuration in the environment's registration.
func (c *OperatorDomainChange) authorize(ctx context.Context, what string, d ports.CustomDomain, configuration []byte) error {
	var list ports.DomainConfiguration
	if err := json.Unmarshal(configuration, &list); err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	if len(list.Domains) == 0 {
		return nil
	}
	hosts := make([]string, 0, len(list.Domains))
	for _, e := range list.Domains {
		hosts = append(hosts, e.Host)
	}
	slices.Sort(hosts)
	delivered, err := c.deps.Hosts.AuthorizeDeliveryHosts(ctx, d.TenantID, d.ProjectName, d.Environment, hosts)
	if err != nil {
		return fmt.Errorf("%s: authorize the hosts in the registration: %w", what, err)
	}
	if !delivered {
		return fmt.Errorf("%s: the environment's entry carries no delivery record to authorize the hosts in", what)
	}
	return nil
}

// domainEntry is the list's entry of a custom domain routed to app.
func domainEntry(app string, d ports.CustomDomain) ports.DomainEntry {
	source := ports.DomainCertificateCertManager
	if d.IsCFManaged() {
		source = ports.DomainCertificateCloudflareEdge
	}
	return ports.DomainEntry{App: app, Host: d.Domain, CertificateSource: source}
}

// DeliveryRequester asks the delivery outbox for an operation in tx.
type DeliveryRequester interface {
	RequestOperation(ctx context.Context, tx *db.PgxTxAdapter, in ports.DeliveryOperationRequest) (ports.DeliveryRequestAnswer, error)
}

// LockedRequests asks for operations in a READ COMMITTED transaction of their own on the
// worker pool, under the environment's lock (lock.HoldEnvironmentLock), the lock a deploy
// asks for its operation under.
type LockedRequests struct {
	Pool   *pgxpool.Pool
	Outbox DeliveryRequester
}

// RequestUnderLock asks for in under the environment's lock.
func (l *LockedRequests) RequestUnderLock(ctx context.Context, tenantID, projectID, environment string, in ports.DeliveryOperationRequest) (ports.DeliveryRequestAnswer, error) {
	return store.InDeliveryWorkerTransaction(ctx, l.Pool, func(ptx pgx.Tx) (ports.DeliveryRequestAnswer, error) {
		if err := lock.HoldEnvironmentLock(ctx, ptx, tenantID, projectID, environment); err != nil {
			return ports.DeliveryRequestAnswer{}, err
		}
		return l.Outbox.RequestOperation(ctx, &db.PgxTxAdapter{Tx: ptx}, in)
	})
}
