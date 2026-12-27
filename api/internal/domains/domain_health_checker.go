// SPDX-License-Identifier: LicenseRef-LoopScale-Proprietary
// Copyright 2025-2026 The LoopRuntime Authors

package domains

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"slices"
	"strings"
	"time"

	"github.com/getloopscale/loop-runtime/api/internal/metrics"
	"github.com/getloopscale/loop-runtime/api/internal/ports"
	"github.com/getloopscale/loop-runtime/pkg/statemachine"
)

// DomainHealthStore abstracts persistence needed by the health checker.
type DomainHealthStore interface {
	// FindPendingForAutoVerify returns pending_verification domains owned by
	// tenants belonging to the given cell (roadmap 03). Pass domain.DefaultCellID
	// or "" for single-cell / backward-compatible behavior.
	FindPendingForAutoVerify(ctx context.Context, cellID string) ([]ports.CustomDomain, error)
	FindActiveForCNAMECheck(ctx context.Context, staleAfter time.Time) ([]ports.CustomDomain, error)
	// FindServing returns the domains that are routed today: active, and
	// degraded during the CNAME grace period.
	FindServing(ctx context.Context) ([]ports.CustomDomain, error)
	FindStalePending(ctx context.Context, maxAge time.Duration) ([]ports.CustomDomain, error)
	FindStaleProvisioning(ctx context.Context, maxAge time.Duration) ([]ports.CustomDomain, error)
	FindActiveWithTLSExpiry(ctx context.Context, withinDays int) ([]ports.CustomDomain, error)
	UpdateVerified(ctx context.Context, read ports.CustomDomain, verifiedAt time.Time) error
	UpdateCNAMECheck(ctx context.Context, domain string, checkTime time.Time, consecutiveFailures int) error
	UpdateFailure(ctx context.Context, domain, status, reason string) error
	UpdateTLS(ctx context.Context, domain, tlsStatus string, expiresAt *time.Time) error
	TransitionStatus(ctx context.Context, domain, expectedStatus, newStatus string) error
	Delete(ctx context.Context, domain string) error
}

// DomainHealthChecker monitors custom domain health.
// Runs every 5 minutes. Responsibilities:
//   - Auto-verify: check pending domains for TXT record (convenience)
//   - Weekly CNAME re-check: detect dangling domains (MEET-033 D7, security)
//   - TLS expiry monitoring: warn on upcoming cert expiry
//   - Stale cleanup: remove domains pending > 7 days
//   - Cluster state convergence: detect missing IngressRoute (MEET-033 D4)
//
// MEET-2026-04-05-033: Background health checker.
type DomainHealthChecker struct {
	// deliveryChanges asks, for a domain of an environment registered for delivery that
	// fails, the change without it; nil when nothing is delivered by operator.
	deliveryChanges ports.DeliveryDomainChanges
	store           DomainHealthStore
	cnameTarget     string // e.g., "cname.dev.getloopscale.com"
	graceDays       int    // CNAME failure grace period (default: 14)
	staleDays       int    // pending cleanup threshold (default: 7)
	logger          *slog.Logger
	interval        time.Duration
	cellID          string // roadmap 03: cell scope for FindPendingForAutoVerify
	// deployedApps is nil where the checker has no release data; the check for
	// a removed app is skipped then.
	deployedApps DeployedAppsReader
	// certificates is nil where the checker cannot reach the edge; tls_status is left
	// alone then.
	certificates CertificateProber
	// certificateInterval is how often a routed domain without a recorded certificate is
	// looked up at the edge.
	certificateInterval time.Duration
	// txt answers the TXT lookups of the auto-verify; net.DefaultResolver unless a test
	// sets another (WithTXTResolver).
	txt TXTResolver
}

// TXTResolver looks up the TXT records of a name. *net.Resolver satisfies it.
type TXTResolver interface {
	LookupTXT(ctx context.Context, name string) ([]string, error)
}

// WithTXTResolver makes the auto-verify look TXT records up through r.
func (h *DomainHealthChecker) WithTXTResolver(r TXTResolver) *DomainHealthChecker {
	h.txt = r
	return h
}

// WithDeployedApps lets the checker fail a domain whose app is no longer part
// of the environment's running release.
func (h *DomainHealthChecker) WithDeployedApps(apps DeployedAppsReader) {
	h.deployedApps = apps
}

// DomainHealthCheckerConfig holds configuration.
type DomainHealthCheckerConfig struct {
	Interval    time.Duration // Default: 5m
	CNAMETarget string        // e.g., "cname.dev.getloopscale.com"
	GraceDays   int           // CNAME failure grace (default: 14, configurable via DOMAIN_CNAME_GRACE_DAYS)
	StaleDays   int           // Pending cleanup threshold (default: 7)
	// CertificateInterval is how often the edge is asked for the certificates not recorded
	// yet. Default: 30s, so a domain shows its certificate soon after it becomes active.
	CertificateInterval time.Duration
	// CellID scopes the checker to a single cell (roadmap 03). Empty means every
	// cell — how the API runs its loops (#450).
	CellID string
}

// DefaultDomainHealthCheckerConfig returns sensible defaults.
func DefaultDomainHealthCheckerConfig() DomainHealthCheckerConfig {
	return DomainHealthCheckerConfig{
		Interval:  5 * time.Minute,
		GraceDays: 14,
		StaleDays: 7,
	}
}

// NewDomainHealthChecker creates a new DomainHealthChecker.
func NewDomainHealthChecker(
	store DomainHealthStore,
	logger *slog.Logger,
	cfg DomainHealthCheckerConfig,
) *DomainHealthChecker {
	interval := cfg.Interval
	if interval == 0 {
		interval = 5 * time.Minute
	}
	graceDays := cfg.GraceDays
	if graceDays == 0 {
		graceDays = 14
	}
	staleDays := cfg.StaleDays
	if staleDays == 0 {
		staleDays = 7
	}
	certificateInterval := cfg.CertificateInterval
	if certificateInterval == 0 {
		certificateInterval = 30 * time.Second
	}
	// Empty means every cell (backgroundloops.Deps) — how the API runs its loops (#450).
	cellID := cfg.CellID
	return &DomainHealthChecker{
		txt:                 net.DefaultResolver,
		store:               store,
		cnameTarget:         cfg.CNAMETarget,
		graceDays:           graceDays,
		staleDays:           staleDays,
		logger:              logger,
		interval:            interval,
		cellID:              cellID,
		certificateInterval: certificateInterval,
	}
}

// Start runs the health checker loop until the context is cancelled.
func (h *DomainHealthChecker) Start(ctx context.Context) {
	ticker := time.NewTicker(h.interval)
	defer ticker.Stop()
	certificateTicker := time.NewTicker(h.certificateInterval)
	defer certificateTicker.Stop()

	h.logger.Info("domain health checker started",
		"interval", h.interval,
		"cname_target", h.cnameTarget,
		"grace_days", h.graceDays,
		"stale_days", h.staleDays)

	for {
		select {
		case <-ctx.Done():
			h.logger.Info("domain health checker stopped")
			return
		case <-ticker.C:
			h.runChecks(ctx)
		case <-certificateTicker.C:
			h.recordCertificates(ctx)
		}
	}
}

func (h *DomainHealthChecker) runChecks(ctx context.Context) {
	h.autoVerifyPending(ctx)
	h.checkCNAME(ctx)
	h.cleanupStalePending(ctx)
	h.checkProvisioningTimeout(ctx) // F-006
	h.checkTLSExpiry(ctx)           // F-005
	h.failDomainsOfRemovedApps(ctx)
}

// failDomainsOfRemovedApps moves a routed domain to failed when the running
// release of its environment no longer has the app the domain points to. A
// deploy that replaces the app stops rendering the domain's route, so the host
// answers 404 from then on while the row still says active.
func (h *DomainHealthChecker) failDomainsOfRemovedApps(ctx context.Context) {
	if h.deployedApps == nil {
		return
	}
	domains, err := h.store.FindServing(ctx)
	if err != nil {
		h.logger.Error("domain health: find serving domains failed", "error", err)
		metrics.DomainHealthCheckerErrors.WithLabelValues("app_removed").Inc()
		return
	}
	for _, d := range domains {
		if ctx.Err() != nil {
			return
		}
		apps, found, err := h.deployedApps.DeployedApps(ctx, d.TenantID, d.ProjectName, d.Environment)
		if err != nil {
			h.logger.Error("domain health: deployed apps lookup failed", "error", err, "domain", d.Domain)
			metrics.DomainHealthCheckerErrors.WithLabelValues("app_removed").Inc()
			continue
		}
		// No running release: there is nothing to compare the domain against.
		if !found || slices.Contains(apps, d.AppName) {
			continue
		}
		failed, err := nextDomainStatus(d.Domain, d.Status, statemachine.DomainAppRemoved)
		if err != nil {
			h.logger.Warn("domain health: removed-app check skipped, status moved on", "error", err, "domain", d.Domain)
			continue
		}
		if err := h.store.UpdateFailure(ctx, d.Domain, failed, appNotDeployedReason(d.AppName, d.Environment)); err != nil {
			h.logger.Error("domain health: removed-app transition failed", "error", err, "domain", d.Domain)
			continue
		}
		h.logger.Warn("domain health: domain failed, its app is no longer deployed",
			"domain", d.Domain, "app", d.AppName, "environment", d.Environment)
		leaveDomainList(ctx, h.deliveryChanges, d, h.logger)
	}
}

// autoVerifyPending checks pending domains for TXT record (convenience feature).
func (h *DomainHealthChecker) autoVerifyPending(ctx context.Context) {
	domains, err := h.store.FindPendingForAutoVerify(ctx, h.cellID)
	if err != nil {
		h.logger.Error("domain health: find pending failed", "error", err)
		return
	}

	for _, d := range domains {
		if ctx.Err() != nil {
			return
		}
		verified, err := verifyTXT(ctx, h.txt, d.Domain, d.VerificationToken)
		if err != nil {
			// CODE-006 fix: log DNS errors instead of swallowing silently
			h.logger.Warn("domain health: auto-verify DNS lookup failed", "domain", d.Domain, "error", err)
			metrics.DomainHealthCheckerErrors.WithLabelValues("auto_verify").Inc()
			continue
		}
		if verified {
			if _, err := nextDomainStatus(d.Domain, d.Status, statemachine.DomainVerify); err != nil {
				h.logger.Warn("domain health: auto-verify skipped, status moved on", "error", err, "domain", d.Domain)
				continue
			}
			now := time.Now().UTC()
			// For the registration and status read before the TXT lookup: a DELETE meanwhile
			// keeps the row in removing, and a new registration of the name is left alone.
			if err := h.store.UpdateVerified(ctx, d, now); errors.Is(err, ports.ErrDomainStatusChanged) {
				h.logger.Info("domain health: auto-verify skipped, status moved on during the lookup", "domain", d.Domain)
			} else if err != nil {
				h.logger.Error("domain health: auto-verify update failed", "error", err, "domain", d.Domain)
			} else {
				h.logger.Info("domain health: auto-verified", "domain", d.Domain)
			}
		}
	}
}

// checkCNAME performs weekly CNAME re-verification for active domains (MEET-033 D7).
// If CNAME is missing for 2 consecutive checks (14 days), domain degrades to failed.
func (h *DomainHealthChecker) checkCNAME(ctx context.Context) {
	if h.cnameTarget == "" {
		return // Skip if no CNAME target configured (local dev)
	}

	// Find active domains whose last_cname_check is older than 7 days
	staleAfter := time.Now().UTC().Add(-7 * 24 * time.Hour)
	domains, err := h.store.FindActiveForCNAMECheck(ctx, staleAfter)
	if err != nil {
		h.logger.Error("domain health: find active for CNAME check failed", "error", err)
		return
	}

	for _, d := range domains {
		if ctx.Err() != nil {
			return
		}

		// v2: skip CNAME check for CF-managed domains (CF zone handles DNS)
		if d.IsCFManaged() {
			continue
		}

		now := time.Now().UTC()
		ok := h.verifyCNAME(ctx, d.Domain)

		if ok {
			// CNAME valid — reset consecutive failures
			if err := h.store.UpdateCNAMECheck(ctx, d.Domain, now, 0); err != nil {
				h.logger.Error("domain health: CNAME check update failed", "error", err, "domain", d.Domain)
			}
			continue
		}

		// CNAME missing — increment consecutive failures
		// F-004: emit CNAME check failure metric
		metrics.DomainCNAMECheckFailures.Inc()
		failures := d.CNAMEConsecutiveFailures + 1
		h.logger.Warn("domain health: CNAME check failed",
			"domain", d.Domain, "tenant_id", d.TenantID, "consecutive_failures", failures)
		if err := h.store.UpdateCNAMECheck(ctx, d.Domain, now, failures); err != nil {
			h.logger.Error("domain health: CNAME check update failed", "error", err, "domain", d.Domain)
			continue
		}

		// At threshold (2 checks = ~14 days): degrade to failed
		maxFailures := h.graceDays / 7
		if maxFailures < 1 {
			maxFailures = 2
		}
		if failures >= maxFailures {
			// F-001 fix: transition to "removing" (not "failed") so that
			// DomainProvisioner.processRemoving() handles gitops cleanup.
			// This removes the IngressRoute + Certificate from the cluster,
			// preventing dangling domain takeover after CNAME loss.
			h.logger.Warn("domain health: CNAME lost — removing domain and cleaning up IngressRoute",
				"domain", d.Domain,
				"consecutive_failures", failures,
				"grace_days", h.graceDays)
			if _, err := transitionDomain(ctx, h.store, d.Domain, d.Status, statemachine.DomainRemove); err != nil {
				h.logger.Error("domain health: transition to removing failed", "error", err, "domain", d.Domain)
			}
		}
	}
}

// verifyCNAME checks if a domain's CNAME points to the expected target.
func (h *DomainHealthChecker) verifyCNAME(ctx context.Context, domain string) bool {
	cname, err := net.DefaultResolver.LookupCNAME(ctx, domain)
	if err != nil {
		return false
	}
	// CNAME returns with trailing dot (e.g., "cname.dev.getloopscale.com.")
	cname = strings.TrimSuffix(cname, ".")
	// SEC-006 fix: require dot-boundary to prevent partial suffix matches
	// (e.g., "evil-cname.dev.getloopscale.com" must NOT match "cname.dev.getloopscale.com")
	return cname == h.cnameTarget
}

// cleanupStalePending removes domains pending verification for longer than staleDays.
func (h *DomainHealthChecker) cleanupStalePending(ctx context.Context) {
	maxAge := time.Duration(h.staleDays) * 24 * time.Hour
	domains, err := h.store.FindStalePending(ctx, maxAge)
	if err != nil {
		h.logger.Error("domain health: find stale pending failed", "error", err)
		return
	}

	for _, d := range domains {
		if ctx.Err() != nil {
			return
		}
		// FIND-005 fix: transition to "removing" instead of direct delete.
		// This preserves the state machine invariant and lets the provisioner's
		// processRemoving handle actual deletion (preventing race with concurrent verify).
		if _, err := transitionDomain(ctx, h.store, d.Domain, d.Status, statemachine.DomainRemove); err != nil {
			h.logger.Error("domain health: stale cleanup transition failed", "error", err, "domain", d.Domain)
		} else {
			h.logger.Info("domain health: stale pending domain marked for removal", "domain", d.Domain, "age_days", h.staleDays)
		}
	}
}

// WithDeliveryDomainChanges asks for the domain change without a domain the checker fails,
// when its environment is registered for delivery.
func (h *DomainHealthChecker) WithDeliveryDomainChanges(c ports.DeliveryDomainChanges) *DomainHealthChecker {
	h.deliveryChanges = c
	return h
}

// checkProvisioningTimeout transitions domains stuck in "provisioning" > 1 hour to "failed".
// F-006: MEET-034 action #4 — prevents permanent stuck state.
func (h *DomainHealthChecker) checkProvisioningTimeout(ctx context.Context) {
	domains, err := h.store.FindStaleProvisioning(ctx, 1*time.Hour)
	if err != nil {
		h.logger.Error("domain health: find stale provisioning failed", "error", err)
		metrics.DomainHealthCheckerErrors.WithLabelValues("provisioning_timeout").Inc()
		return
	}

	for _, d := range domains {
		if ctx.Err() != nil {
			return
		}
		failed, err := nextDomainStatus(d.Domain, d.Status, statemachine.DomainProvisionTimeout)
		if err != nil {
			h.logger.Warn("domain health: provisioning timeout skipped, status moved on", "error", err, "domain", d.Domain)
			continue
		}
		if err := h.store.UpdateFailure(ctx, d.Domain, failed,
			"Provisioning timed out after 1 hour. Run `loopscale deploy` to retry."); err != nil {
			h.logger.Error("domain health: provisioning timeout transition failed", "error", err, "domain", d.Domain)
		} else {
			metrics.DomainProvisioningTimeouts.Inc()
			h.logger.Warn("domain health: domain provisioning timed out", "domain", d.Domain)
			leaveDomainList(ctx, h.deliveryChanges, d, h.logger)
		}
	}
}

// checkTLSExpiry monitors TLS certificate expiry for active domains.
// F-005: emits DomainTLSExpiryDays gauge per domain for alerting.
func (h *DomainHealthChecker) checkTLSExpiry(ctx context.Context) {
	domains, err := h.store.FindActiveWithTLSExpiry(ctx, 30) // within 30 days
	if err != nil {
		h.logger.Error("domain health: find TLS expiry failed", "error", err)
		metrics.DomainHealthCheckerErrors.WithLabelValues("tls_expiry").Inc()
		return
	}

	now := time.Now().UTC()
	for _, d := range domains {
		if d.TLSExpiresAt == nil {
			continue
		}
		daysUntilExpiry := d.TLSExpiresAt.Sub(now).Hours() / 24
		metrics.DomainTLSExpiryDays.WithLabelValues(d.Domain).Set(daysUntilExpiry)

		if daysUntilExpiry < 7 {
			h.logger.Warn("domain health: TLS certificate expiring soon",
				"domain", d.Domain, "days_remaining", int(daysUntilExpiry))
		}
	}
}

// verifyTXT checks DNS TXT records.
// CODE-007 fix: distinguishes NXDOMAIN from transient DNS errors.
func verifyTXT(ctx context.Context, resolver TXTResolver, domain, expectedToken string) (bool, error) {
	txtName := VerificationTXTName(domain)
	records, err := resolver.LookupTXT(ctx, txtName)
	if err != nil {
		// CODE-007 fix: NXDOMAIN is not an error — record just doesn't exist yet
		var dnsErr *net.DNSError
		if errors.As(err, &dnsErr) && dnsErr.IsNotFound {
			return false, nil
		}
		if strings.Contains(err.Error(), "no such host") {
			return false, nil
		}
		return false, err
	}
	for _, record := range records {
		if record == expectedToken {
			return true, nil
		}
	}
	return false, nil
}
